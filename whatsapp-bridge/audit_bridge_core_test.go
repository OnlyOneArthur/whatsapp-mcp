package main

import (
	"context"
	"errors"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"

	"go.mau.fi/whatsmeow"
	waProto "go.mau.fi/whatsmeow/binary/proto"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
	waLog "go.mau.fi/whatsmeow/util/log"
	"google.golang.org/protobuf/proto"
)

// H1: a send that succeeded must still be mirrored locally when the request
// context is canceled right after delivery.
func TestAuditH1CanceledSendContextStillMirrorsRow(t *testing.T) {
	store := newFixtureStore(t)
	peer, err := types.ParseJID(fixturePeerPN + "@s.whatsapp.net")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	send := func(context.Context, types.JID, *waProto.Message, ...whatsmeow.SendRequestExtra) (whatsmeow.SendResponse, error) {
		cancel()
		return fixtureSendResponse(fixtureSentID, "2026-12-14T17:22:40+08:00"), nil
	}
	ok, status, messageID := deliverTextMessage(ctx, send, store, fixtureOwn(fixtureOwnerPN), peer,
		"delivered before cancel", &waProto.Message{Conversation: proto.String("delivered before cancel")}, nil)
	if !ok || status != "Message sent" || messageID != fixtureSentID {
		t.Fatalf("deliverTextMessage = (%v, %q, %q), want (true, Message sent, %q)", ok, status, messageID, fixtureSentID)
	}
	if ctx.Err() == nil {
		t.Fatal("fixture did not cancel the request context")
	}
	sender, content, isFromMe, _, rows := readStoredSend(t, store, peer.ToNonAD().String())
	if rows != 1 || !isFromMe || content != "delivered before cancel" || sender != fixtureOwnerPN+"@s.whatsapp.net" {
		t.Fatalf("mirrored row = (%q, %q, %v, %d rows), want owner/delivered-before-cancel/true/1",
			sender, content, isFromMe, rows)
	}
}

// H2: only PN namespaces are accepted as the account's own identity.
func TestAuditH2OwnIdentityRejectsNonPNServers(t *testing.T) {
	own := &accountIdentity{}
	own.Set(types.NewJID("555", types.HiddenUserServer))
	if got := own.Own(types.NewJID("123", types.DefaultUserServer)); got != (types.JID{}) {
		t.Fatalf("Own after Set(555@lid) = %q, want empty", got.String())
	}

	for _, tc := range []struct {
		name        string
		user, serve string
		want        types.JID
	}{
		{"pn default", "555", types.DefaultUserServer, types.NewJID("555", types.DefaultUserServer)},
		{"pn legacy", "555", types.LegacyUserServer, types.NewJID("555", types.LegacyUserServer)},
		{"pn hosted", "555", types.HostedServer, types.NewJID("555", types.HostedServer)},
		{"lid", "555", types.HiddenUserServer, types.JID{}},
		{"group", "555", types.GroupServer, types.JID{}},
		{"newsletter", "555", types.NewsletterServer, types.JID{}},
		{"bot", "555", types.BotServer, types.JID{}},
		{"broadcast", "555", types.BroadcastServer, types.JID{}},
		{"empty user", "", types.DefaultUserServer, types.JID{}},
		{"empty server", "555", "", types.JID{}},
		{"unknown server", "555", "unknown", types.JID{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			own := &accountIdentity{}
			own.Set(types.NewJID(tc.user, tc.serve))
			got := own.Own(types.NewJID("123", types.DefaultUserServer))
			if got != tc.want {
				t.Fatalf("Own = %q, want %q", got.String(), tc.want.String())
			}
		})
	}

	// An invalid identity replaces a valid snapshot with the zero JID instead
	// of leaking across namespaces.
	cleared := &accountIdentity{}
	cleared.Set(types.NewJID("123", types.DefaultUserServer))
	cleared.Set(types.NewJID("555", types.HiddenUserServer))
	if got := cleared.Own(types.NewJID("123", types.DefaultUserServer)); got != (types.JID{}) {
		t.Fatalf("Own after valid then Set(lid) = %q, want empty", got.String())
	}
}

