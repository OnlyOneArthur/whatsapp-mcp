package main

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"strings"
	"time"
	"unicode/utf8"

	"go.mau.fi/whatsmeow"
	waProto "go.mau.fi/whatsmeow/binary/proto"
	waE2E "go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/types"
	"google.golang.org/protobuf/proto"
)

const (
	maxMediaDownloadBytes = 25 * 1024 * 1024
	maxMediaSendBytes     = 16 * 1024 * 1024
	maxMediaPathBytes     = 4096
	maxMediaFilenameBytes = 120
	maxMediaCaptionRunes  = 1024
	maxMediaCaptionBytes  = 4096
	mediaCacheDirName     = "media"
)

var (
	errMediaWireLimit        = errors.New("media wire byte limit exceeded")
	errMediaTargetNotFound   = errors.New("media target not found")
	errMediaTargetIneligible = errors.New("media target is not eligible")
)

// DownloadMediaRequest identifies one stored media message.
type DownloadMediaRequest struct {
	ChatJID   string `json:"chat_jid"`
	MessageID string `json:"message_id"`
}

// DownloadMediaResponse is returned by POST /api/download. Path is absolute
// within this process's private media cache.
type DownloadMediaResponse struct {
	Success  bool   `json:"success"`
	Message  string `json:"message"`
	Filename string `json:"filename,omitempty"`
	Path     string `json:"path,omitempty"`
}

// mediaDownloadFunc is the transport seam for downloading one message's media.
// The file is opened exclusively beneath the private cache root; tests replace
// this callback with a fake transport.
type mediaDownloadFunc func(ctx context.Context, directPath string, mediaKey, fileSHA256, fileEncSHA256 []byte, mediaType whatsmeow.MediaType, file *os.File) error

// mediaUploadFunc is the upload seam. Production wraps whatsmeow.Client.Upload.
type mediaUploadFunc func(ctx context.Context, plaintext []byte, appInfo whatsmeow.MediaType) (whatsmeow.UploadResponse, error)

// mediaService carries the persisted lookup and injectable transport callbacks
// for the opt-in media download and send paths.
type mediaService struct {
	store     *MessageStore
	own       *accountIdentity
	lifecycle *slog.Logger
	download  mediaDownloadFunc
	upload    mediaUploadFunc
	send      sendMessageFunc
}

func mediaServiceFor(client *whatsmeow.Client, messageStore *MessageStore, own *accountIdentity, lifecycle *slog.Logger) *mediaService {
	return &mediaService{
		store:     messageStore,
		own:       own,
		lifecycle: lifecycle,
		download: func(ctx context.Context, directPath string, mediaKey, fileSHA256, fileEncSHA256 []byte, mediaType whatsmeow.MediaType, file *os.File) error {
			return client.DownloadMediaWithPathToFile(ctx, directPath, fileEncSHA256, fileSHA256, mediaKey, mediaType, "", false, file)
		},
		upload: func(ctx context.Context, plaintext []byte, appInfo whatsmeow.MediaType) (whatsmeow.UploadResponse, error) {
			return client.Upload(ctx, plaintext, appInfo)
		},
		send: func(ctx context.Context, to types.JID, msg *waProto.Message, extra ...whatsmeow.SendRequestExtra) (whatsmeow.SendResponse, error) {
			return client.SendMessage(ctx, to, msg, extra...)
		},
	}
}

// mediaTypeForDownload maps stored media_type strings to pinned SDK constants.
func mediaTypeForDownload(mediaType string) (whatsmeow.MediaType, bool) {
	switch strings.ToLower(strings.TrimSpace(mediaType)) {
	case "image":
		return whatsmeow.MediaImage, true
	case "video":
		return whatsmeow.MediaVideo, true
	case "audio":
		return whatsmeow.MediaAudio, true
	case "document":
		return whatsmeow.MediaDocument, true
	case "sticker":
		// whatsmeow maps StickerMessage to MediaImage; the stored type remains
		// sticker so policy and search can distinguish it.
		return whatsmeow.MediaImage, true
	default:
		return "", false
	}
}

