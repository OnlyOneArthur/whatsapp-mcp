package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func openJournalTestDB(t *testing.T, path string) *sql.DB {
	t.Helper()
	uri := url.URL{
		Path:     filepath.ToSlash(path),
		RawQuery: "mode=rwc&_foreign_keys=on&_busy_timeout=5000",
	}
	db, err := sql.Open("sqlite3", "file:"+uri.EscapedPath()+"?"+uri.RawQuery)
	if err != nil {
		t.Fatalf("open journal test db: %v", err)
	}
	if err := db.Ping(); err != nil {
		_ = db.Close()
		t.Fatalf("ping journal test db: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return db
}

func newJournalTestStore(db *sql.DB, now func() time.Time) *idempotencyStore {
	store := newIdempotencyStore()
	store.db = db
	if now != nil {
		store.now = now
	}
	return store
}

func journalNowFunc(now *time.Time) func() time.Time {
	return func() time.Time { return *now }
}

func journalJSONExecutor(calls *atomic.Int32, status int, body any) func(http.ResponseWriter) {
	return func(w http.ResponseWriter) {
		if calls != nil {
			calls.Add(1)
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_ = json.NewEncoder(w).Encode(body)
	}
}

func journalSuccessBody(messageID string) SendMessageResponse {
	return SendMessageResponse{Success: true, Message: "Message sent", MessageID: messageID}
}

func journalTestDigest(recipient, message string) [32]byte {
	return textSendPayloadDigest(SendMessageRequest{Recipient: recipient, Message: message})
}

func TestJournalInitIsAdditiveAndPreservesSchemaVersion(t *testing.T) {
	path := filepath.Join(t.TempDir(), "messages.db")
	db := openJournalTestDB(t, path)
	ctx := context.Background()
	if err := migrateMessages(ctx, db); err != nil {
		t.Fatalf("migrateMessages: %v", err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO chats (jid, name, last_message_time) VALUES (?, ?, ?)`, "legacy@g.us", "Legacy", nil); err != nil {
		t.Fatalf("insert legacy chat: %v", err)
	}
	if err := initActionJournal(ctx, db); err != nil {
		t.Fatalf("first initActionJournal: %v", err)
	}
	if err := initActionJournal(ctx, db); err != nil {
		t.Fatalf("second initActionJournal: %v", err)
	}
	var version int
	if err := db.QueryRowContext(ctx, "PRAGMA user_version").Scan(&version); err != nil {
		t.Fatalf("read user_version: %v", err)
	}
	if version != 2 {
		t.Fatalf("user_version = %d, want 2", version)
	}
	var tableName string
	if err := db.QueryRowContext(ctx, `SELECT name FROM sqlite_master WHERE type = 'table' AND name = 'action_journal_v1'`).Scan(&tableName); err != nil {
		t.Fatalf("lookup action_journal_v1: %v", err)
	}
	var chatCount int
	if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM chats`).Scan(&chatCount); err != nil || chatCount != 1 {
		t.Fatalf("legacy chats after init = %d, err=%v, want 1", chatCount, err)
	}
	if err := initActionJournal(ctx, nil); err == nil {
		t.Fatal("initActionJournal(nil) = nil, want error")
	}
}

func TestJournalReopenReplaysConfirmedSendAndStoresSanitizedData(t *testing.T) {
	path := filepath.Join(t.TempDir(), "messages.db")
	db1 := openJournalTestDB(t, path)
	ctx := context.Background()
	if err := initActionJournal(ctx, db1); err != nil {
		t.Fatalf("initActionJournal: %v", err)
	}

	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	store1 := newJournalTestStore(db1, journalNowFunc(&now))
	key := "journal_key_1234567890"
	recipient := "15550001111@s.whatsapp.net"
	draft := "secret draft payload"
	digest := journalTestDigest(recipient, draft)
	messageID := "MSG-JOURNAL-1"
	var calls1 atomic.Int32
	first := httptest.NewRecorder()
	store1.handle(first, key, digest, journalJSONExecutor(&calls1, http.StatusOK, journalSuccessBody(messageID)))
	if first.Code != http.StatusOK || calls1.Load() != 1 {
		t.Fatalf("first status/calls = %d/%d, want 200/1; body=%s", first.Code, calls1.Load(), first.Body.String())
	}

	var rawKeyHash, rawDigest []byte
	var state, storedMessageID string
	var statusCode int
	if err := db1.QueryRowContext(ctx, `SELECT key_hash, payload_digest, state, status_code, message_id FROM action_journal_v1`).Scan(&rawKeyHash, &rawDigest, &state, &statusCode, &storedMessageID); err != nil {
		t.Fatalf("query journal row: %v", err)
	}
	if state != "confirmed" || statusCode != http.StatusOK || storedMessageID != messageID {
		t.Fatalf("journal row state/status/id = %q/%d/%q", state, statusCode, storedMessageID)
	}
	if len(rawKeyHash) != 32 || len(rawDigest) != 32 {
		t.Fatalf("journal hash lengths = %d/%d, want 32/32", len(rawKeyHash), len(rawDigest))
	}
	stored := string(rawKeyHash) + string(rawDigest) + state + storedMessageID
	for _, sensitive := range []string{key, recipient, draft, "Message sent", "success", "message_id"} {
		if strings.Contains(stored, sensitive) {
			t.Fatalf("journal stored sensitive/raw content %q", sensitive)
		}
	}

	if err := db1.Close(); err != nil {
		t.Fatalf("close db1: %v", err)
	}
	db2 := openJournalTestDB(t, path)
	if err := initActionJournal(ctx, db2); err != nil {
		t.Fatalf("reopen initActionJournal: %v", err)
	}
	store2 := newJournalTestStore(db2, journalNowFunc(&now))
	var calls2 atomic.Int32
	replay := httptest.NewRecorder()
	store2.handle(replay, key, digest, journalJSONExecutor(&calls2, http.StatusInternalServerError, journalSuccessBody("MUST-NOT-SEND")))
	if replay.Code != http.StatusOK || calls2.Load() != 0 {
		t.Fatalf("replay status/calls = %d/%d, want 200/0; body=%s", replay.Code, calls2.Load(), replay.Body.String())
	}
	var replayed SendMessageResponse
	if err := json.Unmarshal(replay.Body.Bytes(), &replayed); err != nil {
		t.Fatalf("decode replay: %v; body=%s", err, replay.Body.String())
	}
	if !replayed.Success || replayed.MessageID != messageID {
		t.Fatalf("replay payload = %+v, want success with %q", replayed, messageID)
	}

	conflict := httptest.NewRecorder()
	store2.handle(conflict, key, journalTestDigest(recipient, "different draft"), journalJSONExecutor(&calls2, http.StatusOK, journalSuccessBody("MUST-NOT-SEND")))
	if conflict.Code != http.StatusConflict || calls2.Load() != 0 || !strings.Contains(conflict.Body.String(), "idempotency_conflict") {
		t.Fatalf("conflict status/calls/body = %d/%d/%s", conflict.Code, calls2.Load(), conflict.Body.String())
	}
}

func TestJournalUnresolvedAndPendingReplayOnlyInProcess(t *testing.T) {
	path := filepath.Join(t.TempDir(), "messages.db")
	db := openJournalTestDB(t, path)
	ctx := context.Background()
	if err := initActionJournal(ctx, db); err != nil {
		t.Fatalf("initActionJournal: %v", err)
	}
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	store1 := newJournalTestStore(db, journalNowFunc(&now))

	pendingKey := "journal_pending_0001"
	pendingDigest := journalTestDigest("15550002222@s.whatsapp.net", "pending draft")
	pendingPayload := map[string]any{"success": false, "status": "pending_approval", "approval_id": "apr_0123456789abcdef"}
	var pendingCalls atomic.Int32
	firstPending := httptest.NewRecorder()
	store1.handle(firstPending, pendingKey, pendingDigest, journalJSONExecutor(&pendingCalls, http.StatusAccepted, pendingPayload))
	if firstPending.Code != http.StatusAccepted || pendingCalls.Load() != 1 {
		t.Fatalf("pending first status/calls = %d/%d", firstPending.Code, pendingCalls.Load())
	}
	replayPending := httptest.NewRecorder()
	store1.handle(replayPending, pendingKey, pendingDigest, journalJSONExecutor(&pendingCalls, http.StatusOK, journalSuccessBody("MUST-NOT-SEND")))
	if replayPending.Code != firstPending.Code || replayPending.Body.String() != firstPending.Body.String() || pendingCalls.Load() != 1 {
		t.Fatalf("in-process pending replay = %d/%q calls=%d", replayPending.Code, replayPending.Body.String(), pendingCalls.Load())
	}

	uncertainKey := "journal_uncertain_01"
	uncertainDigest := journalTestDigest("15550003333@s.whatsapp.net", "uncertain draft")
	var uncertainCalls atomic.Int32
	firstUncertain := httptest.NewRecorder()
	store1.handle(firstUncertain, uncertainKey, uncertainDigest, journalJSONExecutor(&uncertainCalls, http.StatusBadGateway, SendMessageResponse{Success: false, Message: "Delivery unknown"}))
	if firstUncertain.Code != http.StatusBadGateway || uncertainCalls.Load() != 1 {
		t.Fatalf("uncertain first status/calls = %d/%d", firstUncertain.Code, uncertainCalls.Load())
	}
	replayUncertain := httptest.NewRecorder()
	store1.handle(replayUncertain, uncertainKey, uncertainDigest, journalJSONExecutor(&uncertainCalls, http.StatusOK, journalSuccessBody("MUST-NOT-SEND")))
	if replayUncertain.Code != firstUncertain.Code || replayUncertain.Body.String() != firstUncertain.Body.String() || uncertainCalls.Load() != 1 {
		t.Fatalf("in-process uncertain replay = %d/%q calls=%d", replayUncertain.Code, replayUncertain.Body.String(), uncertainCalls.Load())
	}

	store2 := newJournalTestStore(db, journalNowFunc(&now))
	var restartCalls atomic.Int32
	for _, key := range []string{pendingKey, uncertainKey} {
		digest := pendingDigest
		if key == uncertainKey {
			digest = uncertainDigest
		}
		res := httptest.NewRecorder()
		store2.handle(res, key, digest, journalJSONExecutor(&restartCalls, http.StatusOK, journalSuccessBody("MUST-NOT-SEND")))
		if res.Code != http.StatusServiceUnavailable || !strings.Contains(res.Body.String(), "unknown_delivery") || restartCalls.Load() != 0 {
			t.Fatalf("restart key %q status/body/calls = %d/%s/%d", key, res.Code, res.Body.String(), restartCalls.Load())
		}
	}

	rows, err := db.QueryContext(ctx, `SELECT state, status_code, message_id FROM action_journal_v1 ORDER BY status_code`)
	if err != nil {
		t.Fatalf("query unresolved journal rows: %v", err)
	}
	defer rows.Close()
	var seen int
	for rows.Next() {
		var state, messageID string
		var statusCode int
		if err := rows.Scan(&state, &statusCode, &messageID); err != nil {
			t.Fatalf("scan unresolved journal row: %v", err)
		}
		seen++
		if state != "unresolved" || (statusCode != http.StatusAccepted && statusCode != http.StatusBadGateway) || messageID != "" {
			t.Fatalf("unresolved journal row = %q/%d/%q", state, statusCode, messageID)
		}
	}
	if err := rows.Err(); err != nil || seen != 2 {
		t.Fatalf("unresolved journal rows = %d, err=%v, want 2", seen, err)
	}
}

func TestJournalTwoStoresReservationFailsClosed(t *testing.T) {
	path := filepath.Join(t.TempDir(), "messages.db")
	db1 := openJournalTestDB(t, path)
	ctx := context.Background()
	if err := initActionJournal(ctx, db1); err != nil {
		t.Fatalf("initActionJournal: %v", err)
	}
	db2 := openJournalTestDB(t, path)
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	store1 := newJournalTestStore(db1, journalNowFunc(&now))
	store2 := newJournalTestStore(db2, journalNowFunc(&now))

	key := "journal_two_store_1"
	digest := journalTestDigest("15550004444@s.whatsapp.net", "two store draft")
	started := make(chan struct{})
	release := make(chan struct{})
	var calls1 atomic.Int32
	execute1 := func(w http.ResponseWriter) {
		calls1.Add(1)
		close(started)
		<-release
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_ = json.NewEncoder(w).Encode(journalSuccessBody("MSG-TWO-STORE"))
	}
	firstDone := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		rec := httptest.NewRecorder()
		store1.handle(rec, key, digest, execute1)
		firstDone <- rec
	}()
	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("first store did not reach execute")
	}

	var calls2 atomic.Int32
	second := httptest.NewRecorder()
	store2.handle(second, key, digest, journalJSONExecutor(&calls2, http.StatusOK, journalSuccessBody("MUST-NOT-SEND")))
	if second.Code != http.StatusServiceUnavailable || !strings.Contains(second.Body.String(), "unknown_delivery") || calls2.Load() != 0 {
		t.Fatalf("second store pending status/body/calls = %d/%s/%d", second.Code, second.Body.String(), calls2.Load())
	}
	conflict := httptest.NewRecorder()
	store2.handle(conflict, key, journalTestDigest("15550004444@s.whatsapp.net", "changed"), journalJSONExecutor(&calls2, http.StatusOK, journalSuccessBody("MUST-NOT-SEND")))
	if conflict.Code != http.StatusConflict || calls2.Load() != 0 || !strings.Contains(conflict.Body.String(), "idempotency_conflict") {
		t.Fatalf("second store conflict status/body/calls = %d/%s/%d", conflict.Code, conflict.Body.String(), calls2.Load())
	}

	close(release)
	select {
	case first := <-firstDone:
		if first.Code != http.StatusOK || calls1.Load() != 1 {
			t.Fatalf("first store status/calls = %d/%d; body=%s", first.Code, calls1.Load(), first.Body.String())
		}
	case <-time.After(2 * time.Second):
		t.Fatal("first store did not finish")
	}

	replay := httptest.NewRecorder()
	store2.handle(replay, key, digest, journalJSONExecutor(&calls2, http.StatusOK, journalSuccessBody("MUST-NOT-SEND")))
	if replay.Code != http.StatusOK || calls2.Load() != 0 {
		t.Fatalf("confirmed replay status/calls = %d/%d", replay.Code, calls2.Load())
	}
	var body SendMessageResponse
	if err := json.Unmarshal(replay.Body.Bytes(), &body); err != nil || !body.Success || body.MessageID != "MSG-TWO-STORE" {
		t.Fatalf("confirmed replay body = %s, err=%v", replay.Body.String(), err)
	}
}

func TestJournalExpiryReclaimsReservationAndConfirmedEntry(t *testing.T) {
	path := filepath.Join(t.TempDir(), "messages.db")
	db := openJournalTestDB(t, path)
	ctx := context.Background()
	if err := initActionJournal(ctx, db); err != nil {
		t.Fatalf("initActionJournal: %v", err)
	}
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	store1 := newJournalTestStore(db, journalNowFunc(&now))

	crashKey := "journal_crash_key_01"
	crashDigest := journalTestDigest("15550005555@s.whatsapp.net", "crash draft")
	begin := store1.begin(crashKey, crashDigest)
	if begin.state != idempotencyProceed || begin.entry == nil {
		t.Fatalf("crash reservation state = %v, want proceed", begin.state)
	}
	store2 := newJournalTestStore(db, journalNowFunc(&now))
	var calls atomic.Int32
	blocked := httptest.NewRecorder()
	store2.handle(blocked, crashKey, crashDigest, journalJSONExecutor(&calls, http.StatusOK, journalSuccessBody("MUST-NOT-SEND")))
	if blocked.Code != http.StatusServiceUnavailable || calls.Load() != 0 {
		t.Fatalf("unexpired crash reservation status/calls = %d/%d", blocked.Code, calls.Load())
	}

	confirmedKey := "journal_confirmed_01"
	confirmedDigest := journalTestDigest("15550006666@s.whatsapp.net", "confirmed draft")
	confirmed := store2.begin(confirmedKey, confirmedDigest)
	if confirmed.state != idempotencyProceed {
		t.Fatalf("confirmed reservation state = %v, want proceed", confirmed.state)
	}
	store2.finish(confirmed.entry, idempotentResponse{status: http.StatusOK, body: []byte(`{"success":true,"message":"Message sent","message_id":"MSG-EXP"}`)})

	now = now.Add(idempotencyRetention)
	store3 := newJournalTestStore(db, journalNowFunc(&now))
	reclaimedCrash := store3.begin(crashKey, crashDigest)
	if reclaimedCrash.state != idempotencyProceed {
		t.Fatalf("expired crash reservation state = %v, want proceed", reclaimedCrash.state)
	}
	reclaimedConfirmed := store3.begin(confirmedKey, confirmedDigest)
	if reclaimedConfirmed.state != idempotencyProceed {
		t.Fatalf("expired confirmed entry state = %v, want proceed", reclaimedConfirmed.state)
	}
}

func TestJournalCapacityAndDBErrorsFailClosed(t *testing.T) {
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)

	t.Run("capacity", func(t *testing.T) {
		if maxIdempotencyKeys != 1024 {
			t.Fatalf("maxIdempotencyKeys = %d, want 1024", maxIdempotencyKeys)
		}
		path := filepath.Join(t.TempDir(), "messages.db")
		db := openJournalTestDB(t, path)
		if err := initActionJournal(context.Background(), db); err != nil {
			t.Fatalf("initActionJournal: %v", err)
		}
		store := newJournalTestStore(db, journalNowFunc(&now))
		store.max = 2
		for i := range 2 {
			key := "journal_capacity_" + string(rune('a'+i))
			digest := journalTestDigest("15550007777@s.whatsapp.net", "capacity draft "+key)
			res := store.begin(key, digest)
			if res.state != idempotencyProceed {
				t.Fatalf("capacity begin %d state = %v, want proceed", i, res.state)
			}
			store.finish(res.entry, idempotentResponse{status: http.StatusOK, body: []byte(`{"success":true,"message":"Message sent","message_id":"MSG-CAP"}`)})
		}
		var calls atomic.Int32
		full := httptest.NewRecorder()
		store.handle(full, "journal_capacity_c", journalTestDigest("15550007777@s.whatsapp.net", "capacity draft c"), journalJSONExecutor(&calls, http.StatusOK, journalSuccessBody("MUST-NOT-SEND")))
		if full.Code != http.StatusTooManyRequests || !strings.Contains(full.Body.String(), "idempotency_full") || calls.Load() != 0 {
			t.Fatalf("capacity full status/body/calls = %d/%s/%d", full.Code, full.Body.String(), calls.Load())
		}
		now = now.Add(idempotencyRetention)
		afterExpiry := store.begin("journal_capacity_c", journalTestDigest("15550007777@s.whatsapp.net", "capacity draft c"))
		if afterExpiry.state != idempotencyProceed {
			t.Fatalf("capacity after expiry state = %v, want proceed", afterExpiry.state)
		}
	})

	t.Run("reservation db error fails closed", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "messages.db")
		db := openJournalTestDB(t, path)
		store := newJournalTestStore(db, journalNowFunc(&now))
		var calls atomic.Int32
		rec := httptest.NewRecorder()
		store.handle(rec, "journal_error_key_1", journalTestDigest("15550008888@s.whatsapp.net", "error draft"), journalJSONExecutor(&calls, http.StatusOK, journalSuccessBody("MUST-NOT-SEND")))
		if rec.Code != http.StatusServiceUnavailable || !strings.Contains(rec.Body.String(), "unknown_delivery") || calls.Load() != 0 {
			t.Fatalf("reservation error status/body/calls = %d/%s/%d", rec.Code, rec.Body.String(), calls.Load())
		}
	})

	t.Run("completion db error fails closed", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "messages.db")
		db := openJournalTestDB(t, path)
		if err := initActionJournal(context.Background(), db); err != nil {
			t.Fatalf("initActionJournal: %v", err)
		}
		store := newJournalTestStore(db, journalNowFunc(&now))
		var calls atomic.Int32
		execute := func(w http.ResponseWriter) {
			calls.Add(1)
			_ = db.Close()
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusOK)
			_ = json.NewEncoder(w).Encode(journalSuccessBody("MSG-CLOSED"))
		}
		rec := httptest.NewRecorder()
		store.handle(rec, "journal_error_key_2", journalTestDigest("15550009999@s.whatsapp.net", "completion error draft"), execute)
		if rec.Code != http.StatusServiceUnavailable || !strings.Contains(rec.Body.String(), "unknown_delivery") || calls.Load() != 1 {
			t.Fatalf("completion error status/body/calls = %d/%s/%d", rec.Code, rec.Body.String(), calls.Load())
		}
		var retryCalls atomic.Int32
		retry := httptest.NewRecorder()
		store.handle(retry, "journal_error_key_2", journalTestDigest("15550009999@s.whatsapp.net", "completion error draft"), journalJSONExecutor(&retryCalls, http.StatusOK, journalSuccessBody("MUST-NOT-SEND")))
		if retry.Code != http.StatusServiceUnavailable || retryCalls.Load() != 0 {
			t.Fatalf("retry after completion error status/calls = %d/%d", retry.Code, retryCalls.Load())
		}
	})
}

