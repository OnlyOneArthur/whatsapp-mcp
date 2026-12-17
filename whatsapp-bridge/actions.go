package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"sort"
	"strings"
	"time"

	"go.mau.fi/whatsmeow"
	waProto "go.mau.fi/whatsmeow/binary/proto"
	"go.mau.fi/whatsmeow/types"
	"google.golang.org/protobuf/proto"
)

const (
	maxEditMessageBytes     = 4096
	maxMarkReadIDs          = 50
	maxActionMessageIDBytes = 128
)

var (
	errActionTargetNotFound   = errors.New("message target not found")
	errActionTargetIneligible = errors.New("message target is not eligible")
	errActionMirrorConflict   = errors.New("message changed concurrently")
	errActionUnavailable      = errors.New("action transport unavailable")
)

type EditMessageRequest struct {
	ChatJID   string `json:"chat_jid"`
	MessageID string `json:"message_id"`
	Message   string `json:"message"`
}

type RevokeMessageRequest struct {
	ChatJID   string `json:"chat_jid"`
	MessageID string `json:"message_id"`
}

type MarkReadRequest struct {
	ChatJID    string   `json:"chat_jid"`
	MessageIDs []string `json:"message_ids"`
}

type actionPolicy struct {
	enabled bool
	allowed map[string]bool
}

func loadActionPolicy(envVar string) actionPolicy {
	runtime := loadRuntimePolicy()
	return actionPolicy{
		enabled: runtime.capabilityEnabled(envVar),
		allowed: runtime.allowedRecipients(),
	}
}

func (p actionPolicy) allows(chatJID string) bool {
	return textRecipientJID.MatchString(chatJID) && p.allowed[chatJID]
}

type actionTarget struct {
	Sender    string
	Content   string
	IsFromMe  bool
	MediaType string
}

type markReadTarget struct {
	ID     string
	Sender types.JID
}

func (store *MessageStore) lookupActionTarget(ctx context.Context, chatJID, messageID string) (actionTarget, error) {
	if store == nil {
		return actionTarget{}, fmt.Errorf("%w: store is unavailable", errActionTargetIneligible)
	}
	var target actionTarget
	err := store.db.QueryRowContext(ctx,
		`SELECT COALESCE(sender, ''), COALESCE(content, ''), COALESCE(is_from_me, 0), COALESCE(media_type, '')
		 FROM messages WHERE chat_jid = ? AND id = ?`,
		chatJID, messageID).Scan(&target.Sender, &target.Content, &target.IsFromMe, &target.MediaType)
	if errors.Is(err, sql.ErrNoRows) {
		return actionTarget{}, errActionTargetNotFound
	}
	if err != nil {
		return actionTarget{}, err
	}
	return target, nil
}

func (store *MessageStore) lookupEditTarget(ctx context.Context, chatJID, messageID string) (actionTarget, error) {
	target, err := store.lookupActionTarget(ctx, chatJID, messageID)
	if err != nil {
		return actionTarget{}, err
	}
	if !target.IsFromMe || target.Content == revokedMessageContent || target.MediaType != "" {
		return actionTarget{}, fmt.Errorf("%w: message is not an editable own text message", errActionTargetIneligible)
	}
	return target, nil
}

func (store *MessageStore) lookupRevokeTarget(ctx context.Context, chatJID, messageID string) (actionTarget, error) {
	target, err := store.lookupActionTarget(ctx, chatJID, messageID)
	if err != nil {
		return actionTarget{}, err
	}
	if !target.IsFromMe || target.Content == revokedMessageContent {
		return actionTarget{}, fmt.Errorf("%w: message is not an eligible own message", errActionTargetIneligible)
	}
	return target, nil
}