// validMediaDirectPath validates the persisted authoritative wire path before
// any network or filesystem use. It must be a root-relative path with no
// scheme, traversal, whitespace or control characters.
func validMediaDirectPath(directPath string) bool {
	if directPath == "" || len(directPath) > maxMediaPathBytes {
		return false
	}
	if !strings.HasPrefix(directPath, "/") || strings.HasPrefix(directPath, "//") {
		return false
	}
	if strings.Contains(directPath, "..") || strings.Contains(directPath, "://") {
		return false
	}
	for _, r := range directPath {
		if r <= 0x20 || r == 0x7f || r == '\\' {
			return false
		}
	}
	// Reject an explicit URI scheme prefix (e.g. https: or file:).
	if colon := strings.IndexByte(directPath, ':'); colon >= 0 {
		prefix := directPath[:colon]
		if prefix != "" && strings.Trim(prefix, "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789+.-") == "" {
			return false
		}
	}
	return true
}

var allowedMediaCDNHost = func(host string) bool {
	host = strings.ToLower(host)
	if host == "mmg.whatsapp.net" {
		return true
	}
	if !strings.HasSuffix(host, ".cdn.whatsapp.net") {
		return false
	}
	label := strings.TrimSuffix(host, ".cdn.whatsapp.net")
	if !strings.HasPrefix(label, "media") || label == "media" {
		return false
	}
	for _, r := range label[len("media"):] {
		if (r < 'a' || r > 'z') && (r < '0' || r > '9') && r != '-' {
			return false
		}
	}
	return true
}

func validateMediaURL(rawURL string) error {
	parsed, err := url.Parse(rawURL)
	if err != nil {
		return errors.New("invalid media URL")
	}
	if !strings.EqualFold(parsed.Scheme, "https") || parsed.Opaque != "" || parsed.User != nil {
		return errors.New("media URL must use HTTPS without credentials")
	}
	if port := parsed.Port(); port != "" && port != "443" {
		return errors.New("media URL must use the default HTTPS port")
	}
	if !allowedMediaCDNHost(parsed.Hostname()) {
		return errors.New("media host is not allowed")
	}
	return nil
}

// boundedMediaBody enforces the wire-byte cap without trusting Content-Length.
type boundedMediaBody struct {
	body      io.ReadCloser
	remaining int64
}

func (b *boundedMediaBody) Read(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	if b.remaining <= 0 {
		var probe [1]byte
		n, err := b.body.Read(probe[:])
		if n > 0 {
			return 0, errMediaWireLimit
		}
		return 0, err
	}
	if int64(len(p)) > b.remaining {
		p = p[:b.remaining]
	}
	n, err := b.body.Read(p)
	b.remaining -= int64(n)
	if err != nil {
		return n, err
	}
	if b.remaining == 0 {
		var probe [1]byte
		extra, probeErr := b.body.Read(probe[:])
		if extra > 0 {
			return n, errMediaWireLimit
		}
		if probeErr != nil {
			return n, probeErr
		}
	}
	return n, nil
}

func (b *boundedMediaBody) Close() error { return b.body.Close() }

type mediaTransport struct {
	base http.RoundTripper
}

func (t mediaTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if req == nil || req.URL == nil {
		return nil, errors.New("invalid media request")
	}
	if err := validateMediaURL(req.URL.String()); err != nil {
		return nil, err
	}
	base := t.base
	if base == nil {
		base = http.DefaultTransport
	}
	resp, err := base.RoundTrip(req)
	if err != nil {
		return nil, err
	}
	resp.Body = &boundedMediaBody{body: resp.Body, remaining: maxMediaDownloadBytes}
	resp.ContentLength = -1
	return resp, nil
}

