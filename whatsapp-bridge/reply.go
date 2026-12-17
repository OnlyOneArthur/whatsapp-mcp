package main

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"unicode/utf8"

	waE2E "go.mau.fi/whatsmeow/proto/waE2E"
	"google.golang.org/protobuf/proto"
)

const (
	maxReplyTokenBytes = 128
	maxQuotedTextBytes = 4096
)

var (
	errReplyTargetNotFound   = errors.New("reply target not found")
	errReplyTargetIneligible = errors.New("reply target is not eligible")
)

var replyToken = regexp.MustCompile(`^[A-Za-z0-9._:-]{1,128}$`)

func validReplyToken(id string) bool { return replyToken.MatchString(id) }

type replyTarget struct {
	StanzaID string
	Sender   string
	Content  string
}

func (store *MessageStore) lookupReplyTarget(ctx context.Context, chatJID, messageID string) (*replyTarget, error) {
	if messageID == "" {
		return nil, nil
	}
	if store == nil {
		return nil, fmt.Errorf("%w: store is unavailable", errReplyTargetIneligible)
	}
	var sender, content string
	err := store.db.QueryRowContext(ctx,
		`SELECT COALESCE(sender, ''), COALESCE(content, '') FROM messages WHERE id = ? AND chat_jid = ?`,
		messageID, chatJID).Scan(&sender, &content)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, errReplyTargetNotFound
	}
	if err != nil {
		return nil, err
	}
	if !reactionAuthorJID.MatchString(sender) {
		return nil, fmt.Errorf("%w: target author identity is not verified", errReplyTargetIneligible)
	}
	if strings.TrimSpace(content) == "" {
		return nil, fmt.Errorf("%w: target has no text to quote", errReplyTargetIneligible)
	}
	if content == revokedMessageContent {
		return nil, fmt.Errorf("%w: target message is revoked", errReplyTargetIneligible)
	}
	return &replyTarget{StanzaID: messageID, Sender: sender, Content: content}, nil
}

func buildTextMessage(text string, reply *replyTarget) *waE2E.Message {
	if reply == nil {
		return &waE2E.Message{Conversation: proto.String(text)}
	}
	return &waE2E.Message{ExtendedTextMessage: &waE2E.ExtendedTextMessage{
		Text: proto.String(text),
		ContextInfo: &waE2E.ContextInfo{
			StanzaID:      proto.String(reply.StanzaID),
			Participant:   proto.String(reply.Sender),
			QuotedMessage: &waE2E.Message{Conversation: proto.String(boundedQuotedText(reply.Content))},
		},
	}}
}

func boundedQuotedText(content string) string {
	if len(content) <= maxQuotedTextBytes {
		return content
	}
	cut := maxQuotedTextBytes
	for cut > 0 && !utf8.RuneStart(content[cut]) {
		cut--
	}
	return content[:cut]
}