func TestJournalInitRejectsIncompatibleSchema(t *testing.T) {
	ctx := context.Background()
	baseLookalike := `CREATE TABLE action_journal_v1 (
		key_hash BLOB,
		payload_digest BLOB NOT NULL,
		state TEXT NOT NULL,
		status_code INTEGER NOT NULL,
		message_id TEXT NOT NULL,
		created_at INTEGER NOT NULL,
		expires_at INTEGER NOT NULL
	)`
	cases := []struct {
		name  string
		setup func(*testing.T, *sql.DB)
	}{
		{
			name: "missing uniqueness on key_hash",
			setup: func(t *testing.T, db *sql.DB) {
				if _, err := db.ExecContext(ctx, baseLookalike); err != nil {
					t.Fatalf("create lookalike table: %v", err)
				}
			},
		},
		{
			name: "lookalike view",
			setup: func(t *testing.T, db *sql.DB) {
				if _, err := db.ExecContext(ctx, `CREATE VIEW action_journal_v1 AS SELECT CAST('' AS BLOB) AS key_hash, CAST('' AS BLOB) AS payload_digest, 'reserved' AS state, 0 AS status_code, '' AS message_id, 0 AS created_at, 0 AS expires_at`); err != nil {
					t.Fatalf("create lookalike view: %v", err)
				}
			},
		},
		{
			name: "trigger on journal table",
			setup: func(t *testing.T, db *sql.DB) {
				if err := initActionJournal(ctx, db); err != nil {
					t.Fatalf("init valid journal for trigger setup: %v", err)
				}
				if _, err := db.ExecContext(ctx, `CREATE TRIGGER action_journal_v1_noop AFTER INSERT ON action_journal_v1 BEGIN SELECT 1; END`); err != nil {
					t.Fatalf("create journal trigger: %v", err)
				}
			},
		},
		{
			name: "missing columns",
			setup: func(t *testing.T, db *sql.DB) {
				if _, err := db.ExecContext(ctx, `CREATE TABLE action_journal_v1 (key_hash BLOB PRIMARY KEY)`); err != nil {
					t.Fatalf("create incomplete lookalike table: %v", err)
				}
			},
		},
		{
			name: "unique index not solely on key_hash",
			setup: func(t *testing.T, db *sql.DB) {
				if _, err := db.ExecContext(ctx, baseLookalike); err != nil {
					t.Fatalf("create lookalike table: %v", err)
				}
				if _, err := db.ExecContext(ctx, `CREATE UNIQUE INDEX action_journal_v1_composite_unique ON action_journal_v1(key_hash, payload_digest)`); err != nil {
					t.Fatalf("create composite unique index: %v", err)
				}
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "messages.db")
			db := openJournalTestDB(t, path)
			tc.setup(t, db)
			err := initActionJournal(ctx, db)
			if err == nil {
				t.Fatalf("initActionJournal accepted incompatible schema %q", tc.name)
			}
			if err.Error() != "action journal schema is incompatible" {
				t.Fatalf("initActionJournal error = %q, want sanitized schema error", err.Error())
			}
		})
	}
}

