package main

import (
	"context"
	"crypto/subtle"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math/rand"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"reflect"
	"regexp"
	"strings"
	"sync"
	"syscall"
	"time"

	_ "github.com/mattn/go-sqlite3"

	"go.mau.fi/whatsmeow"
	waProto "go.mau.fi/whatsmeow/binary/proto"
	"go.mau.fi/whatsmeow/store/sqlstore"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
	waLog "go.mau.fi/whatsmeow/util/log"
)

// Message represents a chat message for our client
type Message struct {
	Time      time.Time
	Sender    string
	Content   string
	IsFromMe  bool
	MediaType string
	Filename  string
}

// Database handler for storing message history
type MessageStore struct {
	db *sql.DB
}

// maxStoreTimestampUnix bounds stored timestamps to the RFC3339/Python-safe
// UTC range 1970-01-01T00:00:01Z..9999-12-31T23:59:59Z.
const maxStoreTimestampUnix int64 = 253402300799

// storeDSN creates new stores privately without changing existing permissions.
func storeDSN(name string) (string, error) {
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
	if err := os.MkdirAll(dir, 0700); err != nil {
		return "", err
	}
	path, err := filepath.Abs(filepath.Join(dir, name))
	if err != nil {
		return "", err
	}
	file, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err == nil {
		if err := file.Close(); err != nil {
			return "", err
		}
	} else if !errors.Is(err, os.ErrExist) {
		return "", err
	}
	// Use a relative-style file URI for platform drive letters (SQLite accepts file:C:/...).
	uri := url.URL{Path: filepath.ToSlash(path), RawQuery: "mode=rw&_foreign_keys=on&_busy_timeout=5000"}
	return "file:" + uri.EscapedPath() + "?" + uri.RawQuery, nil
}

func NewMessageStore(ctx context.Context) (*MessageStore, error) {
	dsn, err := storeDSN("messages.db")
	if err != nil {
		return nil, err
	}
	db, err := sql.Open("sqlite3", dsn)
	if err != nil {
		return nil, fmt.Errorf("failed to open message database: %v", err)
	}

	if err := migrateMessages(ctx, db); err != nil {
		db.Close()
		return nil, fmt.Errorf("initialize message schema: %w", err)
	}
	return &MessageStore{db: db}, nil
}

func tableHasColumn(ctx context.Context, tx *sql.Tx, table, column string) (bool, error) {
	rows, err := tx.QueryContext(ctx, `PRAGMA table_info(`+table+`)`)
	if err != nil {
		return false, err
	}
	defer rows.Close()
	for rows.Next() {
		var cid int
		var name, typ string
		var notNull, pk int
		var defaultValue sql.NullString
		if err := rows.Scan(&cid, &name, &typ, &notNull, &defaultValue, &pk); err != nil {
			return false, err
		}
		if name == column {
			return true, nil
		}
	}
	if err := rows.Err(); err != nil {
		return false, err
	}
	return false, nil
}

func migrateMessages(ctx context.Context, db *sql.DB) error {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()

	var version int
	if err := tx.QueryRowContext(ctx, "PRAGMA user_version").Scan(&version); err != nil {
		return err
	}
	switch version {
	case 2:
		return nil
	case 1:
		hasDirectPath, err := tableHasColumn(ctx, tx, "messages", "direct_path")
		if err != nil {
			return err
		}
		if !hasDirectPath {
			if _, err := tx.ExecContext(ctx, `ALTER TABLE messages ADD COLUMN direct_path TEXT`); err != nil {
				return err
			}
		}
	case 0:
		// Adopt the existing schema without rewriting its rows.
		if _, err := tx.ExecContext(ctx, `
			CREATE TABLE IF NOT EXISTS chats (
				jid TEXT PRIMARY KEY,
				name TEXT,
				last_message_time TIMESTAMP
			);

			CREATE TABLE IF NOT EXISTS messages (
				id TEXT,
				chat_jid TEXT,
				sender TEXT,
				content TEXT,
				timestamp TIMESTAMP,
				is_from_me BOOLEAN,
				media_type TEXT,
				filename TEXT,
				url TEXT,
				media_key BLOB,
				file_sha256 BLOB,
				file_enc_sha256 BLOB,
				file_length INTEGER,
				direct_path TEXT,
				PRIMARY KEY (id, chat_jid),
				FOREIGN KEY (chat_jid) REFERENCES chats(jid)
			);
		`); err != nil {
			return err
		}
		hasDirectPath, err := tableHasColumn(ctx, tx, "messages", "direct_path")
		if err != nil {
			return err
		}
		if !hasDirectPath {
			if _, err := tx.ExecContext(ctx, `ALTER TABLE messages ADD COLUMN direct_path TEXT`); err != nil {
				return err
			}
		}
	default:
		return fmt.Errorf("unsupported message schema version %d", version)
	}
	if _, err := tx.ExecContext(ctx, "PRAGMA user_version = 2"); err != nil {
		return err
	}
	return tx.Commit()
}

// Close the database connection
func (store *MessageStore) Close() error {
	return store.db.Close()
}

