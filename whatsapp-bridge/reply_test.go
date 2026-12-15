package main

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"go.mau.fi/whatsmeow"
	waProto "go.mau.fi/whatsmeow/binary/proto"
	waE2E "go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/types"
)

const (
	replyChat        = "100@g.us"
	replyAuthor      = "15551234567@s.whatsapp.net"
	replyTargetID    = "3EB0REPLYTARGET001"
	replyLID         = "987654321012345@lid"
	replySelf        = "15559876543@s.whatsapp.net"
	replyQuotedText  = "quoted original"
	replyPlainStatus = "Sent"
)

// replyFixtureStore opens an isolated app store for reply-target lookups.
func replyFixtureStore(t *testing.T) *MessageStore {
	t.Helper()
	t.Setenv("WHATSAPP_MCP_DATA_DIR", t.TempDir())
	store, err := NewMessageStore(t.Context())
	if err != nil {
		t.Fatalf("NewMessageStore: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	return store
}

// seedReplyTarget writes one row the way live ingestion would.
func seedReplyTarget(t *testing.T, store *MessageStore, id, chatJID, sender, content string, isFromMe bool) {
	t.Helper()
	at, err := time.Parse(time.RFC3339, "2026-12-14T09:22:40Z")
	if err != nil {
		t.Fatalf("fixture time: %v", err)
	}
	if err := store.StoreMessage(t.Context(), id, chatJID, "Fixture chat", sender, content, at, isFromMe,
		"", "", "", nil, nil, nil, 0); err != nil {
		t.Fatalf("StoreMessage: %v", err)
	}
}

// seedMediaOnlyTarget stores a captionless media row: valid, but empty text.
func seedMediaOnlyTarget(t *testing.T, store *MessageStore, id, chatJID, sender string) {
	t.Helper()
	at, err := time.Parse(time.RFC3339, "2026-12-14T09:22:40Z")
	if err != nil {
		t.Fatalf("fixture time: %v", err)
	}
	if err := store.StoreMessage(t.Context(), id, chatJID, "Fixture chat", sender, "", at, false,
		"image", "fixture.jpg", "", nil, nil, nil, 0); err != nil {
		t.Fatalf("StoreMessage: %v", err)
	}
}

// TestPlainSendStillEmitsConversation keeps the default send byte-identical.
func TestPlainSendStillEmitsConversation(t *testing.T) {
	msg := buildTextMessage("hello", nil)
	if got := msg.GetConversation(); got != "hello" {
		t.Fatalf("conversation = %q, want %q", got, "hello")
	}
	if msg.GetExtendedTextMessage() != nil {
		t.Fatal("plain send must not carry an extended text message")
	}
}

// TestQuotedReplyBuildsContextInfo covers both author namespaces.
func TestQuotedReplyBuildsContextInfo(t *testing.T) {
	for name, sender := range map[string]string{"pn": replyChat, "lid": replyLID} {
		t.Run(name, func(t *testing.T) {
			reply := &replyTarget{StanzaID: replyTargetID, Sender: sender, Content: replyQuotedText}
			msg := buildTextMessage("answer", reply)
			if msg.GetConversation() != "" {
				t.Fatal("quoted send must not be a plain conversation")
			}
			ext := msg.GetExtendedTextMessage()
			if ext.GetText() != "answer" {
				t.Fatalf("text = %q, want %q", ext.GetText(), "answer")
			}
			ctx := ext.GetContextInfo()
			if ctx.GetStanzaID() != replyTargetID {
				t.Fatalf("stanza id = %q, want %q", ctx.GetStanzaID(), replyTargetID)
			}
			if ctx.GetParticipant() != sender {
				t.Fatalf("participant = %q, want %q", ctx.GetParticipant(), sender)
			}
			if quoted := ctx.GetQuotedMessage().GetConversation(); quoted != replyQuotedText {
				t.Fatalf("quoted = %q, want %q", quoted, replyQuotedText)
			}
		})
	}
}

// TestQuotedReplyAcceptsSelfAuthoredTarget keeps quoting my own message valid.
func TestQuotedReplyAcceptsSelfAuthoredTarget(t *testing.T) {
	msg := buildTextMessage("answer", &replyTarget{StanzaID: replyTargetID, Sender: replySelf, Content: replyQuotedText})
	if got := msg.GetExtendedTextMessage().GetContextInfo().GetParticipant(); got != replySelf {
		t.Fatalf("participant = %q, want %q", got, replySelf)
	}
}

// TestQuotedContentIsBounded checks the bound never splits a rune.
func TestQuotedContentIsBounded(t *testing.T) {
	msg := buildTextMessage("answer", &replyTarget{StanzaID: replyTargetID, Sender: replyChat, Content: strings.Repeat("é", maxQuotedTextBytes)})
	quoted := msg.GetExtendedTextMessage().GetContextInfo().GetQuotedMessage().GetConversation()
	if len(quoted) > maxQuotedTextBytes {
		t.Fatalf("quoted = %d bytes, want <= %d", len(quoted), maxQuotedTextBytes)
	}
	if !utf8.ValidString(quoted) || quoted == "" {
		t.Fatalf("quoted bound split the encoding: %q", quoted)
	}
}

func TestReplyTokenValidation(t *testing.T) {
	for _, tc := range []struct {
		name string
		id   string
		want bool
	}{
		{"typical id", "3EB0ABCD-01_2:3", true},
		{"empty", "", false},
		{"spaces", "   ", false},
		{"leading space", " " + replyTargetID, false},
		{"control char", "3EB0\x00ABC", false},
		{"newline", "3EB0\nABC", false},
		{"too long", strings.Repeat("a", 129), false},
		{"max length", strings.Repeat("a", 128), true},
		{"non ascii", "3EB0é", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := validReplyToken(tc.id); got != tc.want {
				t.Fatalf("validReplyToken(%q) = %v, want %v", tc.id, got, tc.want)
			}
		})
	}
}

func TestLookupReplyTarget(t *testing.T) {
	store := replyFixtureStore(t)
	seedReplyTarget(t, store, replyTargetID, replyChat, replyAuthor, replyQuotedText, false)

	target, err := store.lookupReplyTarget(t.Context(), replyChat, replyTargetID)
	if err != nil {
		t.Fatalf("lookup: %v", err)
	}
	if target.StanzaID != replyTargetID || target.Sender != replyAuthor || target.Content != replyQuotedText {
		t.Fatalf("target = %+v, want the stored row", target)
	}

	if _, err := store.lookupReplyTarget(t.Context(), replyChat, "MISSING"); !errors.Is(err, errReplyTargetNotFound) {
		t.Fatalf("missing target err = %v, want not found", err)
	}
	// A row in another chat must never be quotable from this one.
	if _, err := store.lookupReplyTarget(t.Context(), "200@s.whatsapp.net", replyTargetID); !errors.Is(err, errReplyTargetNotFound) {
		t.Fatalf("cross-chat err = %v, want not found", err)
	}
}

func TestReplyTargetEligibility(t *testing.T) {
	for _, tc := range []struct {
		name    string
		sender  string
		content string
		wantErr bool
	}{
		{"pn author", "15551234567@s.whatsapp.net", "text", false},
		{"lid author", "123456789012345@lid", "text", false},
		{"bare number", "15551234567", "text", true},
		{"device suffix", "15551234567:7@s.whatsapp.net", "text", true},
		{"unknown sentinel", unknownAuthor, "text", true},
		{"empty content", "15551234567@s.whatsapp.net", "", true},
		{"whitespace content", "15551234567@s.whatsapp.net", " \n\t", true},
		{"revoked content", "15551234567@s.whatsapp.net", revokedMessageContent, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := replyFixtureStore(t)
			if tc.content == "" {
				seedMediaOnlyTarget(t, store, replyTargetID, replyChat, tc.sender)
			} else {
				seedReplyTarget(t, store, replyTargetID, replyChat, tc.sender, tc.content, false)
			}
			_, err := store.lookupReplyTarget(t.Context(), replyChat, replyTargetID)
			if tc.wantErr != errors.Is(err, errReplyTargetIneligible) {
				t.Fatalf("err = %v, want ineligible=%v", err, tc.wantErr)
			}
		})
	}
}

