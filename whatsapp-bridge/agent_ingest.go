package main

import (
	"context"
	"errors"
	"strings"
	"time"
	"unicode/utf8"

	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
)

func classifyAgentLiveMessage(msg *events.Message, own *accountIdentity, client *whatsmeow.Client, policy agentPolicy) (agentIngestEvent, bool) {
	var event agentIngestEvent
	if msg == nil || msg.Message == nil || !policy.valid {
		return event, false
	}
	info := &msg.Info
	if info.ID == "" || info.Timestamp.IsZero() {
		return event, false
	}
	if info.IsFromMe || info.DeviceSentMeta != nil || info.Multicast ||
		info.IsIncomingBroadcast() || !info.BroadcastListOwner.IsEmpty() {
		return event, false
	}
	if msg.IsEdit || info.Edit != "" || protocolPayload(msg) != nil {
		return event, false
	}
	unix := info.Timestamp.UTC().Unix()
	if unix < 1 || unix > maxStoreTimestampUnix {
		return event, false
	}
	content := extractTextContent(msg.Message)
	if strings.TrimSpace(content) == "" || content == revokedMessageContent || !utf8.ValidString(content) {
		return event, false
	}

	chat := info.Chat.ToNonAD()
	if chat.User == "" || chat.Server == "" || chat.IsBroadcastList() {
		return event, false
	}
	rawSender, senderKey, senderPN, senderOK := agentSenderIdentity(info)
	if !senderOK {
		return event, false
	}

	ownIDs := agentOwnIDSet(own, client)
	if ownIDs[rawSender] || ownIDs[senderKey] || (senderPN != "" && ownIDs[senderPN]) {
		return event, false
	}

	var kind, chatJID string
	eventSender := senderKey
	switch chat.Server {
	case types.DefaultUserServer, types.HiddenUserServer:
		if info.IsGroup || rawSender != chat.String() {
			return event, false
		}
		kind = agentKindDM
		chatJID = chat.String()
		eventSender = chatJID
	case types.GroupServer:
		if !info.IsGroup || chat.User == "" {
			return event, false
		}
		kind = agentKindGroupMention
		chatJID = chat.String()
		if !agentExplicitSelfMention(msg, ownIDs) {
			return event, false
		}
	default:
		return event, false
	}
	if !policy.allowBatch(kind, senderPN) {
		return event, false
	}

	return agentIngestEvent{
		ChatJID:   chatJID,
		SenderJID: eventSender,
		SenderPN:  senderPN,
		Kind:      kind,
		MessageID: info.ID,
		Text:      content,
		Mode:      policy.batchMode(kind, senderPN, false),
		Timestamp: unix,
	}, true
}

func agentSenderIdentity(info *types.MessageInfo) (rawSender, senderKey, senderPN string, ok bool) {
	if info == nil {
		return "", "", "", false
	}
	raw := info.Sender.ToNonAD()
	if raw.User == "" || raw.Server == "" {
		return "", "", "", false
	}
	switch raw.Server {
	case types.DefaultUserServer:
		jid := raw.String()
		return jid, jid, jid, true
	case types.HiddenUserServer:
		lid := raw.String()
		alt := info.SenderAlt.ToNonAD()
		if alt.User != "" && alt.Server == types.DefaultUserServer {
			pn := alt.String()
			return lid, pn, pn, true
		}
		return lid, lid, "", true
	default:
		return "", "", "", false
	}
}

func agentOwnIDSet(own *accountIdentity, client *whatsmeow.Client) map[string]bool {
	ids := make(map[string]bool)
	if own != nil {
		own.mu.RLock()
		pn := own.pn
		own.mu.RUnlock()
		if pn.User != "" && pn.Server != "" {
			ids[pn.ToNonAD().String()] = true
		}
	}
	if client != nil && client.Store != nil {
		if lid := client.Store.GetLID(); lid.User != "" && lid.Server != "" {
			ids[lid.ToNonAD().String()] = true
		}
		if client.Store.ID != nil {
			if pn := normalizeOwnJID(*client.Store.ID); pn.User != "" && pn.Server != "" {
				ids[pn.String()] = true
			}
		}
	}
	return ids
}

func agentMessageContextInfos(msg *waE2E.Message) []*waE2E.ContextInfo {
	if msg == nil {
		return nil
	}
	var infos []*waE2E.ContextInfo
	if ext := msg.GetExtendedTextMessage(); ext != nil && ext.GetContextInfo() != nil {
		infos = append(infos, ext.GetContextInfo())
	}
	if image := msg.GetImageMessage(); image != nil && image.GetContextInfo() != nil {
		infos = append(infos, image.GetContextInfo())
	}
	if video := msg.GetVideoMessage(); video != nil && video.GetContextInfo() != nil {
		infos = append(infos, video.GetContextInfo())
	}
	if audio := msg.GetAudioMessage(); audio != nil && audio.GetContextInfo() != nil {
		infos = append(infos, audio.GetContextInfo())
	}
	if document := msg.GetDocumentMessage(); document != nil && document.GetContextInfo() != nil {
		infos = append(infos, document.GetContextInfo())
	}
	return infos
}

func agentExplicitSelfMention(msg *events.Message, ownIDs map[string]bool) bool {
	if msg == nil || len(ownIDs) == 0 {
		return false
	}
	for _, info := range agentMessageContextInfos(msg.Message) {
		for _, raw := range info.GetMentionedJID() {
			if ownIDs[raw] {
				return true
			}
			if jid, err := types.ParseJID(raw); err == nil {
				jid = jid.ToNonAD()
				if ownIDs[jid.String()] {
					return true
				}
			}
		}
	}
	return false
}

func (store *MessageStore) storeLiveMessageWithDirectPath(ctx context.Context, id, chatJID, chatName, sender, content string, timestamp time.Time, isFromMe bool,
	mediaType, filename, url string, mediaKey, fileSHA256, fileEncSHA256 []byte, fileLength uint64, directPath string,
	agentEvent *agentIngestEvent) error {
	if id == "" || chatJID == "" || timestamp.IsZero() || (content == "" && mediaType == "") {
		return nil
	}
	timestamp = timestamp.UTC()
	if unix := timestamp.Unix(); unix < 1 || unix > maxStoreTimestampUnix {
		return errors.New("message timestamp is outside the supported UTC range")
	}
	tx, err := store.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, insertChatSQL, chatJID, chatName, timestamp); err != nil {
		return err
	}
	result, err := tx.ExecContext(ctx, insertMessageSQL,
		id, chatJID, sender, content, timestamp, isFromMe, mediaType, filename, url, mediaKey, fileSHA256, fileEncSHA256, fileLength, directPath)
	if err != nil {
		return err
	}
	inserted, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if inserted == 0 {
		return nil
	}
	if _, err := tx.ExecContext(ctx, updateChatSQL, chatName, timestamp, timestamp, chatJID); err != nil {
		return err
	}
	if agentEvent != nil && store.agent != nil {
		if err := store.agent.ingestLiveTx(ctx, tx, *agentEvent, store.agent.currentTime()); err != nil {
			return err
		}
	}
	return tx.Commit()
}