// StoreMessage inserts a new message and advances its chat summary atomically.
func (store *MessageStore) StoreMessage(ctx context.Context, id, chatJID, chatName, sender, content string, timestamp time.Time, isFromMe bool,
	mediaType, filename, url string, mediaKey, fileSHA256, fileEncSHA256 []byte, fileLength uint64) error {
	return store.StoreMessageWithDirectPath(ctx, id, chatJID, chatName, sender, content, timestamp, isFromMe, mediaType, filename, url, mediaKey, fileSHA256, fileEncSHA256, fileLength, "")
}

// StoreMessageWithDirectPath inserts one message row including its evidential
// media direct path, which is required for safe opt-in media downloads.
func (store *MessageStore) StoreMessageWithDirectPath(ctx context.Context, id, chatJID, chatName, sender, content string, timestamp time.Time, isFromMe bool,
	mediaType, filename, url string, mediaKey, fileSHA256, fileEncSHA256 []byte, fileLength uint64, directPath string) error {
	if id == "" || chatJID == "" || timestamp.IsZero() || (content == "" && mediaType == "") {
		return nil
	}
	// Store one canonical instant: callers pass host-local times (history sync
	// uses time.Unix), and the server both renders and filters on this text.
	timestamp = timestamp.UTC()
	if unix := timestamp.Unix(); unix < 1 || unix > maxStoreTimestampUnix {
		return errors.New("message timestamp is outside the supported UTC range")
	}
	tx, err := store.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, `INSERT INTO chats (jid, name, last_message_time) VALUES (?, ?, ?)
		ON CONFLICT(jid) DO NOTHING`, chatJID, chatName, timestamp); err != nil {
		return err
	}
	result, err := tx.ExecContext(ctx, `INSERT INTO messages
		(id, chat_jid, sender, content, timestamp, is_from_me, media_type, filename, url, media_key, file_sha256, file_enc_sha256, file_length, direct_path)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(id, chat_jid) DO NOTHING`,
		id, chatJID, sender, content, timestamp, isFromMe, mediaType, filename, url, mediaKey, fileSHA256, fileEncSHA256, fileLength, directPath)
	if err != nil {
		return err
	}
	if inserted, err := result.RowsAffected(); err != nil || inserted == 0 {
		return err // Duplicate replay cannot change the summary or original row.
	}
	// Compare instants, not text: legacy messages use the bridge's local offset.
	if _, err := tx.ExecContext(ctx, `UPDATE chats SET
		name = COALESCE(NULLIF(name, ''), ?),
		last_message_time = CASE WHEN julianday(last_message_time) IS NULL OR julianday(last_message_time) < julianday(?)
			THEN ? ELSE last_message_time END
		WHERE jid = ?`, chatName, timestamp, timestamp, chatJID); err != nil {
		return err
	}
	return tx.Commit()
}

// unwrapDocumentWithCaption follows the one wrapper WhatsApp uses when a
// document carries a caption. View-once and ephemeral wrappers are deliberately
// left wrapped: unwrapping them would move private or disappearing content into
// the local store.
func unwrapDocumentWithCaption(msg *waProto.Message) *waProto.Message {
	if msg == nil {
		return nil
	}
	if wrapper := msg.GetDocumentWithCaptionMessage(); wrapper != nil {
		return wrapper.GetMessage()
	}
	return msg
}

// Extract text content from a message
func extractTextContent(msg *waProto.Message) string {
	msg = unwrapDocumentWithCaption(msg)
	if msg == nil {
		return ""
	}

	// Try to get text content
	if text := msg.GetConversation(); text != "" {
		return text
	} else if extendedText := msg.GetExtendedTextMessage(); extendedText != nil {
		return extendedText.GetText()
	}

	// Media captions are user text too; WhatsApp stores them beside the media.
	if img := msg.GetImageMessage(); img != nil && img.GetCaption() != "" {
		return img.GetCaption()
	}
	if vid := msg.GetVideoMessage(); vid != nil && vid.GetCaption() != "" {
		return vid.GetCaption()
	}
	if doc := msg.GetDocumentMessage(); doc != nil {
		return doc.GetCaption()
	}

	return ""
}

// SendMessageResponse represents the response for the send message API.
// MessageID is the SDK message id of a confirmed send; it is omitted on
// failure and when the SDK returns no id.
type SendMessageResponse struct {
	Success   bool   `json:"success"`
	Message   string `json:"message"`
	MessageID string `json:"message_id,omitempty"`
}

// SendMessageRequest represents the request body for the send message API
// ReplyToMessageID asks for a quoted reply to one row already stored in this
// chat; quoting text or an author supplied by the caller is never accepted.
type SendMessageRequest struct {
	Recipient        string `json:"recipient"`
	Message          string `json:"message"`
	MediaPath        string `json:"media_path,omitempty"`
	MediaType        string `json:"media_type,omitempty"`
	Caption          string `json:"caption,omitempty"`
	ReplyToMessageID string `json:"reply_to_message_id,omitempty"`
}

// ReactionRequest names one persisted message target by exact chat and id.
type ReactionRequest struct {
	ChatJID   string `json:"chat_jid"`
	MessageID string `json:"message_id"`
	Emoji     string `json:"emoji"`
}