// mediaHTTPClient is the production egress client. It only permits HTTPS to
// WhatsApp CDN hosts, refuses redirects, and caps streamed wire bytes.
func mediaHTTPClient(base *http.Transport) *http.Client {
	if base == nil {
		base = http.DefaultTransport.(*http.Transport).Clone()
	}
	return &http.Client{
		Transport: mediaTransport{base: base},
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return errors.New("media redirects are refused")
		},
	}
}

func configureMediaHTTPClient(client *whatsmeow.Client) {
	if client == nil {
		return
	}
	client.SetMediaHTTPClient(mediaHTTPClient(nil))
}

func mediaDataDir() (string, error) {
	dir := os.Getenv("WHATSAPP_MCP_DATA_DIR")
	if dir == "" {
		dir = "store"
		if _, err := os.Stat("go.mod"); errors.Is(err, os.ErrNotExist) {
			if _, err := os.Stat(filepath.Join("whatsapp-bridge", "go.mod")); err == nil {
				dir = filepath.Join("whatsapp-bridge", "store")
			}
		}
	} else if !filepath.IsAbs(dir) {
		return "", errors.New("WHATSAPP_MCP_DATA_DIR must be absolute")
	}
	abs, err := filepath.Abs(dir)
	if err != nil {
		return "", err
	}
	if info, err := os.Lstat(abs); err == nil {
		if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
			return "", errors.New("media data directory is unavailable")
		}
	} else if !os.IsNotExist(err) {
		return "", err
	}
	if err := os.MkdirAll(abs, 0700); err != nil {
		return "", err
	}
	info, err := os.Lstat(abs)
	if err != nil || !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return "", errors.New("media data directory is unavailable")
	}
	return abs, nil
}

func cacheChatHash(chatJID string) string {
	sum := sha256.Sum256([]byte(chatJID))
	return hex.EncodeToString(sum[:])[:16]
}

func cacheMessageHash(messageID string) string {
	sum := sha256.Sum256([]byte(messageID))
	return hex.EncodeToString(sum[:])[:16]
}

// sanitizeMediaFilename keeps a basename bounded and allowlisted. It never
// returns a path separator or traversal component.
func sanitizeMediaFilename(name, mediaType string) string {
	clean := strings.ReplaceAll(name, "\\", "/")
	clean = path.Base(clean)
	var b strings.Builder
	for _, r := range clean {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '.' || r == '_' || r == '-' {
			b.WriteRune(r)
		}
	}
	out := strings.Trim(b.String(), ".")
	if out == "" || out == "." || out == ".." {
		ext := "bin"
		switch strings.ToLower(strings.TrimSpace(mediaType)) {
		case "image":
			ext = "jpg"
		case "video":
			ext = "mp4"
		case "audio":
			ext = "ogg"
		case "document":
			ext = "bin"
		case "sticker":
			ext = "webp"
		}
		mt := sanitizeMediaSegment(mediaType, "media")
		if mt == "" || mt == "media" {
			mt = "media"
		}
		out = mt + "." + ext
	}
	if len(out) > maxMediaFilenameBytes {
		ext := path.Ext(out)
		if len(ext) > 16 {
			ext = ""
		}
		keep := maxMediaFilenameBytes - len(ext)
		if keep < 1 {
			keep = maxMediaFilenameBytes
			ext = ""
		}
		out = strings.TrimRight(out[:min(len(out), keep)], ".") + ext
	}
	if out == "" || out == "." || out == ".." {
		return "media.bin"
	}
	return out
}

func sanitizeMediaSegment(value, fallback string) string {
	if len(value) > maxMediaFilenameBytes {
		value = value[:maxMediaFilenameBytes]
	}
	var b strings.Builder
	for _, r := range value {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '.' || r == '_' || r == '-' {
			b.WriteRune(r)
		} else {
			b.WriteByte('_')
		}
	}
	out := strings.Trim(b.String(), ".")
	if out == "" || out == "." || out == ".." {
		return fallback
	}
	return out
}

