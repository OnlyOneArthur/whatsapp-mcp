package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

	"go.mau.fi/whatsmeow"
	waProto "go.mau.fi/whatsmeow/binary/proto"
	"go.mau.fi/whatsmeow/types"
)

func replaceLookupGroupInfo(t *testing.T, fn func(context.Context, *whatsmeow.Client, types.JID) (*types.GroupInfo, error)) {
	t.Helper()
	original := lookupGroupInfo
	t.Cleanup(func() { lookupGroupInfo = original })
	lookupGroupInfo = fn
}

func TestBuildTextMessageGroupMention(t *testing.T) {
	mention := &groupMentionTarget{GroupJID: replyChat, GroupSubject: "Fixture Group"}
	msg := buildTextMessage("@all hello", nil, mention)
	if msg.GetConversation() != "" {
		t.Fatal("mention send must not be a plain conversation")
	}
	ext := msg.GetExtendedTextMessage()
	if ext.GetText() != "@all hello" {
		t.Fatalf("text = %q, want %q", ext.GetText(), "@all hello")
	}
	context := ext.GetContextInfo()
	mentions := context.GetGroupMentions()
	if len(mentions) != 1 {
		t.Fatalf("group mentions = %d, want 1", len(mentions))
	}
	if mentions[0].GetGroupJID() != replyChat || mentions[0].GetGroupSubject() != "Fixture Group" {
		t.Fatalf("mention = %+v, want group JID %q subject %q", mentions[0], replyChat, "Fixture Group")
	}
	if context.GetStanzaID() != "" || context.GetParticipant() != "" || context.GetQuotedMessage() != nil {
		t.Fatalf("mention-only context = %+v, want no quoted reply fields", context)
	}
}

func TestBuildTextMessageGroupMentionWithReply(t *testing.T) {
	reply := &replyTarget{StanzaID: replyTargetID, Sender: replyAuthor, Content: replyQuotedText}
	mention := &groupMentionTarget{GroupJID: replyChat, GroupSubject: "Fixture Group"}
	msg := buildTextMessage("@all answer", reply, mention)
	ext := msg.GetExtendedTextMessage()
	if ext.GetText() != "@all answer" {
		t.Fatalf("text = %q, want %q", ext.GetText(), "@all answer")
	}
	context := ext.GetContextInfo()
	if context.GetStanzaID() != replyTargetID || context.GetParticipant() != replyAuthor {
		t.Fatalf("quoted identity = %q/%q, want %q/%q", context.GetStanzaID(), context.GetParticipant(), replyTargetID, replyAuthor)
	}
	if context.GetQuotedMessage().GetConversation() != replyQuotedText {
		t.Fatalf("quoted text = %q, want %q", context.GetQuotedMessage().GetConversation(), replyQuotedText)
	}
	mentions := context.GetGroupMentions()
	if len(mentions) != 1 || mentions[0].GetGroupJID() != replyChat || mentions[0].GetGroupSubject() != "Fixture Group" {
		t.Fatalf("group mentions = %+v, want group JID %q subject %q", mentions, replyChat, "Fixture Group")
	}
}

func TestResolveGroupMentionUsesTrustedLookupAndCapsSubject(t *testing.T) {
	groupJID := "120363000000000001@g.us"
	var lookedUp types.JID
	var deadline time.Time
	var hasDeadline bool
	replaceLookupGroupInfo(t, func(ctx context.Context, _ *whatsmeow.Client, jid types.JID) (*types.GroupInfo, error) {
		lookedUp = jid
		deadline, hasDeadline = ctx.Deadline()
		return &types.GroupInfo{
			JID:       mustJID(t, groupJID),
			GroupName: types.GroupName{Name: strings.Repeat("é", 300)},
		}, nil
	})
	target, err := resolveGroupMention(t.Context(), nil, mustJID(t, groupJID))
	if err != nil {
		t.Fatalf("resolveGroupMention: %v", err)
	}
	if lookedUp.String() != groupJID {
		t.Fatalf("looked up JID = %q, want %q", lookedUp.String(), groupJID)
	}
	if !hasDeadline || deadline.IsZero() {
		t.Fatal("group info lookup received no deadline")
	}
	if remaining := time.Until(deadline); remaining <= 0 || remaining > groupInfoNameTimeout {
		t.Fatalf("group info deadline remaining = %v, want positive and <= %v", remaining, groupInfoNameTimeout)
	}
	if target.GroupJID != groupJID {
		t.Fatalf("target JID = %q, want %q", target.GroupJID, groupJID)
	}
	if utf8.RuneCountInString(target.GroupSubject) != maxGroupNameRunes || !utf8.ValidString(target.GroupSubject) {
		t.Fatalf("subject runes/valid = %d/%v, want %d/true", utf8.RuneCountInString(target.GroupSubject), utf8.ValidString(target.GroupSubject), maxGroupNameRunes)
	}
}

