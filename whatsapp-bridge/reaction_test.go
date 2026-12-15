package main

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"go.mau.fi/whatsmeow/types"
)

func mustJID(t *testing.T, raw string) types.JID {
	t.Helper()
	jid, err := types.ParseJID(raw)
	if err != nil {
		t.Fatalf("parse %q: %v", raw, err)
	}
	return jid
}

func TestBuildReactionMessageDirect(t *testing.T) {
	chat := mustJID(t, "123@s.whatsapp.net")
	msg, err := buildReactionMessage(chat, ReactionTarget{Sender: "123@s.whatsapp.net"}, "MSG1", "\U0001F44D")
	if err != nil {
		t.Fatalf("buildReactionMessage() error = %v", err)
	}
	reaction := msg.GetReactionMessage()
	if reaction == nil {
		t.Fatal("expected ReactionMessage")
	}
	key := reaction.GetKey()
	if key.GetRemoteJID() != "123@s.whatsapp.net" {
		t.Errorf("RemoteJID = %q", key.GetRemoteJID())
	}
	if key.GetID() != "MSG1" {
		t.Errorf("ID = %q", key.GetID())
	}
	if key.FromMe == nil || key.GetFromMe() {
		t.Errorf("FromMe = %v, want explicit false", key.FromMe)
	}
	if key.Participant != nil {
		t.Errorf("direct chat key must not carry Participant, got %q", key.GetParticipant())
	}
	if reaction.GetText() != "\U0001F44D" {
		t.Errorf("Text = %q", reaction.GetText())
	}
	if reaction.GetSenderTimestampMS() == 0 {
		t.Error("SenderTimestampMS must be set")
	}
}

func TestBuildReactionMessageGroupParticipant(t *testing.T) {
	chat := mustJID(t, "120363000000000001@g.us")
	cases := []struct {
		name   string
		sender string
		want   string
	}{
		{"phone author", "555@s.whatsapp.net", "555@s.whatsapp.net"},
		{"lid author preserved exactly", "999@lid", "999@lid"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			msg, err := buildReactionMessage(chat, ReactionTarget{Sender: tc.sender}, "MSG1", "\U0001F44D")
			if err != nil {
				t.Fatalf("buildReactionMessage() error = %v", err)
			}
			key := msg.GetReactionMessage().GetKey()
			if key.GetParticipant() != tc.want {
				t.Errorf("Participant = %q, want %q", key.GetParticipant(), tc.want)
			}
			if key.GetFromMe() {
				t.Error("incoming group target must not be FromMe")
			}
		})
	}
}

func TestBuildReactionMessageFromMeGroupOmitsParticipant(t *testing.T) {
	chat := mustJID(t, "120363000000000001@g.us")
	msg, err := buildReactionMessage(chat, ReactionTarget{Sender: "555@s.whatsapp.net", IsFromMe: true}, "MSG1", "\U0001F44D")
	if err != nil {
		t.Fatalf("buildReactionMessage() error = %v", err)
	}
	key := msg.GetReactionMessage().GetKey()
	if !key.GetFromMe() {
		t.Error("FromMe = false, want true")
	}
	// Mirrors pinned send.go:511-527, which sets Participant only for incoming keys.
	if key.Participant != nil {
		t.Errorf("own group message key must not carry Participant, got %q", key.GetParticipant())
	}
}