// sendTextFunc is the text transport the REST layer depends on. A confirmed
// send returns the SDK message id so the caller can address the message later.
// replyToMessageID is empty for a plain message; a non-nil error carries the
// reason a send was refused before delivery.
type sendTextFunc func(ctx context.Context, recipient, text, replyToMessageID string) (bool, string, string, error)

// sendMessageFunc is the SDK send call, narrowed to what this process uses so
// the success path can be exercised without a socket.
type sendMessageFunc func(context.Context, types.JID, *waProto.Message, ...whatsmeow.SendRequestExtra) (whatsmeow.SendResponse, error)

// Function to send a WhatsApp message. A nil reply sends plain text; a
// resolved reply target quotes stored content, never caller-supplied text.
func sendWhatsAppMessage(ctx context.Context, client *whatsmeow.Client, messageStore *MessageStore, own *accountIdentity, recipientJID types.JID, message string, reply *replyTarget, lifecycle *slog.Logger) (bool, string, string) {
	if !client.IsConnected() {
		emitSendFailure(lifecycle, whatsmeow.ErrNotConnected)
		return false, "Not connected to WhatsApp", ""
	}

	msg := buildTextMessage(message, reply)
	return deliverTextMessage(ctx, client.SendMessage, messageStore, own, recipientJID, message, msg, lifecycle)
}

// deliverTextMessage confirms one text send and mirrors the result locally.
// The SDK is the source of truth for both the id and the send time; a local
// write failure is recorded but never turns a delivered message into an error.
func deliverTextMessage(ctx context.Context, send sendMessageFunc, messageStore *MessageStore, own *accountIdentity, recipientJID types.JID, text string, msg *waProto.Message, lifecycle *slog.Logger) (bool, string, string) {
	resp, err := send(ctx, recipientJID, msg)
	if err != nil {
		emitSendFailure(lifecycle, err)
		return false, "WhatsApp send failed; delivery may be unknown", ""
	}

	messageID := string(resp.ID)
	if messageID == "" {
		return true, "Message sent", ""
	}
	// No store means nothing to mirror; the confirmed id still belongs to the caller.
	if messageStore == nil {
		return true, "Message sent", messageID
	}
	sentAt := resp.Timestamp
	if sentAt.IsZero() {
		sentAt = time.Now().UTC()
	}
	// Own-sender resolution mirrors authorFromLiveMessage: the echoed message
	// must land on the same (id, chat_jid) row with the same sender.
	sender := authorJID(types.JID{})
	if own != nil {
		sender = authorJID(own.Own(recipientJID))
	}
	// A confirmed delivery must still be mirrored when the request context is
	// canceled or expires right after the SDK returns.
	persistCtx, cancelPersist := context.WithTimeout(context.WithoutCancel(ctx), mirrorStoreTimeout)
	defer cancelPersist()
	if err := messageStore.StoreMessage(persistCtx, messageID, recipientJID.ToNonAD().String(), "", sender, text, sentAt, true,
		"", "", "", nil, nil, nil, 0); err != nil {
		emitStoreFailure(lifecycle)
	}
	return true, "Message sent", messageID
}

// Extract media info from a message
func extractMediaInfo(msg *waProto.Message) (mediaType string, filename string, url string, mediaKey []byte, fileSHA256 []byte, fileEncSHA256 []byte, fileLength uint64, directPath string) {
	msg = unwrapDocumentWithCaption(msg)
	if msg == nil {
		return "", "", "", nil, nil, nil, 0, ""
	}

	// Check for image message
	if img := msg.GetImageMessage(); img != nil {
		return "image", "image_" + time.Now().Format("20060102_150405") + ".jpg",
			img.GetURL(), img.GetMediaKey(), img.GetFileSHA256(), img.GetFileEncSHA256(), img.GetFileLength(), img.GetDirectPath()
	}

	// Check for video message
	if vid := msg.GetVideoMessage(); vid != nil {
		return "video", "video_" + time.Now().Format("20060102_150405") + ".mp4",
			vid.GetURL(), vid.GetMediaKey(), vid.GetFileSHA256(), vid.GetFileEncSHA256(), vid.GetFileLength(), vid.GetDirectPath()
	}

	// Check for audio message
	if aud := msg.GetAudioMessage(); aud != nil {
		return "audio", "audio_" + time.Now().Format("20060102_150405") + ".ogg",
			aud.GetURL(), aud.GetMediaKey(), aud.GetFileSHA256(), aud.GetFileEncSHA256(), aud.GetFileLength(), aud.GetDirectPath()
	}

	// Stickers use the image key namespace at the SDK layer, but keep their own
	// stored media type so search and download policy can address them.
	if sticker := msg.GetStickerMessage(); sticker != nil {
		return "sticker", "sticker.webp",
			sticker.GetURL(), sticker.GetMediaKey(), sticker.GetFileSHA256(), sticker.GetFileEncSHA256(), sticker.GetFileLength(), sticker.GetDirectPath()
	}

	// Check for document message
	if doc := msg.GetDocumentMessage(); doc != nil {
		filename := doc.GetFileName()
		if filename == "" {
			filename = "document_" + time.Now().Format("20060102_150405")
		}
		return "document", filename,
			doc.GetURL(), doc.GetMediaKey(), doc.GetFileSHA256(), doc.GetFileEncSHA256(), doc.GetFileLength(), doc.GetDirectPath()
	}

	return "", "", "", nil, nil, nil, 0, ""
}