func newMediaTempName() (string, error) {
	var random [8]byte
	if _, err := rand.Read(random[:]); err != nil {
		return "", err
	}
	return "." + hex.EncodeToString(random[:]) + ".tmp", nil
}

type mediaTarget struct {
	Content       string
	MediaType     string
	Filename      string
	DirectPath    string
	MediaKey      []byte
	FileSHA256    []byte
	FileEncSHA256 []byte
	FileLength    uint64
}

func (service *mediaService) lookupTarget(ctx context.Context, chatJID, messageID string) (mediaTarget, error) {
	if service == nil || service.store == nil || service.store.db == nil {
		return mediaTarget{}, fmt.Errorf("%w: store is unavailable", errMediaTargetIneligible)
	}
	var target mediaTarget
	var mediaType, filename, directPath sql.NullString
	var fileLength sql.NullInt64
	err := service.store.db.QueryRowContext(ctx,
		`SELECT COALESCE(content, ''), media_type, filename, direct_path, media_key, file_sha256, file_enc_sha256, file_length
		 FROM messages WHERE id = ? AND chat_jid = ?`, messageID, chatJID).
		Scan(&target.Content, &mediaType, &filename, &directPath, &target.MediaKey, &target.FileSHA256, &target.FileEncSHA256, &fileLength)
	if errors.Is(err, sql.ErrNoRows) {
		return mediaTarget{}, errMediaTargetNotFound
	}
	if err != nil {
		return mediaTarget{}, err
	}
	target.MediaType = mediaType.String
	target.Filename = filename.String
	target.DirectPath = directPath.String
	if fileLength.Valid && fileLength.Int64 > 0 {
		target.FileLength = uint64(fileLength.Int64)
	}
	if target.Content == revokedMessageContent {
		return mediaTarget{}, fmt.Errorf("%w: target message is revoked", errMediaTargetIneligible)
	}
	if strings.TrimSpace(target.MediaType) == "" || target.DirectPath == "" ||
		len(target.MediaKey) == 0 || len(target.FileSHA256) == 0 || len(target.FileEncSHA256) == 0 {
		return mediaTarget{}, fmt.Errorf("%w: media metadata is incomplete", errMediaTargetIneligible)
	}
	if !validMediaDirectPath(target.DirectPath) {
		return mediaTarget{}, fmt.Errorf("%w: media direct path is invalid", errMediaTargetIneligible)
	}
	if _, ok := mediaTypeForDownload(target.MediaType); !ok {
		return mediaTarget{}, fmt.Errorf("%w: media type is not supported", errMediaTargetIneligible)
	}
	return target, nil
}

