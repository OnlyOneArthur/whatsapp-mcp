package main

import (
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
	"regexp"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

const (
	maxPendingApprovals = 32
	approvalTTL         = 10 * time.Minute
	maxApprovalPreview  = 160
	maxOpsSocketPathLen = 104
	opsRequestBodyLimit = 4 << 10
	opsSocketFilename   = "ops.sock"
	opsSocketEnvName    = "WHATSAPP_MCP_OPS_SOCKET"
)

var (
	approvalIDPattern    = regexp.MustCompile(`^apr_[0-9a-f]{16}$`)
	errApprovalQueueFull = errors.New("approval queue is full")
	notifySem            = make(chan struct{}, 2)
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
	view ApprovalView
	exp  time.Time
	exec approvalExecFunc
}

type approvalQueue struct {
	mu     sync.Mutex
	items  map[string]*pendingApproval
	order  []string
	now    func() time.Time
	notify func(action, recipient, id string)
}

func newApprovalQueue(notify func(action, recipient, id string)) *approvalQueue {
	if notify == nil {
		notify = defaultDesktopNotify
	}
	return &approvalQueue{
		items:  make(map[string]*pendingApproval),
		now:    time.Now,
		notify: notify,
	}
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

	q.mu.Lock()
	q.pruneLocked(now)
	if len(q.items) >= maxPendingApprovals {
		q.mu.Unlock()
		return ApprovalPendingResponse{}, errApprovalQueueFull
	}
	item := &pendingApproval{
		view: ApprovalView{
			ID:        id,
			Action:    action,
			Recipient: recipient,
			Preview:   sanitizeApprovalPreview(preview),
			CreatedAt: now.Format(time.RFC3339),
			ExpiresAt: exp.Format(time.RFC3339),
		},
		exp:  exp,
		exec: execFn,
	}
	q.items[id] = item
	q.order = append(q.order, id)
	notify := q.notify
	q.mu.Unlock()

	if notify != nil && loadRuntimePolicy().notifyEnabled() {
		notify(action, recipient, id)
	}
	return ApprovalPendingResponse{
		Success:    false,
		Status:     "pending_approval",
		ApprovalID: id,
		ExpiresAt:  item.view.ExpiresAt,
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
		return item, true, true
	}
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
		state = "failed"
	}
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
	return ApprovalDecisionResponse{
		Success:   true,
		Status:    "denied",
		ID:        id,
		Action:    item.view.Action,
		Recipient: item.view.Recipient,
		Message:   "Approval request denied",
	}, http.StatusOK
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
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, opsRequestBodyLimit))
	decoder.DisallowUnknownFields()
	err := decoder.Decode(target)
	if err == nil {
		if trailing := decoder.Decode(new(json.RawMessage)); trailing != io.EOF {
			err = errors.New("multiple JSON values")
		}
	}
	if err != nil {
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
