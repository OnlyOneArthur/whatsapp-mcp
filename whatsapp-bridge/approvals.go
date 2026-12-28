package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"regexp"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

const (
	maxPendingApprovals = 32
	maxApprovalHistory  = 1024
	approvalTTL         = 10 * time.Minute
	maxApprovalPreview  = 160
	maxOpsSocketPathLen = 104
	opsRequestBodyLimit = 4 << 10
	opsSocketFilename   = "ops.sock"
	opsSocketEnvName    = "WHATSAPP_MCP_OPS_SOCKET"
)

var (
	approvalIDPattern         = regexp.MustCompile(`^apr_[0-9a-f]{16}$`)
	errApprovalQueueFull      = errors.New("approval queue is full")
	errApprovalExpired        = errors.New("approval request is expired")
	errApprovalDuplicate      = errors.New("approval request already exists")
	errApprovalAlreadyClaimed = errors.New("approval request is no longer pending")
	notifySem                 = make(chan struct{}, 2)
)

type ApprovalPendingResponse struct {
	Success    bool   `json:"success"`
	Status     string `json:"status"`
	ApprovalID string `json:"approval_id"`
	ExpiresAt  string `json:"expires_at"`
	Message    string `json:"message"`
}

type ApprovalView struct {
	ID        string `json:"id"`
	Action    string `json:"action"`
	Recipient string `json:"recipient"`
	Preview   string `json:"preview"`
	CreatedAt string `json:"created_at"`
	ExpiresAt string `json:"expires_at"`
}

type ApprovalListResponse struct {
	Pending []ApprovalView `json:"pending"`
}

type ApprovalDecisionRequest struct {
	ID string `json:"id"`
}

type ApprovalDecisionResponse struct {
	Success   bool   `json:"success"`
	Status    string `json:"status"`
	ID        string `json:"id"`
	Action    string `json:"action,omitempty"`
	Recipient string `json:"recipient,omitempty"`
	Message   string `json:"message"`
	MessageID string `json:"message_id,omitempty"`
	Path      string `json:"path,omitempty"`
}

type approvalExecResult struct {
	Success   bool
	Message   string
	MessageID string
	Path      string
	Status    int
}

type approvalExecFunc func(ctx context.Context) approvalExecResult

type pendingApproval struct {
	view     ApprovalView
	exp      time.Time
	exec     approvalExecFunc
	claimErr error
}

type approvalHistoryEntry struct {
	status string
	exp    time.Time
}

type approvalQueue struct {
	mu           sync.Mutex
	items        map[string]*pendingApproval
	order        []string
	history      map[string]*approvalHistoryEntry
	historyOrder []string
	now          func() time.Time
	notify       func(action, recipient, id string)
	agentActions *agentStore
}

func newApprovalQueue(notify func(action, recipient, id string)) *approvalQueue {
	if notify == nil {
		notify = defaultDesktopNotify
	}
	return &approvalQueue{
		items:   make(map[string]*pendingApproval),
		history: make(map[string]*approvalHistoryEntry),
		now:     time.Now,
		notify:  notify,
	}
}

func (q *approvalQueue) attachAgentActions(store *agentStore) {
	if q == nil {
		return
	}
	q.mu.Lock()
	defaultClock := q.now == nil || reflect.ValueOf(q.now).Pointer() == reflect.ValueOf(time.Now).Pointer()
	q.agentActions = store
	if store != nil && defaultClock {
		q.now = func() time.Time { return store.currentTime() }
	}
	q.mu.Unlock()
}

func (q *approvalQueue) hasPending(id string) bool {
	if q == nil {
		return false
	}
	now := q.now().UTC()
	q.mu.Lock()
	defer q.mu.Unlock()
	q.pruneLocked(now)
	_, ok := q.items[id]
	return ok
}