// M1: unsupported events (no text, no media) must be dropped before any chat
// name lookup. A nil client would panic in the direct-chat contact lookup.
func TestAuditM1DroppedEventSkipsChatNameLookup(t *testing.T) {
	store := newFixtureStore(t)
	chat := types.NewJID("100", types.DefaultUserServer)
	handleMessage(t.Context(), nil, store, ownAccount(types.JID{}), &events.Message{
		Info: types.MessageInfo{
			ID: "unsupported", Timestamp: time.Unix(100, 0),
			MessageSource: types.MessageSource{Chat: chat, Sender: chat},
		},
		Message: &waProto.Message{},
	}, waLog.Stdout("test", "INFO", false))

	var chats, messages int
	if err := store.db.QueryRow(`SELECT (SELECT count(*) FROM chats), (SELECT count(*) FROM messages)`).Scan(&chats, &messages); err != nil {
		t.Fatal(err)
	}
	if chats != 0 || messages != 0 {
		t.Fatalf("dropped event persisted chats/messages = %d/%d, want 0/0", chats, messages)
	}
}

// M1: a failed group-name lookup must not poison chats.name with the
// "Group <user>" placeholder; the empty name lets a later message fill it.
func TestAuditM1FailedGroupLookupDoesNotPersistPlaceholder(t *testing.T) {
	store := newFixtureStore(t)
	group := types.NewJID("120363000000000001", types.GroupServer)
	handleMessage(t.Context(), nil, store, ownAccount(types.JID{}), &events.Message{
		Info: types.MessageInfo{
			ID: "groupmsg", Timestamp: time.Unix(100, 0),
			MessageSource: types.MessageSource{Chat: group, Sender: types.NewJID("555", types.DefaultUserServer)},
		},
		Message: &waProto.Message{Conversation: proto.String("group fixture")},
	}, waLog.Stdout("test", "INFO", false))

	var name string
	if err := store.db.QueryRow(`SELECT name FROM chats WHERE jid = ?`, group.String()).Scan(&name); err != nil {
		t.Fatalf("chat row: %v", err)
	}
	if name != "" {
		t.Fatalf("chats.name = %q after failed lookup, want empty (no placeholder)", name)
	}
	if err := store.StoreMessage(t.Context(), "groupmsg2", group.String(), "Resolved Group", "555@s.whatsapp.net",
		"later", time.Unix(101, 0), false, "", "", "", nil, nil, nil, 0); err != nil {
		t.Fatalf("later StoreMessage: %v", err)
	}
	if err := store.db.QueryRow(`SELECT name FROM chats WHERE jid = ?`, group.String()).Scan(&name); err != nil {
		t.Fatalf("chat row after retry: %v", err)
	}
	if name != "Resolved Group" {
		t.Fatalf("chats.name = %q after retry, want %q", name, "Resolved Group")
	}
}

// M1: empty and all-skipped history conversations must not trigger a chat
// name lookup (nil client on a direct chat would panic if it did).
func TestAuditM1EmptyHistoryConversationSkipsChatNameLookup(t *testing.T) {
	store := newFixtureStore(t)
	chat := types.NewJID("100", types.DefaultUserServer)
	history := &events.HistorySync{Data: &waProto.HistorySync{
		Conversations: []*waProto.Conversation{
			{ID: proto.String(chat.String())},
			{ID: proto.String(chat.String()), Messages: []*waProto.HistorySyncMsg{
				{Message: &waProto.WebMessageInfo{
					Key:              &waProto.MessageKey{ID: proto.String("skipped")},
					MessageTimestamp: proto.Uint64(10),
					Message:          &waProto.Message{},
				}},
			}},
		},
	}}
	handleHistorySync(t.Context(), nil, store, ownAccount(types.JID{}), history, waLog.Stdout("test", "INFO", false))

	var chats, messages int
	if err := store.db.QueryRow(`SELECT (SELECT count(*) FROM chats), (SELECT count(*) FROM messages)`).Scan(&chats, &messages); err != nil {
		t.Fatal(err)
	}
	if chats != 0 || messages != 0 {
		t.Fatalf("empty history persisted chats/messages = %d/%d, want 0/0", chats, messages)
	}
}

