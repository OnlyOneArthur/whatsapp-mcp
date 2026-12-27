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
	BaseURL              string `json:"base_url"`
	StartupBaseURL       string `json:"startup_base_url"`
	DisabledBaseURL      string `json:"disabled_base_url"`
	Token                string `json:"token"`
	DataDir              string `json:"data_dir"`
	OwnJID               string `json:"own_jid"`
	DirectChat           string `json:"direct_chat"`
	GroupChat            string `json:"group_chat"`
	GroupAuthor          string `json:"group_author"`
	DirectName           string `json:"direct_name"`
	GroupName            string `json:"group_name"`
	DirectTargetID       string `json:"direct_target_id"`
	DirectTargetContent  string `json:"direct_target_content"`
	GroupTargetID        string `json:"group_target_id"`
	GroupContent         string `json:"group_content"`
	EditedID             string `json:"edited_id"`
	EditedContent        string `json:"edited_content"`
	RevokedID            string `json:"revoked_id"`
	RevokedPlaceholder   string `json:"revoked_placeholder"`
	MediaID              string `json:"media_id"`
	MediaContent         string `json:"media_content"`
	MediaPath            string `json:"media_path"`
	AudioPath            string `json:"audio_path"`
	MediaDownload        string `json:"media_download_content"`
	LatestID             string `json:"latest_id"`
	LatestContent        string `json:"latest_content"`
	MissingID            string `json:"missing_id"`
	FailureRecipient     string `json:"failure_recipient"`
	GroupInfoName        string `json:"group_info_name"`
	GroupInfoTopic       string `json:"group_info_topic"`
	GroupInfoOwnerJID    string `json:"group_info_owner_jid"`
	GroupInfoCreatedAt   string `json:"group_info_created_at"`
	GroupInfoAdminJID    string `json:"group_info_admin_jid"`
	GroupInfoSuperAdmin  string `json:"group_info_super_admin_jid"`
	GroupInfoCount       int    `json:"group_info_participant_count"`
	ProfilePictureID     string `json:"profile_picture_id"`
	ProfilePictureType   string `json:"profile_picture_type"`
	ProfilePictureDirect string `json:"profile_picture_direct_path"`
	ActionEditID         string `json:"action_edit_id"`
	ActionEditBefore     string `json:"action_edit_before"`
	ActionEditAfter      string `json:"action_edit_after"`
	ActionRevokeID       string `json:"action_revoke_id"`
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

