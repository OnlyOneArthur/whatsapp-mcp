package main

import (
	"context"

	waE2E "go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
)

// revokedMessageContent replaces the body of a revoked message. The row itself
// stays: local history is never deleted.
const revokedMessageContent = "[Message deleted]"

// protocolPayload returns the protocol envelope for an edit or revoke event.
// Only the event message, its raw counterpart and the edit wrapper
// (FutureProofMessage) are inspected: view-once, ephemeral and other wrappers
// stay opaque, because unwrapping them would move private or disappearing
// content into the local store.
func protocolPayload(msg *events.Message) *waE2E.ProtocolMessage {
	for _, m := range []*waE2E.Message{msg.Message, msg.RawMessage} {
		if pm := m.GetProtocolMessage(); pm != nil {
			return pm
		}
		// WhatsApp delivers an edit as FutureProofMessage{Message:{ProtocolMessage}}.
		if pm := m.GetEditedMessage().GetMessage().GetProtocolMessage(); pm != nil {
			return pm
		}
	}
	return nil
}

// ownForChat resolves this account's own JID for a chat, tolerating a nil
// identity so tests and early startup behave like an unresolved account.
func ownForChat(own *accountIdentity, chat types.JID) types.JID {
	if own == nil {
		return types.JID{}
	}
	return own.Own(chat)
}

// applyProtocolMessage mirrors one inbound edit or revoke onto the row that
// already exists. Chat and author come from the event source only:
// ProtocolMessage.Key.RemoteJID is sender-controlled and is never used to
// choose a target row, so a spoofed key cannot reach another chat.
//
// The author check is deliberate and one-sided: the local store has no
// authoritative group-admin state, so an admin revoke from another number is
// refused rather than guessed at. Unknown senders are refused as well, so one
// unresolved author cannot match a row another unresolved author wrote.
func applyProtocolMessage(ctx context.Context, store *MessageStore, own *accountIdentity, msg *events.Message) (bool, error) {
	pm := protocolPayload(msg)
	if pm == nil || store == nil {
		return false, nil
	}
	targetID := pm.GetKey().GetID()
	if targetID == "" {
		// An empty envelope key carries no target. msg.Info.ID is the envelope's
		// own stanza id, not the message being edited, so accepting it would let
		// an unidentified envelope mutate an unrelated row.
		return false, nil
	}
	chatJID := msg.Info.Chat.String()
	if chatJID == "" {
		return false, nil
	}
	sender := authorFromLiveMessage(&msg.Info, ownForChat(own, msg.Info.Chat))
	if sender == "" || sender == unknownAuthor {
		return false, nil
	}

	var content string
	switch pm.GetType() {
	case waE2E.ProtocolMessage_MESSAGE_EDIT:
		content = extractTextContent(pm.GetEditedMessage())
		if content == "" && msg.IsEdit {
			// The SDK may already have unwrapped EditedMessage into the event.
			content = extractTextContent(msg.Message)
		}
		if content == "" {
			// An edit without text carries nothing this store can show.
			return false, nil
		}
	case waE2E.ProtocolMessage_REVOKE:
		content = revokedMessageContent
	default:
		return false, nil
	}

	changed, err := store.applyProtocolContent(ctx, targetID, chatJID, sender, msg.Info.IsFromMe, content)
	if err != nil {
		return false, err
	}
	return changed > 0, nil
}

// applyProtocolContent updates one row in place and reports how many rows the
// statement touched. Timestamp, id, chat, sender, direction and the chat
// summary are left untouched by construction.
func (store *MessageStore) applyProtocolContent(ctx context.Context, id, chatJID, sender string, isFromMe bool, content string) (int64, error) {
	result, err := store.db.ExecContext(ctx,
		`UPDATE messages SET content = ? WHERE id = ? AND chat_jid = ? AND is_from_me = ? AND sender = ?`,
		content, id, chatJID, isFromMe, sender)
	if err != nil {
		return 0, err
	}
	return result.RowsAffected()
}