func (store *MessageStore) lookupMarkReadTargets(ctx context.Context, chat types.JID, ids []string) ([]markReadTarget, error) {
	if store == nil {
		return nil, fmt.Errorf("%w: store is unavailable", errActionTargetIneligible)
	}
	targets := make([]markReadTarget, 0, len(ids))
	for _, id := range ids {
		var isFromMe bool
		var sender string
		err := store.db.QueryRowContext(ctx,
			`SELECT COALESCE(is_from_me, 0), COALESCE(sender, '')
			 FROM messages WHERE chat_jid = ? AND id = ?`,
			chat.String(), id).Scan(&isFromMe, &sender)
		if errors.Is(err, sql.ErrNoRows) {
			return nil, errActionTargetNotFound
		}
		if err != nil {
			return nil, err
		}
		if isFromMe {
			return nil, fmt.Errorf("%w: outbound messages cannot be marked read", errActionTargetIneligible)
		}
		var senderJID types.JID
		if chat.Server == types.GroupServer {
			parsed, parseErr := types.ParseJID(sender)
			if parseErr != nil || parsed.User == "" || parsed.Server == "" ||
				parsed.Server == types.GroupServer || parsed.Server == types.BroadcastServer ||
				parsed.Server == types.NewsletterServer || parsed.Server == types.BotServer {
				return nil, fmt.Errorf("%w: group sender is not verified", errActionTargetIneligible)
			}
			senderJID = parsed.ToNonAD()
		}
		targets = append(targets, markReadTarget{ID: id, Sender: senderJID})
	}
	return targets, nil
}

func (store *MessageStore) updateEditedMessageContent(ctx context.Context, chatJID, messageID, expectedContent, newContent string) error {
	if store == nil {
		return errors.New("message store unavailable")
	}
	result, err := store.db.ExecContext(ctx,
		`UPDATE messages SET content = ?
		 WHERE chat_jid = ? AND id = ? AND is_from_me = 1
		   AND COALESCE(content, '') = ? AND COALESCE(media_type, '') = ''`,
		newContent, chatJID, messageID, expectedContent)
	if err != nil {
		return err
	}
	rows, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if rows == 0 {
		return errActionMirrorConflict
	}
	return nil
}

func (store *MessageStore) updateRevokedMessageContent(ctx context.Context, chatJID, messageID string) error {
	if store == nil {
		return errors.New("message store unavailable")
	}
	result, err := store.db.ExecContext(ctx,
		`UPDATE messages SET content = ?
		 WHERE chat_jid = ? AND id = ? AND is_from_me = 1 AND COALESCE(content, '') != ?`,
		revokedMessageContent, chatJID, messageID, revokedMessageContent)
	if err != nil {
		return err
	}
	rows, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if rows == 0 {
		return errActionMirrorConflict
	}
	return nil
}

type actionService struct {
	lookupEdit     func(ctx context.Context, chatJID, messageID string) (actionTarget, error)
	lookupRevoke   func(ctx context.Context, chatJID, messageID string) (actionTarget, error)
	lookupMarkRead func(ctx context.Context, chat types.JID, ids []string) ([]markReadTarget, error)
	edit           func(ctx context.Context, chat types.JID, messageID, newText string) (bool, string)
	revoke         func(ctx context.Context, chat types.JID, messageID string) (bool, string)
	markRead       markReadFunc
	store          *MessageStore
	lifecycle      *slog.Logger
}

type markReadFunc func(ctx context.Context, ids []types.MessageID, timestamp time.Time, chat, sender types.JID) error

func actionServiceFor(client *whatsmeow.Client, messageStore *MessageStore, lifecycle *slog.Logger) *actionService {
	return &actionService{
		lookupEdit:     messageStore.lookupEditTarget,
		lookupRevoke:   messageStore.lookupRevokeTarget,
		lookupMarkRead: messageStore.lookupMarkReadTargets,
		edit: func(ctx context.Context, chat types.JID, messageID, newText string) (bool, string) {
			return sendWhatsAppEdit(ctx, client, lifecycle, chat, messageID, newText)
		},
		revoke: func(ctx context.Context, chat types.JID, messageID string) (bool, string) {
			return sendWhatsAppRevoke(ctx, client, lifecycle, chat, messageID)
		},
		markRead: func(ctx context.Context, ids []types.MessageID, timestamp time.Time, chat, sender types.JID) error {
			return sendWhatsAppMarkRead(ctx, client, ids, timestamp, chat, sender)
		},
		store:     messageStore,
		lifecycle: lifecycle,
	}
}

