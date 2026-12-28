package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"flag"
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

type Message struct {
	Time      time.Time
	Sender    string
	Content   string
	IsFromMe  bool
	MediaType string
	Filename  string
}

type MessageStore struct {
	db    *sql.DB
	agent *agentStore
}

const maxStoreTimestampUnix int64 = 253402300799

const (
	insertChatSQL = `INSERT INTO chats (jid, name, last_message_time) VALUES (?, ?, ?)
		ON CONFLICT(jid) DO NOTHING`
	insertMessageSQL = `INSERT INTO messages
		(id, chat_jid, sender, content, timestamp, is_from_me, media_type, filename, url, media_key, file_sha256, file_enc_sha256, file_length, direct_path)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(id, chat_jid) DO NOTHING`
	updateChatSQL = `UPDATE chats SET
		name = COALESCE(NULLIF(name, ''), ?),
		last_message_time = CASE WHEN julianday(last_message_time) IS NULL OR julianday(last_message_time) < julianday(?)
			THEN ? ELSE last_message_time END
		WHERE jid = ?`
)

func resolveStoreDir() (string, error) {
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
	return dir, nil
}

func storeDSN(name string) (string, error) {
	dir, err := resolveStoreDir()
	if err != nil {
		return "", err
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
	if err := initMessageIndexes(ctx, db); err != nil {
		db.Close()
		return nil, fmt.Errorf("initialize message indexes: %w", err)
	}
	if err := initReadState(ctx, db); err != nil {
		db.Close()
		return nil, fmt.Errorf("initialize read state schema: %w", err)
	}
	if err := initActionJournal(ctx, db); err != nil {
		db.Close()
		return nil, fmt.Errorf("initialize action journal schema: %w", err)
	}
	if err := initAgentStore(ctx, db); err != nil {
		db.Close()
		return nil, fmt.Errorf("initialize agent schema: %w", err)
	}
	return &MessageStore{db: db, agent: newAgentStore(db)}, nil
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

func (store *MessageStore) Close() error {
	return store.db.Close()
}

func (store *MessageStore) StoreMessage(ctx context.Context, id, chatJID, chatName, sender, content string, timestamp time.Time, isFromMe bool,
	mediaType, filename, url string, mediaKey, fileSHA256, fileEncSHA256 []byte, fileLength uint64) error {
	return store.StoreMessageWithDirectPath(ctx, id, chatJID, chatName, sender, content, timestamp, isFromMe, mediaType, filename, url, mediaKey, fileSHA256, fileEncSHA256, fileLength, "")
}

func (store *MessageStore) StoreMessageWithDirectPath(ctx context.Context, id, chatJID, chatName, sender, content string, timestamp time.Time, isFromMe bool,
	mediaType, filename, url string, mediaKey, fileSHA256, fileEncSHA256 []byte, fileLength uint64, directPath string) error {
	if id == "" || chatJID == "" || timestamp.IsZero() || (content == "" && mediaType == "") {
		return nil
	}
	timestamp = timestamp.UTC()
	if unix := timestamp.Unix(); unix < 1 || unix > maxStoreTimestampUnix {
		return errors.New("message timestamp is outside the supported UTC range")
	}
	tx, err := store.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, insertChatSQL, chatJID, chatName, timestamp); err != nil {
		return err
	}
	result, err := tx.ExecContext(ctx, insertMessageSQL,
		id, chatJID, sender, content, timestamp, isFromMe, mediaType, filename, url, mediaKey, fileSHA256, fileEncSHA256, fileLength, directPath)
	if err != nil {
		return err
	}
	if inserted, err := result.RowsAffected(); err != nil || inserted == 0 {
		return err
	}
	if _, err := tx.ExecContext(ctx, updateChatSQL, chatName, timestamp, timestamp, chatJID); err != nil {
		return err
	}
	return tx.Commit()
}

type historyMessageWrite struct {
	id, chatJID, chatName, sender, content string
	timestamp                              time.Time
	isFromMe                               bool
	mediaType, filename, url               string
	mediaKey, fileSHA256, fileEncSHA256    []byte
	fileLength                             uint64
	directPath                             string
}

const (
	historyWriteBatchSize = 64
	historyFlushTimeout   = time.Second
)

func flushHistoryBatch(ctx context.Context, messageStore *MessageStore, batch []historyMessageWrite, logger waLog.Logger) (int, bool) {
	if len(batch) == 0 {
		return 0, ctx.Err() == nil
	}
	flushCtx, cancelFlush := context.WithTimeout(context.WithoutCancel(ctx), historyFlushTimeout)
	errs := messageStore.storeHistoryBatch(flushCtx, batch)
	flushErr := flushCtx.Err()
	cancelFlush()
	stored := 0
	for _, err := range errs {
		if err != nil {
			logger.Warnf("Failed to store history message")
			continue
		}
		stored++
	}
	return stored, ctx.Err() == nil && flushErr == nil
}

func (store *MessageStore) storeHistoryBatch(ctx context.Context, batch []historyMessageWrite) []error {
	errs := make([]error, len(batch))
	if len(batch) == 0 {
		return errs
	}
	tx, err := store.db.BeginTx(ctx, nil)
	if err != nil {
		for i := range errs {
			errs[i] = err
		}
		return errs
	}
	txDone := false
	defer func() {
		if !txDone {
			_ = tx.Rollback()
		}
	}()
	insertChat, err := tx.PrepareContext(ctx, insertChatSQL)
	if err != nil {
		for i := range errs {
			errs[i] = err
		}
		return errs
	}
	defer insertChat.Close()
	insertMessage, err := tx.PrepareContext(ctx, insertMessageSQL)
	if err != nil {
		for i := range errs {
			errs[i] = err
		}
		return errs
	}
	defer insertMessage.Close()
	updateChat, err := tx.PrepareContext(ctx, updateChatSQL)
	if err != nil {
		for i := range errs {
			errs[i] = err
		}
		return errs
	}
	defer updateChat.Close()
	for i, item := range batch {
		if item.id == "" || item.chatJID == "" || item.timestamp.IsZero() || (item.content == "" && item.mediaType == "") {
			continue
		}
		timestamp := item.timestamp.UTC()
		if unix := timestamp.Unix(); unix < 1 || unix > maxStoreTimestampUnix {
			errs[i] = errors.New("message timestamp is outside the supported UTC range")
			continue
		}
		if ctxErr := ctx.Err(); ctxErr != nil {
			txDone = true
			_ = tx.Rollback()
			return store.replayHistoryBatch(ctx, batch, errs)
		}
		if _, err := insertChat.ExecContext(ctx, item.chatJID, item.chatName, timestamp); err != nil {
			txDone = true
			_ = tx.Rollback()
			return store.replayHistoryBatch(ctx, batch, errs)
		}
		result, err := insertMessage.ExecContext(ctx,
			item.id, item.chatJID, item.sender, item.content, timestamp, item.isFromMe,
			item.mediaType, item.filename, item.url, item.mediaKey, item.fileSHA256, item.fileEncSHA256, item.fileLength, item.directPath)
		if err != nil {
			txDone = true
			_ = tx.Rollback()
			return store.replayHistoryBatch(ctx, batch, errs)
		}
		inserted, err := result.RowsAffected()
		if err != nil {
			txDone = true
			_ = tx.Rollback()
			return store.replayHistoryBatch(ctx, batch, errs)
		}
		if inserted == 0 {
			continue
		}
		if _, err := updateChat.ExecContext(ctx, item.chatName, timestamp, timestamp, item.chatJID); err != nil {
			txDone = true
			_ = tx.Rollback()
			return store.replayHistoryBatch(ctx, batch, errs)
		}
	}
	if ctxErr := ctx.Err(); ctxErr != nil {
		txDone = true
		_ = tx.Rollback()
		return store.replayHistoryBatch(ctx, batch, errs)
	}
	txDone = true
	if err := tx.Commit(); err != nil {
		for i := range errs {
			if errs[i] == nil {
				errs[i] = err
			}
		}
	}
	return errs
}

func (store *MessageStore) replayHistoryBatch(ctx context.Context, batch []historyMessageWrite, errs []error) []error {
	for i := range batch {
		if err := ctx.Err(); err != nil {
			for j := i; j < len(batch); j++ {
				errs[j] = err
			}
			break
		}
		item := batch[i]
		errs[i] = store.StoreMessageWithDirectPath(ctx, item.id, item.chatJID, item.chatName, item.sender, item.content,
			item.timestamp, item.isFromMe, item.mediaType, item.filename, item.url, item.mediaKey, item.fileSHA256, item.fileEncSHA256, item.fileLength, item.directPath)
	}
	return errs
}

func unwrapDocumentWithCaption(msg *waProto.Message) *waProto.Message {
	if msg == nil {
		return nil
	}
	if wrapper := msg.GetDocumentWithCaptionMessage(); wrapper != nil {
		return wrapper.GetMessage()
	}
	return msg
}

func extractTextContent(msg *waProto.Message) string {
	msg = unwrapDocumentWithCaption(msg)
	if msg == nil {
		return ""
	}

	if text := msg.GetConversation(); text != "" {
		return text
	} else if extendedText := msg.GetExtendedTextMessage(); extendedText != nil {
		return extendedText.GetText()
	}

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

type SendMessageResponse struct {
	Success   bool   `json:"success"`
	Message   string `json:"message"`
	MessageID string `json:"message_id,omitempty"`
}

type SendMessageRequest struct {
	Recipient        string `json:"recipient"`
	Message          string `json:"message"`
	MediaPath        string `json:"media_path,omitempty"`
	MediaType        string `json:"media_type,omitempty"`
	Caption          string `json:"caption,omitempty"`
	ReplyToMessageID string `json:"reply_to_message_id,omitempty"`
	MentionAll       bool   `json:"mention_all,omitempty"`
}

type ReactionRequest struct {
	ChatJID   string `json:"chat_jid"`
	MessageID string `json:"message_id"`
	Emoji     string `json:"emoji"`
}

type sendTextFunc func(ctx context.Context, recipient, text, replyToMessageID string, mentionAll bool) (bool, string, string, error)

type sendMessageFunc func(context.Context, types.JID, *waProto.Message, ...whatsmeow.SendRequestExtra) (whatsmeow.SendResponse, error)

func sendFailureResult(sendErr error, fallbackMessage string) (int, string) {
	switch {
	case errors.Is(sendErr, errReplyTargetNotFound):
		return http.StatusNotFound, "Reply target not found"
	case errors.Is(sendErr, errReplyTargetIneligible):
		return http.StatusConflict, "Reply target is not eligible"
	case errors.Is(sendErr, errMentionAllNotGroup):
		return http.StatusBadRequest, "Mention-all requires a group recipient"
	case errors.Is(sendErr, errMentionAllUnavailable):
		return http.StatusConflict, "Group mention target is not available"
	default:
		return http.StatusBadGateway, fallbackMessage
	}
}

func sendWhatsAppMessage(ctx context.Context, client *whatsmeow.Client, messageStore *MessageStore, own *accountIdentity, recipientJID types.JID, message string, reply *replyTarget, mention *groupMentionTarget, lifecycle *slog.Logger) (bool, string, string) {
	if !client.IsConnected() {
		emitSendFailure(lifecycle, whatsmeow.ErrNotConnected)
		return false, "Not connected to WhatsApp", ""
	}
	if mention != nil {
		if err := validateGroupMentionTarget(recipientJID, mention); err != nil {
			emitSendFailure(lifecycle, err)
			if errors.Is(err, errMentionAllNotGroup) {
				return false, "Mention-all requires a group recipient", ""
			}
			return false, "Group mention target is not available", ""
		}
	}

	msg := buildTextMessage(message, reply, mention)
	return deliverTextMessage(ctx, client.SendMessage, messageStore, own, recipientJID, message, msg, lifecycle)
}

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
	if messageStore == nil {
		return true, "Message sent", messageID
	}
	sentAt := resp.Timestamp
	if sentAt.IsZero() {
		sentAt = time.Now().UTC()
	}
	sender := authorJID(types.JID{})
	if own != nil {
		sender = authorJID(own.Own(recipientJID))
	}
	persistCtx, cancelPersist := context.WithTimeout(context.WithoutCancel(ctx), mirrorStoreTimeout)
	defer cancelPersist()
	if err := messageStore.StoreMessage(persistCtx, messageID, recipientJID.ToNonAD().String(), "", sender, text, sentAt, true,
		"", "", "", nil, nil, nil, 0); err != nil {
		emitStoreFailure(lifecycle)
	}
	return true, "Message sent", messageID
}

func extractMediaInfo(msg *waProto.Message) (mediaType string, filename string, url string, mediaKey []byte, fileSHA256 []byte, fileEncSHA256 []byte, fileLength uint64, directPath string) {
	msg = unwrapDocumentWithCaption(msg)
	if msg == nil {
		return "", "", "", nil, nil, nil, 0, ""
	}

	if img := msg.GetImageMessage(); img != nil {
		return "image", "image_" + time.Now().Format("20060102_150405") + ".jpg",
			img.GetURL(), img.GetMediaKey(), img.GetFileSHA256(), img.GetFileEncSHA256(), img.GetFileLength(), img.GetDirectPath()
	}

	if vid := msg.GetVideoMessage(); vid != nil {
		return "video", "video_" + time.Now().Format("20060102_150405") + ".mp4",
			vid.GetURL(), vid.GetMediaKey(), vid.GetFileSHA256(), vid.GetFileEncSHA256(), vid.GetFileLength(), vid.GetDirectPath()
	}

	if aud := msg.GetAudioMessage(); aud != nil {
		return "audio", "audio_" + time.Now().Format("20060102_150405") + ".ogg",
			aud.GetURL(), aud.GetMediaKey(), aud.GetFileSHA256(), aud.GetFileEncSHA256(), aud.GetFileLength(), aud.GetDirectPath()
	}

	if sticker := msg.GetStickerMessage(); sticker != nil {
		return "sticker", "sticker.webp",
			sticker.GetURL(), sticker.GetMediaKey(), sticker.GetFileSHA256(), sticker.GetFileEncSHA256(), sticker.GetFileLength(), sticker.GetDirectPath()
	}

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

func handleMessage(ctx context.Context, client *whatsmeow.Client, messageStore *MessageStore, own *accountIdentity, msg *events.Message, logger waLog.Logger) {
	chatJID := msg.Info.Chat.String()
	sender := authorFromLiveMessage(&msg.Info, own.Own(msg.Info.Chat))

	if protocolPayload(msg) != nil {
		if _, err := applyProtocolMessage(ctx, messageStore, own, msg); err != nil {
			logger.Warnf("Failed to apply message edit or revoke")
		}
		return
	}

	content := extractTextContent(msg.Message)

	mediaType, filename, url, mediaKey, fileSHA256, fileEncSHA256, fileLength, directPath := extractMediaInfo(msg.Message)

	if content == "" && mediaType == "" {
		return
	}

	name := GetChatName(ctx, client, messageStore, msg.Info.Chat, chatJID, nil, msg.Info.Sender.User, logger)

	var agentEvent *agentIngestEvent
	if event, ok := classifyAgentLiveMessage(msg, own, client, loadRuntimePolicy().loadAgentPolicy()); ok {
		agentEvent = &event
	}

	err := messageStore.storeLiveMessageWithDirectPath(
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
		agentEvent,
	)

	if err != nil {
		logger.Warnf("Failed to store message")
	}
}

var textRecipientJID = regexp.MustCompile(`^(?:[0-9]+@s\.whatsapp\.net|[0-9]+(?:-[0-9]+)?@g\.us)$`)

type bridgeReadiness struct {
	mu               sync.RWMutex
	connected        func() bool
	routesRegistered bool
	loggedOut        bool
}

func newBridgeReadiness() *bridgeReadiness { return &bridgeReadiness{} }

func (r *bridgeReadiness) setConnected(check func() bool) {
	if r == nil {
		return
	}
	r.mu.Lock()
	r.connected = check
	r.mu.Unlock()
}

func (r *bridgeReadiness) markRoutesRegistered() {
	if r == nil {
		return
	}
	r.mu.Lock()
	r.routesRegistered = true
	r.mu.Unlock()
}

func (r *bridgeReadiness) markLoggedOut() {
	if r == nil {
		return
	}
	r.mu.Lock()
	r.loggedOut = true
	r.mu.Unlock()
}

func (r *bridgeReadiness) ready() bool {
	if r == nil {
		return false
	}
	r.mu.RLock()
	connected := r.connected
	routesRegistered := r.routesRegistered
	loggedOut := r.loggedOut
	r.mu.RUnlock()
	return routesRegistered && !loggedOut && connected != nil && connected()
}

func newRESTServer(port int, mux *http.ServeMux, states ...*bridgeReadiness) *http.Server {
	var readiness *bridgeReadiness
	if len(states) > 0 {
		readiness = states[0]
	}
	if readiness == nil {
		readiness = newBridgeReadiness()
	}
	handleHealth := func(path string, ready func() bool) {
		mux.HandleFunc(path, func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Cache-Control", "no-store")
			if r.Method != http.MethodGet && r.Method != http.MethodHead {
				w.Header().Set("Allow", "GET, HEAD")
				w.WriteHeader(http.StatusMethodNotAllowed)
				return
			}
			if ready != nil && !ready() {
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
			w.WriteHeader(http.StatusNoContent)
		})
	}
	handleHealth("/livez", nil)
	handleHealth("/readyz", readiness.ready)
	return &http.Server{
		Addr: fmt.Sprintf("127.0.0.1:%d", port), Handler: mux,
		ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 10 * time.Second,
		WriteTimeout: 30 * time.Second, IdleTimeout: 60 * time.Second,
	}
}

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

func registerRESTRoutesWithReactions(mux *http.ServeMux, sendText sendTextFunc, reactions *reactionService, services ...any) {
	var media *mediaService
	var groupInfo *groupInfoService
	var profilePicture *profilePictureService
	var actions *actionService
	var approvals *approvalQueue
	var agentSvc agentBackend
	var messageStore *MessageStore
	idempotency := newIdempotencyStore()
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
		case *approvalQueue:
			approvals = typed
		case agentBackend:
			agentSvc = typed
		case *MessageStore:
			messageStore = typed
			if typed != nil {
				idempotency.db = typed.db
			}
		}
	}
	if approvals != nil && messageStore != nil {
		approvals.attachAgentActions(messageStore.agent)
	}
	if realBackend, ok := agentSvc.(*realAgentBackend); ok {
		realBackend.configureRuntime(sendText, approvals)
		if approvals != nil && messageStore != nil {
			restoreCtx, cancelRestore := context.WithTimeout(context.Background(), 5*time.Second)
			_ = realBackend.restorePendingApprovals(restoreCtx)
			cancelRestore()
		}
	}

	protect := func(handler http.HandlerFunc) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			policy := loadRuntimePolicy()
			if !policy.validBridgeAuth(r.Header.Values("Authorization")) {
				w.Header().Set("WWW-Authenticate", "Bearer")
				http.Error(w, "Authentication required", http.StatusUnauthorized)
				return
			}
			if r.URL.Path == "/api/action-status" {
				if r.Method != http.MethodGet {
					w.Header().Set("Allow", http.MethodGet)
					http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
					return
				}
				handler(w, r)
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
		policy := loadRuntimePolicy()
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
			if req.MentionAll {
				http.Error(w, "Mention-all is only supported for text sends", http.StatusBadRequest)
				return
			}
			if media == nil {
				http.Error(w, "Media sending is disabled", http.StatusForbidden)
				return
			}
			if _, err := mediaSendEnabled(); err != nil {
				http.Error(w, "Media sending is disabled", http.StatusForbidden)
				return
			}
			recipientAllowed := policy.recipientAllowed(req.Recipient)
			if !recipientAllowed && (!policy.approvalQueueEnabled() || approvals == nil) {
				http.Error(w, "Recipient is not allowed", http.StatusForbidden)
				return
			}
			if req.ReplyToMessageID != "" {
				http.Error(w, "Quoted replies are not supported for media sends", http.StatusBadRequest)
				return
			}
			if !textRecipientJID.MatchString(req.Recipient) {
				http.Error(w, "Invalid recipient JID", http.StatusBadRequest)
				return
			}
			if _, err := types.ParseJID(req.Recipient); err != nil {
				http.Error(w, "Invalid recipient JID", http.StatusBadRequest)
				return
			}
			if _, present, _ := extractIdempotencyKey(r); present {
				http.Error(w, "Idempotency keys are only supported for text sends", http.StatusBadRequest)
				return
			}
			input := mediaSendInput{
				Recipient: req.Recipient, Message: req.Message, MediaPath: req.MediaPath, MediaType: req.MediaType, Caption: req.Caption,
			}
			if !recipientAllowed {
				if !validMediaSendRelativePath(req.MediaPath) {
					http.Error(w, "Invalid media path", http.StatusBadRequest)
					return
				}
				if err := validateMediaCaption(req.Caption); err != nil {
					http.Error(w, "Invalid caption", http.StatusBadRequest)
					return
				}
				preview := fmt.Sprintf("media %s", req.MediaPath)
				if req.Caption != "" {
					preview += " | " + req.Caption
				}
				writePendingApproval(w, approvals, "send_media", req.Recipient, preview, func(execCtx context.Context) approvalExecResult {
					if _, err := mediaSendEnabled(); err != nil {
						return approvalExecResult{Success: false, Message: "Media sending is disabled", Status: http.StatusForbidden}
					}
					ctx, cancel := context.WithTimeout(execCtx, sendRequestTimeout)
					defer cancel()
					resp, status := media.sendMedia(ctx, input)
					return approvalExecResult{Success: resp.Success, Message: resp.Message, MessageID: resp.MessageID, Status: status}
				})
				return
			}
			response, status := media.sendMedia(r.Context(), input)
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(status)
			_ = json.NewEncoder(w).Encode(response)
			return
		}
		if !policy.capabilityEnabled("WHATSAPP_MCP_ENABLE_TEXT_SEND") {
			http.Error(w, "Text sending is disabled", http.StatusForbidden)
			return
		}
		if req.Caption != "" && req.MediaPath == "" {
			http.Error(w, "Caption requires media_path", http.StatusBadRequest)
			return
		}
		if req.MentionAll {
			if _, err := canonicalGroupJID(req.Recipient); err != nil {
				http.Error(w, "Mention-all requires a group recipient", http.StatusBadRequest)
				return
			}
		}
		recipientAllowed := policy.recipientAllowed(req.Recipient)
		if !recipientAllowed && (!policy.approvalQueueEnabled() || approvals == nil) {
			http.Error(w, "Recipient is not allowed", http.StatusForbidden)
			return
		}
		if !textRecipientJID.MatchString(req.Recipient) {
			http.Error(w, "Invalid recipient JID", http.StatusBadRequest)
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
		executeTextSend := func(out http.ResponseWriter) {
			if !recipientAllowed {
				recipient := req.Recipient
				msgText := req.Message
				replyTo := req.ReplyToMessageID
				mentionAll := req.MentionAll
				preview := msgText
				if mentionAll {
					preview += " [mention-all]"
				}
				writePendingApproval(out, approvals, "send_text", recipient, preview, func(execCtx context.Context) approvalExecResult {
					if !loadRuntimePolicy().capabilityEnabled("WHATSAPP_MCP_ENABLE_TEXT_SEND") {
						return approvalExecResult{Success: false, Message: "Text sending is disabled", Status: http.StatusForbidden}
					}
					ctx, cancel := context.WithTimeout(execCtx, sendRequestTimeout)
					defer cancel()
					success, message, messageID, sendErr := sendText(ctx, recipient, msgText, replyTo, mentionAll)
					status := http.StatusOK
					if !success {
						status, message = sendFailureResult(sendErr, message)
					}
					return approvalExecResult{Success: success, Message: message, MessageID: messageID, Status: status}
				})
				return
			}
			ctx, cancel := context.WithTimeout(r.Context(), sendRequestTimeout)
			defer cancel()
			success, message, messageID, sendErr := sendText(ctx, req.Recipient, req.Message, req.ReplyToMessageID, req.MentionAll)
			status := http.StatusOK
			if !success {
				status, message = sendFailureResult(sendErr, message)
			}
			out.Header().Set("Content-Type", "application/json")
			out.WriteHeader(status)
			_ = json.NewEncoder(out).Encode(SendMessageResponse{Success: success, Message: message, MessageID: messageID})
		}
		if key, present, valid := extractIdempotencyKey(r); present {
			if !valid {
				http.Error(w, "Invalid idempotency key", http.StatusBadRequest)
				return
			}
			idempotency.handle(w, key, textSendPayloadDigest(req), executeTextSend)
			return
		}
		executeTextSend(w)
	}))
	mux.HandleFunc("/api/react", protect(func(w http.ResponseWriter, r *http.Request) {
		if reactions == nil {
			http.Error(w, "Reactions are disabled", http.StatusForbidden)
			return
		}
		policy := loadReactionPolicy()
		runtime := loadRuntimePolicy()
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
		recipientAllowed := policy.authorize(req.ChatJID) == nil
		if !recipientAllowed && (!runtime.approvalQueueEnabled() || approvals == nil) {
			http.Error(w, "Recipient is not allowed", http.StatusForbidden)
			return
		}
		if !textRecipientJID.MatchString(req.ChatJID) {
			http.Error(w, "Invalid chat JID", http.StatusBadRequest)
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
		if !recipientAllowed {
			chatJID := req.ChatJID
			emoji := req.Emoji
			preview := fmt.Sprintf("react %s on %s", emoji, messageID)
			writePendingApproval(w, approvals, "react", chatJID, preview, func(execCtx context.Context) approvalExecResult {
				if !loadRuntimePolicy().capabilityEnabled("WHATSAPP_MCP_ENABLE_REACTION_SEND") {
					return approvalExecResult{Success: false, Message: "Reactions are disabled", Status: http.StatusForbidden}
				}
				freshTarget, lookupErr := reactions.lookup(chatJID, messageID)
				if errors.Is(lookupErr, errReactionTargetNotFound) {
					return approvalExecResult{Success: false, Message: "Message target not found", Status: http.StatusNotFound}
				}
				if errors.Is(lookupErr, errReactionTargetIneligible) {
					return approvalExecResult{Success: false, Message: "Message target is not eligible", Status: http.StatusConflict}
				}
				if lookupErr != nil {
					return approvalExecResult{Success: false, Message: "Message target lookup failed", Status: http.StatusInternalServerError}
				}
				if _, buildErr := buildReactionMessage(chat, freshTarget, messageID, emoji); errors.Is(buildErr, errReactionTargetIneligible) {
					return approvalExecResult{Success: false, Message: "Message target identity is not verified", Status: http.StatusConflict}
				} else if buildErr != nil {
					return approvalExecResult{Success: false, Message: "Invalid request format", Status: http.StatusBadRequest}
				}
				ctx, cancel := context.WithTimeout(execCtx, sendRequestTimeout)
				defer cancel()
				success, message := reactions.send(ctx, chat, messageID, freshTarget, emoji)
				status := http.StatusOK
				if !success {
					status = http.StatusBadGateway
				}
				return approvalExecResult{Success: success, Message: message, Status: status}
			})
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
		policy := loadRuntimePolicy()
		if media == nil || !policy.capabilityEnabled("WHATSAPP_MCP_ENABLE_MEDIA_DOWNLOAD") {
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
		if !textRecipientJID.MatchString(req.ChatJID) {
			http.Error(w, "Invalid chat JID", http.StatusBadRequest)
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
		if !policy.recipientAllowed(req.ChatJID) {
			if !policy.approvalQueueEnabled() || approvals == nil {
				http.Error(w, "Recipient is not allowed", http.StatusForbidden)
				return
			}
			frozenReq := req
			preview := fmt.Sprintf("download media %s", req.MessageID)
			writePendingApproval(w, approvals, "download", req.ChatJID, preview, func(execCtx context.Context) approvalExecResult {
				if !loadRuntimePolicy().capabilityEnabled("WHATSAPP_MCP_ENABLE_MEDIA_DOWNLOAD") {
					return approvalExecResult{Success: false, Message: "Media downloads are disabled", Status: http.StatusForbidden}
				}
				ctx, cancel := context.WithTimeout(execCtx, 25*time.Second)
				defer cancel()
				resp, status := media.downloadMedia(ctx, frozenReq)
				return approvalExecResult{Success: resp.Success, Message: resp.Message, Path: resp.Path, Status: status}
			})
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), 25*time.Second)
		defer cancel()
		response, status := media.downloadMedia(ctx, req)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_ = json.NewEncoder(w).Encode(response)
	}))
	mux.HandleFunc("/api/action-status", protect(approvals.handleActionStatus))
	registerActionRoutes(mux, protect, actions, approvals)
	registerAgentRoutes(mux, agentSvc)
}

func registerRESTRoutesWithActions(mux *http.ServeMux, sendText sendTextFunc, reactions *reactionService, actions *actionService) {
	registerRESTRoutesWithReactions(mux, sendText, reactions, actions)
}

type bridgeOptions struct {
	pairOnly      bool
	isInteractive func() bool
}

func parseBridgeArgs(args []string) (bridgeOptions, error) {
	flags := flag.NewFlagSet("whatsapp-bridge", flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	pairOnly := flags.Bool("pair-only", false, "pair or verify WhatsApp session, then exit")
	if err := flags.Parse(args); err != nil {
		return bridgeOptions{}, err
	}
	if flags.NArg() != 0 {
		return bridgeOptions{}, fmt.Errorf("unexpected arguments")
	}
	return bridgeOptions{pairOnly: *pairOnly}, nil
}

const postLoginWaitTimeout = 45 * time.Second

var errLoginTimeout = errors.New("timed out waiting for WhatsApp login to complete")

func pairOnlyExitStatus(connected, loggedIn, canceled bool) int {
	if canceled || !connected || !loggedIn {
		return 1
	}
	return 0
}

func waitForSessionLogin(
	ctx context.Context,
	connectedCh <-chan struct{},
	loginErrCh <-chan error,
	isReady func() bool,
	timeout time.Duration,
) error {
	if isReady() {
		return nil
	}
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case err := <-loginErrCh:
		return err
	case <-connectedCh:
		if isReady() {
			return nil
		}
		return errors.New("WhatsApp connected event arrived without an active logged-in session")
	case <-timer.C:
		if isReady() {
			return nil
		}
		return errLoginTimeout
	}
}

func main() {
	opts, err := parseBridgeArgs(os.Args[1:])
	if err != nil {
		fmt.Fprintf(os.Stderr, "whatsapp-bridge: %v\n", err)
		os.Exit(2)
	}
	ctx, stopSignals := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	status := runWithOptions(ctx, opts)
	stopSignals()
	os.Exit(status)
}

func run(ctx context.Context) int {
	return runWithOptions(ctx, bridgeOptions{})
}

func runWithOptions(ctx context.Context, opts bridgeOptions) int {
	ctx, cancelBridge := context.WithCancel(ctx)
	defer cancelBridge()

	isInteractive := opts.isInteractive
	if isInteractive == nil {
		isInteractive = stdoutIsInteractive
	}

	serverFailed := make(chan struct{})
	statusAfterCancel := func() int {
		if opts.pairOnly {
			return 1
		}
		select {
		case <-serverFailed:
			return 1
		default:
			return 0
		}
	}

	lifecycle := newLifecycleLogger(os.Stderr)
	lifecycle.Info(eventBridgeStart)

	logger := waLog.Stdout("Client", "INFO", true)
	logger.Infof("Starting WhatsApp client...")

	work := newBridgeWork()
	workCtx, cancelWork := context.WithCancel(context.Background())
	defer cancelWork()
	if ctx.Err() != nil {
		return statusAfterCancel()
	}
	dsn, err := storeDSN("whatsapp.db")
	if err != nil {
		if ctx.Err() != nil {
			return statusAfterCancel()
		}
		logger.Errorf("Failed to prepare session store; check WHATSAPP_MCP_DATA_DIR and filesystem permissions")
		return 1
	}
	var mux *http.ServeMux
	var readiness *bridgeReadiness
	var server *http.Server
	var opsServer *http.Server
	var opsSockPath string
	var approvals *approvalQueue
	if !opts.pairOnly {
		approvals = newApprovalQueue(nil)
		mux = http.NewServeMux()
		readiness = newBridgeReadiness()
		server = newRESTServer(8080, mux, readiness)
		server.Handler = work.admitHTTP(server.Handler)
		server.BaseContext = func(net.Listener) context.Context { return workCtx }
		listener, err := (&net.ListenConfig{}).Listen(ctx, "tcp4", server.Addr)
		if err != nil {
			if ctx.Err() != nil {
				return statusAfterCancel()
			}
			logger.Errorf("Failed to listen on loopback for bridge HTTP")
			return 1
		}
		defer listener.Close()
		defer server.Close()
		opsSockPath, err = resolveOpsSocketPath()
		if err != nil {
			logger.Errorf("Failed to resolve ops socket path: %v", err)
			return 1
		}
		opsListener, err := listenOpsSocket(opsSockPath)
		if err != nil {
			logger.Errorf("Failed to listen on private ops socket: %v", err)
			return 1
		}
		opsServer = newOpsServer(approvals)
		opsServer.Handler = work.admitHTTP(opsServer.Handler)
		opsServer.BaseContext = func(net.Listener) context.Context { return workCtx }
		defer func() {
			_ = opsServer.Close()
			_ = opsListener.Close()
			_ = os.Remove(opsSockPath)
		}()
		if ctx.Err() != nil {
			return statusAfterCancel()
		}
		go func() {
			if err := server.Serve(listener); err != nil && !errors.Is(err, http.ErrServerClosed) {
				logger.Errorf("Bridge HTTP server stopped unexpectedly")
				close(serverFailed)
				cancelBridge()
			}
		}()
		go func() {
			if err := opsServer.Serve(opsListener); err != nil && !errors.Is(err, http.ErrServerClosed) {
				logger.Errorf("Bridge ops socket stopped unexpectedly")
				cancelBridge()
			}
		}()
	}

	container, err := sqlstore.New(ctx, "sqlite3", dsn, waLog.Noop)
	if err != nil {
		if ctx.Err() != nil {
			return statusAfterCancel()
		}
		logger.Errorf("Failed to open session store")
		return 1
	}
	dialed := false
	var closeContainerOnce sync.Once
	closeSession := func() error {
		var err error
		closeContainerOnce.Do(func() { err = container.Close() })
		return err
	}
	defer func() {
		if !dialed {
			_ = closeSession()
		}
	}()

	deviceStore, err := container.GetFirstDevice(ctx)
	if err != nil {
		if ctx.Err() != nil {
			return statusAfterCancel()
		}
		logger.Errorf("Failed to get device")
		return 1
	}

	client := whatsmeow.NewClient(deviceStore, waLog.Noop)
	if client == nil {
		if ctx.Err() != nil {
			return statusAfterCancel()
		}
		logger.Errorf("Failed to create WhatsApp client")
		return 1
	}
	client.InitialAutoReconnect = false
	client.AutoReconnectHook = runtimeReconnectHook(ctx, lifecycle, cancelBridge)
	configureMediaHTTPClient(client)
	readiness.setConnected(func() bool { return client.IsConnected() && client.IsLoggedIn() })

	messageStore, err := NewMessageStore(ctx)
	if err != nil {
		if ctx.Err() != nil {
			return statusAfterCancel()
		}
		logger.Errorf("Failed to initialize message store")
		return 1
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
		if opsServer != nil {
			if err := opsServer.Shutdown(budget); err != nil {
				_ = opsServer.Close()
			}
		}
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

	own := &accountIdentity{}
	own.Set(snapshotOwnIDs(deviceStore))

	connectedCh := make(chan struct{})
	var markConnectedOnce sync.Once
	loginErrCh := make(chan error, 1)
	reportLoginErr := func(err error) {
		select {
		case loginErrCh <- err:
		default:
		}
	}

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
			own.Set(v.ID)

		case *events.Connected:
			logger.Infof("Connected to WhatsApp")
			markConnectedOnce.Do(func() { close(connectedCh) })

		case *events.ConnectFailure:
			reportLoginErr(fmt.Errorf("WhatsApp connect failure (reason %d)", int(v.Reason)))

		case *events.TemporaryBan:
			reportLoginErr(fmt.Errorf("WhatsApp temporary ban (code %d)", int(v.Code)))

		case *events.ClientOutdated:
			reportLoginErr(errors.New("WhatsApp client version outdated"))

		case *events.LoggedOut:
			readiness.markLoggedOut()
			logger.Warnf("Device logged out, please scan QR code to log in again")
			handleTerminalDisconnect(lifecycle, v, cancelBridge)

		case *events.StreamReplaced:
			logger.Warnf("Another process connected with the same keys; shutting down")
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
	if opts.pairOnly && pairing && !isInteractive() {
		fmt.Fprintln(os.Stderr, "stdout is not an interactive terminal; --pair-only requires a TTY to display the QR code")
		return 1
	}
	var connected, paired bool
	if err := withStartupCancellation(ctx, cancelSocket, func() error {
		if pairing {
			if !isInteractive() {
				fmt.Fprintln(os.Stderr, "stdout is not an interactive terminal; QR codes will not be displayed")
			}
			lifecycle.Info(eventPairingStart)
			if err := pairNewClient(ctx, client.GetQRChannel, connect, qrPairingTimeout, renderQRCode); err != nil {
				return err
			}
			paired = true
			lifecycle.Info(eventPairingSucceeded)
			fmt.Println("\nQR scan accepted; waiting for WhatsApp login...")
		} else if err := connectWithRetry(ctx, connect, startupConnectMaxAttempts,
			startupConnectBaseDelay, startupConnectMaxDelay, rand.Float64, waitBackoff,
			retryNotice(lifecycle)); err != nil {
			return err
		}
		if err := waitForSessionLogin(ctx, connectedCh, loginErrCh, func() bool {
			return client.IsConnected() && client.IsLoggedIn()
		}, postLoginWaitTimeout); err != nil {
			return err
		}
		connected = client.IsConnected()
		return nil
	}); err != nil {
		if ctx.Err() != nil {
			return statusAfterCancel()
		}
		if pairing && !paired {
			emitPairingFailure(lifecycle, err)
			logger.Errorf("QR pairing did not complete")
		} else {
			lifecycle.Error(eventConnectFailed, "reason", reasonConnectError)
			if errors.Is(err, errLoginTimeout) {
				logger.Errorf("Timed out waiting for WhatsApp login to complete")
			} else {
				logger.Errorf("Failed to connect to WhatsApp")
			}
		}
		return 1
	}
	if !connected {
		logger.Errorf("Failed to establish stable connection")
		return 1
	}
	if ctx.Err() != nil {
		return statusAfterCancel()
	}
	if opts.pairOnly {
		status := pairOnlyExitStatus(connected, client.IsLoggedIn(), ctx.Err() != nil)
		if status != 0 {
			logger.Errorf("WhatsApp session is not logged in")
			return status
		}
		fmt.Println("\nWhatsApp session paired and verified; exiting.")
		return 0
	}

	registerRESTRoutesWithReactions(mux, func(ctx context.Context, recipient, text, replyToMessageID string, mentionAll bool) (bool, string, string, error) {
		jid, err := types.ParseJID(recipient)
		if err != nil {
			return false, "Invalid recipient JID", "", nil
		}
		reply, err := messageStore.lookupReplyTarget(ctx, recipient, replyToMessageID)
		if err != nil {
			return false, "Reply target rejected", "", err
		}
		var mention *groupMentionTarget
		if mentionAll {
			mention, err = resolveGroupMention(ctx, client, jid)
			if err != nil {
				return false, "Group mention target is not available", "", err
			}
		}
		ok, message, messageID := sendWhatsAppMessage(ctx, client, messageStore, own, jid, text, reply, mention, lifecycle)
		return ok, message, messageID, nil
	}, reactionServiceFor(client, messageStore, lifecycle), mediaServiceFor(client, messageStore, own, lifecycle), groupInfoServiceFor(client, lifecycle), profilePictureServiceFor(client, lifecycle), actionServiceFor(client, messageStore, lifecycle), messageStore, approvals, newAgentBackend(messageStore))
	readiness.markRoutesRegistered()
	fmt.Println("\nWhatsApp socket connected. Press Ctrl+C to stop.")
	<-ctx.Done()
	return statusAfterCancel()
}

const groupInfoNameTimeout = 5 * time.Second

var lookupGroupInfo = func(ctx context.Context, client *whatsmeow.Client, jid types.JID) (*types.GroupInfo, error) {
	return client.GetGroupInfo(ctx, jid)
}

func GetChatName(ctx context.Context, client *whatsmeow.Client, messageStore *MessageStore, jid types.JID, chatJID string, conversation interface{}, sender string, logger waLog.Logger) string {
	var existingName string
	err := messageStore.db.QueryRowContext(ctx, "SELECT name FROM chats WHERE jid = ?", chatJID).Scan(&existingName)
	if ctx.Err() != nil {
		return ""
	}
	if err == nil && existingName != "" {
		return existingName
	}

	var name string

	if jid.Server == "g.us" {

		if conversation != nil {
			var displayName, convName *string
			v := reflect.ValueOf(conversation)
			if v.Kind() == reflect.Pointer && !v.IsNil() {
				v = v.Elem()

				if displayNameField := v.FieldByName("DisplayName"); displayNameField.IsValid() && displayNameField.Kind() == reflect.Pointer && !displayNameField.IsNil() {
					dn := displayNameField.Elem().String()
					displayName = &dn
				}

				if nameField := v.FieldByName("Name"); nameField.IsValid() && nameField.Kind() == reflect.Pointer && !nameField.IsNil() {
					n := nameField.Elem().String()
					convName = &n
				}
			}

			if displayName != nil && *displayName != "" {
				name = *displayName
			} else if convName != nil && *convName != "" {
				name = *convName
			}
		}

		if name == "" && ctx.Err() == nil {
			infoCtx, cancel := context.WithTimeout(ctx, groupInfoNameTimeout)
			groupInfo, err := lookupGroupInfo(infoCtx, client, jid)
			cancel()
			if err == nil && groupInfo != nil && groupInfo.Name != "" {
				name = groupInfo.Name
			}
		}

	} else {

		contact, err := client.Store.Contacts.GetContact(ctx, jid)
		if err == nil && contact.FullName != "" {
			name = contact.FullName
		} else if sender != "" {
			name = sender
		} else {
			name = jid.User
		}

	}

	return name
}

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

		jid, err := types.ParseJID(chatJID)
		if err != nil {
			logger.Warnf("Skipped history conversation with invalid JID")
			continue
		}
		jid = jid.ToNonAD()
		chatJID = jid.String()

		if err := messageStore.storeReadStateSnapshot(ctx, chatJID, conversation); err != nil {
			logger.Warnf("Failed to store read state snapshot")
		}

		var name string
		nameResolved := false
		var batch []historyMessageWrite
		flushPending := func() bool {
			stored, ok := flushHistoryBatch(ctx, messageStore, batch, logger)
			syncedCount += stored
			batch = batch[:0]
			return ok
		}
		for _, entry := range conversation.GetMessages() {
			if ctx.Err() != nil {
				flushPending()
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
			if ctx.Err() != nil {
				flushPending()
				return
			}
			batch = append(batch, historyMessageWrite{
				id: key.GetID(), chatJID: chatJID, chatName: name, sender: sender, content: content,
				timestamp: time.Unix(int64(ts), 0), isFromMe: key.GetFromMe(),
				mediaType: mediaType, filename: filename, url: url,
				mediaKey: mediaKey, fileSHA256: fileSHA256, fileEncSHA256: fileEncSHA256,
				fileLength: fileLength, directPath: directPath,
			})
			if len(batch) >= historyWriteBatchSize && !flushPending() {
				return
			}
		}
		if !flushPending() {
			return
		}
	}

	fmt.Printf("History sync complete. Accepted %d messages.\n", syncedCount)
}