// L1: nullable legacy columns must produce eligibility errors, not scan errors.
func TestAuditL1NullColumnsDoNotBreakLookups(t *testing.T) {
	store := replyFixtureStore(t)
	seedReplyTarget(t, store, "NULLLOOKUP", replyChat, replyAuthor, "placeholder", false)
	if _, err := store.db.ExecContext(t.Context(),
		`UPDATE messages SET sender = NULL, content = NULL, is_from_me = NULL, media_type = NULL
		 WHERE id = ? AND chat_jid = ?`, "NULLLOOKUP", replyChat); err != nil {
		t.Fatalf("void columns: %v", err)
	}
	target, err := store.GetReactionTarget(replyChat, "NULLLOOKUP")
	if err != nil {
		t.Fatalf("GetReactionTarget on NULL row: %v", err)
	}
	if target.Sender != "" || target.IsFromMe {
		t.Fatalf("GetReactionTarget = %+v, want empty sender and false from-me", target)
	}
	if _, err := store.lookupReplyTarget(t.Context(), replyChat, "NULLLOOKUP"); !errors.Is(err, errReplyTargetIneligible) {
		t.Fatalf("lookupReplyTarget err = %v, want ineligible", err)
	}
	media := &mediaService{store: store}
	if _, err := media.lookupTarget(t.Context(), replyChat, "NULLLOOKUP"); !errors.Is(err, errMediaTargetIneligible) {
		t.Fatalf("lookupTarget err = %v, want media ineligible", err)
	}
}

// L2: history must normalise device-qualified conversation IDs before storage.
func TestAuditL2HistoryNormalizesDeviceQualifiedJID(t *testing.T) {
	canonical := types.NewJID("123", types.DefaultUserServer)
	raw := "123:5@s.whatsapp.net"
	store := newIngestFixture(t, canonical.String())
	handleHistorySync(t.Context(), nil, store, ownAccount(types.JID{}), &events.HistorySync{Data: &waProto.HistorySync{
		Conversations: []*waProto.Conversation{{
			ID: proto.String(raw),
			Messages: []*waProto.HistorySyncMsg{
				historyEntry("HDEV", 100, false, "", "history text"),
			},
		}},
	}}, waLog.Stdout("test", "INFO", false))
	var canonicalRows, rawRows int
	if err := store.db.QueryRow(`SELECT count(*) FROM messages WHERE id = 'HDEV' AND chat_jid = ?`, canonical.String()).Scan(&canonicalRows); err != nil {
		t.Fatal(err)
	}
	if err := store.db.QueryRow(`SELECT count(*) FROM messages WHERE id = 'HDEV' AND chat_jid = ?`, raw).Scan(&rawRows); err != nil {
		t.Fatal(err)
	}
	if canonicalRows != 1 || rawRows != 0 {
		t.Fatalf("history rows canonical/raw = %d/%d, want 1/0", canonicalRows, rawRows)
	}
}

// L5: GetChatName bounds the SDK group-info lookup even on a background context.
func TestAuditL5GetChatNameBoundsGroupInfoLookup(t *testing.T) {
	store := newFixtureStore(t)
	original := lookupGroupInfo
	t.Cleanup(func() { lookupGroupInfo = original })
	var deadline time.Time
	lookupGroupInfo = func(ctx context.Context, _ *whatsmeow.Client, _ types.JID) (*types.GroupInfo, error) {
		deadline, _ = ctx.Deadline()
		return &types.GroupInfo{GroupName: types.GroupName{Name: "Bounded group"}}, nil
	}
	name := GetChatName(t.Context(), nil, store, types.NewJID("120363000000000001", types.GroupServer),
		groupInfoChat, nil, "", waLog.Stdout("test", "INFO", false))
	if name != "Bounded group" {
		t.Fatalf("GetChatName = %q, want Bounded group", name)
	}
	if deadline.IsZero() {
		t.Fatal("group-info lookup received no deadline")
	}
	if remaining := time.Until(deadline); remaining <= 0 || remaining > groupInfoNameTimeout {
		t.Fatalf("group-info deadline remaining = %v, want positive and <= %v", remaining, groupInfoNameTimeout)
	}
}

