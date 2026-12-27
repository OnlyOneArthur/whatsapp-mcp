package main

import (
	"context"
	"errors"
	"fmt"
	"runtime"
	"testing"
	"time"

	waProto "go.mau.fi/whatsmeow/binary/proto"
	"go.mau.fi/whatsmeow/types/events"
	waLog "go.mau.fi/whatsmeow/util/log"
	"google.golang.org/protobuf/proto"
)

const historyPerfMessages = 128

func syntheticHistorySync(iteration, count int, chatJID string) *events.HistorySync {
	entries := make([]*waProto.HistorySyncMsg, 0, count)
	for i := 0; i < count; i++ {
		id := fmt.Sprintf("perf-%d-%d", iteration, i)
		timestamp := uint64(1_700_000_000 + iteration*count + i)
		entries = append(entries, &waProto.HistorySyncMsg{Message: &waProto.WebMessageInfo{
			Key:              &waProto.MessageKey{ID: proto.String(id), FromMe: proto.Bool(i%2 == 0)},
			MessageTimestamp: proto.Uint64(timestamp),
			Message:          &waProto.Message{Conversation: proto.String("synthetic history fixture")},
		}})
	}
	return &events.HistorySync{Data: &waProto.HistorySync{
		Conversations: []*waProto.Conversation{{
			ID:       proto.String(chatJID),
			Messages: entries,
		}},
	}}
}

type historyReaderStats struct {
	reads   int64
	totalNs int64
	errors  int64
	first   string
}

func startHistoryReader(ctx context.Context, store *MessageStore, chatJID string) func() historyReaderStats {
	stop := make(chan struct{})
	done := make(chan historyReaderStats)
	go func() {
		var stats historyReaderStats
		defer func() { done <- stats }()
		for {
			select {
			case <-stop:
				return
			default:
			}
			start := time.Now()
			var name string
			err := store.db.QueryRowContext(ctx, "SELECT name FROM chats WHERE jid = ?", chatJID).Scan(&name)
			elapsed := time.Since(start).Nanoseconds()
			if err != nil {
				stats.errors++
				if stats.first == "" {
					stats.first = err.Error()
				}
			} else {
				stats.reads++
				stats.totalNs += elapsed
			}
			time.Sleep(100 * time.Microsecond)
		}
	}()
	return func() historyReaderStats {
		close(stop)
		return <-done
	}
}

func benchmarkHistorySyncWrites(b *testing.B, concurrentReader bool) {
	b.ReportAllocs()
	b.Setenv("WHATSAPP_MCP_DATA_DIR", b.TempDir())
	store, err := NewMessageStore(context.Background())
	if err != nil {
		b.Fatal(err)
	}
	defer store.Close()
	const chatJID = "100@s.whatsapp.net"
	if _, err := store.db.Exec("INSERT INTO chats (jid, name, last_message_time) VALUES (?, ?, ?)",
		chatJID, "Perf Chat", time.Unix(1, 0)); err != nil {
		b.Fatal(err)
	}
	own := &accountIdentity{}
	var totalReads, totalErrors, totalReadNs int64
	firstReadError := ""
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		b.StopTimer()
		history := syntheticHistorySync(i, historyPerfMessages, chatJID)
		var stopReader func() historyReaderStats
		if concurrentReader {
			stopReader = startHistoryReader(context.Background(), store, chatJID)
		}
		b.StartTimer()
		handleHistorySync(context.Background(), nil, store, own, history, waLog.Noop)
		b.StopTimer()
		if stopReader != nil {
			stats := stopReader()
			totalReads += stats.reads
			totalErrors += stats.errors
			totalReadNs += stats.totalNs
			if firstReadError == "" {
				firstReadError = stats.first
			}
		}
		var count int
		if err := store.db.QueryRow("SELECT count(*) FROM messages WHERE chat_jid = ?", chatJID).Scan(&count); err != nil {
			b.Fatal(err)
		}
		if want := (i + 1) * historyPerfMessages; count != want {
			b.Fatalf("stored history rows = %d, want %d", count, want)
		}
	}
	if concurrentReader {
		b.ReportMetric(float64(totalReads)/float64(b.N), "reads/op")
		b.ReportMetric(float64(totalErrors)/float64(b.N), "read_errors/op")
		if totalReads > 0 {
			b.ReportMetric(float64(totalReadNs)/float64(totalReads), "read_avg_ns")
		}
		if firstReadError != "" {
			b.Logf("concurrent reader first error: %s", firstReadError)
		}
	}
}

