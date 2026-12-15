package main

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"go.mau.fi/whatsmeow"
	waProto "go.mau.fi/whatsmeow/binary/proto"
	"go.mau.fi/whatsmeow/types"
)

const (
	actionChat    = "123@s.whatsapp.net"
	actionGroup   = "120363000000000001@g.us"
	actionAuthor  = "15551234567@s.whatsapp.net"
	actionGroupA  = "111@s.whatsapp.net"
	actionGroupB  = "333@s.whatsapp.net"
	actionMessage = "Fixture message"
)

func enableActions(t *testing.T) {
	t.Helper()
	t.Setenv("WHATSAPP_MCP_BRIDGE_TOKEN", fixtureToken)
	t.Setenv("WHATSAPP_MCP_ALLOWED_RECIPIENTS", actionChat+","+actionGroup)
	t.Setenv("WHATSAPP_MCP_ENABLE_MESSAGE_EDIT", "1")
	t.Setenv("WHATSAPP_MCP_ENABLE_MESSAGE_REVOKE", "1")
	t.Setenv("WHATSAPP_MCP_ENABLE_MARK_READ", "1")
}

func newActionTestMux(actions *actionService) *http.ServeMux {
	mux := http.NewServeMux()
	registerRESTRoutesWithActions(mux, nil, nil, actions)
	return mux
}

func postAction(t *testing.T, handler http.Handler, path, body string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+fixtureToken)
	res := httptest.NewRecorder()
	handler.ServeHTTP(res, req)
	return res
}

func seedActionRow(t *testing.T, store *MessageStore, id, chatJID, sender, content string, isFromMe bool, mediaType string) time.Time {
	t.Helper()
	at := time.Date(2026, 12, 14, 9, 22, 40, 0, time.UTC)
	if err := store.StoreMessage(t.Context(), id, chatJID, "Fixture chat", sender, content, at, isFromMe,
		mediaType, "", "", nil, nil, nil, 0); err != nil {
		t.Fatalf("StoreMessage: %v", err)
	}
	return at
}

func actionRowContent(t *testing.T, store *MessageStore, chatJID, id string) (string, time.Time) {
	t.Helper()
	var content string
	var timestamp time.Time
	if err := store.db.QueryRowContext(t.Context(),
		`SELECT content, timestamp FROM messages WHERE chat_jid = ? AND id = ?`, chatJID, id).Scan(&content, &timestamp); err != nil {
		t.Fatalf("row lookup: %v", err)
	}
	return content, timestamp
}

func TestActionPoliciesRequireIndependentOptInAndExactAllowlist(t *testing.T) {
	routes := []struct {
		path, env, disabled, body string
	}{
		{"/api/edit", "WHATSAPP_MCP_ENABLE_MESSAGE_EDIT", "Message editing is disabled", `{"chat_jid":"999@s.whatsapp.net","message_id":"MSG1","message":"new"}`},
		{"/api/revoke", "WHATSAPP_MCP_ENABLE_MESSAGE_REVOKE", "Message revocation is disabled", `{"chat_jid":"999@s.whatsapp.net","message_id":"MSG1"}`},
		{"/api/mark-read", "WHATSAPP_MCP_ENABLE_MARK_READ", "Read receipts are disabled", `{"chat_jid":"999@s.whatsapp.net","message_ids":["MSG1"]}`},
	}
	for _, tc := range routes {
		t.Run(tc.path+"/disabled-before-allowlist", func(t *testing.T) {
			t.Setenv("WHATSAPP_MCP_BRIDGE_TOKEN", fixtureToken)
			t.Setenv(tc.env, "0")
			t.Setenv("WHATSAPP_MCP_ALLOWED_RECIPIENTS", "")
			actions := &actionService{
				lookupEdit: func(context.Context, string, string) (actionTarget, error) {
					t.Fatal("lookup must not run")
					return actionTarget{}, nil
				},
				lookupRevoke: func(context.Context, string, string) (actionTarget, error) {
					t.Fatal("lookup must not run")
					return actionTarget{}, nil
				},
				lookupMarkRead: func(context.Context, types.JID, []string) ([]markReadTarget, error) {
					t.Fatal("lookup must not run")
					return nil, nil
				},
			}
			res := postAction(t, newActionTestMux(actions), tc.path, tc.body)
			if res.Code != http.StatusForbidden || !strings.Contains(res.Body.String(), tc.disabled) {
				t.Fatalf("status = %d body = %q, want 403 %q", res.Code, res.Body.String(), tc.disabled)
			}
		})
		t.Run(tc.path+"/allowlist", func(t *testing.T) {
			enableActions(t)
			t.Setenv("WHATSAPP_MCP_ALLOWED_RECIPIENTS", actionChat)
			actions := &actionService{
				lookupEdit: func(context.Context, string, string) (actionTarget, error) {
					t.Fatal("lookup must not run")
					return actionTarget{}, nil
				},
				lookupRevoke: func(context.Context, string, string) (actionTarget, error) {
					t.Fatal("lookup must not run")
					return actionTarget{}, nil
				},
				lookupMarkRead: func(context.Context, types.JID, []string) ([]markReadTarget, error) {
					t.Fatal("lookup must not run")
					return nil, nil
				},
			}
			res := postAction(t, newActionTestMux(actions), tc.path, tc.body)
			if res.Code != http.StatusForbidden {
				t.Fatalf("status = %d want 403", res.Code)
			}
		})
	}
}

