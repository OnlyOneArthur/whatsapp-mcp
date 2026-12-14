package main

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"go.mau.fi/whatsmeow"
	waProto "go.mau.fi/whatsmeow/binary/proto"
	"go.mau.fi/whatsmeow/types"
	"google.golang.org/protobuf/proto"
)

const (
	fixtureSentID  = "3EB0C0FFEE1A2B3C4D5E6F"
	fixturePeerPN  = "15551234567"
	fixtureOwnerPN = "15559876543"
)

func fixtureSendResponse(id, timestamp string) whatsmeow.SendResponse {
	resp := whatsmeow.SendResponse{ID: types.MessageID(id)}
	if timestamp != "" {
		resp.Timestamp, _ = time.Parse(time.RFC3339, timestamp)
	}
	return resp
}

func newFixtureStore(t *testing.T) *MessageStore {
	t.Helper()
	t.Setenv("WHATSAPP_MCP_DATA_DIR", t.TempDir())
	store, err := NewMessageStore(t.Context())
	if err != nil {
		t.Fatalf("NewMessageStore: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	return store
}

func readStoredSend(t *testing.T, store *MessageStore, chatJID string) (sender, content string, isFromMe bool, timestamp time.Time, rows int) {
	t.Helper()
	if err := store.db.QueryRowContext(t.Context(),
		`SELECT sender, content, is_from_me, timestamp, COUNT(*) OVER () FROM messages WHERE chat_jid = ? AND id = ?`,
		chatJID, fixtureSentID).Scan(&sender, &content, &isFromMe, &timestamp, &rows); err != nil {
		t.Fatalf("stored send row: %v", err)
	}
	return sender, content, isFromMe, timestamp, rows
}

func fixtureOwn(pn string) *accountIdentity {
	own := &accountIdentity{}
	if pn != "" {
		jid, _ := types.ParseJID(pn + "@s.whatsapp.net")
		own.Set(jid)
	}
	return own
}

// TestSuccessfulSendReturnsMessageIDAndPersistsRow covers the whole point of
// the change: the SDK response is now observable to callers and the sent text
// is readable locally without waiting for the echo.
func TestSuccessfulSendReturnsMessageIDAndPersistsRow(t *testing.T) {
	store := newFixtureStore(t)
	peer, _ := types.ParseJID(fixturePeerPN + "@s.whatsapp.net")
	sentAt := "2026-12-14T17:22:40+08:00"
	deliveries := 0
	send := func(context.Context, types.JID, *waProto.Message, ...whatsmeow.SendRequestExtra) (whatsmeow.SendResponse, error) {
		deliveries++
		return fixtureSendResponse(fixtureSentID, sentAt), nil
	}
	msg := &waProto.Message{Conversation: proto.String("hello")}

	ok, status, messageID := deliverTextMessage(t.Context(), send, store, fixtureOwn(fixtureOwnerPN), peer, "hello", msg, nil)
	if !ok || status != "Message sent" || messageID != fixtureSentID {
		t.Fatalf("send = (%v, %q, %q), want (true, %q, %q)", ok, status, messageID, "Message sent", fixtureSentID)
	}
	if deliveries != 1 {
		t.Fatalf("deliveries = %d, want 1", deliveries)
	}
	sender, content, isFromMe, timestamp, rows := readStoredSend(t, store, peer.ToNonAD().String())
	if rows != 1 || !isFromMe || content != "hello" || sender != fixtureOwnerPN+"@s.whatsapp.net" {
		t.Fatalf("row = (%q, %q, %v, %d rows), want owner sender and is_from_me", sender, content, isFromMe, rows)
	}
	if want := time.Date(2026, 12, 14, 9, 22, 40, 0, time.UTC); !timestamp.Equal(want) {
		t.Fatalf("timestamp = %s, want %s", timestamp.UTC(), want)
	}
	if timestamp.Location() != time.UTC {
		t.Fatalf("timestamp location = %s, want UTC", timestamp.Location())
	}

	// The live echo of the same send must not duplicate or re-time the row.
	if err := store.StoreMessage(t.Context(), fixtureSentID, peer.ToNonAD().String(), "", fixtureOwnerPN+"@s.whatsapp.net",
		"hello", time.Date(2026, 12, 14, 9, 22, 41, 0, time.UTC), true, "", "", "", nil, nil, nil, 0); err != nil {
		t.Fatalf("echo StoreMessage: %v", err)
	}
	_, content, _, timestamp, rows = readStoredSend(t, store, peer.ToNonAD().String())
	if rows != 1 || content != "hello" || !timestamp.Equal(time.Date(2026, 12, 14, 9, 22, 40, 0, time.UTC)) {
		t.Fatalf("after echo: rows = %d, content = %q, timestamp = %s", rows, content, timestamp.UTC())
	}
}

// TestSendEchoAfterPersistenceKeepsRowIdentity proves the stored sender and id
// are exactly what the echo path writes, so the ON CONFLICT insert is a no-op.
func TestSendSenderMatchesOwnIdentityForGroupsAndDirectChats(t *testing.T) {
	for _, tc := range []struct {
		name, recipient, want string
	}{
		{"direct chat", fixturePeerPN + "@s.whatsapp.net", fixtureOwnerPN + "@s.whatsapp.net"},
		{"group chat", "123456789-987654321@g.us", fixtureOwnerPN + "@s.whatsapp.net"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := newFixtureStore(t)
			recipient, _ := types.ParseJID(tc.recipient)
			send := func(context.Context, types.JID, *waProto.Message, ...whatsmeow.SendRequestExtra) (whatsmeow.SendResponse, error) {
				return fixtureSendResponse(fixtureSentID, "2026-12-14T17:22:40+08:00"), nil
			}
			if ok, _, _ := deliverTextMessage(t.Context(), send, store, fixtureOwn(fixtureOwnerPN), recipient, "hello",
				&waProto.Message{Conversation: proto.String("hello")}, nil); !ok {
				t.Fatal("send failed")
			}
			sender, _, _, _, _ := readStoredSend(t, store, recipient.ToNonAD().String())
			if sender != tc.want {
				t.Fatalf("sender = %q, want %q", sender, tc.want)
			}
		})
	}
}

// TestSendWithoutOwnIdentityKeepsTheUnknownSentinel guards the LID case where
// identity.go deliberately declines to guess an own PN.
func TestSendWithoutOwnIdentityKeepsTheUnknownSentinel(t *testing.T) {
	store := newFixtureStore(t)
	lid, _ := types.ParseJID("123456789012345@lid")
	send := func(context.Context, types.JID, *waProto.Message, ...whatsmeow.SendRequestExtra) (whatsmeow.SendResponse, error) {
		return fixtureSendResponse(fixtureSentID, "2026-12-14T17:22:40+08:00"), nil
	}
	if ok, _, _ := deliverTextMessage(t.Context(), send, store, fixtureOwn(fixtureOwnerPN), lid, "hello",
		&waProto.Message{Conversation: proto.String("hello")}, nil); !ok {
		t.Fatal("send failed")
	}
	sender, _, _, _, _ := readStoredSend(t, store, lid.ToNonAD().String())
	if sender != unknownAuthor {
		t.Fatalf("sender = %q, want %q", sender, unknownAuthor)
	}
}

// TestSendFallsBackToUTCNowWhenTimestampIsZero keeps the row insertable when
// the SDK omits Timestamp.
func TestSendFallsBackToUTCNowWhenTimestampIsZero(t *testing.T) {
	store := newFixtureStore(t)
	peer, _ := types.ParseJID(fixturePeerPN + "@s.whatsapp.net")
	send := func(context.Context, types.JID, *waProto.Message, ...whatsmeow.SendRequestExtra) (whatsmeow.SendResponse, error) {
		return fixtureSendResponse(fixtureSentID, ""), nil
	}
	before := time.Now().UTC().Add(-time.Second)
	if ok, _, _ := deliverTextMessage(t.Context(), send, store, fixtureOwn(fixtureOwnerPN), peer, "hello",
		&waProto.Message{Conversation: proto.String("hello")}, nil); !ok {
		t.Fatal("send failed")
	}
	_, _, _, timestamp, _ := readStoredSend(t, store, peer.ToNonAD().String())
	if timestamp.Location() != time.UTC || timestamp.Before(before) || timestamp.After(time.Now().UTC().Add(time.Second)) {
		t.Fatalf("timestamp = %s, want UTC now", timestamp)
	}
}

// TestSendWithoutResponseIDOmitsIDAndSkipsStore refuses to invent an id: an
// empty SDK id must not create a row that no later echo can address.
func TestSendWithoutResponseIDOmitsIDAndSkipsStore(t *testing.T) {
	store := newFixtureStore(t)
	peer, _ := types.ParseJID(fixturePeerPN + "@s.whatsapp.net")
	send := func(context.Context, types.JID, *waProto.Message, ...whatsmeow.SendRequestExtra) (whatsmeow.SendResponse, error) {
		return fixtureSendResponse("", "2026-12-14T17:22:40+08:00"), nil
	}
	ok, status, messageID := deliverTextMessage(t.Context(), send, store, fixtureOwn(fixtureOwnerPN), peer, "hello",
		&waProto.Message{Conversation: proto.String("hello")}, nil)
	if !ok || status != "Message sent" || messageID != "" {
		t.Fatalf("send = (%v, %q, %q), want success without an id", ok, status, messageID)
	}
	var rows int
	if err := store.db.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM messages`).Scan(&rows); err != nil {
		t.Fatal(err)
	}
	if rows != 0 {
		t.Fatalf("stored rows = %d, want 0", rows)
	}
}

// TestSendStoreFailureStillReportsDelivery keeps the promise that a confirmed
// SDK send is never reported as failed, and that the diagnostic stays bounded.
func TestSendStoreFailureStillReportsDelivery(t *testing.T) {
	store := newFixtureStore(t)
	peer, _ := types.ParseJID(fixturePeerPN + "@s.whatsapp.net")
	send := func(context.Context, types.JID, *waProto.Message, ...whatsmeow.SendRequestExtra) (whatsmeow.SendResponse, error) {
		return fixtureSendResponse(fixtureSentID, "2026-12-14T17:22:40+08:00"), nil
	}
	if err := store.Close(); err != nil {
		t.Fatalf("close store: %v", err)
	}
	var buf bytes.Buffer
	ok, status, messageID := deliverTextMessage(t.Context(), send, store, fixtureOwn(fixtureOwnerPN), peer, "hello",
		&waProto.Message{Conversation: proto.String("hello")}, slog.New(slog.NewJSONHandler(&buf, nil)))
	if !ok || status != "Message sent" || messageID != fixtureSentID {
		t.Fatalf("send = (%v, %q, %q), want success after delivery", ok, status, messageID)
	}
	records := strings.Split(strings.TrimSuffix(buf.String(), "\n"), "\n")
	if len(records) != 1 {
		t.Fatalf("records = %d, want 1: %q", len(records), buf.String())
	}
	var record map[string]any
	if err := json.Unmarshal([]byte(records[0]), &record); err != nil {
		t.Fatalf("record is not JSON: %v", err)
	}
	if record["msg"] != eventStoreFailed || record["reason"] != "store_error" {
		t.Fatalf("record = %v, want %q/store_error", record, eventStoreFailed)
	}
	for _, forbidden := range []string{fixtureSentID, fixturePeerPN, fixtureOwnerPN, "hello", "database is closed"} {
		if strings.Contains(records[0], forbidden) {
			t.Fatalf("record leaked %q: %s", forbidden, records[0])
		}
	}
}

// TestFailedSendOmitsIDAndStoresNothing preserves the existing failure surface.
func TestFailedSendOmitsIDAndStoresNothing(t *testing.T) {
	store := newFixtureStore(t)
	peer, _ := types.ParseJID(fixturePeerPN + "@s.whatsapp.net")
	send := func(context.Context, types.JID, *waProto.Message, ...whatsmeow.SendRequestExtra) (whatsmeow.SendResponse, error) {
		return whatsmeow.SendResponse{}, whatsmeow.ErrNotConnected
	}
	var buf bytes.Buffer
	ok, status, messageID := deliverTextMessage(t.Context(), send, store, fixtureOwn(fixtureOwnerPN), peer, "hello",
		&waProto.Message{Conversation: proto.String("hello")}, slog.New(slog.NewJSONHandler(&buf, nil)))
	if ok || status != "WhatsApp send failed; delivery may be unknown" || messageID != "" {
		t.Fatalf("send = (%v, %q, %q), want the existing 502 surface", ok, status, messageID)
	}
	var rows int
	if err := store.db.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM messages`).Scan(&rows); err != nil {
		t.Fatal(err)
	}
	if rows != 0 {
		t.Fatalf("stored rows = %d, want 0", rows)
	}
	if !strings.Contains(buf.String(), `"msg":"`+eventSendFailed+`"`) {
		t.Fatalf("missing send failure record: %s", buf.String())
	}
}

