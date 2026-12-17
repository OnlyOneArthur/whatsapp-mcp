package main

import (
	"context"

	waE2E "go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
)

const revokedMessageContent = "[Message deleted]"

func protocolPayload(msg *events.Message) *waE2E.ProtocolMessage {
	for _, m := range []*waE2E.Message{msg.Message, msg.RawMessage} {
		if pm := m.GetProtocolMessage(); pm != nil {
			return pm
		}
		if pm := m.GetEditedMessage().GetMessage().GetProtocolMessage(); pm != nil {
			return pm
		}
	}
	return nil
}

func ownForChat(own *accountIdentity, chat types.JID) types.JID {
	if own == nil {
		return types.JID{}
	}
	return own.Own(chat)
}

func applyProtocolMessage(ctx context.Context, store *MessageStore, own *accountIdentity, msg *events.Message) (bool, error) {
	pm := protocolPayload(msg)
	if pm == nil || store == nil {
		return false, nil
	}
	targetID := pm.GetKey().GetID()
	if targetID == "" {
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
			content = extractTextContent(msg.Message)
		}
		if content == "" {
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

func (store *MessageStore) applyProtocolContent(ctx context.Context, id, chatJID, sender string, isFromMe bool, content string) (int64, error) {
	result, err := store.db.ExecContext(ctx,
		`UPDATE messages SET content = ? WHERE id = ? AND chat_jid = ? AND is_from_me = ? AND sender = ?`,
		content, id, chatJID, isFromMe, sender)
	if err != nil {
		return 0, err
	}
	return result.RowsAffected()
}