func TestBuildReactionMessageRefusesUnverifiedTargets(t *testing.T) {
	group := mustJID(t, "120363000000000001@g.us")
	cases := []struct {
		name   string
		chat   types.JID
		target ReactionTarget
		id     string
		emoji  string
	}{
		{"empty message id", mustJID(t, "123@s.whatsapp.net"), ReactionTarget{Sender: "123@s.whatsapp.net"}, "", "\U0001F44D"},
		{"empty emoji removal unsupported", mustJID(t, "123@s.whatsapp.net"), ReactionTarget{Sender: "123@s.whatsapp.net"}, "MSG1", ""},
		{"whitespace emoji", mustJID(t, "123@s.whatsapp.net"), ReactionTarget{Sender: "123@s.whatsapp.net"}, "MSG1", "   "},
		{"control character", mustJID(t, "123@s.whatsapp.net"), ReactionTarget{Sender: "123@s.whatsapp.net"}, "MSG1", "\x00"},
		{"oversized emoji", mustJID(t, "123@s.whatsapp.net"), ReactionTarget{Sender: "123@s.whatsapp.net"}, "MSG1", strings.Repeat("a", 65)},
		{"invalid utf8", mustJID(t, "123@s.whatsapp.net"), ReactionTarget{Sender: "123@s.whatsapp.net"}, "MSG1", string([]byte{0xff, 0xfe})},
		{"group unknown author", group, ReactionTarget{Sender: unknownAuthor}, "MSG1", "\U0001F44D"},
		{"group empty author", group, ReactionTarget{Sender: ""}, "MSG1", "\U0001F44D"},
		{"group bare author", group, ReactionTarget{Sender: "555"}, "MSG1", "\U0001F44D"},
		{"group device author", group, ReactionTarget{Sender: "555:4@s.whatsapp.net"}, "MSG1", "\U0001F44D"},
		{"group non-user server", group, ReactionTarget{Sender: "555@c.us"}, "MSG1", "\U0001F44D"},
		{"newsletter chat", mustJID(t, "120363000000000002@newsletter"), ReactionTarget{Sender: "555@s.whatsapp.net"}, "MSG1", "\U0001F44D"},
		{"broadcast chat", mustJID(t, "123@broadcast"), ReactionTarget{Sender: "555@s.whatsapp.net"}, "MSG1", "\U0001F44D"},
		{"lid direct chat", mustJID(t, "123@lid"), ReactionTarget{Sender: "123@lid"}, "MSG1", "\U0001F44D"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if msg, err := buildReactionMessage(tc.chat, tc.target, tc.id, tc.emoji); err == nil {
				t.Fatalf("expected refusal, got %+v", msg.GetReactionMessage())
			}
		})
	}
}

func TestValidReactionEmojiUnicodeContract(t *testing.T) {
	accepted := []struct {
		name  string
		emoji string
	}{
		{"thumbs up", "\U0001F44D"},
		{"heart on fire", "\u2764\uFE0F\u200D\U0001F525"},
		{"family", "\U0001F468\u200D\U0001F469\u200D\U0001F467"},
		{"technologist medium skin tone", "\U0001F469\U0001F3FD\u200D\U0001F4BB"},
		{"england tag flag", "\U0001F3F4\U000E0067\U000E0062\U000E0065\U000E006E\U000E0067\U000E007F"},
	}
	for _, tc := range accepted {
		t.Run(tc.name, func(t *testing.T) {
			if err := validReactionEmoji(tc.emoji); err != nil {
				t.Errorf("validReactionEmoji(%q) = %v, want nil", tc.emoji, err)
			}
		})
	}

	rejected := []struct {
		name  string
		emoji string
	}{
		{"empty", ""},
		{"whitespace", "   "},
		{"nul", "\x00"},
		{"newline", "\n"},
		{"bidi override", "\u202e\U0001F44D"},
		{"zero width space", "\u200b\U0001F44D"},
		{"private use", "\ue000"},
		{"unassigned tag", "\U000E0000\U0001F44D"},
		{"65 bytes", strings.Repeat("a", 65)},
	}
	for _, tc := range rejected {
		t.Run(tc.name, func(t *testing.T) {
			if err := validReactionEmoji(tc.emoji); err == nil {
				t.Errorf("validReactionEmoji(%q) = nil, want refusal", tc.emoji)
			}
		})
	}
}