func TestResolveGroupMentionSanitizesInvalidSubjectUTF8(t *testing.T) {
	groupJID := "120363000000000001@g.us"
	replaceLookupGroupInfo(t, func(context.Context, *whatsmeow.Client, types.JID) (*types.GroupInfo, error) {
		return &types.GroupInfo{
			JID:       mustJID(t, groupJID),
			GroupName: types.GroupName{Name: "Group \xff Name"},
		}, nil
	})
	target, err := resolveGroupMention(t.Context(), nil, mustJID(t, groupJID))
	if err != nil {
		t.Fatalf("resolveGroupMention: %v", err)
	}
	if !utf8.ValidString(target.GroupSubject) || strings.TrimSpace(target.GroupSubject) == "" {
		t.Fatalf("subject = %q, want valid non-blank UTF-8", target.GroupSubject)
	}
}

func TestResolveGroupMentionRejectsUnavailableTargets(t *testing.T) {
	groupJID := "120363000000000001@g.us"
	for _, tc := range []struct {
		name   string
		lookup func(context.Context, *whatsmeow.Client, types.JID) (*types.GroupInfo, error)
	}{
		{
			name: "lookup error",
			lookup: func(context.Context, *whatsmeow.Client, types.JID) (*types.GroupInfo, error) {
				return nil, errors.New("fixture lookup failure")
			},
		},
		{
			name: "nil group info",
			lookup: func(context.Context, *whatsmeow.Client, types.JID) (*types.GroupInfo, error) {
				return nil, nil
			},
		},
		{
			name: "empty subject",
			lookup: func(context.Context, *whatsmeow.Client, types.JID) (*types.GroupInfo, error) {
				return &types.GroupInfo{JID: mustJID(t, groupJID), GroupName: types.GroupName{Name: ""}}, nil
			},
		},
		{
			name: "blank subject",
			lookup: func(context.Context, *whatsmeow.Client, types.JID) (*types.GroupInfo, error) {
				return &types.GroupInfo{JID: mustJID(t, groupJID), GroupName: types.GroupName{Name: " \n\t "}}, nil
			},
		},
		{
			name: "missing returned JID",
			lookup: func(context.Context, *whatsmeow.Client, types.JID) (*types.GroupInfo, error) {
				return &types.GroupInfo{GroupName: types.GroupName{Name: "Fixture Group"}}, nil
			},
		},
		{
			name: "mismatched returned JID",
			lookup: func(context.Context, *whatsmeow.Client, types.JID) (*types.GroupInfo, error) {
				return &types.GroupInfo{
					JID:       mustJID(t, "120363000000000099@g.us"),
					GroupName: types.GroupName{Name: "Fixture Group"},
				}, nil
			},
		},
		{
			name: "device qualified returned JID",
			lookup: func(context.Context, *whatsmeow.Client, types.JID) (*types.GroupInfo, error) {
				return &types.GroupInfo{
					JID:       types.JID{User: "120363000000000001", Device: 2, Server: types.GroupServer},
					GroupName: types.GroupName{Name: "Fixture Group"},
				}, nil
			},
		},
		{
			name: "direct chat returned JID",
			lookup: func(context.Context, *whatsmeow.Client, types.JID) (*types.GroupInfo, error) {
				return &types.GroupInfo{
					JID:       mustJID(t, "15551234567@s.whatsapp.net"),
					GroupName: types.GroupName{Name: "Fixture Group"},
				}, nil
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			replaceLookupGroupInfo(t, tc.lookup)
			target, err := resolveGroupMention(t.Context(), nil, mustJID(t, groupJID))
			if !errors.Is(err, errMentionAllUnavailable) || target != nil {
				t.Fatalf("resolve = (%+v, %v), want nil and errMentionAllUnavailable", target, err)
			}
		})
	}
}