// Handle regular incoming messages with media support
func handleMessage(ctx context.Context, client *whatsmeow.Client, messageStore *MessageStore, own *accountIdentity, msg *events.Message, logger waLog.Logger) {
	// Save message to database
	chatJID := msg.Info.Chat.String()
	sender := authorFromLiveMessage(&msg.Info, own.Own(msg.Info.Chat))

	// Edits and revokes mutate one existing row in place; they never insert.
	// Bounded, non-destructive and chat/author scoped inside applyProtocolMessage.
	if protocolPayload(msg) != nil {
		if _, err := applyProtocolMessage(ctx, messageStore, own, msg); err != nil {
			logger.Warnf("Failed to apply message edit or revoke")
		}
		return
	}

	// Extract text content
	content := extractTextContent(msg.Message)

	// Extract media info
	mediaType, filename, url, mediaKey, fileSHA256, fileEncSHA256, fileLength, directPath := extractMediaInfo(msg.Message)

	// Skip if there's no content and no media before resolving chat names, so
	// unsupported events never trigger a GetGroupInfo lookup.
	if content == "" && mediaType == "" {
		return
	}

	// Get appropriate chat name (pass nil for conversation since we don't have one for regular messages).
	// The fallback name stays the sender's user part, as before this change.
	name := GetChatName(ctx, client, messageStore, msg.Info.Chat, chatJID, nil, msg.Info.Sender.User, logger)

	// Store message in database
	err := messageStore.StoreMessageWithDirectPath(
		ctx,
		msg.Info.ID,
		chatJID,
		name,
		sender,
		content,
		msg.Info.Timestamp,
		msg.Info.IsFromMe,
		mediaType,
		filename,
		url,
		mediaKey,
		fileSHA256,
		fileEncSHA256,
		fileLength,
		directPath,
	)

	if err != nil {
		logger.Warnf("Failed to store message")
	}
}

// Allow only exact phone-number and group JIDs until alias resolution is verified.
var textRecipientJID = regexp.MustCompile(`^(?:[0-9]+@s\.whatsapp\.net|[0-9]+(?:-[0-9]+)?@g\.us)$`)

func newRESTServer(port int, mux *http.ServeMux) *http.Server {
	mux.HandleFunc("/livez", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			w.Header().Set("Allow", "GET, HEAD")
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	})
	return &http.Server{
		Addr: fmt.Sprintf("127.0.0.1:%d", port), Handler: mux,
		ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 10 * time.Second,
		WriteTimeout: 30 * time.Second, IdleTimeout: 60 * time.Second,
	}
}

// decodeBoundedJSON applies the same body bounds as the text send path.
func decodeBoundedJSON(w http.ResponseWriter, r *http.Request, dst any) error {
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10))
	decoder.DisallowUnknownFields()
	err := decoder.Decode(dst)
	if err == nil {
		if trailing := decoder.Decode(new(json.RawMessage)); trailing != io.EOF {
			err = trailing
			if err == nil {
				err = errors.New("multiple JSON values")
			}
		}
	}
	return err
}