func TestReactionPolicyRequiresExactAllowlist(t *testing.T) {
	policy := reactionPolicy{enabled: true, allowed: map[string]bool{
		"123@s.whatsapp.net":      true,
		"120363000000000001@g.us": true,
	}}
	for _, chat := range []string{"123@s.whatsapp.net", "120363000000000001@g.us"} {
		if err := policy.authorize(chat); err != nil {
			t.Errorf("authorize(%q) = %v, want nil", chat, err)
		}
	}
	for _, chat := range []string{
		"", "1234@s.whatsapp.net", "123@s.whatsapp.net ", " 123@s.whatsapp.net",
		"123@lid", "123@broadcast", "120363000000000002@newsletter", "555",
		"555@s.whatsapp.net:4",
	} {
		if err := policy.authorize(chat); err == nil {
			t.Errorf("authorize(%q) = nil, want refusal", chat)
		}
	}
	if err := (reactionPolicy{}).authorize("123@s.whatsapp.net"); err == nil {
		t.Error("disabled policy must refuse")
	}
}

func TestLoadReactionPolicy(t *testing.T) {
	t.Setenv("WHATSAPP_MCP_ENABLE_REACTION_SEND", "1")
	t.Setenv("WHATSAPP_MCP_ALLOWED_RECIPIENTS", " 123@s.whatsapp.net , 123@lid,bare,120363000000000001@g.us")
	policy := loadReactionPolicy()
	if !policy.enabled {
		t.Fatal("expected enabled policy")
	}
	if err := policy.authorize("123@s.whatsapp.net"); err != nil {
		t.Errorf("phone chat refused: %v", err)
	}
	if err := policy.authorize("120363000000000001@g.us"); err != nil {
		t.Errorf("group chat refused: %v", err)
	}
	if err := policy.authorize("123@lid"); err == nil {
		t.Error("LID chat must never enter the reaction allowlist")
	}
	t.Setenv("WHATSAPP_MCP_ENABLE_REACTION_SEND", "true")
	if loadReactionPolicy().enabled {
		t.Error("only the exact value 1 may enable reactions")
	}
}

func TestGetReactionTargetUsesExactChatAndMessagePair(t *testing.T) {
	t.Setenv("WHATSAPP_MCP_DATA_DIR", t.TempDir())
	store, err := NewMessageStore(t.Context())
	if err != nil {
		t.Fatalf("NewMessageStore: %v", err)
	}
	defer store.Close()

	insert := func(chat string) {
		t.Helper()
		if err := store.StoreMessage(t.Context(), "MSG1", chat, chat, "555@s.whatsapp.net", "hi", time.Now(), false,
			"", "", "", nil, nil, nil, 0); err != nil {
			t.Fatalf("StoreMessage(%q): %v", chat, err)
		}
	}
	insert("123@s.whatsapp.net")
	insert("120363000000000001@g.us")
	if err := store.StoreMessage(t.Context(), "MSGREVOKED", "123@s.whatsapp.net", "123@s.whatsapp.net", "555@s.whatsapp.net",
		revokedMessageContent, time.Now(), false, "", "", "", nil, nil, nil, 0); err != nil {
		t.Fatalf("StoreMessage(revoked): %v", err)
	}

	target, err := store.GetReactionTarget("123@s.whatsapp.net", "MSG1")
	if err != nil {
		t.Fatalf("GetReactionTarget: %v", err)
	}
	if target.Sender != "555@s.whatsapp.net" || target.IsFromMe {
		t.Errorf("target = %+v", target)
	}
	if _, err := store.GetReactionTarget("456@s.whatsapp.net", "MSG1"); !errors.Is(err, errReactionTargetNotFound) {
		t.Errorf("wrong chat error = %v, want errReactionTargetNotFound", err)
	}
	if _, err := store.GetReactionTarget("123@s.whatsapp.net", "MSG2"); !errors.Is(err, errReactionTargetNotFound) {
		t.Errorf("wrong id error = %v, want errReactionTargetNotFound", err)
	}
	if _, err := store.GetReactionTarget("123@s.whatsapp.net", "MSGREVOKED"); !errors.Is(err, errReactionTargetIneligible) {
		t.Errorf("revoked target error = %v, want errReactionTargetIneligible", err)
	}
}