func TestResolveGroupMentionRejectsNonGroupRecipientsWithoutLookup(t *testing.T) {
	calls := 0
	replaceLookupGroupInfo(t, func(context.Context, *whatsmeow.Client, types.JID) (*types.GroupInfo, error) {
		calls++
		return nil, errors.New("lookup must not run")
	})
	for _, tc := range []struct {
		name string
		jid  types.JID
	}{
		{"direct PN", mustJID(t, "15551234567@s.whatsapp.net")},
		{"LID", mustJID(t, "123456789012345@lid")},
		{"bare user", types.JID{User: "100"}},
		{"empty", types.JID{}},
		{"device qualified group", types.JID{User: "120363000000000001", Device: 12, Server: types.GroupServer}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			target, err := resolveGroupMention(t.Context(), nil, tc.jid)
			if !errors.Is(err, errMentionAllNotGroup) || target != nil {
				t.Fatalf("resolve = (%+v, %v), want nil and errMentionAllNotGroup", target, err)
			}
		})
	}
	if calls != 0 {
		t.Fatalf("non-group recipients triggered %d group lookups, want 0", calls)
	}
}

func TestSendRoutePassesMentionAllFlagOnlyWhenRequested(t *testing.T) {
	var calls int
	var gotMention bool
	mux := sendRoute(t, func(_ context.Context, recipient, text, _ string, mentionAll bool) (bool, string, string, error) {
		calls++
		gotMention = mentionAll
		if recipient != replyChat || text == "" {
			t.Fatalf("unexpected send recipient=%q text=%q", recipient, text)
		}
		return true, "Message sent", "M1", nil
	})

	plain := postJSON(t, mux, `{"recipient":"100@g.us","message":"Fixture"}`)
	if plain.Code != http.StatusOK || calls != 1 || gotMention {
		t.Fatalf("plain send = status %d calls %d mention %v, want 200/1/false", plain.Code, calls, gotMention)
	}

	mention := postJSON(t, mux, `{"recipient":"100@g.us","message":"@all Fixture","mention_all":true}`)
	if mention.Code != http.StatusOK || calls != 2 || !gotMention {
		t.Fatalf("mention send = status %d calls %d mention %v, want 200/2/true", mention.Code, calls, gotMention)
	}
}

func TestSendRouteRejectsMentionAllForNonGroupRecipients(t *testing.T) {
	recipients := []string{
		"15551234567@s.whatsapp.net",
		"123456789012345@lid",
		"alias",
		"100",
		"120363000000000001@g.us:12",
	}
	for _, recipient := range recipients {
		t.Run(recipient, func(t *testing.T) {
			t.Setenv("WHATSAPP_MCP_BRIDGE_TOKEN", fixtureToken)
			t.Setenv("WHATSAPP_MCP_ENABLE_TEXT_SEND", "1")
			t.Setenv("WHATSAPP_MCP_ALLOWED_RECIPIENTS", recipient)
			t.Setenv(approvalQueueEnvName, "1")
			t.Setenv(notifyEnvName, "0")

			var calls int
			queue := newApprovalQueue(func(string, string, string) {})
			mux := http.NewServeMux()
			registerRESTRoutesWithReactions(mux, func(context.Context, string, string, string, bool) (bool, string, string, error) {
				calls++
				return true, "Message sent", "M1", nil
			}, nil, queue)

			res := postJSON(t, mux, `{"recipient":`+mustJSON(t, recipient)+`,"message":"@all hello","mention_all":true}`)
			if res.Code != http.StatusBadRequest {
				t.Fatalf("status = %d, want 400; body %s", res.Code, res.Body.String())
			}
			if !strings.Contains(res.Body.String(), "Mention-all requires a group recipient") {
				t.Fatalf("body = %s, want mention-all requires group", res.Body.String())
			}
			if calls != 0 || len(queue.list()) != 0 {
				t.Fatalf("calls/queue = %d/%d, want 0/0", calls, len(queue.list()))
			}
		})
	}
}

func TestSendRouteRejectsMentionAllWithMedia(t *testing.T) {
	var calls int
	mux := sendRoute(t, func(context.Context, string, string, string, bool) (bool, string, string, error) {
		calls++
		return true, "Message sent", "M1", nil
	})
	res := postJSON(t, mux, `{"recipient":"100@g.us","message":"@all Fixture","media_path":"fixture.png","mention_all":true}`)
	if res.Code != http.StatusBadRequest || !strings.Contains(res.Body.String(), "Mention-all is only supported for text sends") {
		t.Fatalf("status/body = %d/%s, want 400 mention-all text only", res.Code, res.Body.String())
	}
	if calls != 0 {
		t.Fatalf("calls = %d, want 0", calls)
	}
}