// registerRESTRoutesWithReactions registers the loopback surface for every
// optional service. A nil service leaves its routes closed.
func registerRESTRoutesWithReactions(mux *http.ServeMux, sendText sendTextFunc, reactions *reactionService, services ...any) {
	var media *mediaService
	var groupInfo *groupInfoService
	var profilePicture *profilePictureService
	var actions *actionService
	for _, service := range services {
		switch typed := service.(type) {
		case *mediaService:
			media = typed
		case *groupInfoService:
			groupInfo = typed
		case *profilePictureService:
			profilePicture = typed
		case *actionService:
			actions = typed
		}
	}
	token := os.Getenv("WHATSAPP_MCP_BRIDGE_TOKEN")
	_, tokenErr := hex.DecodeString(token)
	auth := []byte("Bearer " + token)
	enabled := os.Getenv("WHATSAPP_MCP_ENABLE_TEXT_SEND") == "1"
	allowed := make(map[string]bool)
	for _, entry := range strings.Split(os.Getenv("WHATSAPP_MCP_ALLOWED_RECIPIENTS"), ",") {
		jid := strings.TrimSpace(entry)
		if textRecipientJID.MatchString(jid) {
			allowed[jid] = true
		}
	}

	protect := func(handler http.HandlerFunc) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			values := r.Header.Values("Authorization")
			if len(token) != 64 || tokenErr != nil || len(values) != 1 || subtle.ConstantTimeCompare([]byte(values[0]), auth) != 1 {
				w.Header().Set("WWW-Authenticate", "Bearer")
				http.Error(w, "Authentication required", http.StatusUnauthorized)
				return
			}
			if r.Method != http.MethodPost {
				w.Header().Set("Allow", http.MethodPost)
				http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
				return
			}
			handler(w, r)
		}
	}
	mux.HandleFunc("/api/send", protect(func(w http.ResponseWriter, r *http.Request) {
		var req SendMessageRequest
		decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10))
		decoder.DisallowUnknownFields()
		err := decoder.Decode(&req)
		if err == nil {
			if trailing := decoder.Decode(new(json.RawMessage)); trailing != io.EOF {
				err = trailing
				if err == nil {
					err = errors.New("multiple JSON values")
				}
			}
		}
		if err != nil {
			var oversized *http.MaxBytesError
			if errors.As(err, &oversized) {
				http.Error(w, "Request too large", http.StatusRequestEntityTooLarge)
			} else {
				http.Error(w, "Invalid request format", http.StatusBadRequest)
			}
			return
		}
		if req.MediaPath != "" {
			if media == nil {
				http.Error(w, "Media sending is disabled", http.StatusForbidden)
				return
			}
			if _, err := mediaSendEnabled(); err != nil {
				http.Error(w, "Media sending is disabled", http.StatusForbidden)
				return
			}
			if !allowed[req.Recipient] {
				http.Error(w, "Recipient is not allowed", http.StatusForbidden)
				return
			}
			if req.ReplyToMessageID != "" {
				http.Error(w, "Quoted replies are not supported for media sends", http.StatusBadRequest)
				return
			}
			if _, err := types.ParseJID(req.Recipient); err != nil {
				http.Error(w, "Invalid recipient JID", http.StatusBadRequest)
				return
			}
			response, status := media.sendMedia(r.Context(), mediaSendInput{
				Recipient: req.Recipient, Message: req.Message, MediaPath: req.MediaPath, MediaType: req.MediaType, Caption: req.Caption,
			})
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(status)
			_ = json.NewEncoder(w).Encode(response)
			return
		}
		if !enabled {
			http.Error(w, "Text sending is disabled", http.StatusForbidden)
			return
		}
		if req.Caption != "" && req.MediaPath == "" {
			http.Error(w, "Caption requires media_path", http.StatusBadRequest)
			return
		}
		if !allowed[req.Recipient] {
			http.Error(w, "Recipient is not allowed", http.StatusForbidden)
			return
		}
		if strings.TrimSpace(req.Message) == "" {
			http.Error(w, "Message is required", http.StatusBadRequest)
			return
		}
		if req.ReplyToMessageID != "" && !validReplyToken(req.ReplyToMessageID) {
			http.Error(w, "Invalid reply target", http.StatusBadRequest)
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), sendRequestTimeout)
		defer cancel()
		success, message, messageID, sendErr := sendText(ctx, req.Recipient, req.Message, req.ReplyToMessageID)
		w.Header().Set("Content-Type", "application/json")
		if !success {
			switch {
			case errors.Is(sendErr, errReplyTargetNotFound):
				message = "Reply target not found"
				w.WriteHeader(http.StatusNotFound)
			case errors.Is(sendErr, errReplyTargetIneligible):
				message = "Reply target is not eligible"
				w.WriteHeader(http.StatusConflict)
			default:
				w.WriteHeader(http.StatusBadGateway)
			}
		}
		_ = json.NewEncoder(w).Encode(SendMessageResponse{Success: success, Message: message, MessageID: messageID})
	}))
	mux.HandleFunc("/api/react", protect(func(w http.ResponseWriter, r *http.Request) {
		if reactions == nil {
			http.Error(w, "Reactions are disabled", http.StatusForbidden)
			return
		}
		policy := loadReactionPolicy()
		if !policy.enabled {
			http.Error(w, "Reactions are disabled", http.StatusForbidden)
			return
		}
		var req ReactionRequest
		if err := decodeBoundedJSON(w, r, &req); err != nil {
			var oversized *http.MaxBytesError
			if errors.As(err, &oversized) {
				http.Error(w, "Request too large", http.StatusRequestEntityTooLarge)
			} else {
				http.Error(w, "Invalid request format", http.StatusBadRequest)
			}
			return
		}
		if err := policy.authorize(req.ChatJID); err != nil {
			http.Error(w, "Recipient is not allowed", http.StatusForbidden)
			return
		}
		chat, err := types.ParseJID(req.ChatJID)
		if err != nil || chat.String() != req.ChatJID {
			http.Error(w, "Invalid chat JID", http.StatusBadRequest)
			return
		}
		messageID, ok := actionMessageID(req.MessageID)
		if !ok {
			http.Error(w, "Message id is required", http.StatusBadRequest)
			return
		}
		if err := validReactionEmoji(req.Emoji); err != nil {
			http.Error(w, "Invalid emoji", http.StatusBadRequest)
			return
		}
		target, err := reactions.lookup(req.ChatJID, messageID)
		if errors.Is(err, errReactionTargetNotFound) {
			http.Error(w, "Message target not found", http.StatusNotFound)
			return
		}
		if errors.Is(err, errReactionTargetIneligible) {
			http.Error(w, "Message target is not eligible", http.StatusConflict)
			return
		}
		if err != nil {
			http.Error(w, "Message target lookup failed", http.StatusInternalServerError)
			return
		}
		if _, err := buildReactionMessage(chat, target, messageID, req.Emoji); errors.Is(err, errReactionTargetIneligible) {
			http.Error(w, "Message target identity is not verified", http.StatusConflict)
			return
		} else if err != nil {
			http.Error(w, "Invalid request format", http.StatusBadRequest)
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), sendRequestTimeout)
		defer cancel()
		success, message := reactions.send(ctx, chat, messageID, target, req.Emoji)
		w.Header().Set("Content-Type", "application/json")
		if !success {
			w.WriteHeader(http.StatusBadGateway)
		}
		_ = json.NewEncoder(w).Encode(SendMessageResponse{Success: success, Message: message})
	}))
	mux.HandleFunc("/api/group-info", protect(groupInfo.handle))
	mux.HandleFunc("/api/profile-picture", protect(profilePicture.handle))
	mux.HandleFunc("/api/download", protect(func(w http.ResponseWriter, r *http.Request) {
		if media == nil || os.Getenv("WHATSAPP_MCP_ENABLE_MEDIA_DOWNLOAD") != "1" {
			http.Error(w, "Media downloads are disabled", http.StatusForbidden)
			return
		}
		var req DownloadMediaRequest
		if err := decodeBoundedJSON(w, r, &req); err != nil {
			var oversized *http.MaxBytesError
			if errors.As(err, &oversized) {
				http.Error(w, "Request too large", http.StatusRequestEntityTooLarge)
			} else {
				http.Error(w, "Invalid request format", http.StatusBadRequest)
			}
			return
		}
		chat, err := types.ParseJID(req.ChatJID)
		if err != nil || chat.String() != req.ChatJID {
			http.Error(w, "Invalid chat JID", http.StatusBadRequest)
			return
		}
		if req.MessageID == "" || len(req.MessageID) > 128 {
			http.Error(w, "Message id is required", http.StatusBadRequest)
			return
		}
		if !allowed[req.ChatJID] {
			http.Error(w, "Recipient is not allowed", http.StatusForbidden)
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), 25*time.Second)
		defer cancel()
		response, status := media.downloadMedia(ctx, req)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_ = json.NewEncoder(w).Encode(response)
	}))
	registerActionRoutes(mux, protect, actions)
}

