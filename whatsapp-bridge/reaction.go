package main

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"regexp"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"go.mau.fi/whatsmeow"
	waCommon "go.mau.fi/whatsmeow/proto/waCommon"
	waE2E "go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/types"
	"google.golang.org/protobuf/proto"
)

const maxReactionBytes = 64

type ReactionTarget struct {
	Sender   string
	IsFromMe bool
}

var (
	errReactionTargetNotFound   = errors.New("message target not found")
	errReactionTargetIneligible = errors.New("reaction target is not eligible")
)

var reactionAuthorJID = regexp.MustCompile(`^[0-9]+@(?:s\.whatsapp\.net|lid)$`)

type reactionPolicy struct {
	enabled bool
	allowed map[string]bool
}

func loadReactionPolicy() reactionPolicy {
	policy := reactionPolicy{
		enabled: os.Getenv("WHATSAPP_MCP_ENABLE_REACTION_SEND") == "1",
		allowed: make(map[string]bool),
	}
	for _, entry := range strings.Split(os.Getenv("WHATSAPP_MCP_ALLOWED_RECIPIENTS"), ",") {
		jid := strings.TrimSpace(entry)
		if textRecipientJID.MatchString(jid) {
			policy.allowed[jid] = true
		}
	}
	return policy
}

func (p reactionPolicy) authorize(chatJID string) error {
	if !p.enabled {
		return errors.New("reactions are disabled")
	}
	if !textRecipientJID.MatchString(chatJID) || !p.allowed[chatJID] {
		return errors.New("recipient is not allowed")
	}
	return nil
}

func validReactionEmoji(emoji string) error {
	if !utf8.ValidString(emoji) {
		return errors.New("emoji must be valid UTF-8")
	}
	if strings.TrimSpace(emoji) == "" {
		return errors.New("emoji is required")
	}
	if len(emoji) > maxReactionBytes {
		return errors.New("emoji is too long")
	}
	for _, r := range emoji {
		if unicode.Is(unicode.Cc, r) || unicode.Is(unicode.Cs, r) || unicode.Is(unicode.Co, r) || unicode.Is(unicode.Cn, r) {
			return errors.New("emoji must not contain control or unassigned characters")
		}
		if unicode.Is(unicode.Cf, r) && r != '\u200d' && (r < 0xE0020 || r > 0xE007F) {
			return errors.New("emoji contains a disallowed format character")
		}
	}
	return nil
}

func buildReactionMessage(chat types.JID, target ReactionTarget, messageID, emoji string) (*waE2E.Message, error) {
	if chat.User == "" {
		return nil, errors.New("chat jid is required")
	}
	if messageID == "" {
		return nil, errors.New("message id is required")
	}
	if err := validReactionEmoji(emoji); err != nil {
		return nil, err
	}

	key := &waCommon.MessageKey{
		RemoteJID: proto.String(chat.String()),
		FromMe:    proto.Bool(target.IsFromMe),
		ID:        proto.String(messageID),
	}
	switch chat.Server {
	case types.DefaultUserServer:
	case types.GroupServer:
		if !target.IsFromMe {
			if !reactionAuthorJID.MatchString(target.Sender) {
				return nil, fmt.Errorf("%w: target author identity is not verified", errReactionTargetIneligible)
			}
			key.Participant = proto.String(target.Sender)
		}
	default:
		return nil, fmt.Errorf("%w: reactions are not supported in %q chats", errReactionTargetIneligible, chat.Server)
	}

	return &waE2E.Message{ReactionMessage: &waE2E.ReactionMessage{
		Key:               key,
		Text:              proto.String(emoji),
		SenderTimestampMS: proto.Int64(time.Now().UnixMilli()),
	}}, nil
}

func (store *MessageStore) GetReactionTarget(chatJID, messageID string) (ReactionTarget, error) {
	var target ReactionTarget
	var content string
	err := store.db.QueryRow(
		"SELECT COALESCE(sender, ''), COALESCE(is_from_me, 0), COALESCE(content, '') FROM messages WHERE chat_jid = ? AND id = ?",
		chatJID, messageID,
	).Scan(&target.Sender, &target.IsFromMe, &content)
	if errors.Is(err, sql.ErrNoRows) {
		return ReactionTarget{}, errReactionTargetNotFound
	}
	if err != nil {
		return ReactionTarget{}, err
	}
	if content == revokedMessageContent {
		return ReactionTarget{}, fmt.Errorf("%w: target message is revoked", errReactionTargetIneligible)
	}
	return target, nil
}

type reactionService struct {
	lookup func(chatJID, messageID string) (ReactionTarget, error)
	send   func(ctx context.Context, chat types.JID, messageID string, target ReactionTarget, emoji string) (bool, string)
}

func reactionServiceFor(client *whatsmeow.Client, messageStore *MessageStore, lifecycle *slog.Logger) *reactionService {
	return &reactionService{
		lookup: messageStore.GetReactionTarget,
		send: func(ctx context.Context, chat types.JID, messageID string, target ReactionTarget, emoji string) (bool, string) {
			return sendWhatsAppReaction(ctx, client, lifecycle, chat, messageID, target, emoji)
		},
	}
}

func sendWhatsAppReaction(ctx context.Context, client *whatsmeow.Client, lifecycle *slog.Logger, chat types.JID, messageID string, target ReactionTarget, emoji string) (bool, string) {
	if client == nil || !client.IsConnected() {
		emitReactionFailure(lifecycle, whatsmeow.ErrNotConnected)
		return false, "Not connected to WhatsApp"
	}
	return deliverReaction(ctx, client.SendMessage, lifecycle, chat, messageID, target, emoji)
}

type reactionSendFunc func(context.Context, types.JID, *waE2E.Message, ...whatsmeow.SendRequestExtra) (whatsmeow.SendResponse, error)

func deliverReaction(ctx context.Context, send reactionSendFunc, lifecycle *slog.Logger, chat types.JID, messageID string, target ReactionTarget, emoji string) (bool, string) {
	message, err := buildReactionMessage(chat, target, messageID, emoji)
	if err != nil {
		return false, "Reaction target is not eligible"
	}
	if _, err := send(ctx, chat, message); err != nil {
		emitReactionFailure(lifecycle, err)
		return false, "Reaction delivery may be unknown"
	}
	return true, "Reaction sent"
}