func TestActionRoutesRequireAuthenticationAndPost(t *testing.T) {
	enableActions(t)
	mux := newActionTestMux(&actionService{})
	for _, path := range []string{"/api/edit", "/api/revoke", "/api/mark-read"} {
		for _, auth := range []string{"", "Bearer " + strings.Repeat("0", 64)} {
			req := httptest.NewRequest(http.MethodPost, path, strings.NewReader("not JSON"))
			if auth != "" {
				req.Header.Set("Authorization", auth)
			}
			res := httptest.NewRecorder()
			mux.ServeHTTP(res, req)
			if res.Code != http.StatusUnauthorized {
				t.Errorf("%s auth=%q status = %d, want 401", path, auth, res.Code)
			}
		}
		req := httptest.NewRequest(http.MethodGet, path, nil)
		req.Header.Set("Authorization", "Bearer "+fixtureToken)
		res := httptest.NewRecorder()
		mux.ServeHTTP(res, req)
		if res.Code != http.StatusMethodNotAllowed {
			t.Errorf("%s GET status = %d, want 405", path, res.Code)
		}
	}
}

func TestRESTActionValidationAndDrain(t *testing.T) {
	enableActions(t)
	store := replyFixtureStore(t)
	actions := &actionService{
		lookupEdit:   store.lookupEditTarget,
		lookupRevoke: store.lookupRevokeTarget,
		lookupMarkRead: func(context.Context, types.JID, []string) ([]markReadTarget, error) {
			return []markReadTarget{{ID: "MSG1"}}, nil
		},
		edit:      func(context.Context, types.JID, string, string) (bool, string) { return true, "Message edited" },
		revoke:    func(context.Context, types.JID, string) (bool, string) { return true, "Message revoked" },
		markRead:  func(context.Context, []types.MessageID, time.Time, types.JID, types.JID) error { return nil },
		store:     store,
		lifecycle: newLifecycleLogger(&strings.Builder{}),
	}
	mux := newActionTestMux(actions)
	invalid := []struct {
		name, path, body string
		status           int
	}{
		{"edit unknown field", "/api/edit", `{"chat_jid":"` + actionChat + `","message_id":"MSG1","message":"new","extra":1}`, http.StatusBadRequest},
		{"edit empty message", "/api/edit", `{"chat_jid":"` + actionChat + `","message_id":"MSG1","message":"   "}`, http.StatusBadRequest},
		{"edit too long", "/api/edit", `{"chat_jid":"` + actionChat + `","message_id":"MSG1","message":"` + strings.Repeat("a", maxEditMessageBytes+1) + `"}`, http.StatusBadRequest},
		{"edit oversized", "/api/edit", strings.Repeat(" ", 64<<10) + `{"chat_jid":"` + actionChat + `","message_id":"MSG1","message":"new"}`, http.StatusRequestEntityTooLarge},
		{"revoke missing id", "/api/revoke", `{"chat_jid":"` + actionChat + `","message_id":" "}`, http.StatusBadRequest},
		{"mark read empty list", "/api/mark-read", `{"chat_jid":"` + actionChat + `","message_ids":[]}`, http.StatusBadRequest},
		{"mark read too many", "/api/mark-read", `{"chat_jid":"` + actionChat + `","message_ids":[` + strings.Repeat(`"x",`, 51) + `"y"]}`, http.StatusBadRequest},
		{"mark read empty id", "/api/mark-read", `{"chat_jid":"` + actionChat + `","message_ids":[""]}`, http.StatusBadRequest},
		{"mark read long id", "/api/mark-read", `{"chat_jid":"` + actionChat + `","message_ids":["` + strings.Repeat("x", 129) + `"]}`, http.StatusBadRequest},
	}
	for _, tc := range invalid {
		t.Run(tc.name, func(t *testing.T) {
			res := postAction(t, mux, tc.path, tc.body)
			if res.Code != tc.status {
				t.Fatalf("status = %d want %d body=%s", res.Code, tc.status, res.Body.String())
			}
		})
	}

	t.Run("mark read deduplicates in order", func(t *testing.T) {
		var got []string
		actions.lookupMarkRead = func(_ context.Context, _ types.JID, ids []string) ([]markReadTarget, error) {
			got = append([]string(nil), ids...)
			return []markReadTarget{{ID: ids[0]}, {ID: ids[1]}}, nil
		}
		res := postAction(t, mux, "/api/mark-read", `{"chat_jid":"`+actionChat+`","message_ids":["B","A","B"]}`)
		if res.Code != http.StatusOK {
			t.Fatalf("status = %d body=%s", res.Code, res.Body.String())
		}
		if strings.Join(got, ",") != "B,A" {
			t.Fatalf("ids = %v, want [B A]", got)
		}
	})

	t.Run("drain gate rejects before work", func(t *testing.T) {
		work := newBridgeWork()
		work.stop()
		res := postAction(t, work.admitHTTP(mux), "/api/edit", `{"chat_jid":"`+actionChat+`","message_id":"MSG1","message":"new"}`)
		if res.Code != http.StatusServiceUnavailable {
			t.Fatalf("status = %d want 503", res.Code)
		}
	})
}

