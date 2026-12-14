package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"testing"
	"time"

	"go.mau.fi/whatsmeow"
	waE2E "go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/types"
)

// reactionRecordLines splits emitted stderr-sized JSON into its records so a
// test can prove exactly one reaction_failed line was written.
func reactionRecordLines(t *testing.T, buf *bytes.Buffer) []string {
	t.Helper()
	trimmed := strings.TrimSuffix(buf.String(), "\n")
	if trimmed == "" {
		return nil
	}
	return strings.Split(trimmed, "\n")
}

// TestEmitReactionFailureToleratesNilLogger keeps the helper safe when the
// reaction route is constructed without lifecycle logging.
func TestEmitReactionFailureToleratesNilLogger(t *testing.T) {
	emitReactionFailure(nil, whatsmeow.ErrNotConnected)
}

// TestReactionFailureRecordIsFixedAndRedacted drives the emission path: every
// wrapped cause must collapse to one allowlisted record with no extra fields,
// reusing the send_failed vocabulary so operators alert on one reason set.
func TestReactionFailureRecordIsFixedAndRedacted(t *testing.T) {
	const secret = "15551234567@s.whatsapp.net"
	leak := fmt.Errorf("react %q in %s at /home/operator/private/probe.db", "MSG-LEAK", secret)
	cases := []struct {
		err  error
		want string
	}{
		{fmt.Errorf("%w: %w", whatsmeow.ErrNotConnected, leak), reasonNotConnected},
		{fmt.Errorf("%w: %w", whatsmeow.ErrNotLoggedIn, leak), reasonNotLoggedIn},
		{fmt.Errorf("%w: %w", whatsmeow.ErrRecipientNotOnWhatsApp, leak), reasonRecipientNotOnWhatsApp},
		{fmt.Errorf("%w: %w", whatsmeow.ErrMessageTimedOut, leak), reasonSendTimeout},
		{fmt.Errorf("%w: %w", whatsmeow.ErrIQTimedOut, leak), reasonIQTimeout},
		{fmt.Errorf("%w: %w", context.DeadlineExceeded, leak), reasonSendTimeout},
		{fmt.Errorf("%w: %w", context.Canceled, leak), reasonCancelled},
		{fmt.Errorf("raw sdk text %s emoji \u2705", secret), reasonUnknown},
		{nil, reasonUnknown},
	}
	allowed := map[string]bool{"time": true, "level": true, "msg": true, "reason": true}
	for _, tc := range cases {
		var buf bytes.Buffer
		emitReactionFailure(slog.New(slog.NewJSONHandler(&buf, nil)), tc.err)

		lines := reactionRecordLines(t, &buf)
		if len(lines) != 1 {
			t.Fatalf("%v: records = %d, want 1: %q", tc.err, len(lines), buf.String())
		}
		var record map[string]any
		if err := json.Unmarshal([]byte(lines[0]), &record); err != nil {
			t.Fatalf("%v: record is not JSON: %q", tc.err, lines[0])
		}
		for key := range record {
			if !allowed[key] {
				t.Errorf("%v: unexpected key %q", tc.err, key)
			}
		}
		if record["msg"] != eventReactionFailed {
			t.Errorf("%v: msg = %v, want %q", tc.err, record["msg"], eventReactionFailed)
		}
		if record["level"] != slog.LevelError.String() {
			t.Errorf("%v: level = %v, want ERROR", tc.err, record["level"])
		}
		if got := record["reason"]; got != tc.want {
			t.Errorf("%v: reason = %v, want %q", tc.err, got, tc.want)
		}
		for _, forbidden := range []string{secret, "MSG-LEAK", "\u2705", "private", "/home/", "probe.db", "raw sdk text"} {
			if strings.Contains(lines[0], forbidden) {
				t.Errorf("%v: record leaked %q: %s", tc.err, forbidden, lines[0])
			}
		}
	}
}

// storeReactionTarget persists one row so the real lookup can resolve it.
func storeReactionTarget(t *testing.T, store *MessageStore) types.JID {
	t.Helper()
	chat := mustJID(t, "123@s.whatsapp.net")
	if err := store.StoreMessage(t.Context(), "MSG1", chat.String(), chat.String(), "555@s.whatsapp.net", "hi", time.Now(), false,
		"", "", "", nil, nil, nil, 0); err != nil {
		t.Fatalf("StoreMessage: %v", err)
	}
	return chat
}