func TestSendRouteMentionAllRequiresTextCapability(t *testing.T) {
	t.Setenv("WHATSAPP_MCP_BRIDGE_TOKEN", fixtureToken)
	t.Setenv("WHATSAPP_MCP_ENABLE_TEXT_SEND", "0")
	t.Setenv("WHATSAPP_MCP_ALLOWED_RECIPIENTS", replyChat)
	calls := 0
	mux := http.NewServeMux()
	registerRESTRoutesWithReactions(mux, func(context.Context, string, string, string, bool) (bool, string, string, error) {
		calls++
		return true, "Message sent", "M1", nil
	}, nil)
	res := postJSON(t, mux, `{"recipient":"100@g.us","message":"@all Fixture","mention_all":true}`)
	if res.Code != http.StatusForbidden || !strings.Contains(res.Body.String(), "Text sending is disabled") {
		t.Fatalf("status/body = %d/%s, want 403 text disabled", res.Code, res.Body.String())
	}
	if calls != 0 {
		t.Fatalf("calls = %d, want 0", calls)
	}
}

func TestSendRouteMentionFailureStatuses(t *testing.T) {
	for _, tc := range []struct {
		name    string
		sendErr error
		status  int
		message string
	}{
		{"mention non-group", errMentionAllNotGroup, http.StatusBadRequest, "Mention-all requires a group recipient"},
		{"mention unavailable", errMentionAllUnavailable, http.StatusConflict, "Group mention target is not available"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mux := sendRoute(t, func(context.Context, string, string, string, bool) (bool, string, string, error) {
				return false, "send rejected", "", tc.sendErr
			})
			res := postJSON(t, mux, `{"recipient":"100@g.us","message":"@all Fixture","mention_all":true}`)
			if res.Code != tc.status {
				t.Fatalf("status = %d, want %d; body %s", res.Code, tc.status, res.Body.String())
			}
			var body SendMessageResponse
			if err := json.Unmarshal(res.Body.Bytes(), &body); err != nil {
				t.Fatalf("decode response: %v", err)
			}
			if body.Success || body.Message != tc.message {
				t.Fatalf("response = %+v, want success false message %q", body, tc.message)
			}
		})
	}
}

func TestMentionSendIntegrationBuildsGroupMentionAndMirrorsVisibleText(t *testing.T) {
	store := replyFixtureStore(t)
	own := fixtureOwnPN(t)
	seedReplyTarget(t, store, replyTargetID, replyChat, replyAuthor, replyQuotedText, false)
	replaceLookupGroupInfo(t, func(_ context.Context, _ *whatsmeow.Client, jid types.JID) (*types.GroupInfo, error) {
		return &types.GroupInfo{
			JID:       jid,
			GroupName: types.GroupName{Name: "Fixture Group"},
		}, nil
	})

	const sentID = "3EB0MENTIONINTEG001"
	var sentProto *waProto.Message
	deliveries := 0
	fakeSend := func(_ context.Context, _ types.JID, msg *waProto.Message, _ ...whatsmeow.SendRequestExtra) (whatsmeow.SendResponse, error) {
		deliveries++
		sentProto = msg
		return fixtureSendResponse(sentID, "2026-12-14T17:22:40+08:00"), nil
	}

	mux := sendRoute(t, func(ctx context.Context, recipient, text, replyToMessageID string, mentionAll bool) (bool, string, string, error) {
		jid, err := types.ParseJID(recipient)
		if err != nil {
			return false, "Invalid recipient JID", "", nil
		}
		reply, err := store.lookupReplyTarget(ctx, recipient, replyToMessageID)
		if err != nil {
			return false, "Reply target rejected", "", err
		}
		var mention *groupMentionTarget
		if mentionAll {
			mention, err = resolveGroupMention(ctx, nil, jid)
			if err != nil {
				return false, "send rejected", "", err
			}
		}
		msg := buildTextMessage(text, reply, mention)
		ok, status, messageID := deliverTextMessage(ctx, fakeSend, store, own, jid, text, msg, nil)
		return ok, status, messageID, nil
	})

	res := postJSON(t, mux, `{"recipient":"100@g.us","message":"@all login","mention_all":true,"reply_to_message_id":"`+replyTargetID+`"}`)
	if res.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body %s", res.Code, res.Body.String())
	}
	if deliveries != 1 {
		t.Fatalf("deliveries = %d, want 1", deliveries)
	}
	ext := sentProto.GetExtendedTextMessage()
	if ext.GetText() != "@all login" {
		t.Fatalf("text = %q, want %q", ext.GetText(), "@all login")
	}
	context := ext.GetContextInfo()
	if context.GetStanzaID() != replyTargetID || context.GetParticipant() != replyAuthor {
		t.Fatalf("quoted identity = %q/%q, want %q/%q", context.GetStanzaID(), context.GetParticipant(), replyTargetID, replyAuthor)
	}
	if context.GetQuotedMessage().GetConversation() != replyQuotedText {
		t.Fatalf("quoted text = %q, want %q", context.GetQuotedMessage().GetConversation(), replyQuotedText)
	}
	mentions := context.GetGroupMentions()
	if len(mentions) != 1 || mentions[0].GetGroupJID() != replyChat || mentions[0].GetGroupSubject() != "Fixture Group" {
		t.Fatalf("group mentions = %+v, want group JID %q subject %q", mentions, replyChat, "Fixture Group")
	}
	content, sender, isFromMe, _, _, _, rows := rowContent(t, store, sentID, replyChat)
	if rows != 1 || !isFromMe || content != "@all login" || sender != fixtureOwnerPN+"@s.whatsapp.net" {
		t.Fatalf("mirrored row = (%d rows, %q, %q, fromMe=%v), want visible sent text", rows, sender, content, isFromMe)
	}
}