func sendWhatsAppEdit(ctx context.Context, client *whatsmeow.Client, lifecycle *slog.Logger, chat types.JID, messageID, newText string) (bool, string) {
	if client == nil || !client.IsConnected() {
		emitMessageEditFailure(lifecycle, whatsmeow.ErrNotConnected)
		return false, "Not connected to WhatsApp"
	}
	return deliverEdit(ctx, client, client.SendMessage, lifecycle, chat, messageID, newText)
}

func deliverEdit(ctx context.Context, client *whatsmeow.Client, send sendMessageFunc, lifecycle *slog.Logger, chat types.JID, messageID, newText string) (bool, string) {
	if client == nil {
		emitMessageEditFailure(lifecycle, errActionUnavailable)
		return false, "Message edit failed; delivery may be unknown"
	}
	msg := client.BuildEdit(chat, types.MessageID(messageID), &waProto.Message{Conversation: proto.String(newText)})
	if _, err := send(ctx, chat, msg); err != nil {
		emitMessageEditFailure(lifecycle, err)
		return false, "Message edit failed; delivery may be unknown"
	}
	return true, "Message edited"
}

func sendWhatsAppRevoke(ctx context.Context, client *whatsmeow.Client, lifecycle *slog.Logger, chat types.JID, messageID string) (bool, string) {
	if client == nil || !client.IsConnected() {
		emitMessageRevokeFailure(lifecycle, whatsmeow.ErrNotConnected)
		return false, "Not connected to WhatsApp"
	}
	return deliverRevoke(ctx, client, client.SendMessage, lifecycle, chat, messageID)
}

func deliverRevoke(ctx context.Context, client *whatsmeow.Client, send sendMessageFunc, lifecycle *slog.Logger, chat types.JID, messageID string) (bool, string) {
	if client == nil {
		emitMessageRevokeFailure(lifecycle, errActionUnavailable)
		return false, "Message revocation failed; delivery may be unknown"
	}
	msg := client.BuildRevoke(chat, types.EmptyJID, types.MessageID(messageID))
	if _, err := send(ctx, chat, msg); err != nil {
		emitMessageRevokeFailure(lifecycle, err)
		return false, "Message revocation failed; delivery may be unknown"
	}
	return true, "Message revoked"
}

func sendWhatsAppMarkRead(ctx context.Context, client *whatsmeow.Client, ids []types.MessageID, timestamp time.Time, chat, sender types.JID) error {
	if client == nil || !client.IsConnected() {
		return whatsmeow.ErrNotConnected
	}
	return client.MarkRead(ctx, ids, timestamp, chat, sender)
}

func deliverMarkRead(ctx context.Context, send markReadFunc, lifecycle *slog.Logger, chat types.JID, targets []markReadTarget) (bool, string) {
	if send == nil {
		send = func(context.Context, []types.MessageID, time.Time, types.JID, types.JID) error {
			return errActionUnavailable
		}
	}
	timestamp := time.Now()
	if chat.Server == types.GroupServer {
		type group struct {
			sender types.JID
			ids    []types.MessageID
		}
		groups := make(map[string]*group)
		for _, target := range targets {
			key := target.Sender.ToNonAD().String()
			entry := groups[key]
			if entry == nil {
				entry = &group{sender: target.Sender.ToNonAD()}
				groups[key] = entry
			}
			entry.ids = append(entry.ids, types.MessageID(target.ID))
		}
		keys := make([]string, 0, len(groups))
		for key := range groups {
			keys = append(keys, key)
		}
		sort.Strings(keys)
		failed := false
		for _, key := range keys {
			entry := groups[key]
			if err := send(ctx, entry.ids, timestamp, chat, entry.sender); err != nil {
				emitMarkReadFailure(lifecycle, err)
				failed = true
			}
		}
		if failed {
			return false, "Read receipt delivery may be unknown"
		}
		return true, "Messages marked read"
	}

	ids := make([]types.MessageID, 0, len(targets))
	for _, target := range targets {
		ids = append(ids, types.MessageID(target.ID))
	}
	if err := send(ctx, ids, timestamp, chat, types.EmptyJID); err != nil {
		emitMarkReadFailure(lifecycle, err)
		return false, "Read receipt delivery may be unknown"
	}
	return true, "Messages marked read"
}