func TestEditRouteEligibilityAndMirrorUpdate(t *testing.T) {
	enableActions(t)
	store := replyFixtureStore(t)
	seedActionRow(t, store, "OWNEDIT", actionChat, actionAuthor, "old", true, "")
	seedActionRow(t, store, "INBOUND", actionChat, actionAuthor, "inbound", false, "")
	seedActionRow(t, store, "REVOKED", actionChat, actionAuthor, revokedMessageContent, true, "")
	seedActionRow(t, store, "MEDIA", actionChat, actionAuthor, "caption", true, "image")
	originalTime := seedActionRow(t, store, "UNTOUCHED", actionChat, actionAuthor, "untouched", true, "")

	var calls int
	actions := &actionService{
		lookupEdit: store.lookupEditTarget,
		edit: func(_ context.Context, chat types.JID, messageID, newText string) (bool, string) {
			calls++
			if chat.String() != actionChat || messageID != "OWNEDIT" || newText != "edited" {
				t.Errorf("edit seam = %v %q %q", chat, messageID, newText)
			}
			return true, "Message edited"
		},
		store:     store,
		lifecycle: newLifecycleLogger(&strings.Builder{}),
	}
	mux := newActionTestMux(actions)
	for _, tc := range []struct {
		name, id string
		status   int
		body     string
	}{
		{"missing", "MISSING", http.StatusNotFound, "Message target not found"},
		{"inbound", "INBOUND", http.StatusConflict, "Message target is not eligible"},
		{"revoked", "REVOKED", http.StatusConflict, "Message target is not eligible"},
		{"media", "MEDIA", http.StatusConflict, "Message target is not eligible"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			res := postAction(t, mux, "/api/edit", `{"chat_jid":"`+actionChat+`","message_id":"`+tc.id+`","message":"edited"}`)
			if res.Code != tc.status || !strings.Contains(res.Body.String(), tc.body) {
				t.Fatalf("status = %d body=%s, want %d %q", res.Code, res.Body.String(), tc.status, tc.body)
			}
		})
	}
	if calls != 0 {
		t.Fatalf("ineligible edit reached transport %d times", calls)
	}
	res := postAction(t, mux, "/api/edit", `{"chat_jid":"`+actionChat+`","message_id":"OWNEDIT","message":"  edited  "}`)
	if res.Code != http.StatusOK || !strings.Contains(res.Body.String(), `"success":true`) {
		t.Fatalf("status=%d body=%s", res.Code, res.Body.String())
	}
	if content, _ := actionRowContent(t, store, actionChat, "OWNEDIT"); content != "edited" {
		t.Fatalf("content = %q, want edited", content)
	}
	if content, _ := actionRowContent(t, store, actionChat, "INBOUND"); content != "inbound" {
		t.Fatalf("inbound row changed to %q", content)
	}
	if _, ts := actionRowContent(t, store, actionChat, "UNTOUCHED"); !ts.Equal(originalTime) {
		t.Fatalf("unrelated timestamp changed: %v", ts)
	}
}

