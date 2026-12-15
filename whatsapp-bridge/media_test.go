package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"go.mau.fi/whatsmeow"
	waProto "go.mau.fi/whatsmeow/binary/proto"
	"go.mau.fi/whatsmeow/types"
)

const mediaChat = "100@g.us"

func mediaFixtureStore(t *testing.T) *MessageStore {
	t.Helper()
	t.Setenv("WHATSAPP_MCP_DATA_DIR", t.TempDir())
	store, err := NewMessageStore(t.Context())
	if err != nil {
		t.Fatalf("NewMessageStore: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	return store
}

func seedMediaTarget(t *testing.T, store *MessageStore, id, content, mediaType, directPath, filename string) {
	t.Helper()
	err := store.StoreMessageWithDirectPath(t.Context(), id, mediaChat, "Fixture", "15551234567@s.whatsapp.net",
		content, time.Now().UTC(), false, mediaType, filename, "https://mmg.whatsapp.net/url",
		[]byte("media-key"), bytes.Repeat([]byte{0x11}, 32), bytes.Repeat([]byte{0x22}, 32), 10, directPath)
	if err != nil {
		t.Fatalf("StoreMessageWithDirectPath(%s): %v", id, err)
	}
}

func fakeMediaService(store *MessageStore) *mediaService {
	return &mediaService{
		store: store,
		download: func(_ context.Context, _ string, _, _, _ []byte, _ whatsmeow.MediaType, file *os.File) error {
			_, err := file.Write([]byte("downloaded-media"))
			return err
		},
		upload: func(_ context.Context, plaintext []byte, _ whatsmeow.MediaType) (whatsmeow.UploadResponse, error) {
			sum := sha256.Sum256(plaintext)
			return whatsmeow.UploadResponse{
				URL:           "https://mmg.whatsapp.net/uploaded",
				DirectPath:    "/v/t62/uploaded",
				MediaKey:      []byte("uploaded-key"),
				FileSHA256:    sum[:],
				FileEncSHA256: sum[:],
				FileLength:    uint64(len(plaintext)),
			}, nil
		},
		send: func(_ context.Context, _ types.JID, _ *waProto.Message, _ ...whatsmeow.SendRequestExtra) (whatsmeow.SendResponse, error) {
			return whatsmeow.SendResponse{ID: "MEDIA-SENT-ID", Timestamp: time.Now().UTC()}, nil
		},
	}
}

func mediaMux(t *testing.T, service *mediaService) *http.ServeMux {
	t.Helper()
	t.Setenv("WHATSAPP_MCP_BRIDGE_TOKEN", fixtureToken)
	t.Setenv("WHATSAPP_MCP_ALLOWED_RECIPIENTS", mediaChat)
	mux := http.NewServeMux()
	registerRESTRoutesWithReactions(mux, nil, nil, service)
	return mux
}

func postMediaJSON(t *testing.T, mux *http.ServeMux, route, body string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, route, strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+fixtureToken)
	res := httptest.NewRecorder()
	mux.ServeHTTP(res, req)
	return res
}

var pngFixture = []byte{
	0x89, 0x50, 0x4e, 0x47, 0x0d, 0x0a, 0x1a, 0x0a,
	0x00, 0x00, 0x00, 0x0d, 0x49, 0x48, 0x44, 0x52,
	0x00, 0x00, 0x00, 0x01, 0x00, 0x00, 0x00, 0x01,
	0x08, 0x06, 0x00, 0x00, 0x00, 0x1f, 0x15, 0xc4,
	0x89, 0x00, 0x00, 0x00, 0x0d, 0x49, 0x44, 0x41,
	0x54, 0x78, 0x9c, 0x63, 0x00, 0x01, 0x00, 0x00,
	0x05, 0x00, 0x01, 0x0d, 0x0a, 0x2d, 0xb4, 0x00,
	0x00, 0x00, 0x00, 0x49, 0x45, 0x4e, 0x44, 0xae,
	0x42, 0x60, 0x82,
}

func TestMediaDownloadRequiresAllowlistedChat(t *testing.T) {
	store := mediaFixtureStore(t)
	seedMediaTarget(t, store, "MEDIA-1", "caption", "image", "/v/t62.7118-24/fixture", "fixture.jpg")
	service := fakeMediaService(store)
	t.Setenv("WHATSAPP_MCP_ENABLE_MEDIA_DOWNLOAD", "1")
	t.Setenv("WHATSAPP_MCP_BRIDGE_TOKEN", fixtureToken)
	t.Setenv("WHATSAPP_MCP_ALLOWED_RECIPIENTS", "200@s.whatsapp.net")
	mux := http.NewServeMux()
	registerRESTRoutesWithReactions(mux, nil, nil, service)
	res := postMediaJSON(t, mux, "/api/download", `{"message_id":"MEDIA-1","chat_jid":"`+mediaChat+`"}`)
	if res.Code != http.StatusForbidden || !strings.Contains(res.Body.String(), "Recipient is not allowed") {
		t.Fatalf("disallowed download = %d %q", res.Code, res.Body.String())
	}
}

func TestMediaDownloadPolicyAndCache(t *testing.T) {
	store := mediaFixtureStore(t)
	seedMediaTarget(t, store, "MEDIA-1", "caption", "image", "/v/t62.7118-24/fixture", "../../evil.jpg")
	seedMediaTarget(t, store, "REVOKED-1", revokedMessageContent, "image", "/v/t62.7118-24/fixture", "fixture.jpg")
	service := fakeMediaService(store)

	t.Setenv("WHATSAPP_MCP_ENABLE_MEDIA_DOWNLOAD", "")
	mux := mediaMux(t, service)
	res := postMediaJSON(t, mux, "/api/download", `{"message_id":"MEDIA-1","chat_jid":"`+mediaChat+`"}`)
	if res.Code != http.StatusForbidden || !strings.Contains(res.Body.String(), "Media downloads are disabled") {
		t.Fatalf("disabled download = %d %q", res.Code, res.Body.String())
	}

	t.Setenv("WHATSAPP_MCP_ENABLE_MEDIA_DOWNLOAD", "1")
	res = postMediaJSON(t, mux, "/api/download", `{"message_id":"MISSING","chat_jid":"`+mediaChat+`"}`)
	if res.Code != http.StatusNotFound {
		t.Fatalf("missing target = %d %q", res.Code, res.Body.String())
	}
	res = postMediaJSON(t, mux, "/api/download", `{"message_id":"REVOKED-1","chat_jid":"`+mediaChat+`"}`)
	if res.Code != http.StatusConflict {
		t.Fatalf("revoked target = %d %q", res.Code, res.Body.String())
	}

	var gotDirectPath string
	service.download = func(_ context.Context, directPath string, _, _, _ []byte, _ whatsmeow.MediaType, file *os.File) error {
		gotDirectPath = directPath
		_, err := file.Write([]byte("downloaded-media"))
		return err
	}
	res = postMediaJSON(t, mux, "/api/download", `{"message_id":"MEDIA-1","chat_jid":"`+mediaChat+`"}`)
	if res.Code != http.StatusOK {
		t.Fatalf("download = %d %q", res.Code, res.Body.String())
	}
	if gotDirectPath != "/v/t62.7118-24/fixture" {
		t.Fatalf("direct path = %q", gotDirectPath)
	}
	body := res.Body.String()
	if !strings.Contains(body, `"success":true`) || !strings.Contains(body, `"filename":"evil.jpg"`) {
		t.Fatalf("download body = %s", body)
	}
	if strings.Contains(body, "..") {
		t.Fatalf("download path escaped: %s", body)
	}
}

func TestMediaDownloadRejectsOversizedTransfers(t *testing.T) {
	store := mediaFixtureStore(t)
	seedMediaTarget(t, store, "MEDIA-1", "caption", "image", "/v/t62.7118-24/fixture", "fixture.jpg")
	service := fakeMediaService(store)
	service.download = func(_ context.Context, _ string, _, _, _ []byte, _ whatsmeow.MediaType, file *os.File) error {
		_, err := file.Write(make([]byte, maxMediaDownloadBytes+1))
		return err
	}
	t.Setenv("WHATSAPP_MCP_ENABLE_MEDIA_DOWNLOAD", "1")
	mux := mediaMux(t, service)
	res := postMediaJSON(t, mux, "/api/download", `{"message_id":"MEDIA-1","chat_jid":"`+mediaChat+`"}`)
	if res.Code != http.StatusBadGateway {
		t.Fatalf("oversized download = %d %q", res.Code, res.Body.String())
	}
}

func TestMediaDownloadRejectsIneligibleMetadata(t *testing.T) {
	store := mediaFixtureStore(t)
	seedMediaTarget(t, store, "BAD-PATH", "caption", "image", "https://evil.example/x", "fixture.jpg")
	seedMediaTarget(t, store, "BAD-TYPE", "caption", "animation", "/v/t62/fixture", "fixture.bin")
	service := fakeMediaService(store)
	t.Setenv("WHATSAPP_MCP_ENABLE_MEDIA_DOWNLOAD", "1")
	mux := mediaMux(t, service)
	for _, id := range []string{"BAD-PATH", "BAD-TYPE"} {
		res := postMediaJSON(t, mux, "/api/download", `{"message_id":"`+id+`","chat_jid":"`+mediaChat+`"}`)
		if res.Code != http.StatusConflict {
			t.Fatalf("%s = %d %q", id, res.Code, res.Body.String())
		}
	}
}

func TestMediaDownloadSupportsSticker(t *testing.T) {
	store := mediaFixtureStore(t)
	seedMediaTarget(t, store, "STICKER-1", "caption", "sticker", "/v/t62/sticker", "fixture.webp")
	service := fakeMediaService(store)
	var downloadedType whatsmeow.MediaType
	service.download = func(_ context.Context, _ string, _, _, _ []byte, mediaType whatsmeow.MediaType, file *os.File) error {
		downloadedType = mediaType
		_, err := file.Write([]byte("sticker-bytes"))
		return err
	}
	t.Setenv("WHATSAPP_MCP_ENABLE_MEDIA_DOWNLOAD", "1")
	res := postMediaJSON(t, mediaMux(t, service), "/api/download", `{"message_id":"STICKER-1","chat_jid":"`+mediaChat+`"}`)
	if res.Code != http.StatusOK || !strings.Contains(res.Body.String(), `"filename":"fixture.webp"`) {
		t.Fatalf("sticker download = %d %q", res.Code, res.Body.String())
	}
	if downloadedType != whatsmeow.MediaImage {
		t.Fatalf("sticker SDK media type = %q, want %q", downloadedType, whatsmeow.MediaImage)
	}
}

func TestMediaDirectPathValidation(t *testing.T) {
	for _, path := range []string{"/v/t62.7118-24/fixture", "/v/t62/fixture?x=1"} {
		if !validMediaDirectPath(path) {
			t.Errorf("rejected %q", path)
		}
	}
	for _, path := range []string{"", "v/t62", "//host/x", "https://mmg.whatsapp.net/x", "/v/../x", "/v/ ./x", "/v/x\\y"} {
		if validMediaDirectPath(path) {
			t.Errorf("accepted %q", path)
		}
	}
}

func TestValidateMediaURLRejectsSSRFBypasses(t *testing.T) {
	for _, rawURL := range []string{
		"https://evil.com?@mmg.whatsapp.net/x",
		"https://user@mmg.whatsapp.net/x",
		"https://mmg.whatsapp.net:8443/x",
		"http://mmg.whatsapp.net/x",
		"https://pps.whatsapp.net/v/t62/profile",
	} {
		if err := validateMediaURL(rawURL); err == nil {
			t.Errorf("accepted bypass URL %q", rawURL)
		}
	}
	for _, rawURL := range []string{
		"https://mmg.whatsapp.net/x",
		"https://mmg.whatsapp.net:443/x",
		"https://media-sg1.cdn.whatsapp.net/x",
	} {
		if err := validateMediaURL(rawURL); err != nil {
			t.Errorf("rejected valid URL %q: %v", rawURL, err)
		}
	}
}

func TestMediaSendPolicy(t *testing.T) {
	store := mediaFixtureStore(t)
	sendDir := t.TempDir()
	service := fakeMediaService(store)
	t.Setenv("WHATSAPP_MCP_ENABLE_MEDIA_SEND", "")
	t.Setenv("WHATSAPP_MCP_MEDIA_SEND_DIR", sendDir)
	mux := mediaMux(t, service)

	uploadCalls, downloadCalls := 0, 0
	service.upload = func(context.Context, []byte, whatsmeow.MediaType) (whatsmeow.UploadResponse, error) {
		uploadCalls++
		return whatsmeow.UploadResponse{}, errors.New("must not upload")
	}
	service.download = func(context.Context, string, []byte, []byte, []byte, whatsmeow.MediaType, *os.File) error {
		downloadCalls++
		return nil
	}
	res := postMediaJSON(t, mux, "/api/send", `{"recipient":"`+mediaChat+`","media_path":"photo.png"}`)
	if res.Code != http.StatusForbidden || uploadCalls != 0 || !strings.Contains(res.Body.String(), "Media sending is disabled") {
		t.Fatalf("disabled media send = %d uploads=%d %q", res.Code, uploadCalls, res.Body.String())
	}
	res = postMediaJSON(t, mux, "/api/send", `{"recipient":"999@s.whatsapp.net","media_path":"photo.png"}`)
	if res.Code != http.StatusForbidden || !strings.Contains(res.Body.String(), "Media sending is disabled") {
		t.Fatalf("disabled media send to disallowed recipient = %d %q", res.Code, res.Body.String())
	}

	t.Setenv("WHATSAPP_MCP_ENABLE_MEDIA_SEND", "1")
	if err := os.WriteFile(filepath.Join(sendDir, "photo.png"), pngFixture, 0600); err != nil {
		t.Fatal(err)
	}
	// The send path never uses the download callback.
	if downloadCalls != 0 {
		t.Fatal("download callback ran during send")
	}
	res = postMediaJSON(t, mux, "/api/send", `{"recipient":"999@s.whatsapp.net","media_path":"photo.png"}`)
	if res.Code != http.StatusForbidden || !strings.Contains(res.Body.String(), "Recipient is not allowed") {
		t.Fatalf("enabled media send to disallowed recipient = %d %q", res.Code, res.Body.String())
	}
	res = postMediaJSON(t, mux, "/api/send", `{"recipient":"`+mediaChat+`","media_path":"photo.png","reply_to_message_id":"MEDIA-1"}`)
	if res.Code != http.StatusBadRequest || !strings.Contains(res.Body.String(), "Quoted replies are not supported for media sends") {
		t.Fatalf("quoted media send = %d %q", res.Code, res.Body.String())
	}
	for _, tc := range []struct {
		name, path, mediaType string
		status                int
	}{
		{"traversal", "../photo.png", "", http.StatusBadRequest},
		{"absolute", filepath.Join(sendDir, "photo.png"), "", http.StatusBadRequest},
		{"missing", "missing.png", "", http.StatusBadRequest},
		{"wrong mime", "fake.png", "", http.StatusBadRequest},
		{"invalid audio", "voice.ogg", "audio", http.StatusBadRequest},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body := `{"recipient":"` + mediaChat + `","media_path":"` + tc.path + `"`
			if tc.mediaType != "" {
				body += `,"media_type":"` + tc.mediaType + `"`
			}
			body += "}"
			res := postMediaJSON(t, mux, "/api/send", body)
			if res.Code != tc.status {
				t.Fatalf("status = %d, want %d: %s", res.Code, tc.status, res.Body.String())
			}
		})
	}
	if err := os.WriteFile(filepath.Join(sendDir, "fake.png"), []byte("not an image"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(sendDir, "voice.ogg"), []byte("not ogg"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(sendDir, "photo.png"), filepath.Join(sendDir, "link.png")); err != nil {
		t.Fatal(err)
	}
	res = postMediaJSON(t, mux, "/api/send", `{"recipient":"`+mediaChat+`","media_path":"link.png"}`)
	if res.Code != http.StatusBadRequest {
		t.Fatalf("symlink = %d %q", res.Code, res.Body.String())
	}
	if uploadCalls != 0 {
		t.Fatalf("invalid media reached upload %d times", uploadCalls)
	}
}

func TestMediaSendMirrorsImageAndAudio(t *testing.T) {
	store := mediaFixtureStore(t)
	sendDir := t.TempDir()
	service := fakeMediaService(store)
	t.Setenv("WHATSAPP_MCP_ENABLE_MEDIA_SEND", "1")
	t.Setenv("WHATSAPP_MCP_MEDIA_SEND_DIR", sendDir)
	mux := mediaMux(t, service)

	if err := os.WriteFile(filepath.Join(sendDir, "photo.png"), pngFixture, 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(sendDir, "voice.ogg"), append([]byte("OggS\x00"), bytes.Repeat([]byte{1}, 32)...), 0600); err != nil {
		t.Fatal(err)
	}

	var uploadedTypes []whatsmeow.MediaType
	var sent []*waProto.Message
	sentID := 0
	service.upload = func(_ context.Context, plaintext []byte, kind whatsmeow.MediaType) (whatsmeow.UploadResponse, error) {
		uploadedTypes = append(uploadedTypes, kind)
		return whatsmeow.UploadResponse{
			URL: "https://mmg.whatsapp.net/uploaded", DirectPath: "/v/t62/uploaded",
			MediaKey: []byte("key"), FileSHA256: []byte("sha"), FileEncSHA256: []byte("enc"),
			FileLength: uint64(len(plaintext)),
		}, nil
	}
	service.send = func(_ context.Context, to types.JID, msg *waProto.Message, _ ...whatsmeow.SendRequestExtra) (whatsmeow.SendResponse, error) {
		sent = append(sent, msg)
		sentID++
		return whatsmeow.SendResponse{ID: types.MessageID("MEDIA-" + strconv.Itoa(sentID)), Timestamp: time.Now().UTC()}, nil
	}

	res := postMediaJSON(t, mux, "/api/send", `{"recipient":"`+mediaChat+`","media_path":"photo.png","message":"Look"}`)
	if res.Code != http.StatusOK || !strings.Contains(res.Body.String(), `"success":true`) {
		t.Fatalf("image send = %d %q", res.Code, res.Body.String())
	}
	res = postMediaJSON(t, mux, "/api/send", `{"recipient":"`+mediaChat+`","media_path":"voice.ogg","media_type":"audio"}`)
	if res.Code != http.StatusOK || !strings.Contains(res.Body.String(), `"success":true`) {
		t.Fatalf("audio send = %d %q", res.Code, res.Body.String())
	}
	if len(uploadedTypes) != 2 || uploadedTypes[0] != whatsmeow.MediaImage || uploadedTypes[1] != whatsmeow.MediaAudio {
		t.Fatalf("upload types = %v", uploadedTypes)
	}
	if len(sent) != 2 || sent[0].GetImageMessage().GetCaption() != "Look" || sent[1].GetAudioMessage() == nil {
		t.Fatalf("sent messages = %v", sent)
	}
	if !sent[1].GetAudioMessage().GetPTT() {
		t.Fatal("audio message was not marked as a voice note")
	}

	var mediaType, directPath string
	var fileLength int64
	if err := store.db.QueryRow(`SELECT media_type, direct_path, file_length FROM messages WHERE id = ? AND chat_jid = ?`,
		"MEDIA-2", mediaChat).Scan(&mediaType, &directPath, &fileLength); err != nil {
		t.Fatal(err)
	}
	if directPath != "/v/t62/uploaded" || mediaType != "audio" || fileLength != int64(len("OggS\x00")+32) {
		t.Fatalf("mirror row = %q %q %d", mediaType, directPath, fileLength)
	}
}

func TestMediaSendAttachesCaptionsAndPersists(t *testing.T) {
	store := mediaFixtureStore(t)
	sendDir := t.TempDir()
	service := fakeMediaService(store)
	t.Setenv("WHATSAPP_MCP_ENABLE_MEDIA_SEND", "1")
	t.Setenv("WHATSAPP_MCP_MEDIA_SEND_DIR", sendDir)
	mux := mediaMux(t, service)
	files := map[string][]byte{
		"photo.png": pngFixture,
		"clip.mp4":  append([]byte("\x00\x00\x00\x18ftypmp42"), bytes.Repeat([]byte{2}, 32)...),
		"note.pdf":  []byte("%PDF-1.4 fixture"),
	}
	for name, data := range files {
		if err := os.WriteFile(filepath.Join(sendDir, name), data, 0600); err != nil {
			t.Fatal(err)
		}
	}
	var sent []*waProto.Message
	sentID := 0
	service.send = func(_ context.Context, _ types.JID, msg *waProto.Message, _ ...whatsmeow.SendRequestExtra) (whatsmeow.SendResponse, error) {
		sent = append(sent, msg)
		sentID++
		return whatsmeow.SendResponse{ID: types.MessageID("CAPTION-" + strconv.Itoa(sentID)), Timestamp: time.Now().UTC()}, nil
	}
	for _, tc := range []struct{ file, caption string }{
		{"photo.png", "image caption"},
		{"clip.mp4", "video caption"},
		{"note.pdf", "document caption"},
	} {
		res := postMediaJSON(t, mux, "/api/send", `{"recipient":"`+mediaChat+`","media_path":"`+tc.file+`","caption":"`+tc.caption+`"}`)
		if res.Code != http.StatusOK {
			t.Fatalf("%s send = %d %q", tc.file, res.Code, res.Body.String())
		}
	}
	if len(sent) != 3 || sent[0].GetImageMessage().GetCaption() != "image caption" ||
		sent[1].GetVideoMessage().GetCaption() != "video caption" ||
		sent[2].GetDocumentMessage().GetCaption() != "document caption" {
		t.Fatalf("outbound captions = %v", sent)
	}
	for id, want := range map[string]string{"CAPTION-1": "image caption", "CAPTION-2": "video caption", "CAPTION-3": "document caption"} {
		var content string
		if err := store.db.QueryRow(`SELECT content FROM messages WHERE id = ? AND chat_jid = ?`, id, mediaChat).Scan(&content); err != nil {
			t.Fatal(err)
		}
		if content != want {
			t.Errorf("stored content for %s = %q, want %q", id, content, want)
		}
	}
}

func TestMediaSendRejectsInvalidCaptions(t *testing.T) {
	store := mediaFixtureStore(t)
	sendDir := t.TempDir()
	service := fakeMediaService(store)
	t.Setenv("WHATSAPP_MCP_ENABLE_MEDIA_SEND", "1")
	t.Setenv("WHATSAPP_MCP_ENABLE_TEXT_SEND", "1")
	t.Setenv("WHATSAPP_MCP_MEDIA_SEND_DIR", sendDir)
	mux := mediaMux(t, service)
	if err := os.WriteFile(filepath.Join(sendDir, "photo.png"), pngFixture, 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(sendDir, "voice.ogg"), append([]byte("OggS\x00"), bytes.Repeat([]byte{1}, 32)...), 0600); err != nil {
		t.Fatal(err)
	}
	uploads := 0
	service.upload = func(context.Context, []byte, whatsmeow.MediaType) (whatsmeow.UploadResponse, error) {
		uploads++
		return whatsmeow.UploadResponse{}, errors.New("must not upload")
	}
	for _, tc := range []struct{ name, body string }{
		{"caption without media", `{"recipient":"` + mediaChat + `","caption":"orphan"}`},
		{"control character", `{"recipient":"` + mediaChat + `","media_path":"photo.png","caption":"bad\u0001caption"}`},
		{"oversized caption", `{"recipient":"` + mediaChat + `","media_path":"photo.png","caption":"` + strings.Repeat("a", maxMediaCaptionRunes+1) + `"}`},
		{"audio caption", `{"recipient":"` + mediaChat + `","media_path":"voice.ogg","media_type":"audio","caption":"no audio captions"}`},
		{"legacy message on audio", `{"recipient":"` + mediaChat + `","media_path":"voice.ogg","media_type":"audio","message":"no audio captions"}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			res := postMediaJSON(t, mux, "/api/send", tc.body)
			if res.Code != http.StatusBadRequest {
				t.Fatalf("status = %d, want 400: %s", res.Code, res.Body.String())
			}
		})
	}
	if uploads != 0 {
		t.Fatalf("invalid captions reached upload %d times", uploads)
	}
	valid := fakeMediaService(store)
	service.upload = valid.upload
	res := postMediaJSON(t, mux, "/api/send", `{"recipient":"`+mediaChat+`","media_path":"photo.png","caption":"line one\nline two\ttab"}`)
	if res.Code != http.StatusOK {
		t.Fatalf("allowed whitespace caption = %d %q", res.Code, res.Body.String())
	}
}

func TestMediaHTTPTransportBoundsAndHosts(t *testing.T) {
	calls := 0
	client := mediaHTTPClient(&http.Transport{})
	client.Transport = mediaTransport{base: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		calls++
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(strings.Repeat("x", maxMediaDownloadBytes+1)))}, nil
	})}

	req, _ := http.NewRequest(http.MethodGet, "https://mmg.whatsapp.net/v/t62/fixture", nil)
	res, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_, err = io.ReadAll(res.Body)
	_ = res.Body.Close()
	if !errors.Is(err, errMediaWireLimit) {
		t.Fatalf("oversized body error = %v", err)
	}

	bad, _ := http.NewRequest(http.MethodGet, "https://evil.example/v/fixture", nil)
	if _, err := client.Do(bad); err == nil {
		t.Fatal("non-WhatsApp media host was accepted")
	}
	if calls != 1 {
		t.Fatalf("transport calls = %d", calls)
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (fn roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return fn(r) }

func TestMediaFilenameSanitizer(t *testing.T) {
	if got := sanitizeMediaFilename("", "sticker"); got != "sticker.webp" {
		t.Errorf("sticker fallback = %q, want sticker.webp", got)
	}
	for _, tc := range []struct{ in, want string }{
		{"../../evil.jpg", "evil.jpg"},
		{"photo?.png", "photo.png"},
		{".", "image.jpg"},
		{"", "image.jpg"},
		{strings.Repeat("a", 200) + ".jpg", strings.Repeat("a", 116) + ".jpg"},
	} {
		if got := sanitizeMediaFilename(tc.in, "image"); got != tc.want {
			t.Errorf("sanitize(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestMediaHTTPRejectsRedirect(t *testing.T) {
	client := mediaHTTPClient(&http.Transport{})
	req, _ := http.NewRequest(http.MethodGet, "https://mmg.whatsapp.net/x", nil)
	if err := client.CheckRedirect(req, nil); err == nil {
		t.Fatal("redirects must be refused")
	}
}

func TestMediaRootsRejectSymlinks(t *testing.T) {
	realData := t.TempDir()
	linkedData := filepath.Join(t.TempDir(), "linked-data")
	if err := os.Symlink(realData, linkedData); err != nil {
		t.Fatal(err)
	}
	t.Setenv("WHATSAPP_MCP_DATA_DIR", linkedData)
	if _, err := mediaDataDir(); err == nil {
		t.Fatal("mediaDataDir accepted a symlinked data root")
	}

	realSend := t.TempDir()
	linkedSend := filepath.Join(t.TempDir(), "linked-send")
	if err := os.Symlink(realSend, linkedSend); err != nil {
		t.Fatal(err)
	}
	t.Setenv("WHATSAPP_MCP_ENABLE_MEDIA_SEND", "1")
	t.Setenv("WHATSAPP_MCP_MEDIA_SEND_DIR", linkedSend)
	if _, err := mediaSendEnabled(); err == nil {
		t.Fatal("mediaSendEnabled accepted a symlinked send root")
	}
}