type reactionServiceStub struct {
	lookup func(chatJID, messageID string) (ReactionTarget, error)
	send   func(ctx context.Context, chat types.JID, messageID string, target ReactionTarget, emoji string) (bool, string)
}

func (s *reactionServiceStub) service() *reactionService {
	return &reactionService{lookup: s.lookup, send: s.send}
}

func enableReactions(t *testing.T) {
	t.Helper()
	t.Setenv("WHATSAPP_MCP_BRIDGE_TOKEN", fixtureToken)
	t.Setenv("WHATSAPP_MCP_ENABLE_REACTION_SEND", "1")
	t.Setenv("WHATSAPP_MCP_ALLOWED_RECIPIENTS", "123@s.whatsapp.net,120363000000000001@g.us")
}

// newReactionTestMux registers the REST surface with a fake reaction transport
// so handlers can be driven directly, as main_test.go does for text sending.
func newReactionTestMux(t *testing.T, stub *reactionServiceStub) *http.ServeMux {
	t.Helper()
	if stub != nil {
		if stub.lookup == nil {
			stub.lookup = func(string, string) (ReactionTarget, error) { return ReactionTarget{}, errReactionTargetNotFound }
		}
		if stub.send == nil {
			stub.send = func(context.Context, types.JID, string, ReactionTarget, string) (bool, string) {
				return true, "Reaction sent"
			}
		}
	}
	var service *reactionService
	if stub != nil {
		service = stub.service()
	}
	mux := http.NewServeMux()
	registerRESTRoutesWithReactions(mux, func(context.Context, string, string, string) (bool, string, string, error) {
		t.Error("text sender must not be called for reactions")
		return false, "", "", nil
	}, service)
	return mux
}

func postReaction(t *testing.T, handler http.Handler, body string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/api/react", strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+fixtureToken)
	res := httptest.NewRecorder()
	handler.ServeHTTP(res, req)
	return res
}

func TestRESTReactionRequiresAuthenticationBeforeDecoding(t *testing.T) {
	t.Setenv("WHATSAPP_MCP_BRIDGE_TOKEN", fixtureToken)
	mux := newReactionTestMux(t, nil)
	for _, auth := range []string{"", "Bearer " + strings.Repeat("0", 64)} {
		req := httptest.NewRequest(http.MethodPost, "/api/react", strings.NewReader("not JSON"))
		if auth != "" {
			req.Header.Set("Authorization", auth)
		}
		res := httptest.NewRecorder()
		mux.ServeHTTP(res, req)
		if res.Code != http.StatusUnauthorized {
			t.Errorf("auth %q: status = %d, want 401", auth, res.Code)
		}
	}
	req := httptest.NewRequest(http.MethodGet, "/api/react", nil)
	req.Header.Set("Authorization", "Bearer "+fixtureToken)
	res := httptest.NewRecorder()
	mux.ServeHTTP(res, req)
	if res.Code != http.StatusMethodNotAllowed {
		t.Errorf("GET status = %d, want 405", res.Code)
	}
}

func TestRESTReactionPolicyDefaultsOff(t *testing.T) {
	enableReactions(t)
	t.Setenv("WHATSAPP_MCP_ENABLE_REACTION_SEND", "0")
	server := newReactionTestMux(t, &reactionServiceStub{})
	res := postReaction(t, server, `{"chat_jid":"123@s.whatsapp.net","message_id":"MSG1","emoji":"x"}`)
	if res.Code != http.StatusForbidden {
		t.Errorf("status = %d, want 403", res.Code)
	}
}