func TestRevokeRouteEligibilityAndMirrorUpdate(t *testing.T) {
	enableActions(t)
	store := replyFixtureStore(t)
	seedActionRow(t, store, "OWNREVOKE", actionChat, actionAuthor, "old", true, "")
	seedActionRow(t, store, "INBOUNDREVOKE", actionChat, actionAuthor, "inbound", false, "")
	seedActionRow(t, store, "ALREADYREVOKED", actionChat, actionAuthor, revokedMessageContent, true, "")
	originalTime := seedActionRow(t, store, "OWNMEDIAREVOKE", actionChat, actionAuthor, "caption", true, "image")

	var calls int
	actions := &actionService{
		lookupRevoke: store.lookupRevokeTarget,
		revoke: func(_ context.Context, chat types.JID, messageID string) (bool, string) {
			calls++
			if chat.String() != actionChat || messageID != "OWNREVOKE" {
				t.Errorf("revoke seam = %v %q", chat, messageID)
			}
			return true, "Message revoked"
		},
		store:     store,
		lifecycle: newLifecycleLogger(&strings.Builder{}),
	}
	mux := newActionTestMux(actions)
	for _, tc := range []struct {
		name, id string
		status   int
		body     string
	}{
		{"missing", "MISSING", http.StatusNotFound, "Message target not found"},
		{"inbound", "INBOUNDREVOKE", http.StatusConflict, "Message target is not eligible"},
		{"already revoked", "ALREADYREVOKED", http.StatusConflict, "Message target is not eligible"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			res := postAction(t, mux, "/api/revoke", `{"chat_jid":"`+actionChat+`","message_id":"`+tc.id+`"}`)
			if res.Code != tc.status || !strings.Contains(res.Body.String(), tc.body) {
				t.Fatalf("status=%d body=%s, want %d %q", res.Code, res.Body.String(), tc.status, tc.body)
			}
		})
	}
	if calls != 0 {
		t.Fatalf("ineligible revoke reached transport %d times", calls)
	}
	res := postAction(t, mux, "/api/revoke", `{"chat_jid":"`+actionChat+`","message_id":"OWNREVOKE"}`)
	if res.Code != http.StatusOK || !strings.Contains(res.Body.String(), `"success":true`) {
		t.Fatalf("status=%d body=%s", res.Code, res.Body.String())
	}
	content, ts := actionRowContent(t, store, actionChat, "OWNREVOKE")
	if content != revokedMessageContent {
		t.Fatalf("content = %q, want %q", content, revokedMessageContent)
	}
	if ts.IsZero() {
		t.Fatal("revoke cleared timestamp")
	}
	mediaContent, mediaTime := actionRowContent(t, store, actionChat, "OWNMEDIAREVOKE")
	if mediaContent != "caption" || !mediaTime.Equal(originalTime) {
		t.Fatalf("unrelated media row changed: %q %v", mediaContent, mediaTime)
	}
}