func (q *approvalQueue) addPendingExact(view ApprovalView, exp time.Time, execFn approvalExecFunc, notify bool) error {
	if q == nil {
		return errors.New("approval queue is unavailable")
	}
	if !approvalIDPattern.MatchString(view.ID) || view.Action == "" || view.Recipient == "" ||
		view.CreatedAt == "" || view.ExpiresAt == "" {
		return errors.New("invalid approval request")
	}
	now := q.now().UTC()
	q.mu.Lock()
	q.pruneLocked(now)
	if _, exists := q.items[view.ID]; exists {
		q.mu.Unlock()
		return errApprovalDuplicate
	}
	if !exp.After(now) {
		q.mu.Unlock()
		return errApprovalExpired
	}
	if len(q.items) >= maxPendingApprovals {
		q.mu.Unlock()
		return errApprovalQueueFull
	}
	view.Preview = sanitizeApprovalPreview(view.Preview)
	q.items[view.ID] = &pendingApproval{view: view, exp: exp, exec: execFn}
	q.order = append(q.order, view.ID)
	notifyFn := q.notify
	q.mu.Unlock()
	if notify && notifyFn != nil && loadRuntimePolicy().notifyEnabled() {
		notifyFn(view.Action, view.Recipient, view.ID)
	}
	return nil
}

func newApprovalID() (string, error) {
	var raw [8]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", err
	}
	return "apr_" + hex.EncodeToString(raw[:]), nil
}

func sanitizeApprovalPreview(text string) string {
	clean := strings.ToValidUTF8(text, "\uFFFD")
	var b strings.Builder
	b.Grow(len(clean))
	prevSpace := false
	for _, r := range clean {
		if r < 0x20 || r == 0x7f {
			if !prevSpace {
				b.WriteByte(' ')
				prevSpace = true
			}
			continue
		}
		if r == ' ' || r == '\t' {
			if !prevSpace {
				b.WriteByte(' ')
				prevSpace = true
			}
			continue
		}
		b.WriteRune(r)
		prevSpace = false
	}
	out := strings.TrimSpace(b.String())
	if utf8.RuneCountInString(out) <= maxApprovalPreview {
		return out
	}
	runes := []rune(out)
	return string(runes[:maxApprovalPreview]) + "..."
}

func (q *approvalQueue) pruneHistoryLocked(now time.Time) {
	if len(q.historyOrder) == 0 {
		q.historyOrder = nil
		return
	}
	kept := q.historyOrder[:0]
	for _, id := range q.historyOrder {
		rec, ok := q.history[id]
		if !ok {
			continue
		}
		if !now.Before(rec.exp) {
			delete(q.history, id)
			continue
		}
		kept = append(kept, id)
	}
	q.historyOrder = kept
}

func (q *approvalQueue) setHistoryLocked(id, status string, now, at time.Time) {
	if q.history == nil {
		q.history = make(map[string]*approvalHistoryEntry)
	}
	q.pruneHistoryLocked(now)
	exp := at.Add(approvalTTL)
	if !now.Before(exp) {
		delete(q.history, id)
		for i, existing := range q.historyOrder {
			if existing == id {
				q.historyOrder = append(q.historyOrder[:i], q.historyOrder[i+1:]...)
				break
			}
		}
		return
	}
	if existing, ok := q.history[id]; ok {
		existing.status = status
		existing.exp = exp
		for i, existingID := range q.historyOrder {
			if existingID == id {
				q.historyOrder = append(q.historyOrder[:i], q.historyOrder[i+1:]...)
				break
			}
		}
		q.historyOrder = append(q.historyOrder, id)
	} else {
		q.history[id] = &approvalHistoryEntry{status: status, exp: exp}
		q.historyOrder = append(q.historyOrder, id)
	}
	for len(q.historyOrder) > maxApprovalHistory {
		oldest := q.historyOrder[0]
		delete(q.history, oldest)
		q.historyOrder = q.historyOrder[1:]
	}
}

func (q *approvalQueue) recordHistoryNow(id, status string) {
	q.mu.Lock()
	defer q.mu.Unlock()
	now := q.now().UTC()
	q.setHistoryLocked(id, status, now, now)
}

func (q *approvalQueue) pruneLocked(now time.Time) {
	if len(q.order) == 0 {
		return
	}
	kept := q.order[:0]
	for _, id := range q.order {
		item, ok := q.items[id]
		if !ok {
			continue
		}
		if !now.Before(item.exp) {
			delete(q.items, id)
			q.setHistoryLocked(id, "expired", now, item.exp)
			if q.agentActions != nil {
				_ = q.agentActions.expireAgentApproval(id, now)
			}
			continue
		}
		kept = append(kept, id)
	}
	q.order = kept
}