// L5: GetChatName skips the group-info lookup for canceled contexts and nil results.
func TestAuditL5GetChatNameSkipsNilAndCanceledLookups(t *testing.T) {
	store := newFixtureStore(t)
	original := lookupGroupInfo
	t.Cleanup(func() { lookupGroupInfo = original })

	calls := 0
	lookupGroupInfo = func(context.Context, *whatsmeow.Client, types.JID) (*types.GroupInfo, error) {
		calls++
		return nil, nil
	}
	groupJID := types.NewJID("120363000000000001", types.GroupServer)

	canceled, cancel := context.WithCancel(t.Context())
	cancel()
	if name := GetChatName(canceled, nil, store, groupJID, groupInfoChat, nil, "", waLog.Stdout("test", "INFO", false)); name != "" {
		t.Fatalf("canceled context name = %q, want empty", name)
	}
	if calls != 0 {
		t.Fatalf("group-info lookup ran %d times for canceled context", calls)
	}

	if name := GetChatName(t.Context(), nil, store, groupJID, groupInfoChat, nil, "", waLog.Stdout("test", "INFO", false)); name != "" {
		t.Fatalf("nil group-info name = %q, want empty", name)
	}
	if calls != 1 {
		t.Fatalf("group-info lookup calls = %d, want 1", calls)
	}
}

// M3: StoreMessage rejects timestamps outside the RFC3339/Python-safe range.
func TestAuditM3StoreMessageRejectsOutOfRangeTimestamps(t *testing.T) {
	for _, tc := range []struct {
		name string
		ts   time.Time
	}{
		{"year 10000", time.Date(10000, 1, 1, 0, 0, 0, 0, time.UTC)},
		{"max int64 seconds", time.Unix(math.MaxInt64, 0).UTC()},
		{"unix zero", time.Unix(0, 0).UTC()},
		{"before epoch", time.Unix(-1, 0).UTC()},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := newFixtureStore(t)
			err := store.StoreMessage(t.Context(), "msg", "100@s.whatsapp.net", "Fixture", "555@s.whatsapp.net",
				"text", tc.ts, false, "", "", "", nil, nil, nil, 0)
			if err == nil {
				t.Fatalf("StoreMessage(%s) accepted an out-of-range timestamp", tc.ts.Format(time.RFC3339))
			}
			var chats, messages int
			if err := store.db.QueryRow(`SELECT (SELECT count(*) FROM chats), (SELECT count(*) FROM messages)`).Scan(&chats, &messages); err != nil {
				t.Fatal(err)
			}
			if chats != 0 || messages != 0 {
				t.Fatalf("rejected timestamp persisted chats/messages = %d/%d", chats, messages)
			}
		})
	}

	for _, ts := range []time.Time{time.Unix(1, 0).UTC(), time.Unix(253402300799, 0).UTC()} {
		store := newFixtureStore(t)
		if err := store.StoreMessage(t.Context(), "msg", "100@s.whatsapp.net", "Fixture", "555@s.whatsapp.net",
			"text", ts, false, "", "", "", nil, nil, nil, 0); err != nil {
			t.Fatalf("StoreMessage rejected boundary timestamp %d: %v", ts.Unix(), err)
		}
	}
}

// M3: history sync skips out-of-range timestamps instead of storing them.
func TestAuditM3HistorySkipsOutOfRangeTimestamps(t *testing.T) {
	chat := types.NewJID("100", types.DefaultUserServer)
	store := newIngestFixture(t, chat.String())
	ingestHistory(t, store, ownAccount(types.JID{}), chat,
		historyEntry("year10000", uint64(253402300800), false, "", "too far"),
		historyEntry("maxint", uint64(math.MaxInt64), false, "", "max"),
		historyEntry("earliest", 1, false, "", "earliest ok"),
		historyEntry("latest", uint64(253402300799), false, "", "latest ok"),
	)
	var count int
	if err := store.db.QueryRow(`SELECT count(*) FROM messages`).Scan(&count); err != nil || count != 2 {
		t.Fatalf("history message count = %d, want 2; err = %v", count, err)
	}
	var skipped int
	if err := store.db.QueryRow(`SELECT count(*) FROM messages WHERE id IN ('year10000','maxint')`).Scan(&skipped); err != nil || skipped != 0 {
		t.Fatalf("out-of-range history rows stored = %d, want 0; err = %v", skipped, err)
	}
}