func TestJournalInitAllowsValidRepeatAndReopen(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "messages.db")
	db1 := openJournalTestDB(t, path)
	if err := initActionJournal(ctx, db1); err != nil {
		t.Fatalf("first initActionJournal: %v", err)
	}
	if err := initActionJournal(ctx, db1); err != nil {
		t.Fatalf("repeat initActionJournal: %v", err)
	}
	if err := db1.Close(); err != nil {
		t.Fatalf("close db1: %v", err)
	}
	db2 := openJournalTestDB(t, path)
	if err := initActionJournal(ctx, db2); err != nil {
		t.Fatalf("reopen initActionJournal: %v", err)
	}
}

func TestJournalConfirmedMessageIDRejectsTrimmedInvalidIDsAndRestartReplay(t *testing.T) {
	valid := idempotentResponse{status: http.StatusOK, body: []byte(`{"success":true,"message":"Message sent","message_id":"MSG-VALID"}`)}
	if id, ok := journalConfirmedMessageID(valid); !ok || id != "MSG-VALID" {
		t.Fatalf("valid message id = %q/%v, want MSG-VALID/true", id, ok)
	}
	invalidBodies := [][]byte{
		[]byte(`{"success":true,"message":"Message sent","message_id":" MSG-VALID"}`),
		[]byte(`{"success":true,"message":"Message sent","message_id":"MSG-VALID "}`),
		[]byte(`{"success":true,"message":"Message sent","message_id":"\tMSG-VALID\n"}`),
		[]byte(`{"success":true,"message":"Message sent","message_id":"MSG\u0000VALID"}`),
		[]byte(`{"success":true,"message":"Message sent","message_id":""}`),
	}
	for _, body := range invalidBodies {
		if id, ok := journalConfirmedMessageID(idempotentResponse{status: http.StatusOK, body: body}); ok {
			t.Fatalf("trimmed/invalid message id accepted as %q for body %s", id, body)
		}
	}

	path := filepath.Join(t.TempDir(), "messages.db")
	db := openJournalTestDB(t, path)
	ctx := context.Background()
	if err := initActionJournal(ctx, db); err != nil {
		t.Fatalf("initActionJournal: %v", err)
	}
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	store1 := newJournalTestStore(db, journalNowFunc(&now))
	key := "journal_padded_id_01"
	digest := journalTestDigest("15550001234@s.whatsapp.net", "padded id draft")
	var calls1 atomic.Int32
	first := httptest.NewRecorder()
	store1.handle(first, key, digest, journalJSONExecutor(&calls1, http.StatusOK, journalSuccessBody(" MSG-PADDED ")))
	if first.Code != http.StatusOK || calls1.Load() != 1 {
		t.Fatalf("padded id first status/calls = %d/%d", first.Code, calls1.Load())
	}
	var state, messageID string
	if err := db.QueryRowContext(ctx, `SELECT state, message_id FROM action_journal_v1`).Scan(&state, &messageID); err != nil {
		t.Fatalf("query padded id row: %v", err)
	}
	if state != "unresolved" || messageID != "" {
		t.Fatalf("padded id row state/message_id = %q/%q, want unresolved/empty", state, messageID)
	}
	store2 := newJournalTestStore(db, journalNowFunc(&now))
	var calls2 atomic.Int32
	replay := httptest.NewRecorder()
	store2.handle(replay, key, digest, journalJSONExecutor(&calls2, http.StatusOK, journalSuccessBody("MUST-NOT-SEND")))
	if replay.Code != http.StatusServiceUnavailable || !strings.Contains(replay.Body.String(), "unknown_delivery") || calls2.Load() != 0 {
		t.Fatalf("padded id restart status/body/calls = %d/%s/%d", replay.Code, replay.Body.String(), calls2.Load())
	}
}