func (q *approvalQueue) enqueue(action, recipient, preview string, execFn approvalExecFunc) (ApprovalPendingResponse, error) {
	id, err := newApprovalID()
	if err != nil {
		return ApprovalPendingResponse{}, err
	}
	now := q.now().UTC()
	exp := now.Add(approvalTTL)
	view := ApprovalView{
		ID:        id,
		Action:    action,
		Recipient: recipient,
		Preview:   preview,
		CreatedAt: now.Format(time.RFC3339),
		ExpiresAt: exp.Format(time.RFC3339),
	}
	if err := q.addPendingExact(view, exp, execFn, true); err != nil {
		return ApprovalPendingResponse{}, err
	}
	return ApprovalPendingResponse{
		Success:    false,
		Status:     "pending_approval",
		ApprovalID: id,
		ExpiresAt:  view.ExpiresAt,
		Message:    fmt.Sprintf("Approval required before execution (%s); run: whatsapp-ops approve %s", id, id),
	}, nil
}

func (q *approvalQueue) list() []ApprovalView {
	now := q.now().UTC()
	q.mu.Lock()
	defer q.mu.Unlock()
	q.pruneLocked(now)
	out := make([]ApprovalView, 0, len(q.order))
	for _, id := range q.order {
		if item, ok := q.items[id]; ok {
			out = append(out, item.view)
		}
	}
	return out
}

func (q *approvalQueue) claim(id string) (*pendingApproval, bool, bool) {
	now := q.now().UTC()
	q.mu.Lock()
	defer q.mu.Unlock()
	item, ok := q.items[id]
	if !ok {
		return nil, false, false
	}
	delete(q.items, id)
	for i, existing := range q.order {
		if existing == id {
			q.order = append(q.order[:i], q.order[i+1:]...)
			break
		}
	}
	if !now.Before(item.exp) {
		q.setHistoryLocked(id, "expired", now, item.exp)
		if q.agentActions != nil {
			_ = q.agentActions.expireAgentApproval(id, now)
		}
		return item, true, true
	}
	if q.agentActions != nil {
		found, claimed, claimErr := q.agentActions.claimAgentApproval(id, now)
		if claimErr != nil {
			item.claimErr = claimErr
		} else if found && !claimed {
			item.claimErr = errApprovalAlreadyClaimed
		}
	}
	q.setHistoryLocked(id, "in_progress", now, now)
	return item, true, false
}

func (q *approvalQueue) approve(ctx context.Context, id string) (ApprovalDecisionResponse, int) {
	if !approvalIDPattern.MatchString(id) {
		return ApprovalDecisionResponse{Success: false, Status: "invalid", ID: id, Message: "Invalid approval id"}, http.StatusBadRequest
	}
	item, found, expired := q.claim(id)
	if !found {
		return ApprovalDecisionResponse{Success: false, Status: "not_found", ID: id, Message: "Approval request not found"}, http.StatusNotFound
	}
	if expired {
		return ApprovalDecisionResponse{
			Success: false, Status: "expired", ID: id,
			Action: item.view.Action, Recipient: item.view.Recipient,
			Message: "Approval request expired",
		}, http.StatusGone
	}
	if item.claimErr != nil {
		state := "unknown_delivery"
		status := http.StatusServiceUnavailable
		message := "Approval request could not be claimed"
		if errors.Is(item.claimErr, errApprovalAlreadyClaimed) {
			state = "failed"
			status = http.StatusConflict
			message = "Approval request is no longer pending"
		}
		q.recordHistoryNow(id, state)
		return ApprovalDecisionResponse{
			Success: false, Status: state, ID: id,
			Action: item.view.Action, Recipient: item.view.Recipient,
			Message: message,
		}, status
	}
	res := item.exec(ctx)
	status := res.Status
	if status == 0 {
		if res.Success {
			status = http.StatusOK
		} else {
			status = http.StatusBadGateway
		}
	}
	state := "approved"
	if !res.Success {
		if status >= http.StatusInternalServerError {
			state = "unknown_delivery"
		} else {
			state = "failed"
		}
	}
	q.recordHistoryNow(id, state)
	return ApprovalDecisionResponse{
		Success:   res.Success,
		Status:    state,
		ID:        id,
		Action:    item.view.Action,
		Recipient: item.view.Recipient,
		Message:   res.Message,
		MessageID: res.MessageID,
		Path:      res.Path,
	}, status
}