// sendRoute builds the real routes around a stub sender.
func sendRoute(t *testing.T, send sendTextFunc) *http.ServeMux {
	t.Helper()
	t.Setenv("WHATSAPP_MCP_BRIDGE_TOKEN", fixtureToken)
	t.Setenv("WHATSAPP_MCP_ENABLE_TEXT_SEND", "1")
	t.Setenv("WHATSAPP_MCP_ALLOWED_RECIPIENTS", replyChat)
	mux := http.NewServeMux()
	registerRESTRoutesWithReactions(mux, send, nil)
	return mux
}

func postJSON(t *testing.T, mux *http.ServeMux, body string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/api/send", strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+fixtureToken)
	res := httptest.NewRecorder()
	mux.ServeHTTP(res, req)
	return res
}

// TestSendRouteReplyStatuses pins every status the contract names.
func TestSendRouteReplyStatuses(t *testing.T) {
	store := replyFixtureStore(t)
	seedReplyTarget(t, store, replyTargetID, replyChat, replyAuthor, replyQuotedText, false)
	seedReplyTarget(t, store, "BAREID", replyChat, "15551234567", replyQuotedText, false)
	seedReplyTarget(t, store, "DEVICEID", replyChat, "15551234567:7@s.whatsapp.net", replyQuotedText, false)
	seedReplyTarget(t, store, "UNKNOWNID", replyChat, unknownAuthor, replyQuotedText, false)
	seedMediaOnlyTarget(t, store, "EMPTYID", replyChat, replyAuthor)
	seedReplyTarget(t, store, "REVOKEDID", replyChat, replyAuthor, revokedMessageContent, false)

	for _, tc := range []struct {
		name   string
		body   string
		status int
	}{
		{"plain send", `{"recipient":"100@g.us","message":"Fixture"}`, http.StatusOK},
		{"quoted send", `{"recipient":"100@g.us","message":"Fixture","reply_to_message_id":"` + replyTargetID + `"}`, http.StatusOK},
		{"whitespace id", `{"recipient":"100@g.us","message":"Fixture","reply_to_message_id":"  "}`, http.StatusBadRequest},
		{"control id", `{"recipient":"100@g.us","message":"Fixture","reply_to_message_id":"3EB0\u0000"}`, http.StatusBadRequest},
		{"oversized id", `{"recipient":"100@g.us","message":"Fixture","reply_to_message_id":"` + strings.Repeat("a", 129) + `"}`, http.StatusBadRequest},
		{"missing target", `{"recipient":"100@g.us","message":"Fixture","reply_to_message_id":"MISSING"}`, http.StatusNotFound},
		{"cross-chat target", `{"recipient":"100@g.us","message":"Fixture","reply_to_message_id":"OTHERCHATID"}`, http.StatusNotFound},
		{"bare number author", `{"recipient":"100@g.us","message":"Fixture","reply_to_message_id":"BAREID"}`, http.StatusConflict},
		{"device author", `{"recipient":"100@g.us","message":"Fixture","reply_to_message_id":"DEVICEID"}`, http.StatusConflict},
		{"unknown author", `{"recipient":"100@g.us","message":"Fixture","reply_to_message_id":"UNKNOWNID"}`, http.StatusConflict},
		{"empty content", `{"recipient":"100@g.us","message":"Fixture","reply_to_message_id":"EMPTYID"}`, http.StatusConflict},
		{"revoked content", `{"recipient":"100@g.us","message":"Fixture","reply_to_message_id":"REVOKEDID"}`, http.StatusConflict},
	} {
		t.Run(tc.name, func(t *testing.T) {
			seedReplyTarget(t, store, "OTHERCHATID", "200@s.whatsapp.net", "200@s.whatsapp.net", "elsewhere", false)
			var gotReply string
			mux := sendRoute(t, func(ctx context.Context, recipient, _ /*text*/, replyToMessageID string) (bool, string, string, error) {
				gotReply = replyToMessageID
				if _, err := store.lookupReplyTarget(ctx, recipient, replyToMessageID); err != nil {
					return false, "send rejected", "", err
				}
				return true, replyPlainStatus, "", nil
			})
			res := postJSON(t, mux, tc.body)
			if res.Code != tc.status {
				t.Fatalf("status = %d, want %d (body %s)", res.Code, tc.status, strings.TrimSpace(res.Body.String()))
			}
			if tc.body == `{"recipient":"100@g.us","message":"Fixture"}` && gotReply != "" {
				t.Fatalf("plain send passed reply id %q", gotReply)
			}
		})
	}
}