func (service *mediaService) downloadMedia(ctx context.Context, req DownloadMediaRequest) (DownloadMediaResponse, int) {
	if service == nil || service.download == nil || service.store == nil {
		return DownloadMediaResponse{Success: false, Message: "Media downloads are disabled"}, http.StatusForbidden
	}
	target, err := service.lookupTarget(ctx, req.ChatJID, req.MessageID)
	switch {
	case errors.Is(err, errMediaTargetNotFound):
		return DownloadMediaResponse{Success: false, Message: "Message target not found"}, http.StatusNotFound
	case errors.Is(err, errMediaTargetIneligible):
		return DownloadMediaResponse{Success: false, Message: "Message target is not eligible"}, http.StatusConflict
	case err != nil:
		return DownloadMediaResponse{Success: false, Message: "Message target lookup failed"}, http.StatusInternalServerError
	}
	sdkType, _ := mediaTypeForDownload(target.MediaType)
	dataDir, err := mediaDataDir()
	if err != nil {
		emitMediaFailure(service.lifecycle)
		return DownloadMediaResponse{Success: false, Message: "Media download failed"}, http.StatusBadGateway
	}
	root, err := os.OpenRoot(dataDir)
	if err != nil {
		emitMediaFailure(service.lifecycle)
		return DownloadMediaResponse{Success: false, Message: "Media download failed"}, http.StatusBadGateway
	}
	defer root.Close()
	filename := sanitizeMediaFilename(target.Filename, target.MediaType)
	msgSeg := cacheMessageHash(req.MessageID)
	dirRel := path.Join(mediaCacheDirName, cacheChatHash(req.ChatJID), msgSeg)
	if err := root.MkdirAll(dirRel, 0700); err != nil {
		emitMediaFailure(service.lifecycle)
		return DownloadMediaResponse{Success: false, Message: "Media download failed"}, http.StatusBadGateway
	}
	finalRel := path.Join(dirRel, filename)
	tempName, err := newMediaTempName()
	if err != nil {
		emitMediaFailure(service.lifecycle)
		return DownloadMediaResponse{Success: false, Message: "Media download failed"}, http.StatusBadGateway
	}
	tempRel := path.Join(dirRel, tempName)
	file, err := root.OpenFile(tempRel, os.O_RDWR|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		emitMediaFailure(service.lifecycle)
		return DownloadMediaResponse{Success: false, Message: "Media download failed"}, http.StatusBadGateway
	}
	cleanupTemp := func() {
		_ = file.Close()
		_ = root.Remove(tempRel)
	}
	if err := service.download(ctx, target.DirectPath, target.MediaKey, target.FileSHA256, target.FileEncSHA256, sdkType, file); err != nil {
		cleanupTemp()
		emitMediaFailure(service.lifecycle)
		return DownloadMediaResponse{Success: false, Message: "Media download failed"}, http.StatusBadGateway
	}
	info, err := file.Stat()
	if err != nil || info.Size() == 0 || info.Size() > maxMediaDownloadBytes {
		cleanupTemp()
		emitMediaFailure(service.lifecycle)
		return DownloadMediaResponse{Success: false, Message: "Media download failed"}, http.StatusBadGateway
	}
	if err := file.Sync(); err != nil {
		cleanupTemp()
		emitMediaFailure(service.lifecycle)
		return DownloadMediaResponse{Success: false, Message: "Media download failed"}, http.StatusBadGateway
	}
	if err := file.Close(); err != nil {
		_ = root.Remove(tempRel)
		emitMediaFailure(service.lifecycle)
		return DownloadMediaResponse{Success: false, Message: "Media download failed"}, http.StatusBadGateway
	}
	if err := root.Rename(tempRel, finalRel); err != nil {
		_ = root.Remove(tempRel)
		emitMediaFailure(service.lifecycle)
		return DownloadMediaResponse{Success: false, Message: "Media download failed"}, http.StatusBadGateway
	}
	absPath := filepath.Join(dataDir, mediaCacheDirName, cacheChatHash(req.ChatJID), msgSeg, filename)
	return DownloadMediaResponse{Success: true, Message: "Media downloaded", Filename: filename, Path: absPath}, http.StatusOK
}

func mediaSendEnabled() (string, error) {
	if os.Getenv("WHATSAPP_MCP_ENABLE_MEDIA_SEND") != "1" {
		return "", errors.New("disabled")
	}
	dir := os.Getenv("WHATSAPP_MCP_MEDIA_SEND_DIR")
	if dir == "" || !filepath.IsAbs(dir) {
		return "", errors.New("disabled")
	}
	info, err := os.Lstat(dir)
	if err != nil || !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return "", errors.New("disabled")
	}
	return dir, nil
}

func validMediaSendRelativePath(p string) bool {
	if p == "" || len(p) > maxMediaPathBytes {
		return false
	}
	if strings.ContainsRune(p, 0) || strings.ContainsAny(p, "\\:") {
		return false
	}
	if filepath.IsAbs(p) || path.IsAbs(p) {
		return false
	}
	if filepath.VolumeName(p) != "" {
		return false
	}
	for _, r := range p {
		if r < 0x20 || r == 0x7f {
			return false
		}
	}
	clean := path.Clean(p)
	if clean != p || clean == "." || strings.HasPrefix(clean, "../") || clean == ".." {
		return false
	}
	for _, segment := range strings.Split(clean, "/") {
		if segment == "" || segment == "." || segment == ".." {
			return false
		}
	}
	return true
}

