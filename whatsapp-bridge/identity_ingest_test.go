package main

import (
	"testing"
	"time"

	waProto "go.mau.fi/whatsmeow/binary/proto"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
	waLog "go.mau.fi/whatsmeow/util/log"
	"google.golang.org/protobuf/proto"
)

func newIngestFixture(t *testing.T, chatJIDs ...string) *MessageStore {
	t.Helper()
	t.Setenv("WHATSAPP_MCP_DATA_DIR", t.TempDir())
	messageStore, err := NewMessageStore(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { messageStore.Close() })
	for _, jid := range chatJIDs {
		if _, err := messageStore.db.Exec("INSERT INTO chats VALUES (?, ?, ?)", jid, "Fixture chat", time.Unix(1, 0)); err != nil {
			t.Fatal(err)
		}
	}
	return messageStore
}

func ownAccount(pn types.JID) *accountIdentity {
	own := &accountIdentity{}
	own.Set(pn)
	return own
}

func storedSender(t *testing.T, messageStore *MessageStore, id, chatJID string) string {
	t.Helper()
	var sender string
	if err := messageStore.db.QueryRow("SELECT sender FROM messages WHERE id = ? AND chat_jid = ?", id, chatJID).Scan(&sender); err != nil {
		t.Fatalf("stored row %s/%s: %v", id, chatJID, err)
	}
	return sender
}

func historyEntry(id string, seconds uint64, fromMe bool, participant string, text string) *waProto.HistorySyncMsg {
	key := &waProto.MessageKey{ID: proto.String(id), FromMe: proto.Bool(fromMe)}
	if participant != "" {
		key.Participant = proto.String(participant)
	}
	return &waProto.HistorySyncMsg{Message: &waProto.WebMessageInfo{
		Key: key, MessageTimestamp: proto.Uint64(seconds),
		Message: &waProto.Message{Conversation: proto.String(text)},
	}}
}

func historyEntryFromSelf(id string, seconds uint64, selfAuthor, text string) *waProto.HistorySyncMsg {
	entry := historyEntry(id, seconds, true, "", text)
	entry.Message.OriginalSelfAuthorUserJIDString = proto.String(selfAuthor)
	return entry
}

func ingestHistory(t *testing.T, messageStore *MessageStore, own *accountIdentity, chat types.JID, entries ...*waProto.HistorySyncMsg) {
	t.Helper()
	handleHistorySync(t.Context(), nil, messageStore, own, &events.HistorySync{Data: &waProto.HistorySync{
		Conversations: []*waProto.Conversation{{ID: proto.String(chat.String()), Messages: entries}},
	}}, waLog.Stdout("test", "INFO", false))
}

func ingestLive(t *testing.T, messageStore *MessageStore, own *accountIdentity, info types.MessageInfo, text string) {
	t.Helper()
	handleMessage(t.Context(), nil, messageStore, own, &events.Message{
		Info:    info,
		Message: &waProto.Message{Conversation: proto.String(text)},
	}, waLog.Stdout("test", "INFO", false))
}