// TestSendRouteSDKErrorIs502 keeps the existing failure status.
func TestSendRouteSDKErrorIs502(t *testing.T) {
	mux := sendRoute(t, func(context.Context, string, string, string) (bool, string, string, error) {
		return false, "WhatsApp send failed; delivery may be unknown", "", nil
	})
	res := postJSON(t, mux, `{"recipient":"100@g.us","message":"Fixture"}`)
	if res.Code != http.StatusBadGateway {
		t.Fatalf("status = %d, want %d", res.Code, http.StatusBadGateway)
	}
	var body SendMessageResponse
	if err := json.Unmarshal(res.Body.Bytes(), &body); err != nil || body.Success {
		t.Fatalf("body = %s (err %v), want an unsuccessful response", res.Body.String(), err)
	}
}

// TestSendRouteUnavailableDuringDrain asserts the 503 contract.
func TestSendRouteUnavailableDuringDrain(t *testing.T) {
	mux := sendRoute(t, func(context.Context, string, string, string) (bool, string, string, error) {
		return true, replyPlainStatus, "", nil
	})
	work := newBridgeWork()
	work.stop()
	h := work.admitHTTP(mux)
	req := httptest.NewRequest(http.MethodPost, "/api/send", strings.NewReader(`{"recipient":"100@g.us","message":"Fixture"}`))
	req.Header.Set("Authorization", "Bearer "+fixtureToken)
	res := httptest.NewRecorder()
	h.ServeHTTP(res, req)
	if res.Code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want %d", res.Code, http.StatusServiceUnavailable)
	}
}