var mediaExtensionKinds = map[string]string{
	".jpg": "image", ".jpeg": "image", ".png": "image", ".webp": "image",
	".mp4": "video",
	".pdf": "document", ".txt": "document", ".csv": "document", ".json": "document", ".zip": "document", ".docx": "document", ".xlsx": "document",
	".ogg": "audio", ".opus": "audio",
}

func detectedMediaMIME(data []byte) string {
	ct := http.DetectContentType(data)
	if idx := strings.IndexByte(ct, ';'); idx >= 0 {
		ct = ct[:idx]
	}
	return strings.ToLower(strings.TrimSpace(ct))
}

func compatibleMediaMIME(ext, detected string) bool {
	switch ext {
	case ".jpg", ".jpeg":
		return detected == "image/jpeg"
	case ".png":
		return detected == "image/png"
	case ".webp":
		return detected == "image/webp"
	case ".mp4":
		return detected == "video/mp4"
	case ".pdf":
		return detected == "application/pdf"
	case ".txt", ".csv", ".json":
		return detected == "text/plain"
	case ".zip", ".docx", ".xlsx":
		return detected == "application/zip"
	case ".ogg", ".opus":
		return detected == "application/ogg" || detected == "audio/ogg"
	default:
		return false
	}
}

type mediaSendInput struct {
	Recipient string
	Message   string
	MediaPath string
	MediaType string
	Caption   string
}

// validateMediaCaption bounds user-supplied caption text and rejects control
// bytes that would make the stored row unsafe to render. Newlines and tabs are
// the only controls WhatsApp captions legitimately carry.
func validateMediaCaption(caption string) error {
	if !utf8.ValidString(caption) || len(caption) > maxMediaCaptionBytes || utf8.RuneCountInString(caption) > maxMediaCaptionRunes {
		return errors.New("invalid caption")
	}
	for _, r := range caption {
		if (r < 0x20 && r != '\n' && r != '\t') || r == 0x7f {
			return errors.New("invalid caption")
		}
	}
	return nil
}

