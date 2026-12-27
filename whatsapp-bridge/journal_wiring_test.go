package main

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
)

func journalWiringRequest(t *testing.T, token, key, recipient, message string) *http.Request {
	t.Helper()
	var body bytes.Buffer
	if err := json.NewEncoder(&body).Encode(map[string]string{
		"recipient": recipient,
		"message":   message,
	}); err != nil {
		t.Fatalf("encode request: %v", err)
	}
	req := httptest.NewRequest(http.MethodPost, "/api/send", &body)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Idempotency-Key", key)
	return req
}

func TestJournalWiringNewMessageStoreAddsJournalAndFailsClosed(t *testing.T) {
	t.Run("creates both additive tables and keeps version 2", func(t *testing.T) {
		t.Setenv("WHATSAPP_MCP_DATA_DIR", t.TempDir())
		store, err := NewMessageStore(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		defer store.Close()

		var version, tables int
		if err := store.db.QueryRow(`PRAGMA user_version`).Scan(&version); err != nil || version != 2 {
			t.Fatalf("user_version = %d, err = %v, want 2", version, err)
		}
		if err := store.db.QueryRow(`SELECT count(*) FROM sqlite_schema WHERE type = 'table' AND name IN ('chat_read_state_v1', 'action_journal_v1')`).Scan(&tables); err != nil || tables != 2 {
			t.Fatalf("additive tables = %d, err = %v, want 2", tables, err)
		}
	})

	t.Run("journal setup failure closes store", func(t *testing.T) {
		dir := t.TempDir()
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
			CREATE INDEX action_journal_v1 ON chats(jid);
			PRAGMA user_version = 2;
		`); err != nil {
			db.Close()
			t.Fatal(err)
		}
		if err := db.Close(); err != nil {
			t.Fatal(err)
		}
		if store, err := NewMessageStore(t.Context()); err == nil {
			store.Close()
			t.Fatal("NewMessageStore succeeded despite conflicting action_journal_v1 index")
		}
	})
}

func TestJournalWiringProductionSendReplayAndPendingRestart(t *testing.T) {
	token := strings.Repeat("e", 64)
	trusted := "15550001001@s.whatsapp.net"
	unlisted := "15550001002@s.whatsapp.net"
	t.Setenv(envFileVarName, "")
	t.Setenv("WHATSAPP_MCP_BRIDGE_TOKEN", token)
	t.Setenv("WHATSAPP_MCP_ENABLE_TEXT_SEND", "1")
	t.Setenv("WHATSAPP_MCP_ALLOWED_RECIPIENTS", trusted)
	t.Setenv(approvalQueueEnvName, "1")
	t.Setenv(notifyEnvName, "0")
	t.Setenv("WHATSAPP_MCP_DATA_DIR", t.TempDir())

	store1, err := NewMessageStore(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	closed1 := false
	defer func() {
		if !closed1 {
			_ = store1.Close()
		}
	}()

	var transportCalls atomic.Int32
	transport := func(context.Context, string, string, string, bool) (bool, string, string, error) {
		calls := transportCalls.Add(1)
		return true, "Message sent", fmt.Sprintf("MSG-WIRE-%d", calls), nil
	}
	queue1 := newApprovalQueue(func(string, string, string) {})
	mux1 := http.NewServeMux()
	registerRESTRoutesWithReactions(mux1, transport, nil, store1, queue1)

	confirmedKey := "journal_wire_confirmed_01"
	confirmedRec := httptest.NewRecorder()
	mux1.ServeHTTP(confirmedRec, journalWiringRequest(t, token, confirmedKey, trusted, "confirmed fixture"))
	if confirmedRec.Code != http.StatusOK || transportCalls.Load() != 1 {
		t.Fatalf("first confirmed status/calls = %d/%d; body=%s", confirmedRec.Code, transportCalls.Load(), confirmedRec.Body.String())
	}
	var firstResponse SendMessageResponse
	if err := json.Unmarshal(confirmedRec.Body.Bytes(), &firstResponse); err != nil {
		t.Fatalf("decode first confirmed: %v; body=%s", err, confirmedRec.Body.String())
	}
	if !firstResponse.Success || firstResponse.MessageID != "MSG-WIRE-1" {
		t.Fatalf("first confirmed response = %+v", firstResponse)
	}

	pendingKey := "journal_wire_pending_0001"
	pendingRec := httptest.NewRecorder()
	mux1.ServeHTTP(pendingRec, journalWiringRequest(t, token, pendingKey, unlisted, "pending fixture"))
	if pendingRec.Code != http.StatusAccepted || transportCalls.Load() != 1 || len(queue1.list()) != 1 {
		t.Fatalf("pending approval status/calls/queue = %d/%d/%d; body=%s", pendingRec.Code, transportCalls.Load(), len(queue1.list()), pendingRec.Body.String())
	}

	if err := store1.Close(); err != nil {
		t.Fatal(err)
	}
	closed1 = true

	store2, err := NewMessageStore(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer store2.Close()
	queue2 := newApprovalQueue(func(string, string, string) {})
	mux2 := http.NewServeMux()
	registerRESTRoutesWithReactions(mux2, transport, nil, store2, queue2)

	replayRec := httptest.NewRecorder()
	mux2.ServeHTTP(replayRec, journalWiringRequest(t, token, confirmedKey, trusted, "confirmed fixture"))
	if replayRec.Code != http.StatusOK || transportCalls.Load() != 1 {
		t.Fatalf("restart replay status/calls = %d/%d, want 200/1; body=%s", replayRec.Code, transportCalls.Load(), replayRec.Body.String())
	}
	var replayResponse SendMessageResponse
	if err := json.Unmarshal(replayRec.Body.Bytes(), &replayResponse); err != nil {
		t.Fatalf("decode replay: %v; body=%s", err, replayRec.Body.String())
	}
	if !replayResponse.Success || replayResponse.MessageID != firstResponse.MessageID {
		t.Fatalf("restart replay response = %+v, want confirmed id %q", replayResponse, firstResponse.MessageID)
	}

	pendingRestartRec := httptest.NewRecorder()
	mux2.ServeHTTP(pendingRestartRec, journalWiringRequest(t, token, pendingKey, unlisted, "pending fixture"))
	if pendingRestartRec.Code != http.StatusServiceUnavailable || transportCalls.Load() != 1 || len(queue2.list()) != 0 {
		t.Fatalf("restart pending status/calls/queue = %d/%d/%d, want 503/1/0; body=%s", pendingRestartRec.Code, transportCalls.Load(), len(queue2.list()), pendingRestartRec.Body.String())
	}
	var pendingRestart map[string]any
	if err := json.Unmarshal(pendingRestartRec.Body.Bytes(), &pendingRestart); err != nil {
		t.Fatalf("decode restart pending: %v; body=%s", err, pendingRestartRec.Body.String())
	}
	if pendingRestart["status"] != "unknown_delivery" || pendingRestart["success"] != false {
		t.Fatalf("restart pending body = %s", pendingRestartRec.Body.String())
	}
}