func TestRESTReactionRejectsDisallowedAndMalformedRequests(t *testing.T) {
	enableReactions(t)
	stub := &reactionServiceStub{
		lookup: func(string, string) (ReactionTarget, error) { return ReactionTarget{}, errReactionTargetNotFound },
	}
	server := newReactionTestMux(t, stub)
	cases := []struct {
		name string
		body string
		want int
	}{
		{"unlisted chat", `{"chat_jid":"1234@s.whatsapp.net","message_id":"MSG1","emoji":"x"}`, http.StatusForbidden},
		{"lid chat", `{"chat_jid":"123@lid","message_id":"MSG1","emoji":"x"}`, http.StatusForbidden},
		{"bare id", `{"chat_jid":"123","message_id":"MSG1","emoji":"x"}`, http.StatusForbidden},
		{"malformed json", `{`, http.StatusBadRequest},
		{"unknown field", `{"chat_jid":"123@s.whatsapp.net","message_id":"MSG1","emoji":"x","extra":1}`, http.StatusBadRequest},
		{"multiple values", `{"chat_jid":"123@s.whatsapp.net","message_id":"MSG1","emoji":"x"}{}`, http.StatusBadRequest},
		{"empty message id", `{"chat_jid":"123@s.whatsapp.net","message_id":"","emoji":"x"}`, http.StatusBadRequest},
		{"whitespace message id", `{"chat_jid":"123@s.whatsapp.net","message_id":"   ","emoji":"x"}`, http.StatusBadRequest},
		{"ascii message id over byte limit", `{"chat_jid":"123@s.whatsapp.net","message_id":"` + strings.Repeat("a", 129) + `","emoji":"x"}`, http.StatusBadRequest},
		{"unicode message id over byte limit", `{"chat_jid":"123@s.whatsapp.net","message_id":"` + strings.Repeat("é", 65) + `","emoji":"x"}`, http.StatusBadRequest},
		{"empty emoji", `{"chat_jid":"123@s.whatsapp.net","message_id":"MSG1","emoji":""}`, http.StatusBadRequest},
		{"oversized", `{"chat_jid":"123@s.whatsapp.net","message_id":"MSG1","emoji":"` + strings.Repeat("a", 64<<10) + `"}`, http.StatusRequestEntityTooLarge},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if res := postReaction(t, server, tc.body); res.Code != tc.want {
				t.Errorf("status = %d, want %d", res.Code, tc.want)
			}
		})
	}
}

func TestRESTReactionTargetResolution(t *testing.T) {
	enableReactions(t)
	cases := []struct {
		name   string
		lookup func(string, string) (ReactionTarget, error)
		want   int
	}{
		{"unknown target", func(string, string) (ReactionTarget, error) { return ReactionTarget{}, errReactionTargetNotFound }, http.StatusNotFound},
		{"store failure", func(string, string) (ReactionTarget, error) { return ReactionTarget{}, errors.New("boom") }, http.StatusInternalServerError},
		{"revoked target", func(string, string) (ReactionTarget, error) {
			return ReactionTarget{}, errReactionTargetIneligible
		}, http.StatusConflict},
		{"legacy bare author in group", func(string, string) (ReactionTarget, error) {
			return ReactionTarget{Sender: "555"}, nil
		}, http.StatusConflict},
		{"unknown author in group", func(string, string) (ReactionTarget, error) {
			return ReactionTarget{Sender: unknownAuthor}, nil
		}, http.StatusConflict},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			stub := &reactionServiceStub{lookup: tc.lookup, send: func(context.Context, types.JID, string, ReactionTarget, string) (bool, string) {
				t.Error("send must not be reached")
				return false, ""
			}}
			server := newReactionTestMux(t, stub)
			res := postReaction(t, server, `{"chat_jid":"120363000000000001@g.us","message_id":"MSG1","emoji":"x"}`)
			if res.Code != tc.want {
				t.Errorf("status = %d, want %d", res.Code, tc.want)
			}
		})
	}
}