func (q *approvalQueue) deny(id string) (ApprovalDecisionResponse, int) {
	if !approvalIDPattern.MatchString(id) {
		return ApprovalDecisionResponse{Success: false, Status: "invalid", ID: id, Message: "Invalid approval id"}, http.StatusBadRequest
	}
	item, found, expired := q.claim(id)
	if !found {
		return ApprovalDecisionResponse{Success: false, Status: "not_found", ID: id, Message: "Approval request not found"}, http.StatusNotFound
	}
	if expired {
		return ApprovalDecisionResponse{
			Success: false, Status: "expired", ID: id,
			Action: item.view.Action, Recipient: item.view.Recipient,
			Message: "Approval request expired",
		}, http.StatusGone
	}
	if item.claimErr != nil {
		state := "unknown_delivery"
		status := http.StatusServiceUnavailable
		message := "Approval request could not be claimed"
		if errors.Is(item.claimErr, errApprovalAlreadyClaimed) {
			state = "failed"
			status = http.StatusConflict
			message = "Approval request is no longer pending"
		}
		q.recordHistoryNow(id, state)
		return ApprovalDecisionResponse{
			Success: false, Status: state, ID: id,
			Action: item.view.Action, Recipient: item.view.Recipient, Message: message,
		}, status
	}
	if q.agentActions != nil {
		if err := q.agentActions.denyAgentApproval(id, q.now().UTC()); err != nil {
			q.recordHistoryNow(id, "failed")
			return ApprovalDecisionResponse{
				Success: false, Status: "failed", ID: id,
				Action: item.view.Action, Recipient: item.view.Recipient,
				Message: "Approval denial could not be recorded",
			}, http.StatusInternalServerError
		}
	}
	q.recordHistoryNow(id, "denied")
	return ApprovalDecisionResponse{
		Success:   true,
		Status:    "denied",
		ID:        id,
		Action:    item.view.Action,
		Recipient: item.view.Recipient,
		Message:   "Approval request denied",
	}, http.StatusOK
}

func (q *approvalQueue) actionStatus(id string) string {
	now := q.now().UTC()
	q.mu.Lock()
	defer q.mu.Unlock()
	q.pruneLocked(now)
	q.pruneHistoryLocked(now)
	if _, ok := q.items[id]; ok {
		return "pending_approval"
	}
	if rec, ok := q.history[id]; ok {
		return rec.status
	}
	return "not_found"
}

func (q *approvalQueue) handleActionStatus(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", http.MethodGet)
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}
	id := r.URL.Query().Get("id")
	if !approvalIDPattern.MatchString(id) {
		http.Error(w, "Invalid approval id", http.StatusBadRequest)
		return
	}
	status := "not_found"
	if q != nil {
		status = q.actionStatus(id)
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(struct {
		Status string `json:"status"`
	}{Status: status})
}

func writePendingApproval(w http.ResponseWriter, queue *approvalQueue, action, recipient, preview string, execFn approvalExecFunc) {
	resp, err := queue.enqueue(action, recipient, preview, execFn)
	if err != nil {
		if errors.Is(err, errApprovalQueueFull) {
			http.Error(w, "Approval queue is full; review pending items with whatsapp-ops pending", http.StatusTooManyRequests)
			return
		}
		http.Error(w, "Failed to queue approval request", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusAccepted)
	_ = json.NewEncoder(w).Encode(resp)
}

var approvalNotificationLabels = map[string]string{
	"send_text":  "Text message pending",
	"send_media": "Media message pending",
	"react":      "Reaction pending",
	"edit":       "Message edit pending",
	"revoke":     "Message revoke pending",
	"mark_read":  "Mark read pending",
	"download":   "Media download pending",
}

const approvalNotificationFallback = "Approval request pending"

func approvalNotificationBody(action string) string {
	label, ok := approvalNotificationLabels[action]
	if !ok {
		label = approvalNotificationFallback
	}
	minutes := int(approvalTTL / time.Minute)
	return fmt.Sprintf("%s · Expires in %d min\nReview: whatsapp-ops pending", label, minutes)
}

func defaultDesktopNotify(action, _, _ string) {
	bin, err := exec.LookPath("notify-send")
	if err != nil {
		return
	}
	select {
	case notifySem <- struct{}{}:
	default:
		return
	}
	title := "WhatsApp · Approval needed"
	body := approvalNotificationBody(action)
	go func() {
		defer func() { <-notifySem }()
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = exec.CommandContext(ctx, bin,
			"--app-name=whatsapp-mcp",
			"--icon=mail-message-new",
			"--urgency=normal",
			"--", title, body,
		).Run()
	}()
}

func decodeOpsRequest(w http.ResponseWriter, r *http.Request, target any) bool {
	raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, opsRequestBodyLimit))
	if err != nil {
		var oversized *http.MaxBytesError
		if errors.As(err, &oversized) {
			http.Error(w, "Request too large", http.StatusRequestEntityTooLarge)
		} else {
			http.Error(w, "Invalid request format", http.StatusBadRequest)
		}
		return false
	}
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || !agentJSONStrictObject(trimmed, target) {
		http.Error(w, "Invalid request format", http.StatusBadRequest)
		return false
	}
	decoder := json.NewDecoder(bytes.NewReader(trimmed))
	decoder.DisallowUnknownFields()
	err = decoder.Decode(target)
	if err == nil {
		if trailing := decoder.Decode(new(json.RawMessage)); trailing != io.EOF {
			err = errors.New("multiple JSON values")
		}
	}
	if err != nil {
		http.Error(w, "Invalid request format", http.StatusBadRequest)
		return false
	}
	return true
}