// registerRESTRoutesWithActions keeps the message-action-only entry point used
// by focused tests; production wires every service through main().
func registerRESTRoutesWithActions(mux *http.ServeMux, sendText sendTextFunc, reactions *reactionService, actions *actionService) {
	registerRESTRoutesWithReactions(mux, sendText, reactions, actions)
}

func main() {
	ctx, stopSignals := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stopSignals()
	ctx, cancelBridge := context.WithCancel(ctx)
	defer cancelBridge()

	// Lifecycle records go to stderr as one JSON object per line; stdout keeps
	// the interactive QR output and status lines.
	lifecycle := newLifecycleLogger(os.Stderr)
	lifecycle.Info(eventBridgeStart)

	// Set up logger
	logger := waLog.Stdout("Client", "INFO", true)
	logger.Infof("Starting WhatsApp client...")

	// Serve only process liveness until the existing socket startup check.
	work := newBridgeWork()
	workCtx, cancelWork := context.WithCancel(context.Background())
	defer cancelWork()
	mux := http.NewServeMux()
	server := newRESTServer(8080, mux)
	server.Handler = work.admitHTTP(server.Handler)
	server.BaseContext = func(net.Listener) context.Context { return workCtx }
	listener, err := (&net.ListenConfig{}).Listen(ctx, "tcp4", server.Addr)
	if err != nil {
		if ctx.Err() == nil {
			logger.Errorf("Failed to listen on loopback for bridge HTTP")
		}
		return
	}
	defer listener.Close()
	defer server.Close() // Also covers failures before the app drain is installed.
	if ctx.Err() != nil {
		return
	}
	go func() {
		if err := server.Serve(listener); err != nil && !errors.Is(err, http.ErrServerClosed) {
			logger.Errorf("Bridge HTTP server stopped unexpectedly")
			cancelBridge()
		}
	}()

	dsn, err := storeDSN("whatsapp.db")
	if err != nil {
		logger.Errorf("Failed to prepare session store; check WHATSAPP_MCP_DATA_DIR and filesystem permissions")
		return
	}
	// SDK logs are not a redaction boundary.
	container, err := sqlstore.New(ctx, "sqlite3", dsn, waLog.Noop)
	if err != nil {
		logger.Errorf("Failed to open session store")
		return
	}
	dialed := false
	var closeContainerOnce sync.Once
	closeSession := func() error {
		var err error
		closeContainerOnce.Do(func() { err = container.Close() })
		return err
	}
	defer func() {
		// Fallback for early returns before the drain cleanup is installed.
		// If a dialed owner is still active (drain timed out), leave the
		// session container alone rather than closing it underneath that owner.
		if !dialed {
			_ = closeSession()
		}
	}()

	// GetFirstDevice supplies an unsaved device for a fresh store.
	deviceStore, err := container.GetFirstDevice(ctx)
	if err != nil {
		logger.Errorf("Failed to get device")
		return
	}

	// Create client instance
	client := whatsmeow.NewClient(deviceStore, waLog.Noop)
	if client == nil {
		logger.Errorf("Failed to create WhatsApp client")
		return
	}
	// Retries are owned by connectWithRetry below: the SDK's own initial
	// reconnect would otherwise run in the background while startup also
	// retries, and its terminal-event handling is ours to emit (R08).
	client.InitialAutoReconnect = false
	configureMediaHTTPClient(client)

	messageStore, err := NewMessageStore(ctx)
	if err != nil {
		logger.Errorf("Failed to initialize message store")
		return
	}

	socketCtx, cancelSocket := context.WithCancel(context.Background())
	defer cancelSocket()
	client.BackgroundEventCtx = socketCtx
	defer func() {
		if ctx.Err() != nil {
			lifecycle.Info(eventShutdownRequested)
		}
		budget, cancelBudget := context.WithTimeout(context.Background(), shutdownTimeout)
		defer cancelBudget()
		err := drainBridge(budget, server, work, cancelWork, func() error {
			return closeBridge(budget, cancelSocket, func() {
				if dialed {
					client.Disconnect()
				}
			}, closeSession, messageStore.Close)
		})
		if err != nil {
			lifecycle.Warn(eventShutdownIncomplete)
		}
	}()

	// Own account identity is snapshotted from the persisted device before
	// Connect so ingestion never reads the SDK's mutable Store fields.
	own := &accountIdentity{}
	own.Set(snapshotOwnIDs(deviceStore))

	client.AddEventHandler(func(evt interface{}) {
		if !work.begin() {
			return
		}
		defer work.end()
		switch v := evt.(type) {
		case *events.Message:
			handleMessage(workCtx, client, messageStore, own, v, logger)

		case *events.HistorySync:
			handleHistorySync(workCtx, client, messageStore, own, v, logger)

		case *events.PairSuccess:
			// Pairing completes on the SDK's goroutine; the event payload is
			// immutable, so it is the only authenticated source the bridge
			// copies into its own snapshot.
			own.Set(v.ID)

		case *events.Connected:
			logger.Infof("Connected to WhatsApp")

		case *events.LoggedOut:
			logger.Warnf("Device logged out, please scan QR code to log in again")
			// Reported, not stopped: the SDK deletes the session store on its
			// own goroutine with the socket context this process installed.
			handleTerminalDisconnect(lifecycle, v, cancelBridge)

		case *events.StreamReplaced:
			logger.Warnf("Another process connected with the same keys; shutting down")
			// Nothing is left to serve: the SDK suppressed reconnect and this
			// process no longer owns the session, so drain and exit.
			handleTerminalDisconnect(lifecycle, v, cancelBridge)
		}
	})

	connect := func() error {
		if err := ctx.Err(); err != nil {
			return err
		}
		dialed = true
		return client.Connect()
	}
	pairing := deviceStore.ID == nil
	var connected bool
	if err := withStartupCancellation(ctx, cancelSocket, func() error {
		if pairing {
			if !stdoutIsInteractive() {
				fmt.Fprintln(os.Stderr, "stdout is not an interactive terminal; QR codes will not be displayed")
			}
			lifecycle.Info(eventPairingStart)
			if err := pairNewClient(ctx, client.GetQRChannel, connect, qrPairingTimeout, renderQRCode); err != nil {
				return err
			}
			lifecycle.Info(eventPairingSucceeded)
			fmt.Println("\nQR scan accepted; checking the socket.")
		} else if err := connectWithRetry(ctx, connect, startupConnectMaxAttempts,
			startupConnectBaseDelay, startupConnectMaxDelay, rand.Float64, waitBackoff,
			retryNotice(lifecycle)); err != nil {
			return err
		}
		// Preserve the startup socket check; it is not authenticated readiness.
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(2 * time.Second):
		}
		// IsConnected takes the SDK's socket lock; a reconnect can hold it
		// during a dial. Keep startup cancellation linked until this returns.
		connected = client.IsConnected()
		return nil
	}); err != nil {
		if ctx.Err() != nil {
			return
		}
		if pairing {
			emitPairingFailure(lifecycle, err)
			logger.Errorf("QR pairing did not complete")
		} else {
			lifecycle.Error(eventConnectFailed, "reason", reasonConnectError)
			logger.Errorf("Failed to connect to WhatsApp")
		}
		return
	}
	if !connected {
		logger.Errorf("Failed to establish stable connection")
		return
	}
	if ctx.Err() != nil {
		return
	}

	registerRESTRoutesWithReactions(mux, func(ctx context.Context, recipient, text, replyToMessageID string) (bool, string, string, error) {
		jid, err := types.ParseJID(recipient)
		if err != nil {
			return false, "Invalid recipient JID", "", nil
		}
		reply, err := messageStore.lookupReplyTarget(ctx, recipient, replyToMessageID)
		if err != nil {
			return false, "Reply target rejected", "", err
		}
		ok, message, messageID := sendWhatsAppMessage(ctx, client, messageStore, own, jid, text, reply, lifecycle)
		return ok, message, messageID, nil
	}, reactionServiceFor(client, messageStore, lifecycle), mediaServiceFor(client, messageStore, own, lifecycle), groupInfoServiceFor(client, lifecycle), profilePictureServiceFor(client, lifecycle), actionServiceFor(client, messageStore, lifecycle))
	fmt.Println("\nWhatsApp socket connected. Press Ctrl+C to stop.")
	<-ctx.Done()
}