func decodeActionJSON(w http.ResponseWriter, r *http.Request, dst any) bool {
	if err := decodeBoundedJSON(w, r, dst); err != nil {
		var oversized *http.MaxBytesError
		if errors.As(err, &oversized) {
			http.Error(w, "Request too large", http.StatusRequestEntityTooLarge)
		} else {
			http.Error(w, "Invalid request format", http.StatusBadRequest)
		}
		return false
	}
	return true
}

func parseActionChat(chatJID string) (types.JID, bool) {
	chat, err := types.ParseJID(chatJID)
	if err != nil || chat.String() != chatJID || chat.User == "" {
		return types.JID{}, false
	}
	switch chat.Server {
	case types.DefaultUserServer, types.GroupServer:
		return chat, true
	default:
		return types.JID{}, false
	}
}

func actionMessageID(raw string) (string, bool) {
	id := strings.TrimSpace(raw)
	if id == "" || len(id) > maxActionMessageIDBytes {
		return "", false
	}
	return id, true
}

func mapLookupError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, errActionTargetNotFound):
		http.Error(w, "Message target not found", http.StatusNotFound)
	case errors.Is(err, errActionTargetIneligible):
		http.Error(w, "Message target is not eligible", http.StatusConflict)
	default:
		http.Error(w, "Message target lookup failed", http.StatusInternalServerError)
	}
}

func persistActionMirror(ctx context.Context, actions *actionService, update func(context.Context) error) {
	if actions == nil || actions.store == nil {
		return
	}
	persistCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), mirrorStoreTimeout)
	defer cancel()
	if err := update(persistCtx); err != nil {
		emitStoreFailure(actions.lifecycle)
	}
}

func writeActionResponse(w http.ResponseWriter, success bool, message string) {
	w.Header().Set("Content-Type", "application/json")
	if !success {
		w.WriteHeader(http.StatusBadGateway)
	}
	_ = json.NewEncoder(w).Encode(SendMessageResponse{Success: success, Message: message})
}