func BenchmarkHistorySyncWrites(b *testing.B) {
	b.Run("solo", func(b *testing.B) { benchmarkHistorySyncWrites(b, false) })
	b.Run("concurrent_read", func(b *testing.B) { benchmarkHistorySyncWrites(b, true) })
}

func newHistoryTestStore(t *testing.T) *MessageStore {
	t.Helper()
	t.Setenv("WHATSAPP_MCP_DATA_DIR", t.TempDir())
	store, err := NewMessageStore(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := store.Close(); err != nil {
			t.Errorf("close history test store: %v", err)
		}
	})
	return store
}

type historyWarningLogger struct{ warnings []string }

func (l *historyWarningLogger) Warnf(msg string, args ...any) {
	l.warnings = append(l.warnings, fmt.Sprintf(msg, args...))
}
func (l *historyWarningLogger) Errorf(string, ...any) {}
func (l *historyWarningLogger) Infof(string, ...any)  {}
func (l *historyWarningLogger) Debugf(string, ...any) {}
func (l *historyWarningLogger) Sub(string) waLog.Logger {
	return l
}

func waitForHistoryDBWaiter(t *testing.T, store *MessageStore, want int64) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for store.db.Stats().WaitCount < want {
		if time.Now().After(deadline) {
			t.Fatalf("database waiter count = %d, want at least %d", store.db.Stats().WaitCount, want)
		}
		runtime.Gosched()
	}
}

func historyWriteForTest(id, chatJID, chatName, content string, seconds int64) historyMessageWrite {
	return historyMessageWrite{
		id: id, chatJID: chatJID, chatName: chatName,
		sender: "555@s.whatsapp.net", content: content,
		timestamp: time.Unix(seconds, 0),
	}
}

func TestHistoryBatchPreservesPerMessageAtomicityAndReplay(t *testing.T) {
	store := newHistoryTestStore(t)
	const chatJID = "100@s.whatsapp.net"
	if err := store.StoreMessage(t.Context(), "seed", chatJID, "", "555@s.whatsapp.net", "seed",
		time.Unix(100, 0), false, "", "", "", nil, nil, nil, 0); err != nil {
		t.Fatal(err)
	}
	if _, err := store.db.Exec(`CREATE TRIGGER fail_history_message BEFORE INSERT ON messages
		WHEN NEW.id = 'bad' BEGIN SELECT RAISE(ABORT, 'fixture history rollback'); END;`); err != nil {
		t.Fatal(err)
	}
	batch := []historyMessageWrite{
		historyWriteForTest("good-1", chatJID, "Fixture chat", "one", 200),
		historyWriteForTest("bad", chatJID, "Fixture chat", "bad", 300),
		historyWriteForTest("good-2", chatJID, "Fixture chat", "two", 150),
		historyWriteForTest("good-1", chatJID, "Fixture chat", "replayed", 400),
	}
	errs := store.storeHistoryBatch(t.Context(), batch)
	if len(errs) != len(batch) {
		t.Fatalf("batch result length = %d, want %d", len(errs), len(batch))
	}
	for i, err := range errs {
		wantErr := i == 1
		if (err != nil) != wantErr {
			t.Fatalf("batch error[%d] = %v, wantErr=%v", i, err, wantErr)
		}
	}
	var rows int
	if err := store.db.QueryRow("SELECT count(*) FROM messages WHERE id IN ('good-1', 'good-2')").Scan(&rows); err != nil || rows != 2 {
		t.Fatalf("stored good rows = %d, err = %v, want 2", rows, err)
	}
	var content string
	if err := store.db.QueryRow("SELECT content FROM messages WHERE id = 'good-1' AND chat_jid = ?", chatJID).Scan(&content); err != nil || content != "one" {
		t.Fatalf("good-1 content = %q, err = %v, want original fixture", content, err)
	}
	if err := store.db.QueryRow("SELECT content FROM messages WHERE id = 'good-2' AND chat_jid = ?", chatJID).Scan(&content); err != nil || content != "two" {
		t.Fatalf("good-2 content = %q, err = %v, want fixture", content, err)
	}
	var name string
	var last time.Time
	if err := store.db.QueryRow("SELECT name, last_message_time FROM chats WHERE jid = ?", chatJID).Scan(&name, &last); err != nil {
		t.Fatal(err)
	}
	if name != "Fixture chat" || last.Unix() != 200 {
		t.Fatalf("chat summary = %q/%d, want Fixture chat/200", name, last.Unix())
	}
}