const groupInfoNameTimeout = 5 * time.Second

// lookupGroupInfo is a test seam around the SDK's unbounded group-info call.
var lookupGroupInfo = func(ctx context.Context, client *whatsmeow.Client, jid types.JID) (*types.GroupInfo, error) {
	return client.GetGroupInfo(ctx, jid)
}

// GetChatName determines the appropriate name for a chat based on JID and other info
func GetChatName(ctx context.Context, client *whatsmeow.Client, messageStore *MessageStore, jid types.JID, chatJID string, conversation interface{}, sender string, logger waLog.Logger) string {
	// First, check if chat already exists in database with a name
	var existingName string
	err := messageStore.db.QueryRowContext(ctx, "SELECT name FROM chats WHERE jid = ?", chatJID).Scan(&existingName)
	if ctx.Err() != nil {
		return ""
	}
	if err == nil && existingName != "" {
		// Chat exists with a name, use that
		return existingName
	}

	// Need to determine chat name
	var name string

	if jid.Server == "g.us" {
		// This is a group chat

		// Use conversation data if provided (from history sync)
		if conversation != nil {
			// Extract name from conversation if available
			// This uses type assertions to handle different possible types
			var displayName, convName *string
			// Try to extract the fields we care about regardless of the exact type
			v := reflect.ValueOf(conversation)
			if v.Kind() == reflect.Pointer && !v.IsNil() {
				v = v.Elem()

				// Try to find DisplayName field
				if displayNameField := v.FieldByName("DisplayName"); displayNameField.IsValid() && displayNameField.Kind() == reflect.Pointer && !displayNameField.IsNil() {
					dn := displayNameField.Elem().String()
					displayName = &dn
				}

				// Try to find Name field
				if nameField := v.FieldByName("Name"); nameField.IsValid() && nameField.Kind() == reflect.Pointer && !nameField.IsNil() {
					n := nameField.Elem().String()
					convName = &n
				}
			}

			// Use the name we found
			if displayName != nil && *displayName != "" {
				name = *displayName
			} else if convName != nil && *convName != "" {
				name = *convName
			}
		}

		// If we didn't get a name, try group info under a short bound so a
		// stalled SDK call cannot block ingestion or shutdown. A failed lookup
		// leaves the name empty so a later message retries instead of caching
		// a placeholder.
		if name == "" && ctx.Err() == nil {
			infoCtx, cancel := context.WithTimeout(ctx, groupInfoNameTimeout)
			groupInfo, err := lookupGroupInfo(infoCtx, client, jid)
			cancel()
			if err == nil && groupInfo != nil && groupInfo.Name != "" {
				name = groupInfo.Name
			}
		}

	} else {
		// This is an individual contact

		// Just use contact info (full name)
		contact, err := client.Store.Contacts.GetContact(ctx, jid)
		if err == nil && contact.FullName != "" {
			name = contact.FullName
		} else if sender != "" {
			// Fallback to sender
			name = sender
		} else {
			// Last fallback to JID
			name = jid.User
		}

	}

	return name
}