func newOpsHandler(queue *approvalQueue) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/ops/approvals", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			w.Header().Set("Allow", http.MethodGet)
			http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(ApprovalListResponse{Pending: queue.list()})
	})
	mux.HandleFunc("/ops/approvals/approve", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			w.Header().Set("Allow", http.MethodPost)
			http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
			return
		}
		var req ApprovalDecisionRequest
		if !decodeOpsRequest(w, r, &req) {
			return
		}
		resp, status := queue.approve(r.Context(), strings.TrimSpace(req.ID))
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_ = json.NewEncoder(w).Encode(resp)
	})
	mux.HandleFunc("/ops/approvals/deny", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			w.Header().Set("Allow", http.MethodPost)
			http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
			return
		}
		var req ApprovalDecisionRequest
		if !decodeOpsRequest(w, r, &req) {
			return
		}
		resp, status := queue.deny(strings.TrimSpace(req.ID))
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_ = json.NewEncoder(w).Encode(resp)
	})
	return mux
}

func resolveOpsSocketPath() (string, error) {
	if override := strings.TrimSpace(os.Getenv(opsSocketEnvName)); override != "" {
		if !filepath.IsAbs(override) {
			return "", errors.New("WHATSAPP_MCP_OPS_SOCKET must be absolute")
		}
		if len(override) > maxOpsSocketPathLen {
			return "", errors.New("ops socket path is too long")
		}
		return override, nil
	}
	dir, err := resolveStoreDir()
	if err != nil {
		return "", err
	}
	absDir, err := filepath.Abs(dir)
	if err != nil {
		return "", err
	}
	sockPath := filepath.Join(absDir, opsSocketFilename)
	if len(sockPath) > maxOpsSocketPathLen {
		return "", errors.New("ops socket path is too long")
	}
	return sockPath, nil
}

func listenOpsSocket(sockPath string) (net.Listener, error) {
	if !filepath.IsAbs(sockPath) {
		return nil, errors.New("ops socket path must be absolute")
	}
	if len(sockPath) > maxOpsSocketPathLen {
		return nil, errors.New("ops socket path is too long")
	}
	parent := filepath.Dir(sockPath)
	parentInfo, err := os.Lstat(parent)
	if err != nil || !parentInfo.IsDir() || parentInfo.Mode()&os.ModeSymlink != 0 {
		return nil, errors.New("ops socket parent directory is invalid")
	}
	if info, err := os.Lstat(sockPath); err == nil {
		if info.Mode()&os.ModeSymlink != 0 || info.Mode()&os.ModeSocket == 0 {
			return nil, errors.New("ops socket path exists and is not a socket")
		}
		conn, dialErr := net.DialTimeout("unix", sockPath, 200*time.Millisecond)
		if dialErr == nil {
			_ = conn.Close()
			return nil, errors.New("ops socket is already in use")
		}
		if err := os.Remove(sockPath); err != nil {
			return nil, err
		}
	} else if !os.IsNotExist(err) {
		return nil, err
	}
	listener, err := net.Listen("unix", sockPath)
	if err != nil {
		return nil, err
	}
	if err := os.Chmod(sockPath, 0o600); err != nil {
		_ = listener.Close()
		_ = os.Remove(sockPath)
		return nil, err
	}
	return wrapPeerCredListener(listener), nil
}

func newOpsServer(queue *approvalQueue) *http.Server {
	return &http.Server{
		Handler:           newOpsHandler(queue),
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       10 * time.Second,
		WriteTimeout:      35 * time.Second,
		IdleTimeout:       30 * time.Second,
	}
}