// M5: the unset default data directory resolves inside whatsapp-bridge/store
// when launched from the repository root, and stays "store" inside the bridge
// or any unrelated directory.
func TestAuditM5DefaultDataDirResolution(t *testing.T) {
	orig, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = os.Chdir(orig) }()
	t.Setenv("WHATSAPP_MCP_DATA_DIR", "")

	base := t.TempDir()
	bridgeDir := filepath.Join(base, "bridge")
	if err := os.MkdirAll(bridgeDir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(bridgeDir, "go.mod"), []byte("module fixture\n"), 0600); err != nil {
		t.Fatal(err)
	}

	repoDir := filepath.Join(base, "repo")
	if err := os.MkdirAll(filepath.Join(repoDir, "whatsapp-bridge"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repoDir, "whatsapp-bridge", "go.mod"), []byte("module fixture\n"), 0600); err != nil {
		t.Fatal(err)
	}

	otherDir := filepath.Join(base, "other")
	if err := os.MkdirAll(otherDir, 0700); err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct {
		name, cwd, want string
	}{
		{"bridge directory", bridgeDir, filepath.Join(bridgeDir, "store", "messages.db")},
		{"repo root", repoDir, filepath.Join(repoDir, "whatsapp-bridge", "store", "messages.db")},
		{"unrelated directory", otherDir, filepath.Join(otherDir, "store", "messages.db")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := os.Chdir(tc.cwd); err != nil {
				t.Fatal(err)
			}
			if _, err := storeDSN("messages.db"); err != nil {
				t.Fatalf("storeDSN: %v", err)
			}
			if _, err := os.Stat(tc.want); err != nil {
				t.Fatalf("expected default store file %s: %v", tc.want, err)
			}
		})
	}
}

// M6: the shutdown budget covers a full in-flight send plus its local mirror.
func TestAuditM6ShutdownBudgetCoversInFlightSend(t *testing.T) {
	if sendRequestTimeout != 20*time.Second || mirrorStoreTimeout != 5*time.Second || shutdownTimeout != 30*time.Second {
		t.Fatalf("timeouts = send %s / mirror %s / shutdown %s, want 20s/5s/30s",
			sendRequestTimeout, mirrorStoreTimeout, shutdownTimeout)
	}
	if shutdownTimeout <= sendRequestTimeout+mirrorStoreTimeout {
		t.Fatalf("shutdownTimeout %s must exceed sendRequestTimeout+mirrorStoreTimeout (%s)",
			shutdownTimeout, sendRequestTimeout+mirrorStoreTimeout)
	}
}

// L3: closeBridge closes the session container after Disconnect and before the
// app store, regardless of whether a dial occurred.
func TestAuditL3CloseBridgeClosesSessionBeforeAppStore(t *testing.T) {
	budget, cancelBudget := context.WithTimeout(t.Context(), time.Second)
	defer cancelBudget()
	socketCtx, cancelSocket := context.WithCancel(t.Context())
	defer cancelSocket()
	var order []string
	err := closeBridge(budget, cancelSocket, func() {
		order = append(order, "disconnect")
	}, func() error {
		order = append(order, "session")
		return nil
	}, func() error {
		order = append(order, "app")
		return nil
	})
	if err != nil {
		t.Fatalf("closeBridge: %v", err)
	}
	want := []string{"disconnect", "session", "app"}
	if len(order) != len(want) {
		t.Fatalf("close order = %v, want %v", order, want)
	}
	for i := range want {
		if order[i] != want[i] {
			t.Fatalf("close order = %v, want %v", order, want)
		}
	}
	if socketCtx.Err() == nil {
		t.Error("socket context was not canceled before disconnect")
	}
}

// L5: the REST server bounds response writes and idle keep-alive connections.
func TestAuditL5RESTServerTimeouts(t *testing.T) {
	server := newRESTServer(0, http.NewServeMux())
	if server.ReadHeaderTimeout != 5*time.Second || server.ReadTimeout != 10*time.Second {
		t.Fatalf("read timeouts = %s/%s, want 5s/10s", server.ReadHeaderTimeout, server.ReadTimeout)
	}
	if server.WriteTimeout != 30*time.Second || server.IdleTimeout != 60*time.Second {
		t.Fatalf("write/idle timeouts = %s/%s, want 30s/60s", server.WriteTimeout, server.IdleTimeout)
	}
}

// L1: lookupReplyTarget refuses a revoked row.
func TestAuditL1RevokedReplyTargetIsIneligible(t *testing.T) {
	store := replyFixtureStore(t)
	seedReplyTarget(t, store, "REVOKEDLOOKUP", replyChat, replyAuthor, revokedMessageContent, false)
	_, err := store.lookupReplyTarget(t.Context(), replyChat, "REVOKEDLOOKUP")
	if !errors.Is(err, errReplyTargetIneligible) {
		t.Fatalf("revoked reply lookup err = %v, want errReplyTargetIneligible", err)
	}
}