// Handle history sync events
func handleHistorySync(ctx context.Context, client *whatsmeow.Client, messageStore *MessageStore, own *accountIdentity, historySync *events.HistorySync, logger waLog.Logger) {
	conversations := historySync.Data.GetConversations()
	fmt.Printf("Received history sync event with %d conversations\n", len(conversations))

	syncedCount := 0
	for _, conversation := range conversations {
		if ctx.Err() != nil {
			return
		}
		chatJID := conversation.GetID()
		if chatJID == "" {
			continue
		}

		// Try to parse the JID and normalize it to the same device-free identity
		// live ingestion uses for chats and messages.
		jid, err := types.ParseJID(chatJID)
		if err != nil {
			logger.Warnf("Skipped history conversation with invalid JID")
			continue
		}
		jid = jid.ToNonAD()
		chatJID = jid.String()

		// Resolve the chat name lazily: an empty or all-skipped conversation must
		// not trigger a name lookup.
		var name string
		nameResolved := false
		for _, entry := range conversation.GetMessages() {
			if ctx.Err() != nil {
				return
			}
			msg := entry.GetMessage()
			key := msg.GetKey()
			ts := msg.GetMessageTimestamp()
			if key.GetID() == "" || ts == 0 || ts > uint64(maxStoreTimestampUnix) {
				continue
			}
			content := extractTextContent(msg.GetMessage())
			mediaType, filename, url, mediaKey, fileSHA256, fileEncSHA256, fileLength, directPath := extractMediaInfo(msg.GetMessage())
			if content == "" && mediaType == "" {
				continue
			}
			if !nameResolved {
				name = GetChatName(ctx, client, messageStore, jid, chatJID, conversation, "", logger)
				nameResolved = true
			}
			sender := authorFromHistoryMessage(jid, msg, own.Own(jid))
			if err := messageStore.StoreMessageWithDirectPath(ctx, key.GetID(), chatJID, name, sender, content,
				time.Unix(int64(ts), 0), key.GetFromMe(), mediaType, filename, url, mediaKey, fileSHA256, fileEncSHA256, fileLength, directPath); err != nil {
				logger.Warnf("Failed to store history message")
			} else {
				syncedCount++
			}
		}
	}

	fmt.Printf("History sync complete. Accepted %d messages.\n", syncedCount)
}