func TestRESTReactionSendsExactTarget(t *testing.T) {
	enableReactions(t)
	var gotChat types.JID
	var gotTarget ReactionTarget
	var gotEmoji string
	calls := 0
	stub := &reactionServiceStub{
		lookup: func(chatJID, messageID string) (ReactionTarget, error) {
			if chatJID != "120363000000000001@g.us" || messageID != "MSG1" {
				t.Errorf("lookup(%q, %q)", chatJID, messageID)
			}
			return ReactionTarget{Sender: "555@s.whatsapp.net"}, nil
		},
		send: func(_ context.Context, chat types.JID, messageID string, target ReactionTarget, emoji string) (bool, string) {
			calls++
			gotChat, gotTarget, gotEmoji = chat, target, emoji
			if messageID != "MSG1" {
				t.Errorf("send messageID = %q", messageID)
			}
			return true, "Reaction sent"
		},
	}
	server := newReactionTestMux(t, stub)
	res := postReaction(t, server, `{"chat_jid":"120363000000000001@g.us","message_id":"MSG1","emoji":"\u2705"}`)
	if res.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", res.Code, res.Body.String())
	}
	if calls != 1 || gotChat.String() != "120363000000000001@g.us" || gotTarget.Sender != "555@s.whatsapp.net" || gotEmoji != "\u2705" {
		t.Errorf("calls=%d chat=%q target=%+v emoji=%q", calls, gotChat, gotTarget, gotEmoji)
	}
}

func TestRESTReactionSendFailureIsBadGateway(t *testing.T) {
	enableReactions(t)
	stub := &reactionServiceStub{
		lookup: func(string, string) (ReactionTarget, error) {
			return ReactionTarget{Sender: "123@s.whatsapp.net"}, nil
		},
		send: func(context.Context, types.JID, string, ReactionTarget, string) (bool, string) {
			return false, "Reaction delivery may be unknown"
		},
	}
	server := newReactionTestMux(t, stub)
	res := postReaction(t, server, `{"chat_jid":"123@s.whatsapp.net","message_id":"MSG1","emoji":"x"}`)
	if res.Code != http.StatusBadGateway {
		t.Errorf("status = %d, want 502", res.Code)
	}
	if !strings.Contains(res.Body.String(), "success\":false") {
		t.Errorf("body = %s", res.Body.String())
	}
}

// TestRESTReactionRefusedWhileDraining pins the R08 drain contract onto the
// reaction route: once drain starts the gate answers 503 and the transport is
// never reached.
func TestRESTReactionRefusedWhileDraining(t *testing.T) {
	enableReactions(t)
	lookedUp := false
	stub := &reactionServiceStub{
		lookup: func(string, string) (ReactionTarget, error) {
			lookedUp = true
			return ReactionTarget{Sender: "123@s.whatsapp.net"}, nil
		},
	}
	mux := newReactionTestMux(t, stub)
	work := newBridgeWork()
	work.stop()
	admitted := work.admitHTTP(mux)
	res := postReaction(t, admitted, `{"chat_jid":"123@s.whatsapp.net","message_id":"MSG1","emoji":"x"}`)
	if res.Code != http.StatusServiceUnavailable {
		t.Errorf("status = %d, want 503 while draining", res.Code)
	}
	if lookedUp {
		t.Error("draining bridge must not reach the reaction transport")
	}
}