func (service *mediaService) sendMedia(ctx context.Context, input mediaSendInput) (SendMessageResponse, int) {
	sendDir, err := mediaSendEnabled()
	if err != nil {
		return SendMessageResponse{Success: false, Message: "Media sending is disabled"}, http.StatusForbidden
	}
	if service == nil || service.upload == nil || service.send == nil || service.store == nil {
		return SendMessageResponse{Success: false, Message: "Media sending is disabled"}, http.StatusForbidden
	}
	if !validMediaSendRelativePath(input.MediaPath) {
		return SendMessageResponse{Success: false, Message: "Invalid media path"}, http.StatusBadRequest
	}
	root, err := os.OpenRoot(sendDir)
	if err != nil {
		return SendMessageResponse{Success: false, Message: "Invalid media path"}, http.StatusBadRequest
	}
	defer root.Close()
	info, err := root.Lstat(input.MediaPath)
	if err != nil || info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
		return SendMessageResponse{Success: false, Message: "Invalid media path"}, http.StatusBadRequest
	}
	if info.Size() == 0 {
		return SendMessageResponse{Success: false, Message: "Media file is empty"}, http.StatusBadRequest
	}
	if info.Size() > maxMediaSendBytes {
		return SendMessageResponse{Success: false, Message: "Media file is too large"}, http.StatusRequestEntityTooLarge
	}
	file, err := root.Open(input.MediaPath)
	if err != nil {
		return SendMessageResponse{Success: false, Message: "Invalid media path"}, http.StatusBadRequest
	}
	openedInfo, err := file.Stat()
	if err != nil || !openedInfo.Mode().IsRegular() || !os.SameFile(info, openedInfo) {
		_ = file.Close()
		return SendMessageResponse{Success: false, Message: "Invalid media path"}, http.StatusBadRequest
	}
	data, err := io.ReadAll(io.LimitReader(file, maxMediaSendBytes+1))
	closeErr := file.Close()
	if err != nil || closeErr != nil {
		return SendMessageResponse{Success: false, Message: "Media read failed"}, http.StatusBadRequest
	}
	if len(data) == 0 {
		return SendMessageResponse{Success: false, Message: "Media file is empty"}, http.StatusBadRequest
	}
	if len(data) > maxMediaSendBytes {
		return SendMessageResponse{Success: false, Message: "Media file is too large"}, http.StatusRequestEntityTooLarge
	}

	base := path.Base(input.MediaPath)
	ext := strings.ToLower(path.Ext(base))
	kind, ok := mediaExtensionKinds[ext]
	if !ok || !compatibleMediaMIME(ext, detectedMediaMIME(data)) {
		return SendMessageResponse{Success: false, Message: "Unsupported or invalid media file"}, http.StatusBadRequest
	}
	declared := strings.ToLower(strings.TrimSpace(input.MediaType))
	if declared != "" && declared != kind {
		return SendMessageResponse{Success: false, Message: "Invalid media type"}, http.StatusBadRequest
	}
	if (declared == "audio" || kind == "audio") && (len(data) < 4 || string(data[:4]) != "OggS") {
		return SendMessageResponse{Success: false, Message: "Invalid audio file"}, http.StatusBadRequest
	}
	caption := input.Caption
	if caption == "" {
		caption = input.Message
	}
	if caption != "" {
		if err := validateMediaCaption(caption); err != nil {
			return SendMessageResponse{Success: false, Message: "Invalid caption"}, http.StatusBadRequest
		}
		if kind == "audio" {
			return SendMessageResponse{Success: false, Message: "Captions are not supported for audio"}, http.StatusBadRequest
		}
	}
	base = sanitizeMediaFilename(base, kind)

	sdkType, ok := mediaTypeForDownload(kind)
	if !ok {
		return SendMessageResponse{Success: false, Message: "Unsupported media type"}, http.StatusBadRequest
	}
	recipientJID, err := types.ParseJID(input.Recipient)
	if err != nil {
		return SendMessageResponse{Success: false, Message: "Invalid recipient JID"}, http.StatusBadRequest
	}
	ctx, cancel := context.WithTimeout(ctx, sendRequestTimeout)
	defer cancel()
	uploadResp, err := service.upload(ctx, data, sdkType)
	if err != nil {
		emitSendFailure(service.lifecycle, err)
		return SendMessageResponse{Success: false, Message: "Media upload failed; delivery may be unknown"}, http.StatusBadGateway
	}
	message := buildOutboundMediaMessage(kind, ext, base, caption, uploadResp)
	sendResp, err := service.send(ctx, recipientJID, message)
	if err != nil {
		emitSendFailure(service.lifecycle, err)
		return SendMessageResponse{Success: false, Message: "WhatsApp send failed; delivery may be unknown"}, http.StatusBadGateway
	}
	messageID := string(sendResp.ID)
	if messageID != "" {
		sentAt := sendResp.Timestamp
		if sentAt.IsZero() {
			sentAt = time.Now().UTC()
		}
		sender := authorJID(types.JID{})
		if service.own != nil {
			sender = authorJID(service.own.Own(recipientJID))
		}
		persistCtx, cancelPersist := context.WithTimeout(context.WithoutCancel(ctx), mirrorStoreTimeout)
		defer cancelPersist()
		if err := service.store.StoreMessageWithDirectPath(persistCtx, messageID, recipientJID.ToNonAD().String(), "", sender, caption,
			sentAt, true, kind, base, uploadResp.URL, uploadResp.MediaKey, uploadResp.FileSHA256, uploadResp.FileEncSHA256, uploadResp.FileLength, uploadResp.DirectPath); err != nil {
			emitStoreFailure(service.lifecycle)
		}
	}
	return SendMessageResponse{Success: true, Message: "Media sent", MessageID: messageID}, http.StatusOK
}