// TestQuotedSendStillEmitsSendFailed keeps observability on the reply path.
func TestQuotedSendStillEmitsSendFailed(t *testing.T) {
	var buf strings.Builder
	ok, message, _ := sendWhatsAppMessage(context.Background(), nil, nil, nil, mustJID(t, replyChat), "answer",
		&replyTarget{StanzaID: replyTargetID, Sender: replyChat, Content: replyQuotedText},
		slog.New(slog.NewJSONHandler(&buf, nil)))
	if ok || message == "" {
		t.Fatalf("send = (%v, %q), want a failure", ok, message)
	}
	if !strings.Contains(buf.String(), `"msg":"send_failed"`) {
		t.Fatalf("log = %s, want a send_failed log record", buf.String())
	}
}

// TestQuotedReplyMirrorsThenEditAndRevokeApply is the Wave 2 cross-slice
// proof: one quoted send over the real route returns the SDK id, mirrors the
// sent text as an own row, and the same row then accepts an edit and a revoke
// from the account that sent it.
func TestQuotedReplyMirrorsThenEditAndRevokeApply(t *testing.T) {
	store := replyFixtureStore(t)
	own := fixtureOwnPN(t)
	const sentID = "3EB0INTEGRATION0001"
	seedReplyTarget(t, store, replyTargetID, replyChat, replyAuthor, replyQuotedText, false)

	var sentProto *waProto.Message
	deliveries := 0
	fakeSend := func(_ context.Context, _ types.JID, msg *waProto.Message, _ ...whatsmeow.SendRequestExtra) (whatsmeow.SendResponse, error) {
		deliveries++
		sentProto = msg
		return fixtureSendResponse(sentID, "2026-12-14T17:22:40+08:00"), nil
	}

	// Mirrors the production closure in main(): parse, look up, build, deliver.
	mux := sendRoute(t, func(ctx context.Context, recipient, text, replyToMessageID string) (bool, string, string, error) {
		jid, err := types.ParseJID(recipient)
		if err != nil {
			return false, "Invalid recipient JID", "", nil
		}
		reply, err := store.lookupReplyTarget(ctx, recipient, replyToMessageID)
		if err != nil {
			return false, "Reply target rejected", "", err
		}
		msg := buildTextMessage(text, reply)
		ok, status, messageID := deliverTextMessage(ctx, fakeSend, store, own, jid, text, msg, nil)
		return ok, status, messageID, nil
	})

	res := postJSON(t, mux, `{"recipient":"`+replyChat+`","message":"answer","reply_to_message_id":"`+replyTargetID+`"}`)
	if res.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body %s)", res.Code, strings.TrimSpace(res.Body.String()))
	}
	var response SendMessageResponse
	if err := json.Unmarshal(res.Body.Bytes(), &response); err != nil {
		t.Fatalf("response: %v", err)
	}
	if !response.Success || response.MessageID != sentID {
		t.Fatalf("response = (%v, %q), want the confirmed send id %q", response.Success, response.MessageID, sentID)
	}
	if deliveries != 1 {
		t.Fatalf("deliveries = %d, want 1", deliveries)
	}

	context := sentProto.GetExtendedTextMessage().GetContextInfo()
	if got := context.GetStanzaID(); got != replyTargetID {
		t.Fatalf("stanza id = %q, want %q", got, replyTargetID)
	}
	if got := context.GetParticipant(); got != replyAuthor {
		t.Fatalf("quoted participant = %q, want the stored author %q", got, replyAuthor)
	}
	if got := context.GetQuotedMessage().GetConversation(); got != replyQuotedText {
		t.Fatalf("quoted text = %q, want the stored content %q", got, replyQuotedText)
	}

	content, sender, isFromMe, _, _, _, rows := rowContent(t, store, sentID, replyChat)
	if rows != 1 || !isFromMe || content != "answer" || sender != fixtureOwnerPN+"@s.whatsapp.net" {
		t.Fatalf("mirrored row = (%d rows, %q, %q, fromMe=%v), want the own sent text", rows, sender, content, isFromMe)
	}

	ownPN := fixtureOwnerPN + "@s.whatsapp.net"
	edit := liveEvent(replyChat, ownPN, "EDITSTANZAINTEG01", true,
		&waE2E.Message{ProtocolMessage: editEnvelope(sentID, replyChat, "answer edited")}, nil)
	if changed, err := applyProtocolMessage(t.Context(), store, own, edit); err != nil || !changed {
		t.Fatalf("edit apply = (%v, %v), want the mirrored row updated", changed, err)
	}
	content, sender, isFromMe, _, _, _, rows = rowContent(t, store, sentID, replyChat)
	if rows != 1 || content != "answer edited" || !isFromMe || sender != ownPN {
		t.Fatalf("edited row = (%d rows, %q, %q, fromMe=%v), want the edit in place", rows, content, sender, isFromMe)
	}

	revoke := liveEvent(replyChat, ownPN, "REVOKESTANZAINTEG01", true,
		&waE2E.Message{ProtocolMessage: revokeEnvelope(sentID, replyChat)}, nil)
	if changed, err := applyProtocolMessage(t.Context(), store, own, revoke); err != nil || !changed {
		t.Fatalf("revoke apply = (%v, %v), want the row replaced in place", changed, err)
	}
	content, sender, isFromMe, _, _, _, rows = rowContent(t, store, sentID, replyChat)
	if rows != 1 || content != revokePlaceholder || !isFromMe || sender != ownPN {
		t.Fatalf("revoked row = (%d rows, %q, %q, fromMe=%v), want %q without deleting", rows, sender, content, isFromMe, revokePlaceholder)
	}
}