func TestHistoryBatchCanceledContextStoresNothing(t *testing.T) {
	store := newHistoryTestStore(t)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	batch := []historyMessageWrite{
		historyWriteForTest("cancel-1", "100@s.whatsapp.net", "Fixture chat", "one", 200),
		historyWriteForTest("cancel-2", "100@s.whatsapp.net", "Fixture chat", "two", 300),
	}
	errs := store.storeHistoryBatch(ctx, batch)
	for i, err := range errs {
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("batch error[%d] = %v, want context.Canceled", i, err)
		}
	}
	var rows int
	if err := store.db.QueryRow("SELECT count(*) FROM messages").Scan(&rows); err != nil || rows != 0 {
		t.Fatalf("stored rows after canceled batch = %d, err = %v, want 0", rows, err)
	}
}

func TestHistoryFlushPersistsAcceptedBatchWhenCallerCancelsDuringBeginTx(t *testing.T) {
	store := newHistoryTestStore(t)
	store.db.SetMaxOpenConns(1)
	conn, err := store.db.Conn(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	const chatJID = "100@s.whatsapp.net"
	batch := []historyMessageWrite{
		historyWriteForTest("flush-hold-1", chatJID, "Fixture chat", "one", 200),
		historyWriteForTest("flush-hold-2", chatJID, "Fixture chat", "two", 300),
	}
	type flushResult struct {
		stored int
		ok     bool
	}
	done := make(chan flushResult, 1)
	go func() {
		stored, ok := flushHistoryBatch(ctx, store, batch, waLog.Noop)
		done <- flushResult{stored: stored, ok: ok}
	}()

	waitForHistoryDBWaiter(t, store, 1)
	cancel()
	if err := conn.Close(); err != nil {
		t.Fatal(err)
	}
	var result flushResult
	select {
	case result = <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("flushHistoryBatch did not finish after connection release")
	}
	if result.stored != len(batch) {
		t.Fatalf("stored count = %d, want %d", result.stored, len(batch))
	}
	if result.ok {
		t.Fatal("flush status = true after caller cancellation, want false")
	}
	var rows int
	if err := store.db.QueryRow("SELECT count(*) FROM messages WHERE id IN ('flush-hold-1', 'flush-hold-2')").Scan(&rows); err != nil || rows != len(batch) {
		t.Fatalf("accepted rows = %d, err = %v, want %d", rows, err, len(batch))
	}
}

func TestHistoryBatchCanceledWhileBeginTxWaitsLeavesNothingDurable(t *testing.T) {
	store := newHistoryTestStore(t)
	store.db.SetMaxOpenConns(1)
	conn, err := store.db.Conn(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	const chatJID = "100@s.whatsapp.net"
	batch := []historyMessageWrite{
		historyWriteForTest("direct-hold-1", chatJID, "Fixture chat", "one", 200),
		historyWriteForTest("direct-hold-2", chatJID, "Fixture chat", "two", 300),
	}
	done := make(chan []error, 1)
	go func() { done <- store.storeHistoryBatch(ctx, batch) }()

	waitForHistoryDBWaiter(t, store, 1)
	cancel()
	if err := conn.Close(); err != nil {
		t.Fatal(err)
	}
	var errs []error
	select {
	case errs = <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("storeHistoryBatch did not finish after cancellation")
	}
	for i, err := range errs {
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("batch error[%d] = %v, want context.Canceled", i, err)
		}
	}
	var rows int
	if err := store.db.QueryRow("SELECT count(*) FROM messages").Scan(&rows); err != nil || rows != 0 {
		t.Fatalf("stored rows after canceled batch = %d, err = %v, want 0", rows, err)
	}
}

func TestHistoryFlushLogsSanitizedRecoveryTimeout(t *testing.T) {
	store := newHistoryTestStore(t)
	store.db.SetMaxOpenConns(1)
	conn, err := store.db.Conn(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()

	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	logger := &historyWarningLogger{}
	batch := []historyMessageWrite{
		historyWriteForTest("timeout-1", "100@s.whatsapp.net", "Fixture chat", "secret fixture payload", 200),
	}
	type flushResult struct {
		stored int
		ok     bool
	}
	done := make(chan flushResult, 1)
	go func() {
		stored, ok := flushHistoryBatch(ctx, store, batch, logger)
		done <- flushResult{stored: stored, ok: ok}
	}()

	waitForHistoryDBWaiter(t, store, 1)
	var result flushResult
	select {
	case result = <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("flushHistoryBatch did not finish at recovery timeout")
	}
	if result.stored != 0 || result.ok {
		t.Fatalf("flush result = %d/%v, want 0/false", result.stored, result.ok)
	}
	if len(logger.warnings) == 0 {
		t.Fatal("recovery timeout did not log a sanitized warning")
	}
	for _, warning := range logger.warnings {
		if warning != "Failed to store history message" {
			t.Fatalf("warning = %q, want sanitized fixture message", warning)
		}
	}
	if err := conn.Close(); err != nil {
		t.Fatal(err)
	}
	var rows int
	if err := store.db.QueryRow("SELECT count(*) FROM messages").Scan(&rows); err != nil || rows != 0 {
		t.Fatalf("stored rows after recovery timeout = %d, err = %v, want 0", rows, err)
	}
}

func TestHistorySyncBatchesManyMessages(t *testing.T) {
	store := newHistoryTestStore(t)
	const chatJID = "100@s.whatsapp.net"
	if _, err := store.db.Exec("INSERT INTO chats (jid, name, last_message_time) VALUES (?, ?, ?)",
		chatJID, "Fixture chat", time.Unix(1, 0)); err != nil {
		t.Fatal(err)
	}
	const messageCount = 130
	history := syntheticHistorySync(0, messageCount, chatJID)
	own := &accountIdentity{}
	handleHistorySync(t.Context(), nil, store, own, history, waLog.Noop)
	var rows int
	if err := store.db.QueryRow("SELECT count(*) FROM messages WHERE chat_jid = ?", chatJID).Scan(&rows); err != nil || rows != messageCount {
		t.Fatalf("history rows = %d, err = %v, want %d", rows, err, messageCount)
	}
	var last time.Time
	if err := store.db.QueryRow("SELECT last_message_time FROM chats WHERE jid = ?", chatJID).Scan(&last); err != nil {
		t.Fatal(err)
	}
	wantLast := int64(1_700_000_000 + messageCount - 1)
	if last.Unix() != wantLast {
		t.Fatalf("chat last timestamp = %d, want %d", last.Unix(), wantLast)
	}
}

func syntheticMediaHistorySync(iteration, count int, chatJID string) *events.HistorySync {
	entries := make([]*waProto.HistorySyncMsg, 0, count)
	for i := 0; i < count; i++ {
		id := fmt.Sprintf("perf-%d-%d", iteration, i)
		timestamp := uint64(1_700_000_000 + iteration*count + i)
		var body *waProto.Message
		switch i % 6 {
		case 3:
			body = &waProto.Message{DocumentMessage: &waProto.DocumentMessage{
				Caption:       proto.String("synthetic media caption"),
				FileName:      proto.String(fmt.Sprintf("fixture-%d.pdf", i)),
				URL:           proto.String("https://mmg.whatsapp.net/fixture-document"),
				DirectPath:    proto.String("/v/t62/fixture-document"),
				MediaKey:      []byte("fixture-document-key"),
				FileSHA256:    []byte("fixture-document-sha"),
				FileEncSHA256: []byte("fixture-document-enc"),
				FileLength:    proto.Uint64(1234),
			}}
		case 4:
			body = &waProto.Message{ImageMessage: &waProto.ImageMessage{
				Caption:       proto.String("synthetic image caption"),
				URL:           proto.String("https://mmg.whatsapp.net/fixture-image"),
				DirectPath:    proto.String("/v/t62/fixture-image"),
				MediaKey:      []byte("fixture-image-key"),
				FileSHA256:    []byte("fixture-image-sha"),
				FileEncSHA256: []byte("fixture-image-enc"),
				FileLength:    proto.Uint64(2345),
			}}
		case 5:
			body = &waProto.Message{DocumentMessage: &waProto.DocumentMessage{
				FileName:      proto.String(fmt.Sprintf("media-only-%d.bin", i)),
				URL:           proto.String("https://mmg.whatsapp.net/fixture-media-only"),
				DirectPath:    proto.String("/v/t62/fixture-media-only"),
				MediaKey:      []byte("fixture-media-only-key"),
				FileSHA256:    []byte("fixture-media-only-sha"),
				FileEncSHA256: []byte("fixture-media-only-enc"),
				FileLength:    proto.Uint64(3456),
			}}
		default:
			body = &waProto.Message{Conversation: proto.String("synthetic history fixture")}
		}
		entries = append(entries, &waProto.HistorySyncMsg{Message: &waProto.WebMessageInfo{
			Key:              &waProto.MessageKey{ID: proto.String(id), FromMe: proto.Bool(i%2 == 0)},
			MessageTimestamp: proto.Uint64(timestamp),
			Message:          body,
		}})
	}
	return &events.HistorySync{Data: &waProto.HistorySync{
		Conversations: []*waProto.Conversation{{
			ID:       proto.String(chatJID),
			Messages: entries,
		}},
	}}
}

func TestHistorySyncMediaMixWithConcurrentObserver(t *testing.T) {
	store := newHistoryTestStore(t)
	const chatJID = "100@s.whatsapp.net"
	if _, err := store.db.Exec("INSERT INTO chats (jid, name, last_message_time) VALUES (?, ?, ?)",
		chatJID, "Fixture chat", time.Unix(1, 0)); err != nil {
		t.Fatal(err)
	}
	const messageCount = 130
	history := syntheticMediaHistorySync(0, messageCount, chatJID)
	stop := make(chan struct{})
	ready := make(chan struct{})
	done := make(chan historyReaderStats, 1)
	go func() {
		var stats historyReaderStats
		first := true
		for {
			select {
			case <-stop:
				done <- stats
				return
			default:
			}
			start := time.Now()
			var count int
			err := store.db.QueryRowContext(t.Context(), "SELECT count(*) FROM messages WHERE chat_jid = ?", chatJID).Scan(&count)
			elapsed := time.Since(start).Nanoseconds()
			if err != nil {
				stats.errors++
				if stats.first == "" {
					stats.first = err.Error()
				}
			} else {
				stats.reads++
				stats.totalNs += elapsed
			}
			if first {
				close(ready)
				first = false
			}
			time.Sleep(100 * time.Microsecond)
		}
	}()
	<-ready
	own := &accountIdentity{}
	handleHistorySync(t.Context(), nil, store, own, history, waLog.Noop)
	close(stop)
	stats := <-done
	if stats.errors != 0 || stats.reads == 0 {
		t.Fatalf("concurrent observer reads/errors = %d/%d (%s), want positive reads and no errors", stats.reads, stats.errors, stats.first)
	}
	var rows, documents, images int
	if err := store.db.QueryRow("SELECT count(*) FROM messages WHERE chat_jid = ?", chatJID).Scan(&rows); err != nil || rows != messageCount {
		t.Fatalf("history rows = %d, err = %v, want %d", rows, err, messageCount)
	}
	if err := store.db.QueryRow("SELECT count(*) FROM messages WHERE chat_jid = ? AND media_type = 'document'", chatJID).Scan(&documents); err != nil {
		t.Fatal(err)
	}
	if err := store.db.QueryRow("SELECT count(*) FROM messages WHERE chat_jid = ? AND media_type = 'image'", chatJID).Scan(&images); err != nil {
		t.Fatal(err)
	}
	if documents != 43 || images != 21 {
		t.Fatalf("media mix documents/images = %d/%d, want 43/21", documents, images)
	}
	var mediaType, filename, content, directPath string
	var fileLength uint64
	if err := store.db.QueryRow(`SELECT media_type, filename, content, direct_path, file_length
		FROM messages WHERE id = 'perf-0-3' AND chat_jid = ?`, chatJID).Scan(&mediaType, &filename, &content, &directPath, &fileLength); err != nil {
		t.Fatal(err)
	}
	if mediaType != "document" || filename != "fixture-3.pdf" || content != "synthetic media caption" ||
		directPath != "/v/t62/fixture-document" || fileLength != 1234 {
		t.Fatalf("document fixture = %q/%q/%q/%q/%d", mediaType, filename, content, directPath, fileLength)
	}
	if err := store.db.QueryRow(`SELECT media_type, filename, content FROM messages
		WHERE id = 'perf-0-5' AND chat_jid = ?`, chatJID).Scan(&mediaType, &filename, &content); err != nil {
		t.Fatal(err)
	}
	if mediaType != "document" || filename != "media-only-5.bin" || content != "" {
		t.Fatalf("media-only fixture = %q/%q/%q", mediaType, filename, content)
	}
	if err := store.db.QueryRow(`SELECT media_type, filename, content FROM messages
		WHERE id = 'perf-0-4' AND chat_jid = ?`, chatJID).Scan(&mediaType, &filename, &content); err != nil {
		t.Fatal(err)
	}
	if mediaType != "image" || filename == "" || content != "synthetic image caption" {
		t.Fatalf("image fixture = %q/%q/%q", mediaType, filename, content)
	}
}

func TestHistoryReplayCanceledContextStoresNothing(t *testing.T) {
	store := newHistoryTestStore(t)
	store.db.SetMaxOpenConns(1)
	conn, err := store.db.Conn(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()

	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	const chatJID = "100@s.whatsapp.net"
	batch := []historyMessageWrite{
		historyWriteForTest("replay-canceled-1", chatJID, "Fixture chat", "one", 200),
		historyWriteForTest("replay-canceled-2", chatJID, "Fixture chat", "two", 300),
	}
	errs := make([]error, len(batch))
	errs = store.replayHistoryBatch(ctx, batch, errs)
	for i, err := range errs {
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("replay error[%d] = %v, want context.Canceled", i, err)
		}
	}
	if err := conn.Close(); err != nil {
		t.Fatal(err)
	}
	var rows int
	if err := store.db.QueryRow("SELECT count(*) FROM messages").Scan(&rows); err != nil || rows != 0 {
		t.Fatalf("stored rows after canceled replay = %d, err = %v, want 0", rows, err)
	}
}

func TestHistoryBatchCanceledContextDoesNotAcquireHeldConnection(t *testing.T) {
	store := newHistoryTestStore(t)
	store.db.SetMaxOpenConns(1)
	conn, err := store.db.Conn(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()

	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	batch := []historyMessageWrite{
		historyWriteForTest("held-1", "100@s.whatsapp.net", "Fixture chat", "one", 200),
		historyWriteForTest("held-2", "100@s.whatsapp.net", "Fixture chat", "two", 300),
	}
	errs := store.storeHistoryBatch(ctx, batch)
	for i, err := range errs {
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("batch error[%d] = %v, want context.Canceled", i, err)
		}
	}
	if err := conn.Close(); err != nil {
		t.Fatal(err)
	}
	var rows int
	if err := store.db.QueryRow("SELECT count(*) FROM messages").Scan(&rows); err != nil || rows != 0 {
		t.Fatalf("stored rows after canceled batch = %d, err = %v, want 0", rows, err)
	}
}