// TestReactionHandlerEmitsReactionFailedWhenDisconnected exercises the
// production composition with no client: the HTTP contract must stay at 502
// with the existing fixed text while exactly one redacted record is written.
func TestReactionHandlerEmitsReactionFailedWhenDisconnected(t *testing.T) {
	enableReactions(t)
	store, err := NewMessageStore(t.Context())
	if err != nil {
		t.Fatalf("NewMessageStore: %v", err)
	}
	t.Cleanup(func() { store.Close() })
	storeReactionTarget(t, store)

	var buf bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&buf, nil))
	mux := http.NewServeMux()
	registerRESTRoutesWithReactions(mux, nil, reactionServiceFor(nil, store, logger))

	res := postReaction(t, mux, `{"chat_jid":"123@s.whatsapp.net","message_id":"MSG1","emoji":"x"}`)
	if res.Code != http.StatusBadGateway {
		t.Fatalf("status = %d, want 502; body %s", res.Code, res.Body.String())
	}
	if !strings.Contains(res.Body.String(), "Not connected to WhatsApp") {
		t.Errorf("body = %s, want the unchanged transport refusal", res.Body.String())
	}

	lines := reactionRecordLines(t, &buf)
	if len(lines) != 1 {
		t.Fatalf("records = %d, want 1: %q", len(lines), buf.String())
	}
	var record map[string]any
	if err := json.Unmarshal([]byte(lines[0]), &record); err != nil {
		t.Fatalf("record is not JSON: %q", lines[0])
	}
	if record["msg"] != eventReactionFailed || record["reason"] != reasonNotConnected {
		t.Fatalf("record = %v, want msg=%q reason=%q", record, eventReactionFailed, reasonNotConnected)
	}
	for _, forbidden := range []string{"MSG1", "s.whatsapp.net", "hi"} {
		if strings.Contains(lines[0], forbidden) {
			t.Fatalf("record leaked %q: %s", forbidden, lines[0])
		}
	}
}

// TestReactionHandlerEmitsReactionFailedOnSendError covers the SDK rejection
// branch: a transport failure must produce one record classified from the
// sentinel, with the handler's 502 and fixed body unchanged.
func TestReactionHandlerEmitsReactionFailedOnSendError(t *testing.T) {
	enableReactions(t)
	const secret = "15551234567@s.whatsapp.net"
	leak := fmt.Errorf("send failed for %q to %s", "MSG-LEAK", secret)

	var buf bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&buf, nil))
	service := &reactionService{
		lookup: func(chatJID, messageID string) (ReactionTarget, error) {
			return ReactionTarget{Sender: "555@s.whatsapp.net"}, nil
		},
		send: func(ctx context.Context, chat types.JID, messageID string, target ReactionTarget, emoji string) (bool, string) {
			return deliverReaction(ctx, func(context.Context, types.JID, *waE2E.Message, ...whatsmeow.SendRequestExtra) (whatsmeow.SendResponse, error) {
				return whatsmeow.SendResponse{}, fmt.Errorf("%w: %w", whatsmeow.ErrIQTimedOut, leak)
			}, logger, chat, messageID, target, emoji)
		},
	}
	mux := http.NewServeMux()
	registerRESTRoutesWithReactions(mux, nil, service)

	res := postReaction(t, mux, `{"chat_jid":"123@s.whatsapp.net","message_id":"MSG1","emoji":"x"}`)
	if res.Code != http.StatusBadGateway {
		t.Fatalf("status = %d, want 502; body %s", res.Code, res.Body.String())
	}
	if !strings.Contains(res.Body.String(), "Reaction delivery may be unknown") {
		t.Errorf("body = %s, want the unchanged fixed text", res.Body.String())
	}

	lines := reactionRecordLines(t, &buf)
	if len(lines) != 1 {
		t.Fatalf("records = %d, want 1: %q", len(lines), buf.String())
	}
	var record map[string]any
	if err := json.Unmarshal([]byte(lines[0]), &record); err != nil {
		t.Fatalf("record is not JSON: %q", lines[0])
	}
	if record["msg"] != eventReactionFailed || record["reason"] != reasonIQTimeout {
		t.Fatalf("record = %v, want msg=%q reason=%q", record, eventReactionFailed, reasonIQTimeout)
	}
	for _, forbidden := range []string{"MSG-LEAK", secret, "probe"} {
		if strings.Contains(lines[0], forbidden) {
			t.Fatalf("record leaked %q: %s", forbidden, lines[0])
		}
	}
	if errors.Is(fmt.Errorf("%w", whatsmeow.ErrIQTimedOut), whatsmeow.ErrIQTimedOut) == false {
		t.Fatal("sentinel wiring is broken")
	}
}