func buildOutboundMediaMessage(kind, ext, filename, caption string, upload whatsmeow.UploadResponse) *waProto.Message {
	length := upload.FileLength
	switch kind {
	case "image":
		msg := &waE2E.ImageMessage{
			Mimetype:      proto.String(imageMIMEForExt(ext)),
			URL:           proto.String(upload.URL),
			DirectPath:    proto.String(upload.DirectPath),
			MediaKey:      upload.MediaKey,
			FileSHA256:    upload.FileSHA256,
			FileEncSHA256: upload.FileEncSHA256,
			FileLength:    proto.Uint64(length),
		}
		if caption != "" {
			msg.Caption = proto.String(caption)
		}
		return &waProto.Message{ImageMessage: msg}
	case "video":
		msg := &waE2E.VideoMessage{
			Mimetype:      proto.String("video/mp4"),
			URL:           proto.String(upload.URL),
			DirectPath:    proto.String(upload.DirectPath),
			MediaKey:      upload.MediaKey,
			FileSHA256:    upload.FileSHA256,
			FileEncSHA256: upload.FileEncSHA256,
			FileLength:    proto.Uint64(length),
		}
		if caption != "" {
			msg.Caption = proto.String(caption)
		}
		return &waProto.Message{VideoMessage: msg}
	case "audio":
		return &waProto.Message{AudioMessage: &waE2E.AudioMessage{
			Mimetype:      proto.String(audioMIMEForExt(ext)),
			URL:           proto.String(upload.URL),
			DirectPath:    proto.String(upload.DirectPath),
			MediaKey:      upload.MediaKey,
			FileSHA256:    upload.FileSHA256,
			FileEncSHA256: upload.FileEncSHA256,
			FileLength:    proto.Uint64(length),
			PTT:           proto.Bool(true),
		}}
	case "document":
		msg := &waE2E.DocumentMessage{
			Mimetype:      proto.String(documentMIMEForExt(ext)),
			FileName:      proto.String(filename),
			URL:           proto.String(upload.URL),
			DirectPath:    proto.String(upload.DirectPath),
			MediaKey:      upload.MediaKey,
			FileSHA256:    upload.FileSHA256,
			FileEncSHA256: upload.FileEncSHA256,
			FileLength:    proto.Uint64(length),
		}
		if caption != "" {
			msg.Caption = proto.String(caption)
		}
		return &waProto.Message{DocumentMessage: msg}
	default:
		return nil
	}
}

func imageMIMEForExt(ext string) string {
	switch ext {
	case ".png":
		return "image/png"
	case ".webp":
		return "image/webp"
	default:
		return "image/jpeg"
	}
}

func audioMIMEForExt(ext string) string {
	if ext == ".opus" {
		return "audio/opus"
	}
	return "audio/ogg"
}

func documentMIMEForExt(ext string) string {
	switch ext {
	case ".pdf":
		return "application/pdf"
	case ".txt":
		return "text/plain"
	case ".csv":
		return "text/csv"
	case ".json":
		return "application/json"
	case ".zip":
		return "application/zip"
	case ".docx":
		return "application/vnd.openxmlformats-officedocument.wordprocessingml.document"
	case ".xlsx":
		return "application/vnd.openxmlformats-officedocument.spreadsheetml.sheet"
	default:
		return "application/octet-stream"
	}
}

func emitMediaFailure(logger *slog.Logger) {
	if logger == nil {
		return
	}
	logger.Warn(eventMediaDownloadFailed, "reason", reasonMediaDownloadError)
}