func TestApprovalQueueMentionAllPreservesFlagPreviewAndLookup(t *testing.T) {
	token := fixtureToken
	unlistedGroup := "120363000000000001@g.us"
	const fixtureSubject = "SECRET-GROUP-SUBJECT"
	t.Setenv(envFileVarName, "")
	t.Setenv("WHATSAPP_MCP_BRIDGE_TOKEN", token)
	t.Setenv("WHATSAPP_MCP_ENABLE_TEXT_SEND", "1")
	t.Setenv("WHATSAPP_MCP_ALLOWED_RECIPIENTS", "999@g.us")
	t.Setenv(approvalQueueEnvName, "1")
	t.Setenv(notifyEnvName, "0")

	var lookups atomic.Int32
	replaceLookupGroupInfo(t, func(_ context.Context, _ *whatsmeow.Client, jid types.JID) (*types.GroupInfo, error) {
		lookups.Add(1)
		return &types.GroupInfo{
			JID:       jid,
			GroupName: types.GroupName{Name: fixtureSubject},
		}, nil
	})

	var sent atomic.Int32
	var gotMention atomic.Bool
	queue := newApprovalQueue(func(string, string, string) {})
	mux := http.NewServeMux()
	registerRESTRoutesWithReactions(mux, func(ctx context.Context, recipient, text, replyTo string, mentionAll bool) (bool, string, string, error) {
		sent.Add(1)
		gotMention.Store(mentionAll)
		if mentionAll {
			jid, err := types.ParseJID(recipient)
			if err != nil {
				return false, "Invalid recipient JID", "", err
			}
			mention, err := resolveGroupMention(ctx, nil, jid)
			if err != nil {
				return false, "send rejected", "", err
			}
			msg := buildTextMessage(text, nil, mention)
			if len(msg.GetExtendedTextMessage().GetContextInfo().GetGroupMentions()) != 1 {
				return false, "missing mention", "", nil
			}
		}
		return true, "Message sent", "M1", nil
	}, nil, queue)

	res := postJSON(t, mux, `{"recipient":"`+unlistedGroup+`","message":"@all visible payload","mention_all":true}`)
	if res.Code != http.StatusAccepted {
		t.Fatalf("status = %d, want 202; body %s", res.Code, res.Body.String())
	}
	var pending ApprovalPendingResponse
	if err := json.Unmarshal(res.Body.Bytes(), &pending); err != nil {
		t.Fatalf("decode pending: %v", err)
	}
	if sent.Load() != 0 || lookups.Load() != 0 {
		t.Fatalf("before approval sent/lookups = %d/%d, want 0/0", sent.Load(), lookups.Load())
	}
	listed := queue.list()
	if len(listed) != 1 {
		t.Fatalf("pending list = %d, want 1", len(listed))
	}
	preview := listed[0].Preview
	if !strings.Contains(preview, "@all visible payload") || !strings.Contains(preview, "[mention-all]") {
		t.Fatalf("preview = %q, want visible text with mention-all marker", preview)
	}
	if strings.Contains(preview, fixtureSubject) || utf8.RuneCountInString(preview) > maxApprovalPreview+3 {
		t.Fatalf("preview = %q, leaked group subject or exceeded bound", preview)
	}

	resp, status := queue.approve(t.Context(), pending.ApprovalID)
	if status != http.StatusOK || !resp.Success {
		t.Fatalf("approve = status %d resp %+v, want 200 success", status, resp)
	}
	if sent.Load() != 1 || lookups.Load() != 1 || !gotMention.Load() {
		t.Fatalf("after approval sent/lookups/mention = %d/%d/%v, want 1/1/true", sent.Load(), lookups.Load(), gotMention.Load())
	}
}