func TestMarkReadRouteGroupBatchingAndEligibility(t *testing.T) {
	enableActions(t)
	store := replyFixtureStore(t)
	seedActionRow(t, store, "G3", actionGroup, actionGroupA, "one", false, "")
	seedActionRow(t, store, "G1", actionGroup, "333:1@s.whatsapp.net", "two", false, "")
	seedActionRow(t, store, "G2", actionGroup, actionGroupB, "three", false, "")
	seedActionRow(t, store, "OWNREAD", actionGroup, actionGroupA, "outbound", true, "")
	seedActionRow(t, store, "BADSENDER", actionGroup, "unknown", "inbound", false, "")
	seedActionRow(t, store, "D1", actionChat, actionAuthor, "direct", false, "")

	type call struct {
		ids    []string
		chat   string
		sender string
	}
	var calls []call
	actions := &actionService{
		lookupMarkRead: store.lookupMarkReadTargets,
		markRead: func(_ context.Context, ids []types.MessageID, timestamp time.Time, chat, sender types.JID) error {
			if timestamp.IsZero() {
				t.Error("markRead timestamp is zero")
			}
			raw := make([]string, len(ids))
			for i, id := range ids {
				raw[i] = string(id)
			}
			calls = append(calls, call{ids: raw, chat: chat.String(), sender: sender.String()})
			return nil
		},
	}
	mux := newActionTestMux(actions)
	for _, tc := range []struct {
		name, body string
		status     int
	}{
		{"missing", `{"chat_jid":"` + actionGroup + `","message_ids":["G1","MISSING"]}`, http.StatusNotFound},
		{"own", `{"chat_jid":"` + actionGroup + `","message_ids":["G1","OWNREAD"]}`, http.StatusConflict},
		{"bad group sender", `{"chat_jid":"` + actionGroup + `","message_ids":["BADSENDER"]}`, http.StatusConflict},
	} {
		t.Run(tc.name, func(t *testing.T) {
			res := postAction(t, mux, "/api/mark-read", tc.body)
			if res.Code != tc.status {
				t.Fatalf("status=%d body=%s want %d", res.Code, res.Body.String(), tc.status)
			}
		})
	}
	if len(calls) != 0 {
		t.Fatalf("ineligible mark-read reached transport: %+v", calls)
	}
	res := postAction(t, mux, "/api/mark-read",
		`{"chat_jid":"`+actionGroup+`","message_ids":["G3","G1","G2","G1"]}`)
	if res.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", res.Code, res.Body.String())
	}
	if len(calls) != 2 {
		t.Fatalf("calls = %+v, want 2 sender batches", calls)
	}
	if calls[0].sender != actionGroupA || strings.Join(calls[0].ids, ",") != "G3" {
		t.Fatalf("first call = %+v, want sender %s ids [G3]", calls[0], actionGroupA)
	}
	if calls[1].sender != actionGroupB || strings.Join(calls[1].ids, ",") != "G1,G2" {
		t.Fatalf("second call = %+v, want sender %s ids [G1 G2]", calls[1], actionGroupB)
	}
	if calls[0].chat != actionGroup || calls[1].chat != actionGroup {
		t.Fatalf("chat mismatch: %+v", calls)
	}

	calls = nil
	res = postAction(t, mux, "/api/mark-read", `{"chat_jid":"`+actionChat+`","message_ids":["D1"]}`)
	if res.Code != http.StatusOK {
		t.Fatalf("direct status=%d body=%s", res.Code, res.Body.String())
	}
	if len(calls) != 1 || calls[0].sender != types.EmptyJID.String() || strings.Join(calls[0].ids, ",") != "D1" {
		t.Fatalf("direct call = %+v, want EmptyJID [D1]", calls)
	}
}