// TestRESTReactionAdmittedWhileRunning pins the non-draining admission path:
// a configured service answers through the same work gate that guards text.
func TestRESTReactionAdmittedWhileRunning(t *testing.T) {
	enableReactions(t)
	var lookedUp bool
	stub := &reactionServiceStub{
		lookup: func(_, _ string) (ReactionTarget, error) {
			lookedUp = true
			return ReactionTarget{Sender: "123@s.whatsapp.net", IsFromMe: true}, nil
		},
		send: func(context.Context, types.JID, string, ReactionTarget, string) (bool, string) {
			return true, "Reaction sent"
		},
	}
	work := newBridgeWork()
	defer work.stop()
	handler := work.admitHTTP(newReactionTestMux(t, stub))
	res := postReaction(t, handler, `{"chat_jid":"123@s.whatsapp.net","message_id":"MSG1","emoji":"x"}`)
	if res.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 while running; body %s", res.Code, res.Body.String())
	}
	if !lookedUp {
		t.Error("running bridge must reach the reaction transport")
	}
}

// TestReactionServiceFromStoreIsWired covers the composition main() uses. The
// service is built from a real store, so an unresolved target would answer 404
// instead of reaching the transport; a nil client keeps the send network-free.
func TestReactionServiceFromStoreIsWired(t *testing.T) {
	enableReactions(t)
	store, err := NewMessageStore(t.Context())
	if err != nil {
		t.Fatalf("NewMessageStore: %v", err)
	}
	t.Cleanup(func() { store.Close() })
	chat := mustJID(t, "123@s.whatsapp.net")
	if err := store.StoreMessage(t.Context(), "MSG1", chat.String(), chat.String(), "555@s.whatsapp.net", "hi", time.Now(), false,
		"", "", "", nil, nil, nil, 0); err != nil {
		t.Fatalf("StoreMessage: %v", err)
	}
	mux := http.NewServeMux()
	registerRESTRoutesWithReactions(mux, nil, reactionServiceFor(nil, store, nil))
	res := postReaction(t, mux, `{"chat_jid":"123@s.whatsapp.net","message_id":"MSG1","emoji":"x"}`)
	if res.Code != http.StatusBadGateway {
		t.Fatalf("status = %d, want 502 without a client; body %s", res.Code, res.Body.String())
	}
	if !strings.Contains(res.Body.String(), "Not connected to WhatsApp") {
		t.Errorf("body = %s, want the transport refusal", res.Body.String())
	}
}

func TestReactionOptInDoesNotEnableTextSending(t *testing.T) {
	t.Setenv("WHATSAPP_MCP_BRIDGE_TOKEN", fixtureToken)
	t.Setenv("WHATSAPP_MCP_ALLOWED_RECIPIENTS", "123@s.whatsapp.net")
	t.Setenv("WHATSAPP_MCP_ENABLE_REACTION_SEND", "1")
	t.Setenv("WHATSAPP_MCP_ENABLE_TEXT_SEND", "0")
	mux := http.NewServeMux()
	registerRESTRoutesWithReactions(mux, nil, nil)
	req := httptest.NewRequest(http.MethodPost, "/api/send", strings.NewReader(`{"recipient":"123@s.whatsapp.net","message":"hi"}`))
	req.Header.Set("Authorization", "Bearer "+fixtureToken)
	res := httptest.NewRecorder()
	mux.ServeHTTP(res, req)
	if res.Code != http.StatusForbidden {
		t.Errorf("text status = %d, want 403", res.Code)
	}
}

func TestTextOptInDoesNotEnableReactions(t *testing.T) {
	t.Setenv("WHATSAPP_MCP_BRIDGE_TOKEN", fixtureToken)
	t.Setenv("WHATSAPP_MCP_ALLOWED_RECIPIENTS", "123@s.whatsapp.net")
	t.Setenv("WHATSAPP_MCP_ENABLE_TEXT_SEND", "1")
	t.Setenv("WHATSAPP_MCP_ENABLE_REACTION_SEND", "")
	mux := http.NewServeMux()
	registerRESTRoutesWithReactions(mux, nil, nil)
	res := postReaction(t, mux, `{"chat_jid":"123@s.whatsapp.net","message_id":"MSG1","emoji":"x"}`)
	if res.Code != http.StatusForbidden {
		t.Errorf("reaction status = %d, want 403", res.Code)
	}
}