func TestApprovalQueueMentionAllFailureStatusMapping(t *testing.T) {
	token := fixtureToken
	unlistedGroup := "120363000000000001@g.us"
	t.Setenv(envFileVarName, "")
	t.Setenv("WHATSAPP_MCP_BRIDGE_TOKEN", token)
	t.Setenv("WHATSAPP_MCP_ENABLE_TEXT_SEND", "1")
	t.Setenv("WHATSAPP_MCP_ALLOWED_RECIPIENTS", "999@g.us")
	t.Setenv(approvalQueueEnvName, "1")
	t.Setenv(notifyEnvName, "0")

	queue := newApprovalQueue(func(string, string, string) {})
	mux := http.NewServeMux()
	registerRESTRoutesWithReactions(mux, func(context.Context, string, string, string, bool) (bool, string, string, error) {
		return false, "send rejected", "", errMentionAllUnavailable
	}, nil, queue)

	res := postJSON(t, mux, `{"recipient":"`+unlistedGroup+`","message":"@all payload","mention_all":true}`)
	if res.Code != http.StatusAccepted {
		t.Fatalf("status = %d, want 202", res.Code)
	}
	var pending ApprovalPendingResponse
	if err := json.Unmarshal(res.Body.Bytes(), &pending); err != nil {
		t.Fatalf("decode pending: %v", err)
	}
	resp, status := queue.approve(t.Context(), pending.ApprovalID)
	if status != http.StatusConflict || resp.Success || resp.Message != "Group mention target is not available" {
		t.Fatalf("approve = status %d resp %+v, want 409 with canonical message", status, resp)
	}
}

func TestApprovalQueueMentionAllRechecksLiveTextCapability(t *testing.T) {
	token := fixtureToken
	unlistedGroup := "120363000000000001@g.us"
	envPath := writeTempPolicyFile(t, ""+
		"WHATSAPP_MCP_BRIDGE_TOKEN="+token+"\n"+
		"WHATSAPP_MCP_ENABLE_TEXT_SEND=1\n"+
		"WHATSAPP_MCP_APPROVAL_QUEUE=1\n"+
		"WHATSAPP_MCP_NOTIFY=0\n", 0o600)
	t.Setenv(envFileVarName, envPath)

	var sent atomic.Int32
	queue := newApprovalQueue(func(string, string, string) {})
	mux := http.NewServeMux()
	registerRESTRoutesWithReactions(mux, func(context.Context, string, string, string, bool) (bool, string, string, error) {
		sent.Add(1)
		return true, "Message sent", "M1", nil
	}, nil, queue)

	res := postJSON(t, mux, `{"recipient":"`+unlistedGroup+`","message":"@all queued payload","mention_all":true}`)
	if res.Code != http.StatusAccepted {
		t.Fatalf("queue status = %d, want 202; body %s", res.Code, res.Body.String())
	}
	var pending ApprovalPendingResponse
	if err := json.Unmarshal(res.Body.Bytes(), &pending); err != nil {
		t.Fatalf("decode pending: %v", err)
	}

	if err := os.WriteFile(envPath, []byte("WHATSAPP_MCP_BRIDGE_TOKEN="+token+"\nWHATSAPP_MCP_ENABLE_TEXT_SEND=0\nWHATSAPP_MCP_APPROVAL_QUEUE=1\n"), 0o600); err != nil {
		t.Fatalf("rewrite env file: %v", err)
	}
	resp, status := queue.approve(t.Context(), pending.ApprovalID)
	if status != http.StatusForbidden || resp.Success || sent.Load() != 0 {
		t.Fatalf("expected 403 and zero sends after capability disabled; got status=%d resp=%+v sent=%d", status, resp, sent.Load())
	}
}