func TestMarkReadContinuesAllGroupsAfterBatchFailure(t *testing.T) {
	enableActions(t)
	store := replyFixtureStore(t)
	const middleSender = "222@s.whatsapp.net"
	seedActionRow(t, store, "G1", actionGroup, actionGroupA, "one", false, "")
	seedActionRow(t, store, "G2", actionGroup, middleSender, "two", false, "")
	seedActionRow(t, store, "G3", actionGroup, actionGroupB, "three", false, "")

	var calls []string
	var logBuf strings.Builder
	actions := &actionService{
		lookupMarkRead: store.lookupMarkReadTargets,
		markRead: func(_ context.Context, _ []types.MessageID, _ time.Time, _ types.JID, sender types.JID) error {
			calls = append(calls, sender.String())
			if sender.String() == middleSender {
				return errors.New("batch failure")
			}
			return nil
		},
		lifecycle: newLifecycleLogger(&logBuf),
	}
	res := postAction(t, newActionTestMux(actions), "/api/mark-read",
		`{"chat_jid":"`+actionGroup+`","message_ids":["G1","G2","G3"]}`)
	if res.Code != http.StatusBadGateway {
		t.Fatalf("status=%d body=%s, want 502", res.Code, res.Body.String())
	}
	want := []string{actionGroupA, middleSender, actionGroupB}
	if strings.Join(calls, ",") != strings.Join(want, ",") {
		t.Fatalf("calls = %v, want every group in sorted order %v", calls, want)
	}
	if !strings.Contains(logBuf.String(), `"msg":"`+eventMarkReadFailed+`"`) {
		t.Fatalf("mark_read_failed not logged: %s", logBuf.String())
	}
	if strings.Contains(res.Body.String(), actionGroupA) || strings.Contains(res.Body.String(), middleSender) ||
		strings.Contains(res.Body.String(), actionGroupB) {
		t.Fatalf("response leaked sender identifiers: %s", res.Body.String())
	}
}

func TestActionMirrorsResolveRacesAfterTransportSuccess(t *testing.T) {
	for _, tc := range []struct {
		name, path, body, racedContent, wantContent, transportMessage string
		wantStoreFailure                                              bool
	}{
		{"edit loses to concurrent revoke", "/api/edit",
			`{"chat_jid":"` + actionChat + `","message_id":"RACE","message":"new"}`,
			revokedMessageContent, revokedMessageContent, "Message edited", true},
		{"revoke supersedes concurrent edit", "/api/revoke",
			`{"chat_jid":"` + actionChat + `","message_id":"RACE"}`,
			"concurrent edit", revokedMessageContent, "Message revoked", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			enableActions(t)
			store := replyFixtureStore(t)
			seedActionRow(t, store, "RACE", actionChat, actionAuthor, "old", true, "")
			var logBuf strings.Builder
			race := func() (bool, string) {
				if _, err := store.db.ExecContext(t.Context(),
					`UPDATE messages SET content = ? WHERE chat_jid = ? AND id = ?`,
					tc.racedContent, actionChat, "RACE"); err != nil {
					t.Fatalf("concurrent update: %v", err)
				}
				return true, tc.transportMessage
			}
			actions := &actionService{
				lookupEdit:   store.lookupEditTarget,
				lookupRevoke: store.lookupRevokeTarget,
				edit: func(context.Context, types.JID, string, string) (bool, string) {
					return race()
				},
				revoke: func(context.Context, types.JID, string) (bool, string) {
					return race()
				},
				store:     store,
				lifecycle: newLifecycleLogger(&logBuf),
			}
			res := postAction(t, newActionTestMux(actions), tc.path, tc.body)
			if res.Code != http.StatusOK {
				t.Fatalf("status=%d body=%s, want 200 after transport success", res.Code, res.Body.String())
			}
			if !strings.Contains(res.Body.String(), `"success":true`) || !strings.Contains(res.Body.String(), tc.transportMessage) {
				t.Fatalf("response = %s, want success %q", res.Body.String(), tc.transportMessage)
			}
			if content, _ := actionRowContent(t, store, actionChat, "RACE"); content != tc.wantContent {
				t.Fatalf("content = %q, want %q", content, tc.wantContent)
			}
			logged := strings.Contains(logBuf.String(), `"msg":"`+eventStoreFailed+`"`)
			if logged != tc.wantStoreFailure {
				t.Fatalf("store_failed logged = %v, want %v: %s", logged, tc.wantStoreFailure, logBuf.String())
			}
		})
	}
}