func TestCrossLanguageE2E(t *testing.T) {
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
		actionEditID     = "3EB0CROSSACTIONEDIT07"
		actionRevokeID   = "3EB0CROSSACTIONREV08"
		actionEditBefore = "Action edit before"
		actionEditAfter  = "Action edit after"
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
		profileID        = "cross-language-profile-picture"
		profileDirect    = "/v/t62.7/cross-language-profile"
		ownJID           = fixtureOwnerPN + "@s.whatsapp.net"
		failureRecipient = "199@s.whatsapp.net"
	)

	root := t.TempDir()
	dataDir := filepath.Join(root, "store")
	t.Setenv("WHATSAPP_MCP_DATA_DIR", dataDir)
	t.Setenv("WHATSAPP_MCP_BRIDGE_TOKEN", token)
	t.Setenv("WHATSAPP_MCP_ENABLE_TEXT_SEND", "1")
	t.Setenv("WHATSAPP_MCP_ENABLE_REACTION_SEND", "1")
	t.Setenv("WHATSAPP_MCP_ENABLE_MEDIA_DOWNLOAD", "1")
	t.Setenv("WHATSAPP_MCP_ENABLE_MEDIA_SEND", "1")
	t.Setenv("WHATSAPP_MCP_ENABLE_GROUP_INFO", "1")
	t.Setenv("WHATSAPP_MCP_ENABLE_PROFILE_PICTURE", "1")
	t.Setenv("WHATSAPP_MCP_ENABLE_MESSAGE_EDIT", "1")
	t.Setenv("WHATSAPP_MCP_ENABLE_MESSAGE_REVOKE", "1")
	t.Setenv("WHATSAPP_MCP_ENABLE_MARK_READ", "1")
	sendDir := filepath.Join(root, "media-send")
	if err := os.MkdirAll(sendDir, 0700); err != nil {
		t.Fatalf("create media send dir: %v", err)
	}
	t.Setenv("WHATSAPP_MCP_MEDIA_SEND_DIR", sendDir)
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
	if err := store.StoreMessageWithDirectPath(t.Context(), mediaID, directChat, directName, directChat, mediaContent,
		base.Add(2*time.Second), false, "image", "fixture.jpg", "https://mmg.whatsapp.net/media-fixture",
		[]byte("media-key"), []byte("file-sha"), []byte("enc-sha"), 21, "/v/t62.7118-24/fixture-media"); err != nil {
		t.Fatalf("StoreMessageWithDirectPath(%s): %v", mediaID, err)
	}
	seed(editedID, directChat, directName, directChat, "Before edit", base.Add(3*time.Second), false, "", "")
	seed(revokedID, directChat, directName, directChat, revokedContent, base.Add(4*time.Second), false, "", "")
	seed(groupTargetID, groupChat, groupName, groupAuthor, groupContent, base.Add(5*time.Second), false, "", "")
	seed(latestID, directChat, directName, directChat, latestContent, base.Add(6*time.Second), false, "", "")
	seed(actionEditID, directChat, directName, ownJID, actionEditBefore, base.Add(-2*time.Second), true, "", "")
	seed(actionRevokeID, directChat, directName, ownJID, "Action revoke before", base.Add(-time.Second), true, "", "")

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
	sendText := func(ctx context.Context, recipient, text, replyToMessageID string, _ bool) (bool, string, string, error) {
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
		msg := buildTextMessage(text, reply, nil)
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

	mediaPath, audioPath := "photo.png", "voice.ogg"
	mediaDownload := "cross-language media fixture"
	if err := os.WriteFile(filepath.Join(sendDir, mediaPath), pngFixture, 0600); err != nil {
		t.Fatalf("write media fixture: %v", err)
	}
	if err := os.WriteFile(filepath.Join(sendDir, audioPath), append([]byte("OggS\x00"), []byte("cross-language-audio")...), 0600); err != nil {
		t.Fatalf("write audio fixture: %v", err)
	}
	if err := os.WriteFile(filepath.Join(sendDir, "bad.ogg"), []byte("not ogg"), 0600); err != nil {
		t.Fatalf("write invalid audio fixture: %v", err)
	}
	var sentMedia []*waProto.Message
	var uploadKinds []whatsmeow.MediaType
	mediaSequence := 0
	media := &mediaService{
		store: store, own: own,
		download: func(_ context.Context, _ string, _, _, _ []byte, _ whatsmeow.MediaType, file *os.File) error {
			_, err := file.Write([]byte(mediaDownload))
			return err
		},
		upload: func(_ context.Context, plaintext []byte, kind whatsmeow.MediaType) (whatsmeow.UploadResponse, error) {
			captureMu.Lock()
			uploadKinds = append(uploadKinds, kind)
			captureMu.Unlock()
			return whatsmeow.UploadResponse{
				URL: "https://mmg.whatsapp.net/e2e-upload", DirectPath: "/v/t62/e2e-upload",
				MediaKey: []byte("media-key"), FileSHA256: []byte("file-sha"), FileEncSHA256: []byte("enc-sha"),
				FileLength: uint64(len(plaintext)),
			}, nil
		},
		send: func(_ context.Context, jid types.JID, msg *waProto.Message, _ ...whatsmeow.SendRequestExtra) (whatsmeow.SendResponse, error) {
			if jid.User == "199" {
				return whatsmeow.SendResponse{}, errors.New("fixture media transport failure")
			}
			captureMu.Lock()
			sentMedia = append(sentMedia, msg)
			mediaSequence++
			id := fmt.Sprintf("3EB0CROSSMEDIA%06d", mediaSequence)
			captureMu.Unlock()
			return whatsmeow.SendResponse{ID: types.MessageID(id), Timestamp: time.Date(2026, 1, 2, 3, 5, 0, 0, time.UTC)}, nil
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

	profilePicture := &profilePictureService{
		lookup: func(ctx context.Context, jid types.JID, params *whatsmeow.GetProfilePictureParams) (*types.ProfilePictureInfo, error) {
			if jid.String() != directChat {
				return nil, whatsmeow.ErrProfilePictureNotSet
			}
			pictureType := "image"
			if params != nil && params.Preview {
				pictureType = "preview"
			}
			return &types.ProfilePictureInfo{
				ID:         profileID,
				Type:       pictureType,
				DirectPath: profileDirect,
				URL:        "https://mmg.whatsapp.net" + profileDirect,
			}, nil
		},
	}

	actions := &actionService{
		lookupEdit:     store.lookupEditTarget,
		lookupRevoke:   store.lookupRevokeTarget,
		lookupMarkRead: store.lookupMarkReadTargets,
		edit: func(context.Context, types.JID, string, string) (bool, string) {
			return true, "Message edited"
		},
		revoke: func(context.Context, types.JID, string) (bool, string) {
			return true, "Message revoked"
		},
		markRead: func(context.Context, []types.MessageID, time.Time, types.JID, types.JID) error {
			return nil
		},
		store:     store,
		lifecycle: newLifecycleLogger(&strings.Builder{}),
	}
	enabledMux := http.NewServeMux()
	registerRESTRoutesWithReactions(enabledMux, sendText, reactions, media, groupInfo, profilePicture, actions)
	baseURL := startCrossLanguageServer(t, enabledMux)
	startupURL := startCrossLanguageServer(t, http.NewServeMux())
	var mediaEnvMu sync.Mutex
	disabledMedia := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mediaEnvMu.Lock()
		defer mediaEnvMu.Unlock()
		for _, name := range []string{"WHATSAPP_MCP_ENABLE_MEDIA_DOWNLOAD", "WHATSAPP_MCP_ENABLE_MEDIA_SEND"} {
			previous, had := os.LookupEnv(name)
			_ = os.Unsetenv(name)
			defer func() {
				if had {
					_ = os.Setenv(name, previous)
				}
			}()
		}
		enabledMux.ServeHTTP(w, r)
	})
	disabledMux := http.NewServeMux()
	disabledMux.Handle("/", disabledMedia)
	disabledURL := startCrossLanguageServer(t, disabledMux)

	manifest := crossLanguageManifest{
		BaseURL:              baseURL,
		StartupBaseURL:       startupURL,
		DisabledBaseURL:      disabledURL,
		Token:                token,
		DataDir:              dataDir,
		OwnJID:               ownJID,
		DirectChat:           directChat,
		GroupChat:            groupChat,
		GroupAuthor:          groupAuthor,
		DirectName:           directName,
		GroupName:            groupName,
		DirectTargetID:       directTargetID,
		DirectTargetContent:  directContent,
		GroupTargetID:        groupTargetID,
		GroupContent:         groupContent,
		EditedID:             editedID,
		EditedContent:        editedContent,
		RevokedID:            revokedID,
		RevokedPlaceholder:   revokedMessageContent,
		MediaID:              mediaID,
		MediaContent:         mediaContent,
		MediaPath:            mediaPath,
		AudioPath:            audioPath,
		MediaDownload:        mediaDownload,
		LatestID:             latestID,
		LatestContent:        latestContent,
		MissingID:            missingID,
		FailureRecipient:     failureRecipient,
		GroupInfoName:        groupInfoName,
		GroupInfoTopic:       groupInfoTopic,
		GroupInfoOwnerJID:    ownJID,
		GroupInfoCreatedAt:   groupInfoCreated,
		GroupInfoAdminJID:    groupAuthor,
		GroupInfoSuperAdmin:  groupInfoSuper,
		GroupInfoCount:       2,
		ProfilePictureID:     profileID,
		ProfilePictureType:   "preview",
		ProfilePictureDirect: profileDirect,
		ActionEditID:         actionEditID,
		ActionEditBefore:     actionEditBefore,
		ActionEditAfter:      actionEditAfter,
		ActionRevokeID:       actionRevokeID,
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
	plainKeyedCaptures := 0
	failureKeyedCaptures := 0
	conflictCaptures := 0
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
		conversation := message.GetConversation()
		switch {
		case conversation == "Cross-language outgoing text" && captured.recipient == directChat:
			plainSeen = true
			plainKeyedCaptures++
		case conversation == "Fake transport failure probe" && captured.recipient == failureRecipient:
			failureKeyedCaptures++
		case conversation == "Idempotency conflict probe":
			conflictCaptures++
		}
	}
	if !plainSeen || !quoteSeen {
		t.Fatalf("captured text sends: plain=%v quote=%v, want both", plainSeen, quoteSeen)
	}
	if plainKeyedCaptures != 1 {
		t.Fatalf("keyed plain text transport captures = %d, want exactly 1", plainKeyedCaptures)
	}
	if failureKeyedCaptures != 1 {
		t.Fatalf("keyed failure transport captures = %d, want exactly 1", failureKeyedCaptures)
	}
	if conflictCaptures != 0 {
		t.Fatalf("conflicting keyed payload transport captures = %d, want 0", conflictCaptures)
	}
	if len(uploadKinds) != 5 || uploadKinds[0] != whatsmeow.MediaImage ||
		uploadKinds[1] != whatsmeow.MediaAudio || uploadKinds[2] != whatsmeow.MediaImage ||
		uploadKinds[3] != whatsmeow.MediaImage || uploadKinds[4] != whatsmeow.MediaImage {
		t.Fatalf("media upload kinds = %v, want [image audio image image image]", uploadKinds)
	}
	if len(sentMedia) != 4 {
		t.Fatalf("media send count = %d, want 4", len(sentMedia))
	}
	if sentMedia[0].GetImageMessage() == nil {
		t.Fatalf("first media send is not an image")
	}
	if audio := sentMedia[1].GetAudioMessage(); audio == nil || !audio.GetPTT() {
		t.Fatalf("audio media send is not a voice note: %v", audio)
	}
	if got := sentMedia[2].GetImageMessage().GetCaption(); got != "Cross-language media caption" {
		t.Fatalf("captioned image media send caption = %q", got)
	}
	if got := sentMedia[3].GetImageMessage().GetCaption(); got != "Wave 4 captioned media FTS needle" {
		t.Fatalf("cross-feature captioned media send caption = %q", got)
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
