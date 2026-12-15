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

// replyToken accepts the bounded message-id shape the MCP server forwards. A
// reply id only ever selects a row in this store and is never rewritten, so an
// unexpected charset is refused instead of normalised.
var replyToken = regexp.MustCompile(`^[A-Za-z0-9._:-]{1,128}$`)

// validReplyToken reports whether a caller-supplied reply id is well formed.
func validReplyToken(id string) bool { return replyToken.MatchString(id) }

// replyTarget is the persisted row a quoted reply references.
type replyTarget struct {
	StanzaID string
	Sender   string
	Content  string
}

// lookupReplyTarget resolves a reply id strictly inside one chat. An empty id
// means a plain message and returns (nil, nil).
//
// The caller chooses the row by id; the author and the quoted text always come
// from the store, so a request cannot fabricate either, and the author must be
// a namespace-explicit device-free JID, which keeps the participant field clear
// of :device suffixes that iOS mis-attributes.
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

// buildTextMessage builds a plain text message, or a quoted reply when a target
// is given. The quoted body is bounded without splitting a rune.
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

// boundedQuotedText caps the quoted body at a rune boundary so the protobuf
// string never carries a truncated encoding.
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
