package main

import (
	"testing"
	"time"

	waCommon "go.mau.fi/whatsmeow/proto/waCommon"
	waE2E "go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
	waLog "go.mau.fi/whatsmeow/util/log"
	"google.golang.org/protobuf/proto"
)

const (
	revokePlaceholder = "[Message deleted]"
	fixtureChat       = "100@s.whatsapp.net"
	fixtureGroup      = "120363000000000001@g.us"
	authorA           = "100@s.whatsapp.net"
	authorB           = "200@s.whatsapp.net"
	targetMessageID   = "3EB0AUTHORMSG0001"
	storedAt          = "2026-12-14T09:22:40Z"
)

func protocolFixtureStore(t *testing.T) *MessageStore {
	t.Helper()
	t.Setenv("WHATSAPP_MCP_DATA_DIR", t.TempDir())
	store, err := NewMessageStore(t.Context())
	if err != nil {
		t.Fatalf("NewMessageStore: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	return store
}

func fixtureStoredAt(t *testing.T) time.Time {
	t.Helper()
	at, err := time.Parse(time.RFC3339, storedAt)
	if err != nil {
		t.Fatalf("fixture timestamp: %v", err)
	}
	return at
}

// seedMessage writes one row exactly as live ingestion would.
func seedMessage(t *testing.T, store *MessageStore, id, chatJID, sender, content string, isFromMe bool) {
	t.Helper()
	if err := store.StoreMessage(t.Context(), id, chatJID, "Fixture chat", sender, content, fixtureStoredAt(t), isFromMe,
		"", "", "", nil, nil, nil, 0); err != nil {
		t.Fatalf("StoreMessage: %v", err)
	}
}

func rowContent(t *testing.T, store *MessageStore, id, chatJID string) (content, sender string, isFromMe bool, timestamp time.Time, name string, lastMessageTime time.Time, rows int) {
	t.Helper()
	if err := store.db.QueryRowContext(t.Context(),
		`SELECT m.content, m.sender, m.is_from_me, m.timestamp, c.name, c.last_message_time, COUNT(*) OVER ()
		 FROM messages m JOIN chats c ON c.jid = m.chat_jid WHERE m.id = ? AND m.chat_jid = ?`,
		id, chatJID).Scan(&content, &sender, &isFromMe, &timestamp, &name, &lastMessageTime, &rows); err != nil {
		t.Fatalf("row %s/%s: %v", id, chatJID, err)
	}
	return content, sender, isFromMe, timestamp, name, lastMessageTime, rows
}

func messageCount(t *testing.T, store *MessageStore) int {
	t.Helper()
	var rows int
	if err := store.db.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM messages`).Scan(&rows); err != nil {
		t.Fatalf("count messages: %v", err)
	}
	return rows
}

func editEnvelope(id, remoteJID, text string) *waE2E.ProtocolMessage {
	pm := &waE2E.ProtocolMessage{
		Type: waE2E.ProtocolMessage_MESSAGE_EDIT.Enum(),
		Key:  &waCommon.MessageKey{ID: proto.String(id), RemoteJID: proto.String(remoteJID)},
	}
	if text != "" || id != "" {
		pm.EditedMessage = &waE2E.Message{Conversation: proto.String(text)}
	}
	return pm
}

func revokeEnvelope(id, remoteJID string) *waE2E.ProtocolMessage {
	return &waE2E.ProtocolMessage{
		Type: waE2E.ProtocolMessage_REVOKE.Enum(),
		Key:  &waCommon.MessageKey{ID: proto.String(id), RemoteJID: proto.String(remoteJID)},
	}
}

func liveEvent(chatJID, senderJID, infoID string, fromMe bool, raw, unwrapped *waE2E.Message) *events.Message {
	chat, _ := types.ParseJID(chatJID)
	sender, _ := types.ParseJID(senderJID)
	return &events.Message{
		Info: types.MessageInfo{
			MessageSource: types.MessageSource{Chat: chat, Sender: sender, IsFromMe: fromMe},
			ID:            infoID,
			Timestamp:     fixtureTimestamp(),
		},
		Message:    unwrapped,
		RawMessage: raw,
	}
}

// fixtureTimestamp avoids a *testing.T dependency in event builders.
func fixtureTimestamp() time.Time {
	at, _ := time.Parse(time.RFC3339, storedAt)
	return at
}

func fixtureOwnPN(t *testing.T) *accountIdentity {
	t.Helper()
	own := &accountIdentity{}
	jid, err := types.ParseJID("15559876543@s.whatsapp.net")
	if err != nil {
		t.Fatalf("own jid: %v", err)
	}
	own.Set(jid)
	return own
}

// TestLiveEditUpdatesContentInPlace covers the client.go shape: the event
// carries the new content and Info.ID is already the target id.
func TestLiveEditUpdatesContentInPlace(t *testing.T) {
	store := protocolFixtureStore(t)
	seedMessage(t, store, targetMessageID, fixtureChat, fixtureChat, "original text", false)
	msg := liveEvent(fixtureChat, fixtureChat, targetMessageID, false,
		&waE2E.Message{ProtocolMessage: editEnvelope(targetMessageID, fixtureChat, "edited text")},
		&waE2E.Message{Conversation: proto.String("edited text")})

	if changed, err := applyProtocolMessage(t.Context(), store, nil, msg); err != nil || !changed {
		t.Fatalf("apply = (%v, %v), want a change", changed, err)
	}
	content, sender, isFromMe, timestamp, name, summary, rows := rowContent(t, store, targetMessageID, fixtureChat)
	if rows != 1 || content != "edited text" {
		t.Fatalf("row = (%d rows, %q), want the edited content", rows, content)
	}
	if sender != fixtureChat || isFromMe {
		t.Fatalf("row identity = (%q, %v), want sender/fromMe preserved", sender, isFromMe)
	}
	if !timestamp.Equal(fixtureStoredAt(t)) || timestamp.Location() != time.UTC {
		t.Fatalf("timestamp = %s, want the original instant", timestamp.UTC())
	}
	if name != "Fixture chat" || !summary.Equal(fixtureStoredAt(t)) {
		t.Fatalf("chat summary = (%q, %s), want it preserved", name, summary.UTC())
	}
}

// TestWrappedEditUpdatesContentInPlace covers the raw shape where the protocol
// envelope is still the event message.
func TestWrappedEditUpdatesContentInPlace(t *testing.T) {
	store := protocolFixtureStore(t)
	seedMessage(t, store, targetMessageID, fixtureChat, fixtureChat, "original text", false)
	msg := liveEvent(fixtureChat, fixtureChat, targetMessageID, false, nil,
		&waE2E.Message{ProtocolMessage: editEnvelope(targetMessageID, fixtureChat, "edited text")})
	msg.IsEdit = true

	if changed, err := applyProtocolMessage(t.Context(), store, nil, msg); err != nil || !changed {
		t.Fatalf("apply = (%v, %v), want a change", changed, err)
	}
	if content, _, _, _, _, _, _ := rowContent(t, store, targetMessageID, fixtureChat); content != "edited text" {
		t.Fatalf("content = %q, want the edited text", content)
	}
}

// TestRevokeReplacesContentWithoutDeleting keeps rows addressable after a
// revoke, as required by the never-delete rule.
func TestRevokeReplacesContentWithoutDeleting(t *testing.T) {
	store := protocolFixtureStore(t)
	seedMessage(t, store, targetMessageID, fixtureChat, fixtureChat, "secret text", false)
	msg := liveEvent(fixtureChat, fixtureChat, "REVOKEOWNID", false,
		nil, &waE2E.Message{ProtocolMessage: revokeEnvelope(targetMessageID, fixtureChat)})

	if changed, err := applyProtocolMessage(t.Context(), store, nil, msg); err != nil || !changed {
		t.Fatalf("apply = (%v, %v), want a change", changed, err)
	}
	content, _, _, timestamp, _, summary, rows := rowContent(t, store, targetMessageID, fixtureChat)
	if rows != 1 || content != revokePlaceholder {
		t.Fatalf("row = (%d rows, %q), want %q", rows, content, revokePlaceholder)
	}
	if !timestamp.Equal(fixtureStoredAt(t)) || !summary.Equal(fixtureStoredAt(t)) {
		t.Fatalf("timestamps moved: row %s summary %s", timestamp.UTC(), summary.UTC())
	}
}

// TestCrossChatSpoofIsIgnored proves ProtocolMessage.Key.RemoteJID cannot
// redirect a mutation into a different chat.
func TestCrossChatSpoofIsIgnored(t *testing.T) {
	store := protocolFixtureStore(t)
	seedMessage(t, store, targetMessageID, fixtureGroup, fixtureGroup, "group text", false)
	seedMessage(t, store, targetMessageID, fixtureChat, fixtureChat, "direct text", false)
	before := messageCount(t, store)
	// The event arrives on the direct chat but points at the group row.
	msg := liveEvent(fixtureChat, fixtureChat, targetMessageID, false,
		nil, &waE2E.Message{ProtocolMessage: revokeEnvelope(targetMessageID, fixtureGroup)})

	if _, err := applyProtocolMessage(t.Context(), store, nil, msg); err != nil {
		t.Fatalf("apply: %v", err)
	}
	if content, _, _, _, _, _, _ := rowContent(t, store, targetMessageID, fixtureGroup); content != "group text" {
		t.Fatalf("group row = %q, want it untouched", content)
	}
	if content, _, _, _, _, _, _ := rowContent(t, store, targetMessageID, fixtureChat); content != revokePlaceholder {
		t.Fatalf("direct row = %q, want the same-chat mutation applied", content)
	}
	if after := messageCount(t, store); after != before {
		t.Fatalf("rows = %d, want %d (no inserts)", after, before)
	}
}

// TestCrossAuthorEditAndRevokeAreRefused covers group spoofing: the DB has no
// authoritative admin state, so only the author may mutate a row.
func TestCrossAuthorEditAndRevokeAreRefused(t *testing.T) {
	for _, tc := range []struct {
		name   string
		raw    *waE2E.Message
		unread *waE2E.Message
	}{
		{"edit", nil, &waE2E.Message{ProtocolMessage: editEnvelope(targetMessageID, fixtureGroup, "spoofed")}},
		{"revoke", nil, &waE2E.Message{ProtocolMessage: revokeEnvelope(targetMessageID, fixtureGroup)}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := protocolFixtureStore(t)
			seedMessage(t, store, targetMessageID, fixtureGroup, authorA, "author A text", false)
			msg := liveEvent(fixtureGroup, authorB, targetMessageID, false, tc.raw, tc.unread)
			changed, err := applyProtocolMessage(t.Context(), store, nil, msg)
			if err != nil || changed {
				t.Fatalf("apply = (%v, %v), want a refused no-op", changed, err)
			}
			if content, _, _, _, _, _, _ := rowContent(t, store, targetMessageID, fixtureGroup); content != "author A text" {
				t.Fatalf("content = %q, want it untouched", content)
			}
		})
	}
}

// TestMismatchedIsFromMeIsRefused keeps the direction bit part of the key.
func TestMismatchedIsFromMeIsRefused(t *testing.T) {
	store := protocolFixtureStore(t)
	seedMessage(t, store, targetMessageID, fixtureChat, authorA, "incoming text", false)
	own := fixtureOwnPN(t)
	msg := liveEvent(fixtureChat, authorA, targetMessageID, true,
		nil, &waE2E.Message{ProtocolMessage: revokeEnvelope(targetMessageID, fixtureChat)})

	if changed, err := applyProtocolMessage(t.Context(), store, own, msg); err != nil || changed {
		t.Fatalf("apply = (%v, %v), want a refused no-op", changed, err)
	}
	if content, _, _, _, _, _, _ := rowContent(t, store, targetMessageID, fixtureChat); content != "incoming text" {
		t.Fatalf("content = %q, want it untouched", content)
	}
}

// TestUnresolvedSenderIsRefused stops one unknown sender from matching a row
// another unknown sender wrote.
func TestUnresolvedSenderIsRefused(t *testing.T) {
	store := protocolFixtureStore(t)
	seedMessage(t, store, targetMessageID, fixtureChat, unknownAuthor, "orphan text", false)
	msg := liveEvent(fixtureChat, "", targetMessageID, false,
		nil, &waE2E.Message{ProtocolMessage: revokeEnvelope(targetMessageID, fixtureChat)})

	if changed, err := applyProtocolMessage(t.Context(), store, nil, msg); err != nil || changed {
		t.Fatalf("apply = (%v, %v), want a refused no-op", changed, err)
	}
	if content, _, _, _, _, _, _ := rowContent(t, store, targetMessageID, fixtureChat); content != "orphan text" {
		t.Fatalf("content = %q, want it untouched", content)
	}
}

// TestUnknownTargetIsANoOp proves a mutation never fabricates a row.
func TestUnknownTargetIsANoOp(t *testing.T) {
	store := protocolFixtureStore(t)
	seedMessage(t, store, "some-other-message", fixtureChat, fixtureChat, "kept", false)
	before := messageCount(t, store)
	msg := liveEvent(fixtureChat, fixtureChat, "MISSINGID", false,
		nil, &waE2E.Message{ProtocolMessage: editEnvelope("MISSINGID", fixtureChat, "edited")})

	if changed, err := applyProtocolMessage(t.Context(), store, nil, msg); err != nil || changed {
		t.Fatalf("apply = (%v, %v), want a no-op", changed, err)
	}
	if after := messageCount(t, store); after != before {
		t.Fatalf("rows = %d, want %d", after, before)
	}
	if content, _, _, _, _, _, _ := rowContent(t, store, "some-other-message", fixtureChat); content != "kept" {
		t.Fatalf("unrelated row = %q", content)
	}
}

// TestEmptyEditContentIsANoOp keeps a content-less edit from erasing a row.
func TestEmptyEditContentIsANoOp(t *testing.T) {
	for _, tc := range []struct {
		name string
		pm   *waE2E.ProtocolMessage
	}{
		{"nil edited message", &waE2E.ProtocolMessage{
			Type: waE2E.ProtocolMessage_MESSAGE_EDIT.Enum(),
			Key:  &waCommon.MessageKey{ID: proto.String(targetMessageID)},
		}},
		{"empty conversation", editEnvelope(targetMessageID, fixtureChat, "")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := protocolFixtureStore(t)
			seedMessage(t, store, targetMessageID, fixtureChat, fixtureChat, "original text", false)
			msg := liveEvent(fixtureChat, fixtureChat, targetMessageID, false, nil, &waE2E.Message{ProtocolMessage: tc.pm})
			if changed, err := applyProtocolMessage(t.Context(), store, nil, msg); err != nil || changed {
				t.Fatalf("apply = (%v, %v), want a no-op", changed, err)
			}
			if content, _, _, _, _, _, _ := rowContent(t, store, targetMessageID, fixtureChat); content != "original text" {
				t.Fatalf("content = %q, want the original text", content)
			}
		})
	}
}

// TestViewOnceProtocolMessageStaysOpaque refuses to look inside wrappers whose
// contents this process does not unwrap.
func TestViewOnceProtocolMessageStaysOpaque(t *testing.T) {
	store := protocolFixtureStore(t)
	seedMessage(t, store, targetMessageID, fixtureChat, fixtureChat, "original text", false)
	wrapped := &waE2E.Message{ViewOnceMessageV2: &waE2E.FutureProofMessage{
		Message: &waE2E.Message{ProtocolMessage: editEnvelope(targetMessageID, fixtureChat, "edited")},
	}}
	msg := liveEvent(fixtureChat, fixtureChat, targetMessageID, false, nil, wrapped)

	if changed, err := applyProtocolMessage(t.Context(), store, nil, msg); err != nil || changed {
		t.Fatalf("apply = (%v, %v), want a no-op for a view-once wrapper", changed, err)
	}
	if content, _, _, _, _, _, _ := rowContent(t, store, targetMessageID, fixtureChat); content != "original text" {
		t.Fatalf("content = %q, want it untouched", content)
	}
}

// TestHandleMessageRoutesProtocolEvents keeps the hook wired: an edit must not
// fall through to the insert path.
func TestHandleMessageRoutesProtocolEvents(t *testing.T) {
	store := protocolFixtureStore(t)
	seedMessage(t, store, targetMessageID, fixtureChat, fixtureChat, "original text", false)
	before := messageCount(t, store)
	msg := liveEvent(fixtureChat, fixtureChat, targetMessageID, false,
		nil, &waE2E.Message{ProtocolMessage: editEnvelope(targetMessageID, fixtureChat, "edited text")})
	handleMessage(t.Context(), nil, store, nil, msg, waLog.Noop)

	if content, _, _, _, _, _, _ := rowContent(t, store, targetMessageID, fixtureChat); content != "edited text" {
		t.Fatalf("content = %q, want the edit applied through handleMessage", content)
	}
	if after := messageCount(t, store); after != before {
		t.Fatalf("rows = %d, want %d (protocol events never insert)", after, before)
	}
}

// TestEditedMessageWrapperEditIsHandled covers WhatsApp's edit envelope shape:
// the protocol message sits inside FutureProofMessage.Message. Only this
// wrapper is drilled into; view-once and ephemeral stay opaque.
func TestEditedMessageWrapperEditIsHandled(t *testing.T) {
	for name, place := range map[string]string{"unwrapped": "message", "raw": "raw"} {
		t.Run(name, func(t *testing.T) {
			store := protocolFixtureStore(t)
			seedMessage(t, store, targetMessageID, fixtureChat, fixtureChat, "original text", false)
			wrapped := &waE2E.Message{EditedMessage: &waE2E.FutureProofMessage{
				Message: &waE2E.Message{ProtocolMessage: editEnvelope(targetMessageID, fixtureChat, "edited via wrapper")},
			}}
			// The stanza id deliberately differs from the target: only the envelope key may select the row.
			msg := liveEvent(fixtureChat, fixtureChat, "EDITSTANZA0001", false, nil, nil)
			if place == "raw" {
				msg.RawMessage = wrapped
			} else {
				msg.Message = wrapped
			}

			if changed, err := applyProtocolMessage(t.Context(), store, nil, msg); err != nil || !changed {
				t.Fatalf("apply = (%v, %v), want a change", changed, err)
			}
			if content, _, _, _, _, _, _ := rowContent(t, store, targetMessageID, fixtureChat); content != "edited via wrapper" {
				t.Fatalf("content = %q, want the wrapped edit applied", content)
			}
		})
	}
}

// TestEmptyKeyIDIsIgnored proves msg.Info.ID cannot stand in for a missing
// envelope key: on a live event it is the envelope's own stanza id, so
// accepting it would mutate whichever row happens to share that id.
func TestEmptyKeyIDIsIgnored(t *testing.T) {
	for name, envelope := range map[string]func() *waE2E.ProtocolMessage{
		"edit":   func() *waE2E.ProtocolMessage { return editEnvelope("", fixtureChat, "should not apply") },
		"revoke": func() *waE2E.ProtocolMessage { return revokeEnvelope("", fixtureChat) },
	} {
		t.Run(name, func(t *testing.T) {
			store := protocolFixtureStore(t)
			seedMessage(t, store, targetMessageID, fixtureChat, fixtureChat, "original text", false)
			before := messageCount(t, store)
			// Info.ID equals an existing row, which the old fallback would have used.
			msg := liveEvent(fixtureChat, fixtureChat, targetMessageID, false, nil,
				&waE2E.Message{ProtocolMessage: envelope()})

			if changed, err := applyProtocolMessage(t.Context(), store, nil, msg); err != nil || changed {
				t.Fatalf("apply = (%v, %v), want a no-op for an empty envelope key", changed, err)
			}
			if content, _, _, _, _, _, _ := rowContent(t, store, targetMessageID, fixtureChat); content != "original text" {
				t.Fatalf("content = %q, want it untouched", content)
			}
			if after := messageCount(t, store); after != before {
				t.Fatalf("rows = %d, want %d", after, before)
			}
		})
	}
}