func registerActionRoutes(mux *http.ServeMux, protect func(http.HandlerFunc) http.HandlerFunc, actions *actionService, approvals *approvalQueue) {
	mux.HandleFunc("/api/edit", protect(func(w http.ResponseWriter, r *http.Request) {
		policy := loadActionPolicy("WHATSAPP_MCP_ENABLE_MESSAGE_EDIT")
		runtime := loadRuntimePolicy()
		if !policy.enabled {
			http.Error(w, "Message editing is disabled", http.StatusForbidden)
			return
		}
		var req EditMessageRequest
		if !decodeActionJSON(w, r, &req) {
			return
		}
		recipientAllowed := policy.allows(req.ChatJID)
		if !recipientAllowed && (!runtime.approvalQueueEnabled() || approvals == nil) {
			http.Error(w, "Recipient is not allowed", http.StatusForbidden)
			return
		}
		if actions == nil || actions.lookupEdit == nil || actions.edit == nil {
			http.Error(w, "Message editing is unavailable", http.StatusServiceUnavailable)
			return
		}
		chat, ok := parseActionChat(req.ChatJID)
		if !ok {
			http.Error(w, "Invalid chat JID", http.StatusBadRequest)
			return
		}
		messageID, ok := actionMessageID(req.MessageID)
		if !ok {
			http.Error(w, "Message id is required", http.StatusBadRequest)
			return
		}
		newText := strings.TrimSpace(req.Message)
		if newText == "" {
			http.Error(w, "Message is required", http.StatusBadRequest)
			return
		}
		if len(newText) > maxEditMessageBytes {
			http.Error(w, "Message is too long", http.StatusBadRequest)
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), sendRequestTimeout)
		defer cancel()
		target, err := actions.lookupEdit(ctx, req.ChatJID, messageID)
		if err != nil {
			mapLookupError(w, err)
			return
		}
		if !recipientAllowed {
			chatJID := req.ChatJID
			preview := fmt.Sprintf("edit %s -> %s", messageID, newText)
			writePendingApproval(w, approvals, "edit", chatJID, preview, func(execCtx context.Context) approvalExecResult {
				if !loadRuntimePolicy().capabilityEnabled("WHATSAPP_MCP_ENABLE_MESSAGE_EDIT") {
					return approvalExecResult{Success: false, Message: "Message editing is disabled", Status: http.StatusForbidden}
				}
				callCtx, callCancel := context.WithTimeout(execCtx, sendRequestTimeout)
				defer callCancel()
				freshTarget, lookupErr := actions.lookupEdit(callCtx, chatJID, messageID)
				if lookupErr != nil {
					status := http.StatusInternalServerError
					msg := "Message target lookup failed"
					switch {
					case errors.Is(lookupErr, errActionTargetNotFound):
						status = http.StatusNotFound
						msg = "Message target not found"
					case errors.Is(lookupErr, errActionTargetIneligible):
						status = http.StatusConflict
						msg = "Message target is not eligible"
					}
					return approvalExecResult{Success: false, Message: msg, Status: status}
				}
				success, message := actions.edit(callCtx, chat, messageID, newText)
				if success {
					persistActionMirror(callCtx, actions, func(persistCtx context.Context) error {
						return actions.store.updateEditedMessageContent(persistCtx, chatJID, messageID, freshTarget.Content, newText)
					})
					return approvalExecResult{Success: true, Message: message, Status: http.StatusOK}
				}
				return approvalExecResult{Success: false, Message: message, Status: http.StatusBadGateway}
			})
			return
		}
		success, message := actions.edit(ctx, chat, messageID, newText)
		if success {
			persistActionMirror(ctx, actions, func(persistCtx context.Context) error {
				return actions.store.updateEditedMessageContent(persistCtx, req.ChatJID, messageID, target.Content, newText)
			})
		}
		writeActionResponse(w, success, message)
	}))

	mux.HandleFunc("/api/revoke", protect(func(w http.ResponseWriter, r *http.Request) {
		policy := loadActionPolicy("WHATSAPP_MCP_ENABLE_MESSAGE_REVOKE")
		runtime := loadRuntimePolicy()
		if !policy.enabled {
			http.Error(w, "Message revocation is disabled", http.StatusForbidden)
			return
		}
		var req RevokeMessageRequest
		if !decodeActionJSON(w, r, &req) {
			return
		}
		recipientAllowed := policy.allows(req.ChatJID)
		if !recipientAllowed && (!runtime.approvalQueueEnabled() || approvals == nil) {
			http.Error(w, "Recipient is not allowed", http.StatusForbidden)
			return
		}
		if actions == nil || actions.lookupRevoke == nil || actions.revoke == nil {
			http.Error(w, "Message revocation is unavailable", http.StatusServiceUnavailable)
			return
		}
		chat, ok := parseActionChat(req.ChatJID)
		if !ok {
			http.Error(w, "Invalid chat JID", http.StatusBadRequest)
			return
		}
		messageID, ok := actionMessageID(req.MessageID)
		if !ok {
			http.Error(w, "Message id is required", http.StatusBadRequest)
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), sendRequestTimeout)
		defer cancel()
		if _, err := actions.lookupRevoke(ctx, req.ChatJID, messageID); err != nil {
			mapLookupError(w, err)
			return
		}
		if !recipientAllowed {
			chatJID := req.ChatJID
			preview := fmt.Sprintf("revoke %s", messageID)
			writePendingApproval(w, approvals, "revoke", chatJID, preview, func(execCtx context.Context) approvalExecResult {
				if !loadRuntimePolicy().capabilityEnabled("WHATSAPP_MCP_ENABLE_MESSAGE_REVOKE") {
					return approvalExecResult{Success: false, Message: "Message revocation is disabled", Status: http.StatusForbidden}
				}
				callCtx, callCancel := context.WithTimeout(execCtx, sendRequestTimeout)
				defer callCancel()
				if _, lookupErr := actions.lookupRevoke(callCtx, chatJID, messageID); lookupErr != nil {
					status := http.StatusInternalServerError
					msg := "Message target lookup failed"
					switch {
					case errors.Is(lookupErr, errActionTargetNotFound):
						status = http.StatusNotFound
						msg = "Message target not found"
					case errors.Is(lookupErr, errActionTargetIneligible):
						status = http.StatusConflict
						msg = "Message target is not eligible"
					}
					return approvalExecResult{Success: false, Message: msg, Status: status}
				}
				success, message := actions.revoke(callCtx, chat, messageID)
				if success {
					persistActionMirror(callCtx, actions, func(persistCtx context.Context) error {
						return actions.store.updateRevokedMessageContent(persistCtx, chatJID, messageID)
					})
					return approvalExecResult{Success: true, Message: message, Status: http.StatusOK}
				}
				return approvalExecResult{Success: false, Message: message, Status: http.StatusBadGateway}
			})
			return
		}
		success, message := actions.revoke(ctx, chat, messageID)
		if success {
			persistActionMirror(ctx, actions, func(persistCtx context.Context) error {
				return actions.store.updateRevokedMessageContent(persistCtx, req.ChatJID, messageID)
			})
		}
		writeActionResponse(w, success, message)
	}))

	mux.HandleFunc("/api/mark-read", protect(func(w http.ResponseWriter, r *http.Request) {
		policy := loadActionPolicy("WHATSAPP_MCP_ENABLE_MARK_READ")
		runtime := loadRuntimePolicy()
		if !policy.enabled {
			http.Error(w, "Read receipts are disabled", http.StatusForbidden)
			return
		}
		var req MarkReadRequest
		if !decodeActionJSON(w, r, &req) {
			return
		}
		recipientAllowed := policy.allows(req.ChatJID)
		if !recipientAllowed && (!runtime.approvalQueueEnabled() || approvals == nil) {
			http.Error(w, "Recipient is not allowed", http.StatusForbidden)
			return
		}
		if actions == nil || actions.lookupMarkRead == nil {
			http.Error(w, "Read receipts are unavailable", http.StatusServiceUnavailable)
			return
		}
		chat, ok := parseActionChat(req.ChatJID)
		if !ok {
			http.Error(w, "Invalid chat JID", http.StatusBadRequest)
			return
		}
		if len(req.MessageIDs) == 0 || len(req.MessageIDs) > maxMarkReadIDs {
			http.Error(w, "Invalid message ids", http.StatusBadRequest)
			return
		}
		ids := make([]string, 0, len(req.MessageIDs))
		seen := make(map[string]bool, len(req.MessageIDs))
		for _, raw := range req.MessageIDs {
			id, ok := actionMessageID(raw)
			if !ok {
				http.Error(w, "Invalid message id", http.StatusBadRequest)
				return
			}
			if !seen[id] {
				seen[id] = true
				ids = append(ids, id)
			}
		}
		ctx, cancel := context.WithTimeout(r.Context(), sendRequestTimeout)
		defer cancel()
		targets, err := actions.lookupMarkRead(ctx, chat, ids)
		if err != nil {
			mapLookupError(w, err)
			return
		}
		if !recipientAllowed {
			chatJID := req.ChatJID
			frozenIDs := append([]string(nil), ids...)
			preview := fmt.Sprintf("mark_read %d message(s)", len(frozenIDs))
			writePendingApproval(w, approvals, "mark_read", chatJID, preview, func(execCtx context.Context) approvalExecResult {
				if !loadRuntimePolicy().capabilityEnabled("WHATSAPP_MCP_ENABLE_MARK_READ") {
					return approvalExecResult{Success: false, Message: "Read receipts are disabled", Status: http.StatusForbidden}
				}
				callCtx, callCancel := context.WithTimeout(execCtx, sendRequestTimeout)
				defer callCancel()
				freshTargets, lookupErr := actions.lookupMarkRead(callCtx, chat, frozenIDs)
				if lookupErr != nil {
					status := http.StatusInternalServerError
					msg := "Message target lookup failed"
					switch {
					case errors.Is(lookupErr, errActionTargetNotFound):
						status = http.StatusNotFound
						msg = "Message target not found"
					case errors.Is(lookupErr, errActionTargetIneligible):
						status = http.StatusConflict
						msg = "Message target is not eligible"
					}
					return approvalExecResult{Success: false, Message: msg, Status: status}
				}
				success, message := deliverMarkRead(callCtx, actions.markRead, actions.lifecycle, chat, freshTargets)
				if success {
					return approvalExecResult{Success: true, Message: message, Status: http.StatusOK}
				}
				return approvalExecResult{Success: false, Message: message, Status: http.StatusBadGateway}
			})
			return
		}
		success, message := deliverMarkRead(ctx, actions.markRead, actions.lifecycle, chat, targets)
		writeActionResponse(w, success, message)
	}))
}