func TestActionMirrorSurvivesCanceledRequestContext(t *testing.T) {
	for _, tc := range []struct {
		name, path, body, want string
	}{
		{"edit", "/api/edit", `{"chat_jid":"` + actionChat + `","message_id":"CANCELEDIT","message":"edited after cancel"}`, "edited after cancel"},
		{"revoke", "/api/revoke", `{"chat_jid":"` + actionChat + `","message_id":"CANCELREVOKE"}`, revokedMessageContent},
	} {
		t.Run(tc.name, func(t *testing.T) {
			enableActions(t)
			store := replyFixtureStore(t)
			if tc.name == "edit" {
				seedActionRow(t, store, "CANCELEDIT", actionChat, actionAuthor, "old", true, "")
			} else {
				seedActionRow(t, store, "CANCELREVOKE", actionChat, actionAuthor, "old", true, "")
			}
			requestCtx, cancel := context.WithCancel(context.Background())
			actions := &actionService{
				lookupEdit:   store.lookupEditTarget,
				lookupRevoke: store.lookupRevokeTarget,
				edit: func(context.Context, types.JID, string, string) (bool, string) {
					cancel()
					return true, "Message edited"
				},
				revoke: func(context.Context, types.JID, string) (bool, string) {
					cancel()
					return true, "Message revoked"
				},
				store:     store,
				lifecycle: newLifecycleLogger(&strings.Builder{}),
			}
			req := httptest.NewRequest(http.MethodPost, tc.path, strings.NewReader(tc.body)).WithContext(requestCtx)
			req.Header.Set("Authorization", "Bearer "+fixtureToken)
			res := httptest.NewRecorder()
			newActionTestMux(actions).ServeHTTP(res, req)
			if res.Code != http.StatusOK {
				t.Fatalf("status=%d body=%s", res.Code, res.Body.String())
			}
			id := strings.Split(tc.body, `"`)[7]
			if content, _ := actionRowContent(t, store, actionChat, id); content != tc.want {
				t.Fatalf("mirrored content = %q, want %q", content, tc.want)
			}
		})
	}
}

func TestActionLifecycleLogsAreRedacted(t *testing.T) {
	var buf strings.Builder
	logger := newLifecycleLogger(&buf)
	client := &whatsmeow.Client{}
	ctx := context.Background()
	failingSend := func(context.Context, types.JID, *waProto.Message, ...whatsmeow.SendRequestExtra) (whatsmeow.SendResponse, error) {
		return whatsmeow.SendResponse{}, errors.New("secret 15551234567@s.whatsapp.net payload")
	}
	if ok, _ := deliverEdit(ctx, client, failingSend, logger, mustJID(t, actionChat), "MSG1", "secret body"); ok {
		t.Fatal("failing edit reported success")
	}
	if ok, _ := deliverRevoke(ctx, client, failingSend, logger, mustJID(t, actionChat), "MSG1"); ok {
		t.Fatal("failing revoke reported success")
	}
	failingMark := func(context.Context, []types.MessageID, time.Time, types.JID, types.JID) error {
		return errors.New("secret mark-read failure")
	}
	if ok, _ := deliverMarkRead(ctx, failingMark, logger, mustJID(t, actionChat), []markReadTarget{{ID: "MSG1"}}); ok {
		t.Fatal("failing mark-read reported success")
	}
	logText := buf.String()
	for _, event := range []string{eventMessageEditFailed, eventMessageRevokeFailed, eventMarkReadFailed} {
		if !strings.Contains(logText, `"msg":"`+event+`"`) {
			t.Errorf("missing %s in logs: %s", event, logText)
		}
	}
	if strings.Contains(logText, "secret") || strings.Contains(logText, "15551234567") || strings.Contains(logText, "MSG1") {
		t.Fatalf("lifecycle record leaked raw error or identifiers: %s", logText)
	}
	if strings.Contains(logText, reasonUnknown) == false {
		t.Fatalf("expected allowlisted unknown reason: %s", logText)
	}

	// A confirmed send whose mirror update fails emits store_failed without
	// changing the successful HTTP response.
	enableActions(t)
	store := replyFixtureStore(t)
	seedActionRow(t, store, "STOREERR", actionChat, actionAuthor, "old", true, "")
	if err := store.Close(); err != nil {
		t.Fatalf("close store: %v", err)
	}
	var storeBuf strings.Builder
	storeActions := &actionService{
		lookupEdit: func(context.Context, string, string) (actionTarget, error) { return actionTarget{}, nil },
		edit:       func(context.Context, types.JID, string, string) (bool, string) { return true, "Message edited" },
		store:      store,
		lifecycle:  newLifecycleLogger(&storeBuf),
	}
	res := postAction(t, newActionTestMux(storeActions), "/api/edit",
		`{"chat_jid":"`+actionChat+`","message_id":"STOREERR","message":"new"}`)
	if res.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", res.Code, res.Body.String())
	}
	if !strings.Contains(storeBuf.String(), `"msg":"`+eventStoreFailed+`"`) {
		t.Fatalf("store_failed not logged: %s", storeBuf.String())
	}
}

