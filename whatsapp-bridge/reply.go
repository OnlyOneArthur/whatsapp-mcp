package main

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"unicode/utf8"

	"go.mau.fi/whatsmeow"
	waE2E "go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/types"
	"google.golang.org/protobuf/proto"
)

const (
	maxReplyTokenBytes = 128
	maxQuotedTextBytes = 4096
)

var (
	errReplyTargetNotFound   = errors.New("reply target not found")
	errReplyTargetIneligible = errors.New("reply target is not eligible")
	errMentionAllNotGroup    = errors.New("mention-all requires a group recipient")
	errMentionAllUnavailable = errors.New("group mention target is not available")
)

var replyToken = regexp.MustCompile(`^[A-Za-z0-9._:-]{1,128}$`)

func validReplyToken(id string) bool { return replyToken.MatchString(id) }

type replyTarget struct {
	StanzaID string
	Sender   string
	Content  string
}

type groupMentionTarget struct {
	GroupJID     string
	GroupSubject string
}

func resolveGroupMention(ctx context.Context, client *whatsmeow.Client, recipientJID types.JID) (*groupMentionTarget, error) {
	canonical, err := canonicalGroupJID(recipientJID.String())
	if err != nil {
		return nil, errMentionAllNotGroup
	}
	lookupCtx, cancel := context.WithTimeout(ctx, groupInfoNameTimeout)
	defer cancel()
	info, err := lookupGroupInfo(lookupCtx, client, canonical)
	if err != nil || info == nil {
		return nil, errMentionAllUnavailable
	}
	returned, err := canonicalGroupJID(info.JID.String())
	if err != nil || returned.String() != canonical.String() {
		return nil, errMentionAllUnavailable
	}
	subject := capGroupText(info.Name, maxGroupNameRunes)
	if !utf8.ValidString(subject) || strings.TrimSpace(subject) == "" {
		return nil, errMentionAllUnavailable
	}
	return &groupMentionTarget{GroupJID: canonical.String(), GroupSubject: subject}, nil
}

func validateGroupMentionTarget(recipientJID types.JID, mention *groupMentionTarget) error {
	if mention == nil {
		return nil
	}
	canonical, err := canonicalGroupJID(recipientJID.String())
	if err != nil {
		return errMentionAllNotGroup
	}
	if mention.GroupJID != canonical.String() {
		return errMentionAllUnavailable
	}
	if !utf8.ValidString(mention.GroupSubject) || strings.TrimSpace(mention.GroupSubject) == "" || utf8.RuneCountInString(mention.GroupSubject) > maxGroupNameRunes {
		return errMentionAllUnavailable
	}
	return nil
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

func buildTextMessage(text string, reply *replyTarget, mention *groupMentionTarget) *waE2E.Message {
	if reply == nil && mention == nil {
		return &waE2E.Message{Conversation: proto.String(text)}
	}
	context := &waE2E.ContextInfo{}
	if reply != nil {
		context.StanzaID = proto.String(reply.StanzaID)
		context.Participant = proto.String(reply.Sender)
		context.QuotedMessage = &waE2E.Message{Conversation: proto.String(boundedQuotedText(reply.Content))}
	}
	if mention != nil {
		context.GroupMentions = []*waE2E.GroupMention{{
			GroupJID:     proto.String(mention.GroupJID),
			GroupSubject: proto.String(mention.GroupSubject),
		}}
	}
	return &waE2E.Message{ExtendedTextMessage: &waE2E.ExtendedTextMessage{
		Text:        proto.String(text),
		ContextInfo: context,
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
