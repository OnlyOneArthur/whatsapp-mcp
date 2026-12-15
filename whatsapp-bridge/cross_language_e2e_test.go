package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"go.mau.fi/whatsmeow"
	waProto "go.mau.fi/whatsmeow/binary/proto"
	waE2E "go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/types"
)

type crossLanguageManifest struct {
	BaseURL             string `json:"base_url"`
	StartupBaseURL      string `json:"startup_base_url"`
	Token               string `json:"token"`
	DataDir             string `json:"data_dir"`
	OwnJID              string `json:"own_jid"`
	DirectChat          string `json:"direct_chat"`
	GroupChat           string `json:"group_chat"`
	GroupAuthor         string `json:"group_author"`
	DirectName          string `json:"direct_name"`
	GroupName           string `json:"group_name"`
	DirectTargetID      string `json:"direct_target_id"`
	DirectTargetContent string `json:"direct_target_content"`
	GroupTargetID       string `json:"group_target_id"`
	GroupContent        string `json:"group_content"`
	EditedID            string `json:"edited_id"`
	EditedContent       string `json:"edited_content"`
	RevokedID           string `json:"revoked_id"`
	RevokedPlaceholder  string `json:"revoked_placeholder"`
	MediaID             string `json:"media_id"`
	MediaContent        string `json:"media_content"`
	LatestID            string `json:"latest_id"`
	LatestContent       string `json:"latest_content"`
	MissingID           string `json:"missing_id"`
	FailureRecipient    string `json:"failure_recipient"`
	GroupInfoName       string `json:"group_info_name"`
	GroupInfoTopic      string `json:"group_info_topic"`
	GroupInfoOwnerJID   string `json:"group_info_owner_jid"`
	GroupInfoCreatedAt  string `json:"group_info_created_at"`
	GroupInfoAdminJID   string `json:"group_info_admin_jid"`
	GroupInfoSuperAdmin string `json:"group_info_super_admin_jid"`
	GroupInfoCount      int    `json:"group_info_participant_count"`
}

type capturedTextSend struct {
	recipient string
	message   *waProto.Message
}

type capturedReactionSend struct {
	chat      string
	messageID string
	target    ReactionTarget
	emoji     string
	message   *waE2E.Message
}

func startCrossLanguageServer(t *testing.T, mux *http.ServeMux) string {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen on ephemeral loopback port: %v", err)
	}
	server := newRESTServer(0, mux)
	server.Addr = listener.Addr().String()
	serveDone := make(chan error, 1)
	go func() {
		serveDone <- server.Serve(listener)
	}()
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		_ = server.Shutdown(ctx)
		_ = server.Close()
		select {
		case err := <-serveDone:
			if err != nil && !errors.Is(err, http.ErrServerClosed) {
				t.Errorf("ephemeral bridge server: %v", err)
			}
		case <-time.After(time.Second):
			t.Errorf("ephemeral bridge server did not stop")
		}
	})
	return "http://" + listener.Addr().String() + "/api"
}