func TestIngestLiveDirectChatKeepsAuthorNamespace(t *testing.T) {
	tests := []struct {
		name   string
		server string
		want   string
	}{
		{"PN", types.DefaultUserServer, "123@s.whatsapp.net"},
		{"LID", types.HiddenUserServer, "123@lid"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			chat := types.NewJID("123", tc.server)
			messageStore := newIngestFixture(t, chat.String())
			ingestLive(t, messageStore, ownAccount(types.JID{}), types.MessageInfo{
				ID: "live", Timestamp: time.Unix(100, 0),
				MessageSource: types.MessageSource{Chat: chat, Sender: chat},
			}, "live fixture")
			if got := storedSender(t, messageStore, "live", chat.String()); got != tc.want {
				t.Fatalf("live author = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestIngestLiveGroupKeepsParticipantNamespace(t *testing.T) {
	chat := types.NewJID("120363", types.GroupServer)
	messageStore := newIngestFixture(t, chat.String())
	ingestLive(t, messageStore, ownAccount(types.JID{}), types.MessageInfo{
		ID: "group-live", Timestamp: time.Unix(110, 0),
		MessageSource: types.MessageSource{
			Chat: chat, Sender: types.NewJID("999", types.HiddenUserServer), IsGroup: true,
		},
	}, "group live fixture")
	if got := storedSender(t, messageStore, "group-live", chat.String()); got != "999@lid" {
		t.Fatalf("live group author = %q, want %q", got, "999@lid")
	}
}

func TestIngestHistoryDirectChatKeepsAuthorNamespace(t *testing.T) {
	tests := []struct {
		name   string
		server string
		want   string
	}{
		{"PN", types.DefaultUserServer, "999@s.whatsapp.net"},
		{"LID", types.HiddenUserServer, "999@lid"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			chat := types.NewJID("999", tc.server)
			messageStore := newIngestFixture(t, chat.String())
			ingestHistory(t, messageStore, ownAccount(types.JID{}), chat,
				historyEntry("direct", 200, false, "", "history fixture"))
			if got := storedSender(t, messageStore, "direct", chat.String()); got != tc.want {
				t.Fatalf("history author = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestIngestHistoryGroupDropsDeviceQualification(t *testing.T) {
	chat := types.NewJID("120363", types.GroupServer)
	messageStore := newIngestFixture(t, chat.String())
	ingestHistory(t, messageStore, ownAccount(types.JID{}), chat,
		historyEntry("group", 300, false, "555:12@s.whatsapp.net", "group fixture"))
	if got := storedSender(t, messageStore, "group", chat.String()); got != "555@s.whatsapp.net" {
		t.Fatalf("group author = %q, want %q", got, "555@s.whatsapp.net")
	}
}

func TestIngestHistoryFromMeUsesOwnNamespace(t *testing.T) {
	chat := types.NewJID("123", types.DefaultUserServer)
	messageStore := newIngestFixture(t, chat.String())
	own := ownAccount(types.NewJID("555", types.DefaultUserServer))
	ingestHistory(t, messageStore, own, chat, historyEntry("mine", 400, true, "", "own fixture"))
	if got := storedSender(t, messageStore, "mine", chat.String()); got != "555@s.whatsapp.net" {
		t.Fatalf("from-me PN author = %q, want %q", got, "555@s.whatsapp.net")
	}
}

func TestIngestHistoryFromMeKeepsAuthoritativeAuthor(t *testing.T) {
	chat := types.NewJID("999", types.HiddenUserServer)
	messageStore := newIngestFixture(t, chat.String())
	own := ownAccount(types.NewJID("555", types.DefaultUserServer))
	ingestHistory(t, messageStore, own, chat, historyEntryFromSelf("mine-self", 405, "777@lid", "own self fixture"))
	if got := storedSender(t, messageStore, "mine-self", chat.String()); got != "777@lid" {
		t.Fatalf("from-me authoritative author = %q, want %q", got, "777@lid")
	}
}

func TestIngestHistoryFromMeLIDWithoutAuthoritativeAuthorStoresUnknown(t *testing.T) {
	chat := types.NewJID("999", types.HiddenUserServer)
	messageStore := newIngestFixture(t, chat.String())
	own := ownAccount(types.NewJID("555", types.DefaultUserServer))
	ingestHistory(t, messageStore, own, chat, historyEntry("mine-lid", 410, true, "", "own lid fixture"))
	if got := storedSender(t, messageStore, "mine-lid", chat.String()); got != unknownAuthor {
		t.Fatalf("from-me LID author = %q, want %q", got, unknownAuthor)
	}
}

func TestIngestHistoryFromMeUnknownNamespaceStoresUnknown(t *testing.T) {
	chat := types.JID{User: "999", Server: "unknown"}
	messageStore := newIngestFixture(t, chat.String())
	own := ownAccount(types.NewJID("555", types.DefaultUserServer))
	ingestHistory(t, messageStore, own, chat, historyEntry("mine-unknown", 420, true, "", "own unknown fixture"))
	if got := storedSender(t, messageStore, "mine-unknown", chat.String()); got != unknownAuthor {
		t.Fatalf("from-me unknown-namespace author = %q, want %q", got, unknownAuthor)
	}
}

func TestIngestUnknownAuthorIsNeverGuessed(t *testing.T) {
	group := types.NewJID("120363", types.GroupServer)
	direct := types.NewJID("123", types.DefaultUserServer)
	messageStore := newIngestFixture(t, group.String(), direct.String())
	own := ownAccount(types.JID{})

	ingestHistory(t, messageStore, own, group, historyEntry("group-unknown", 500, false, "", "no participant"))
	if got := storedSender(t, messageStore, "group-unknown", group.String()); got != unknownAuthor {
		t.Fatalf("group history author = %q, want %q", got, unknownAuthor)
	}

	ingestLive(t, messageStore, own, types.MessageInfo{
		ID: "live-unknown", Timestamp: time.Unix(510, 0),
		MessageSource: types.MessageSource{Chat: direct},
	}, "no sender")
	if got := storedSender(t, messageStore, "live-unknown", direct.String()); got != unknownAuthor {
		t.Fatalf("live author = %q, want %q", got, unknownAuthor)
	}
}

func TestIngestLegacyMixedRowsPreserved(t *testing.T) {
	chat := types.NewJID("999", types.HiddenUserServer)
	messageStore := newIngestFixture(t, chat.String())

	schemaBefore := schemaSQL(t, messageStore)
	if _, err := messageStore.db.Exec(
		"INSERT INTO messages (id, chat_jid, sender, content, timestamp, is_from_me) VALUES (?, ?, ?, ?, ?, ?)",
		"legacy", chat.String(), "999", "legacy body", time.Unix(50, 0), false,
	); err != nil {
		t.Fatal(err)
	}

	own := ownAccount(types.JID{})
	ingestHistory(t, messageStore, own, chat, historyEntry("new", 200, false, "", "new body"))
	ingestLive(t, messageStore, own, types.MessageInfo{
		ID: "new-live", Timestamp: time.Unix(210, 0),
		MessageSource: types.MessageSource{Chat: chat, Sender: chat},
	}, "new live body")

	if got := storedSender(t, messageStore, "legacy", chat.String()); got != "999" {
		t.Fatalf("legacy bare sender rewritten to %q", got)
	}
	if got := storedSender(t, messageStore, "new", chat.String()); got != "999@lid" {
		t.Fatalf("history author = %q, want %q", got, "999@lid")
	}
	if got := storedSender(t, messageStore, "new-live", chat.String()); got != "999@lid" {
		t.Fatalf("live author = %q, want %q", got, "999@lid")
	}
	if after := schemaSQL(t, messageStore); after != schemaBefore {
		t.Fatalf("schema changed:\nbefore %s\nafter  %s", schemaBefore, after)
	}
	var version, chats, messages int
	if err := messageStore.db.QueryRow("PRAGMA user_version").Scan(&version); err != nil || version != 2 {
		t.Fatalf("schema version = %d, err = %v, want 2", version, err)
	}
	if err := messageStore.db.QueryRow("SELECT (SELECT count(*) FROM chats), (SELECT count(*) FROM messages)").Scan(&chats, &messages); err != nil {
		t.Fatal(err)
	}
	if chats != 1 || messages != 3 {
		t.Fatalf("rows = %d chats / %d messages, want 1/3", chats, messages)
	}
	var name string
	if err := messageStore.db.QueryRow("SELECT name FROM chats WHERE jid = ?", chat.String()).Scan(&name); err != nil || name != "Fixture chat" {
		t.Fatalf("chat row changed: %q, err = %v", name, err)
	}
}

func TestIngestReplayKeepsFirstRow(t *testing.T) {
	chat := types.NewJID("999", types.HiddenUserServer)
	messageStore := newIngestFixture(t, chat.String())
	ingestHistory(t, messageStore, ownAccount(types.JID{}), chat,
		historyEntry("first", 500, false, "", "original body"),
		historyEntry("first", 500, false, "", "replayed body"))

	var body string
	var count int
	if err := messageStore.db.QueryRow("SELECT content, (SELECT count(*) FROM messages) FROM messages WHERE id = 'first'").Scan(&body, &count); err != nil {
		t.Fatal(err)
	}
	if body != "original body" || count != 1 {
		t.Fatalf("rows = %d, body = %q", count, body)
	}
}

func schemaSQL(t *testing.T, messageStore *MessageStore) string {
	t.Helper()
	rows, err := messageStore.db.Query("SELECT name || ':' || sql FROM sqlite_master WHERE type = 'table' AND name IN ('chats', 'messages') ORDER BY name")
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out string
	for rows.Next() {
		var line string
		if err := rows.Scan(&line); err != nil {
			t.Fatal(err)
		}
		out += line + "\n"
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}
