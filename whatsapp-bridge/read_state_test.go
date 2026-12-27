package main

import (
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	waProto "go.mau.fi/whatsmeow/binary/proto"
	"go.mau.fi/whatsmeow/types/events"
	waLog "go.mau.fi/whatsmeow/util/log"
	"google.golang.org/protobuf/proto"
)

type readStateRow struct {
	unreadCount    sql.NullInt64
	markedUnread   sql.NullInt64
	conversationTS int64
	observedAt     int64
}

func newReadStateStore(t *testing.T) *MessageStore {
	t.Helper()
	t.Setenv("WHATSAPP_MCP_DATA_DIR", t.TempDir())
	store, err := NewMessageStore(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { store.Close() })
	return store
}

func readStateConversation(id string, ts *uint64, unread *uint32, marked *bool) *waProto.Conversation {
	return &waProto.Conversation{
		ID:                    proto.String(id),
		ConversationTimestamp: ts,
		UnreadCount:           unread,
		MarkedAsUnread:        marked,
	}
}

func ingestReadState(t *testing.T, store *MessageStore, logger waLog.Logger, conversations ...*waProto.Conversation) {
	t.Helper()
	handleHistorySync(t.Context(), nil, store, &accountIdentity{}, &events.HistorySync{
		Data: &waProto.HistorySync{Conversations: conversations},
	}, logger)
}