// TestSendRouteReturnsMessageIDOnSuccessAndOmitsItOnFailure pins the wire
// contract the Python server parses.
func TestSendRouteReturnsMessageIDOnSuccessAndOmitsItOnFailure(t *testing.T) {
	t.Setenv("WHATSAPP_MCP_BRIDGE_TOKEN", fixtureToken)
	t.Setenv("WHATSAPP_MCP_ENABLE_TEXT_SEND", "1")
	t.Setenv("WHATSAPP_MCP_ALLOWED_RECIPIENTS", "100@g.us")
	for _, tc := range []struct {
		name, messageID, statusMessage string
		success                        bool
		status                         int
	}{
		{"success", fixtureSentID, "Message sent", true, http.StatusOK},
		{"success without id", "", "Message sent", true, http.StatusOK},
		{"failure", "", "WhatsApp send failed; delivery may be unknown", false, http.StatusBadGateway},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mux := http.NewServeMux()
			registerRESTRoutesWithReactions(mux, func(context.Context, string, string, string) (bool, string, string, error) {
				return tc.success, tc.statusMessage, tc.messageID, nil
			}, nil)
			req := httptest.NewRequest(http.MethodPost, "/api/send", strings.NewReader(`{"recipient":"100@g.us","message":"Fixture"}`))
			req.Header.Set("Authorization", "Bearer "+fixtureToken)
			res := httptest.NewRecorder()
			mux.ServeHTTP(res, req)
			if res.Code != tc.status {
				t.Fatalf("status = %d, want %d; body %s", res.Code, tc.status, res.Body.String())
			}
			body := res.Body.String()
			if tc.success && !strings.Contains(body, `"success":true`) {
				t.Fatalf("body = %s, want success true", body)
			}
			present := strings.Contains(body, `"message_id":"`+tc.messageID+`"`)
			if tc.messageID == "" && strings.Contains(body, `"message_id"`) {
				t.Fatalf("body = %s, want no message_id key", body)
			}
			if tc.messageID != "" && !present {
				t.Fatalf("body = %s, want message_id %q", body, tc.messageID)
			}
		})
	}
}

// TestSendWithoutStoreStillReturnsTheID keeps a confirmed id usable when the
// bridge has no store to mirror into.
func TestSendWithoutStoreStillReturnsTheID(t *testing.T) {
	peer, _ := types.ParseJID(fixturePeerPN + "@s.whatsapp.net")
	send := func(context.Context, types.JID, *waProto.Message, ...whatsmeow.SendRequestExtra) (whatsmeow.SendResponse, error) {
		return fixtureSendResponse(fixtureSentID, "2026-12-14T17:22:40+08:00"), nil
	}
	ok, status, messageID := deliverTextMessage(t.Context(), send, nil, fixtureOwn(fixtureOwnerPN), peer, "hello",
		&waProto.Message{Conversation: proto.String("hello")}, nil)
	if !ok || status != "Message sent" || messageID != fixtureSentID {
		t.Fatalf("send = (%v, %q, %q), want the confirmed id without a store", ok, status, messageID)
	}
}