func TestCrossLanguageBridgePythonE2E(t *testing.T) {
	if os.Getenv("WHATSAPP_MCP_RUN_E2E") != "1" {
		t.Skip("set WHATSAPP_MCP_RUN_E2E=1 to run the Go/Python cross-language suite")
	}

	const (
		token            = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
		directChat       = fixtureChat
		groupChat        = fixtureGroup
		directName       = "Fixture direct"
		groupName        = "Fixture group"
		directTargetID   = "3EB0CROSSDIRECT0001"
		mediaID          = "3EB0CROSSMEDIA0002"
		editedID         = "3EB0CROSSEDIT0003"
		revokedID        = "3EB0CROSSREVOKE0004"
		groupTargetID    = "3EB0CROSSGROUP0005"
		latestID         = "3EB0CROSSLATEST0006"
		missingID        = "3EB0CROSSMISSING9999"
		directContent    = "Direct fixture text"
		mediaContent     = "Captioned fixture"
		editedContent    = "Edited fixture content"
		revokedContent   = "Secret fixture text"
		groupContent     = "Group fixture text"
		latestContent    = "Latest direct text"
		groupAuthor      = fixturePeerPN + "@s.whatsapp.net"
		groupInfoName    = "Fixture group info"
		groupInfoTopic   = "Fixture group topic"
		groupInfoCreated = "2020-01-02T03:04:05Z"
		groupInfoSuper   = "16660000000@s.whatsapp.net"
		ownJID           = fixtureOwnerPN + "@s.whatsapp.net"
		failureRecipient = "199@s.whatsapp.net"
	)

	root := t.TempDir()
	dataDir := filepath.Join(root, "store")
	t.Setenv("WHATSAPP_MCP_DATA_DIR", dataDir)
	t.Setenv("WHATSAPP_MCP_BRIDGE_TOKEN", token)
	t.Setenv("WHATSAPP_MCP_ENABLE_TEXT_SEND", "1")
	t.Setenv("WHATSAPP_MCP_ENABLE_REACTION_SEND", "1")
	t.Setenv("WHATSAPP_MCP_ENABLE_GROUP_INFO", "1")
	t.Setenv(
		"WHATSAPP_MCP_ALLOWED_RECIPIENTS",
		strings.Join([]string{directChat, failureRecipient, groupChat}, ","),
	)

	store, err := NewMessageStore(t.Context())
	if err != nil {
		t.Fatalf("NewMessageStore: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	own := fixtureOwnPN(t)

	base := time.Date(2026, 1, 2, 3, 4, 0, 0, time.UTC)
	seed := func(id, chatJID, chatName, sender, content string, at time.Time, isFromMe bool, mediaType, filename string) {
		t.Helper()
		if err := store.StoreMessage(t.Context(), id, chatJID, chatName, sender, content, at, isFromMe,
			mediaType, filename, "", nil, nil, nil, 0); err != nil {
			t.Fatalf("StoreMessage(%s): %v", id, err)
		}
	}
	seed(directTargetID, directChat, directName, directChat, directContent, base.Add(time.Second), false, "", "")
	seed(mediaID, directChat, directName, directChat, mediaContent, base.Add(2*time.Second), false, "image", "fixture.jpg")
	seed(editedID, directChat, directName, directChat, "Before edit", base.Add(3*time.Second), false, "", "")
	seed(revokedID, directChat, directName, directChat, revokedContent, base.Add(4*time.Second), false, "", "")
	seed(groupTargetID, groupChat, groupName, groupAuthor, groupContent, base.Add(5*time.Second), false, "", "")
	seed(latestID, directChat, directName, directChat, latestContent, base.Add(6*time.Second), false, "", "")

	editEvent := liveEvent(directChat, directChat, "E2E-EDIT-ENVELOPE", false,
		&waE2E.Message{ProtocolMessage: editEnvelope(editedID, directChat, editedContent)}, nil)
	if changed, err := applyProtocolMessage(t.Context(), store, own, editEvent); err != nil || !changed {
		t.Fatalf("applyProtocolMessage(edit) = (%v, %v), want (true, nil)", changed, err)
	}
	revokeEvent := liveEvent(directChat, directChat, "E2E-REVOKE-ENVELOPE", false,
		&waE2E.Message{ProtocolMessage: revokeEnvelope(revokedID, directChat)}, nil)
	if changed, err := applyProtocolMessage(t.Context(), store, own, revokeEvent); err != nil || !changed {
		t.Fatalf("applyProtocolMessage(revoke) = (%v, %v), want (true, nil)", changed, err)
	}

	var captureMu sync.Mutex
	var sentTexts []capturedTextSend
	var sentReactions []capturedReactionSend
	var groupLookups int
	sendSequence := 0
	sendText := func(ctx context.Context, recipient, text, replyToMessageID string) (bool, string, string, error) {
		recipientJID, parseErr := types.ParseJID(recipient)
		if parseErr != nil {
			return false, "", "", parseErr
		}
		var reply *replyTarget
		if replyToMessageID != "" {
			var lookupErr error
			reply, lookupErr = store.lookupReplyTarget(ctx, recipient, replyToMessageID)
			if lookupErr != nil {
				return false, "", "", lookupErr
			}
		}
		msg := buildTextMessage(text, reply)
		fakeSend := func(_ context.Context, jid types.JID, message *waProto.Message, _ ...whatsmeow.SendRequestExtra) (whatsmeow.SendResponse, error) {
			captureMu.Lock()
			sentTexts = append(sentTexts, capturedTextSend{
				recipient: jid.ToNonAD().String(),
				message:   message,
			})
			failure := jid.User == "199"
			var id string
			if !failure {
				sendSequence++
				id = fmt.Sprintf("3EB0CROSS%06d", sendSequence)
			}
			captureMu.Unlock()
			if failure {
				return whatsmeow.SendResponse{}, errors.New("fixture transport failure")
			}
			return whatsmeow.SendResponse{
				ID:        types.MessageID(id),
				Timestamp: time.Date(2026, 1, 2, 3, 5, 0, 0, time.UTC),
			}, nil
		}
		success, status, messageID := deliverTextMessage(ctx, fakeSend, store, own, recipientJID, text, msg, nil)
		return success, status, messageID, nil
	}
	reactions := &reactionService{
		lookup: store.GetReactionTarget,
		send: func(_ context.Context, chat types.JID, messageID string, target ReactionTarget, emoji string) (bool, string) {
			message, buildErr := buildReactionMessage(chat, target, messageID, emoji)
			if buildErr != nil {
				return false, "Reaction target is not eligible"
			}
			captureMu.Lock()
			sentReactions = append(sentReactions, capturedReactionSend{
				chat:      chat.String(),
				messageID: messageID,
				target:    target,
				emoji:     emoji,
				message:   message,
			})
			captureMu.Unlock()
			return true, "Reaction sent"
		},
	}

	groupInfo := &groupInfoService{lookup: func(ctx context.Context, jid types.JID) (*types.GroupInfo, error) {
		if _, ok := ctx.Deadline(); !ok {
			return nil, errors.New("missing group lookup deadline")
		}
		if jid.String() != groupChat {
			return nil, fmt.Errorf("unexpected group lookup jid %s", jid)
		}
		captureMu.Lock()
		groupLookups++
		captureMu.Unlock()
		return &types.GroupInfo{
			JID:          jid,
			GroupName:    types.GroupName{Name: groupInfoName},
			GroupTopic:   types.GroupTopic{Topic: groupInfoTopic},
			OwnerJID:     types.NewJID("999", types.HiddenUserServer),
			OwnerPN:      types.NewJID(fixtureOwnerPN, types.DefaultUserServer),
			GroupCreated: time.Date(2020, 1, 2, 3, 4, 5, 0, time.UTC),
			Participants: []types.GroupParticipant{
				{JID: types.NewJID("999", types.HiddenUserServer), PhoneNumber: types.NewJID(fixturePeerPN, types.DefaultUserServer), IsAdmin: true},
				{JID: types.NewJID("16660000000", types.DefaultUserServer), IsSuperAdmin: true},
			},
			ParticipantCount: 2,
		}, nil
	}}

	enabledMux := http.NewServeMux()
	registerRESTRoutesWithReactions(enabledMux, sendText, reactions, groupInfo)
	baseURL := startCrossLanguageServer(t, enabledMux)
	startupURL := startCrossLanguageServer(t, http.NewServeMux())

	manifest := crossLanguageManifest{
		BaseURL:             baseURL,
		StartupBaseURL:      startupURL,
		Token:               token,
		DataDir:             dataDir,
		OwnJID:              ownJID,
		DirectChat:          directChat,
		GroupChat:           groupChat,
		GroupAuthor:         groupAuthor,
		DirectName:          directName,
		GroupName:           groupName,
		DirectTargetID:      directTargetID,
		DirectTargetContent: directContent,
		GroupTargetID:       groupTargetID,
		GroupContent:        groupContent,
		EditedID:            editedID,
		EditedContent:       editedContent,
		RevokedID:           revokedID,
		RevokedPlaceholder:  revokedMessageContent,
		MediaID:             mediaID,
		MediaContent:        mediaContent,
		LatestID:            latestID,
		LatestContent:       latestContent,
		MissingID:           missingID,
		FailureRecipient:    failureRecipient,
		GroupInfoName:       groupInfoName,
		GroupInfoTopic:      groupInfoTopic,
		GroupInfoOwnerJID:   ownJID,
		GroupInfoCreatedAt:  groupInfoCreated,
		GroupInfoAdminJID:   groupAuthor,
		GroupInfoSuperAdmin: groupInfoSuper,
		GroupInfoCount:      2,
	}
	manifestPath := filepath.Join(root, "cross-language-e2e.json")
	encoded, err := json.MarshalIndent(manifest, "", "  ")
	if err != nil {
		t.Fatalf("marshal E2E manifest: %v", err)
	}
	if err := os.WriteFile(manifestPath, encoded, 0600); err != nil {
		t.Fatalf("write E2E manifest: %v", err)
	}
	t.Setenv("WHATSAPP_MCP_CROSS_LANGUAGE_MANIFEST", manifestPath)

	cmdCtx, cancel := context.WithTimeout(t.Context(), 60*time.Second)
	defer cancel()
	cmd := exec.CommandContext(cmdCtx, "uv", "run", "--locked", "--no-build", "--python", "3.11", "python", "test_cross_language_e2e.py")
	cmd.Dir = filepath.Join("..", "whatsapp-mcp-server")
	cmd.Env = os.Environ()
	output, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("cross-language Python suite failed: %v\n%s", err, output)
	}
	if !strings.Contains(string(output), "OK") {
		t.Fatalf("cross-language Python suite did not report success:\n%s", output)
	}

	captureMu.Lock()
	defer captureMu.Unlock()
	if groupLookups != 1 {
		t.Fatalf("group info lookup count = %d, want 1", groupLookups)
	}
	var plainSeen, quoteSeen bool
	for _, captured := range sentTexts {
		message := captured.message
		if message == nil {
			continue
		}
		if extended := message.GetExtendedTextMessage(); extended != nil {
			quoteSeen = true
			contextInfo := extended.GetContextInfo()
			if contextInfo == nil {
				t.Fatalf("quoted reply was sent without ContextInfo")
			}
			if got := contextInfo.GetStanzaID(); got != directTargetID {
				t.Fatalf("quoted StanzaID = %q, want %q", got, directTargetID)
			}
			if got := contextInfo.GetParticipant(); got != directChat {
				t.Fatalf("quoted Participant = %q, want %q", got, directChat)
			}
			if got := contextInfo.GetQuotedMessage().GetConversation(); got != directContent {
				t.Fatalf("quoted content = %q, want %q", got, directContent)
			}
			if got := extended.GetText(); got != "Quoted reply text" {
				t.Fatalf("quoted reply text = %q, want %q", got, "Quoted reply text")
			}
			continue
		}
		if message.GetConversation() == "Cross-language outgoing text" {
			plainSeen = true
		}
	}
	if !plainSeen || !quoteSeen {
		t.Fatalf("captured text sends: plain=%v quote=%v, want both", plainSeen, quoteSeen)
	}

	const (
		emojiFamily = "\U0001F468\u200d\U0001F469\u200d\U0001F467"
		emojiFire   = "\u2764\ufe0f\u200d\U0001F525"
	)
	if len(sentReactions) != 2 {
		t.Fatalf("reaction send count = %d, want 2", len(sentReactions))
	}
	var familySeen, fireSeen bool
	for _, captured := range sentReactions {
		reaction := captured.message.GetReactionMessage()
		if reaction == nil || reaction.GetKey() == nil {
			t.Fatalf("captured reaction has no key")
		}
		switch captured.emoji {
		case emojiFamily:
			familySeen = true
			if captured.chat != groupChat || captured.messageID != groupTargetID {
				t.Fatalf("group reaction = %s/%s, want %s/%s", captured.chat, captured.messageID, groupChat, groupTargetID)
			}
			if got := reaction.GetKey().GetRemoteJID(); got != groupChat {
				t.Fatalf("group reaction RemoteJID = %q, want %q", got, groupChat)
			}
			if got := reaction.GetKey().GetID(); got != groupTargetID {
				t.Fatalf("group reaction ID = %q, want %q", got, groupTargetID)
			}
			if got := reaction.GetKey().GetParticipant(); got != groupAuthor {
				t.Fatalf("group reaction Participant = %q, want %q", got, groupAuthor)
			}
		case emojiFire:
			fireSeen = true
			if captured.chat != directChat || captured.messageID != directTargetID {
				t.Fatalf("direct reaction = %s/%s, want %s/%s", captured.chat, captured.messageID, directChat, directTargetID)
			}
			if got := reaction.GetKey().GetRemoteJID(); got != directChat {
				t.Fatalf("direct reaction RemoteJID = %q, want %q", got, directChat)
			}
			if got := reaction.GetKey().GetID(); got != directTargetID {
				t.Fatalf("direct reaction ID = %q, want %q", got, directTargetID)
			}
			if got := reaction.GetKey().GetParticipant(); got != "" {
				t.Fatalf("direct reaction Participant = %q, want empty", got)
			}
		default:
			t.Fatalf("unexpected reaction emoji %q was sent to the fake transport", captured.emoji)
		}
	}
	if !familySeen || !fireSeen {
		t.Fatalf("captured reactions: family=%v fire=%v, want both", familySeen, fireSeen)
	}
	t.Logf("Go/Python cross-language E2E suite: %s", strings.TrimSpace(string(output)))
}