func readStateRows(t *testing.T, store *MessageStore) map[string]readStateRow {
	t.Helper()
	rows, err := store.db.Query(`SELECT chat_jid, unread_count, marked_unread, conversation_ts, observed_at FROM chat_read_state_v1`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	out := make(map[string]readStateRow)
	for rows.Next() {
		var jid string
		var row readStateRow
		if err := rows.Scan(&jid, &row.unreadCount, &row.markedUnread, &row.conversationTS, &row.observedAt); err != nil {
			t.Fatal(err)
		}
		if _, exists := out[jid]; exists {
			t.Fatalf("duplicate read-state row for %q", jid)
		}
		out[jid] = row
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

func TestReadStateHistorySyncStoresExplicitSnapshots(t *testing.T) {
	store := newReadStateStore(t)
	nowBefore := time.Now().Unix()
	ingestReadState(t, store, waLog.Noop,
		readStateConversation("123:4@s.whatsapp.net", proto.Uint64(100), proto.Uint32(5), proto.Bool(false)),
		readStateConversation("zero@s.whatsapp.net", proto.Uint64(200), proto.Uint32(0), nil),
		readStateConversation("120363@g.us", proto.Uint64(300), nil, proto.Bool(true)),
		readStateConversation("absent@s.whatsapp.net", proto.Uint64(400), nil, nil),
		readStateConversation("notimestamp@s.whatsapp.net", nil, proto.Uint32(1), proto.Bool(false)),
		readStateConversation("zerotimestamp@s.whatsapp.net", proto.Uint64(0), proto.Uint32(1), proto.Bool(false)),
		readStateConversation("hugetimestamp@s.whatsapp.net", proto.Uint64(uint64(maxStoreTimestampUnix)+1), proto.Uint32(1), proto.Bool(false)),
		readStateConversation("overflowtimestamp@s.whatsapp.net", proto.Uint64(^uint64(0)), proto.Uint32(1), proto.Bool(false)),
		readStateConversation("stale@s.whatsapp.net", proto.Uint64(500), proto.Uint32(4), nil),
	)
	nowAfter := time.Now().Unix()

	rows := readStateRows(t, store)
	if len(rows) != 4 {
		t.Fatalf("stored %d snapshots, want 4: %+v", len(rows), rows)
	}
	for _, ignored := range []string{"absent@s.whatsapp.net", "notimestamp@s.whatsapp.net", "zerotimestamp@s.whatsapp.net", "hugetimestamp@s.whatsapp.net", "overflowtimestamp@s.whatsapp.net"} {
		if _, ok := rows[ignored]; ok {
			t.Fatalf("stored unusable snapshot for %s", ignored)
		}
	}

	normalized, ok := rows["123@s.whatsapp.net"]
	if !ok || !normalized.unreadCount.Valid || normalized.unreadCount.Int64 != 5 ||
		!normalized.markedUnread.Valid || normalized.markedUnread.Int64 != 0 ||
		normalized.conversationTS != 100 {
		t.Fatalf("normalized snapshot = %+v, ok=%v", normalized, ok)
	}
	if normalized.observedAt < nowBefore || normalized.observedAt > nowAfter {
		t.Fatalf("observed_at = %d, want within [%d, %d]", normalized.observedAt, nowBefore, nowAfter)
	}

	zero, ok := rows["zero@s.whatsapp.net"]
	if !ok || !zero.unreadCount.Valid || zero.unreadCount.Int64 != 0 || zero.markedUnread.Valid || zero.conversationTS != 200 {
		t.Fatalf("zero snapshot = %+v, ok=%v", zero, ok)
	}

	markedOnly, ok := rows["120363@g.us"]
	if !ok || markedOnly.unreadCount.Valid || !markedOnly.markedUnread.Valid || markedOnly.markedUnread.Int64 != 1 || markedOnly.conversationTS != 300 {
		t.Fatalf("marked-only snapshot = %+v, ok=%v", markedOnly, ok)
	}

	stale := rows["stale@s.whatsapp.net"]
	if !stale.unreadCount.Valid || stale.unreadCount.Int64 != 4 || stale.markedUnread.Valid || stale.conversationTS != 500 {
		t.Fatalf("initial stale fixture = %+v", stale)
	}
	if _, err := store.db.Exec(`UPDATE chat_read_state_v1 SET observed_at = 777 WHERE chat_jid = 'stale@s.whatsapp.net'`); err != nil {
		t.Fatal(err)
	}
	ingestReadState(t, store, waLog.Noop,
		readStateConversation("stale@s.whatsapp.net", proto.Uint64(400), proto.Uint32(9), proto.Bool(true)),
	)
	staleAfter := readStateRows(t, store)["stale@s.whatsapp.net"]
	if !staleAfter.unreadCount.Valid || staleAfter.unreadCount.Int64 != 4 || staleAfter.markedUnread.Valid ||
		staleAfter.conversationTS != 500 || staleAfter.observedAt != 777 {
		t.Fatalf("stale snapshot overwrote newer state: %+v", staleAfter)
	}

	var messages int
	if err := store.db.QueryRow(`SELECT count(*) FROM messages`).Scan(&messages); err != nil {
		t.Fatal(err)
	}
	if messages != 0 {
		t.Fatalf("read-state ingestion invented %d messages", messages)
	}
}

type readStateCaptureLogger struct {
	mu    sync.Mutex
	lines []string
}

func (l *readStateCaptureLogger) append(line string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.lines = append(l.lines, line)
}

func (l *readStateCaptureLogger) Warnf(msg string, args ...interface{}) {
	l.append(fmt.Sprintf(msg, args...))
}

func (l *readStateCaptureLogger) Errorf(msg string, args ...interface{}) {
	l.append(fmt.Sprintf(msg, args...))
}

func (l *readStateCaptureLogger) Infof(msg string, args ...interface{}) {
	l.append(fmt.Sprintf(msg, args...))
}

func (l *readStateCaptureLogger) Debugf(msg string, args ...interface{}) {
	l.append(fmt.Sprintf(msg, args...))
}

func (l *readStateCaptureLogger) Sub(string) waLog.Logger { return l }

func TestReadStateStoreFailureIsSanitized(t *testing.T) {
	store := newReadStateStore(t)
	if _, err := store.db.Exec(`CREATE TRIGGER fail_read_state BEFORE INSERT ON chat_read_state_v1
		BEGIN SELECT RAISE(ABORT, 'sensitive fixture 987654321@s.whatsapp.net'); END;`); err != nil {
		t.Fatal(err)
	}
	logger := &readStateCaptureLogger{}
	ingestReadState(t, store, logger,
		readStateConversation("987654321@s.whatsapp.net", proto.Uint64(100), proto.Uint32(1), proto.Bool(true)),
	)
	if rows := readStateRows(t, store); len(rows) != 0 {
		t.Fatalf("failed snapshot stored rows: %+v", rows)
	}
	if len(logger.lines) == 0 {
		t.Fatal("expected a warning for the failed snapshot")
	}
	for _, line := range logger.lines {
		for _, sensitive := range []string{"987654321", "@s.whatsapp.net", "sensitive", "fixture", "RAISE"} {
			if strings.Contains(line, sensitive) {
				t.Fatalf("warning leaked %q: %q", sensitive, line)
			}
		}
	}
}

func readStateLegacyV2DB(t *testing.T, dir string) *sql.DB {
	t.Helper()
	t.Setenv("WHATSAPP_MCP_DATA_DIR", dir)
	dsn, err := storeDSN("messages.db")
	if err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite3", dsn)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`
		CREATE TABLE chats (jid TEXT PRIMARY KEY, name TEXT, last_message_time TIMESTAMP);
		CREATE TABLE messages (
			id TEXT, chat_jid TEXT, sender TEXT, content TEXT, timestamp TIMESTAMP, is_from_me BOOLEAN,
			media_type TEXT, filename TEXT, url TEXT, media_key BLOB, file_sha256 BLOB,
			file_enc_sha256 BLOB, file_length INTEGER, direct_path TEXT,
			PRIMARY KEY (id, chat_jid), FOREIGN KEY (chat_jid) REFERENCES chats(jid)
		);
		INSERT INTO chats VALUES ('legacy@s.whatsapp.net', 'Legacy fixture', '2025-01-01 00:00:00+00:00');
		INSERT INTO messages (id, chat_jid, sender, content, timestamp, is_from_me)
			VALUES ('legacy-id', 'legacy@s.whatsapp.net', 'legacy@s.whatsapp.net', 'legacy fixture', '2025-01-01 00:00:00+00:00', 0);
		PRAGMA user_version = 2;
	`); err != nil {
		db.Close()
		t.Fatal(err)
	}
	return db
}

func TestReadStateMigrationReopenBackupAndOldReader(t *testing.T) {
	dir := t.TempDir()
	legacy := readStateLegacyV2DB(t, dir)
	var tablesBefore, version int
	if err := legacy.QueryRow(`SELECT count(*) FROM sqlite_schema WHERE type='table' AND name IN ('chats','messages')`).Scan(&tablesBefore); err != nil || tablesBefore != 2 {
		legacy.Close()
		t.Fatalf("legacy tables = %d, err = %v", tablesBefore, err)
	}
	if err := legacy.QueryRow(`PRAGMA user_version`).Scan(&version); err != nil || version != 2 {
		legacy.Close()
		t.Fatalf("legacy version = %d, err = %v", version, err)
	}
	if err := legacy.Close(); err != nil {
		t.Fatal(err)
	}

	store, err := NewMessageStore(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if err := store.db.QueryRow(`PRAGMA user_version`).Scan(&version); err != nil || version != 2 {
		store.Close()
		t.Fatalf("migrated version = %d, err = %v, want 2", version, err)
	}
	ingestReadState(t, store, waLog.Noop,
		readStateConversation("snapshot@s.whatsapp.net", proto.Uint64(250), proto.Uint32(3), nil),
		readStateConversation("marks@whatsapp.net", proto.Uint64(260), nil, proto.Bool(true)),
	)
	rowsBefore := readStateRows(t, store)
	if len(rowsBefore) != 2 || rowsBefore["snapshot@s.whatsapp.net"].unreadCount.Int64 != 3 {
		store.Close()
		t.Fatalf("stored snapshots = %+v", rowsBefore)
	}

	var tableSQLBefore string
	if err := store.db.QueryRow(`SELECT sql FROM sqlite_schema WHERE type='table' AND name='chat_read_state_v1'`).Scan(&tableSQLBefore); err != nil {
		store.Close()
		t.Fatal(err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}

	for i := 0; i < 2; i++ {
		reopened, err := NewMessageStore(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		var tableSQLAfter string
		if err := reopened.db.QueryRow(`SELECT sql FROM sqlite_schema WHERE type='table' AND name='chat_read_state_v1'`).Scan(&tableSQLAfter); err != nil {
			reopened.Close()
			t.Fatal(err)
		}
		if tableSQLAfter != tableSQLBefore {
			reopened.Close()
			t.Fatalf("read-state schema changed on reopen:\nbefore %s\nafter  %s", tableSQLBefore, tableSQLAfter)
		}
		if rows := readStateRows(t, reopened); len(rows) != 2 ||
			rows["snapshot@s.whatsapp.net"].conversationTS != 250 ||
			!rows["marks@whatsapp.net"].markedUnread.Valid || rows["marks@whatsapp.net"].markedUnread.Int64 != 1 {
			reopened.Close()
			t.Fatalf("reopened snapshots = %+v", rows)
		}
		if err := reopened.db.QueryRow(`PRAGMA user_version`).Scan(&version); err != nil || version != 2 {
			reopened.Close()
			t.Fatalf("reopened version = %d, err = %v", version, err)
		}
		if migrated := migrateMessages(t.Context(), reopened.db); migrated != nil {
			reopened.Close()
			t.Fatalf("old v2 reader migration failed: %v", migrated)
		}
		if rows := readStateRows(t, reopened); len(rows) != 2 {
			reopened.Close()
			t.Fatalf("old v2 reader changed snapshots: %+v", rows)
		}
		if err := reopened.Close(); err != nil {
			t.Fatal(err)
		}
	}

	sourceBytes, err := os.ReadFile(filepath.Join(dir, "messages.db"))
	if err != nil {
		t.Fatal(err)
	}
	restoreDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(restoreDir, "messages.db"), sourceBytes, 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("WHATSAPP_MCP_DATA_DIR", restoreDir)
	restored, err := NewMessageStore(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer restored.Close()
	if err := restored.db.QueryRow(`PRAGMA user_version`).Scan(&version); err != nil || version != 2 {
		t.Fatalf("restored version = %d, err = %v", version, err)
	}
	rowsAfter := readStateRows(t, restored)
	if len(rowsAfter) != 2 || rowsAfter["snapshot@s.whatsapp.net"] != rowsBefore["snapshot@s.whatsapp.net"] ||
		rowsAfter["marks@whatsapp.net"] != rowsBefore["marks@whatsapp.net"] {
		t.Fatalf("restored snapshots = %+v, before = %+v", rowsAfter, rowsBefore)
	}
	var legacyText string
	if err := restored.db.QueryRow(`SELECT content FROM messages WHERE id='legacy-id'`).Scan(&legacyText); err != nil || legacyText != "legacy fixture" {
		t.Fatalf("restored legacy message = %q, err = %v", legacyText, err)
	}
	var tablesAfter int
	if err := restored.db.QueryRow(`SELECT count(*) FROM sqlite_schema WHERE type='table' AND name IN ('chats','messages')`).Scan(&tablesAfter); err != nil || tablesAfter != 2 {
		t.Fatalf("restored legacy tables = %d, err = %v", tablesAfter, err)
	}
}

func TestReadStateMigrationRejectsConflictingSchemaObject(t *testing.T) {
	dir := t.TempDir()
	legacy := readStateLegacyV2DB(t, dir)
	if _, err := legacy.Exec(`CREATE VIEW chat_read_state_v1 AS SELECT 1 AS conflict`); err != nil {
		legacy.Close()
		t.Fatal(err)
	}
	if err := legacy.Close(); err != nil {
		t.Fatal(err)
	}
	if store, err := NewMessageStore(t.Context()); err == nil {
		store.Close()
		t.Fatal("accepted a conflicting chat_read_state_v1 view")
	}
	t.Setenv("WHATSAPP_MCP_DATA_DIR", dir)
	dsn, err := storeDSN("messages.db")
	if err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite3", dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var version, views int
	if err := db.QueryRow(`PRAGMA user_version`).Scan(&version); err != nil || version != 2 {
		t.Fatalf("version after failed read-state setup = %d, err = %v", version, err)
	}
	if err := db.QueryRow(`SELECT count(*) FROM sqlite_schema WHERE type='view' AND name='chat_read_state_v1'`).Scan(&views); err != nil || views != 1 {
		t.Fatalf("conflicting view count = %d, err = %v", views, err)
	}
}