func TestActionServiceTransportFailureIs502(t *testing.T) {
	enableActions(t)
	store := replyFixtureStore(t)
	seedActionRow(t, store, "FAIL", actionChat, actionAuthor, "old", true, "")
	actions := &actionService{
		lookupEdit: store.lookupEditTarget,
		edit: func(context.Context, types.JID, string, string) (bool, string) {
			return false, "Message edit failed; delivery may be unknown"
		},
		store:     store,
		lifecycle: newLifecycleLogger(&strings.Builder{}),
	}
	res := postAction(t, newActionTestMux(actions), "/api/edit",
		`{"chat_jid":"`+actionChat+`","message_id":"FAIL","message":"new"}`)
	if res.Code != http.StatusBadGateway || !strings.Contains(res.Body.String(), `"success":false`) {
		t.Fatalf("status=%d body=%s", res.Code, res.Body.String())
	}
	if content, _ := actionRowContent(t, store, actionChat, "FAIL"); content != "old" {
		t.Fatalf("failed edit changed row to %q", content)
	}
}

func TestDeliverEditAndRevokeBuildPinnedSDKMessages(t *testing.T) {
	client := &whatsmeow.Client{}
	chat := mustJID(t, actionChat)
	var editMsg, revokeMsg *waProto.Message
	send := func(_ context.Context, gotChat types.JID, msg *waProto.Message, _ ...whatsmeow.SendRequestExtra) (whatsmeow.SendResponse, error) {
		if gotChat.String() != chat.String() {
			t.Errorf("chat = %v want %v", gotChat, chat)
		}
		if msg.GetEditedMessage() != nil {
			editMsg = msg
		}
		if msg.GetProtocolMessage() != nil {
			revokeMsg = msg
		}
		return whatsmeow.SendResponse{}, nil
	}
	if ok, _ := deliverEdit(context.Background(), client, send, nil, chat, "EDITID", "new text"); !ok {
		t.Fatal("deliverEdit failed")
	}
	editProto := editMsg.GetEditedMessage().GetMessage().GetProtocolMessage()
	if editProto.GetType().String() != "MESSAGE_EDIT" || editProto.GetKey().GetID() != "EDITID" ||
		editProto.GetKey().GetRemoteJID() != actionChat || !editProto.GetKey().GetFromMe() ||
		editProto.GetEditedMessage().GetConversation() != "new text" {
		t.Fatalf("edit protocol = %+v", editProto)
	}
	if ok, _ := deliverRevoke(context.Background(), client, send, nil, chat, "REVOKEID"); !ok {
		t.Fatal("deliverRevoke failed")
	}
	revokeProto := revokeMsg.GetProtocolMessage()
	if revokeProto.GetType().String() != "REVOKE" || revokeProto.GetKey().GetID() != "REVOKEID" ||
		revokeProto.GetKey().GetRemoteJID() != actionChat || !revokeProto.GetKey().GetFromMe() ||
		revokeProto.GetKey().GetParticipant() != "" {
		t.Fatalf("revoke protocol = %+v", revokeProto)
	}
}
