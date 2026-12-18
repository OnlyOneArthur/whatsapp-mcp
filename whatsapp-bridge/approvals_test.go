package main

import (
	"bytes"
	"context"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"go.mau.fi/whatsmeow/types"
)

func authJSONRequest(t *testing.T, method, target, token string, body any) *http.Request {
	t.Helper()
	var buf bytes.Buffer
	if body != nil {
		if err := json.NewEncoder(&buf).Encode(body); err != nil {
			t.Fatalf("encode request: %v", err)
		}
	}
	req := httptest.NewRequest(method, target, &buf)
	req.Header.Set("Content-Type", "application/json")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	return req
}

func TestApprovalQueueAllowlistedSendsImmediatelyAndUnlistedQueues(t *testing.T) {
	token := strings.Repeat("d", 64)
	trusted := "15550000001@s.whatsapp.net"
	unlisted := "15550000002@s.whatsapp.net"
	t.Setenv(envFileVarName, "")
	t.Setenv("WHATSAPP_MCP_BRIDGE_TOKEN", token)
	t.Setenv("WHATSAPP_MCP_ENABLE_TEXT_SEND", "1")
	t.Setenv("WHATSAPP_MCP_ALLOWED_RECIPIENTS", trusted)
	t.Setenv(approvalQueueEnvName, "1")
	t.Setenv(notifyEnvName, "1")

	var sentCount atomic.Int32
	var lastRecipient string
	var mu sync.Mutex
	var notifyEvents []string

	queue := newApprovalQueue(func(action, recipient, id string) {
		mu.Lock()
		defer mu.Unlock()
		notifyEvents = append(notifyEvents, action+"|"+recipient+"|"+id)
	})
	mux := http.NewServeMux()
	registerRESTRoutesWithReactions(mux, func(ctx context.Context, recipient, text, replyTo string, _ bool) (bool, string, string, error) {
		sentCount.Add(1)
		mu.Lock()
		lastRecipient = recipient
		mu.Unlock()
		return true, "Message sent", "MSG-" + recipient[:4], nil
	}, nil, queue)

	// 1. Allowlisted recipient sends immediately without queuing.
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, authJSONRequest(t, http.MethodPost, "/api/send", token, map[string]string{
		"recipient": trusted,
		"message":   "secret direct message",
	}))
	if rec.Code != http.StatusOK {
		t.Fatalf("allowlisted send status = %d, want 200; body=%s", rec.Code, rec.Body.String())
	}
	if sentCount.Load() != 1 {
		t.Fatalf("sentCount = %d, want 1", sentCount.Load())
	}
	if len(queue.list()) != 0 {
		t.Fatalf("expected empty queue for allowlisted send")
	}

	// 2. Unlisted recipient returns 202 pending_approval and does NOT send yet.
	rec2 := httptest.NewRecorder()
	mux.ServeHTTP(rec2, authJSONRequest(t, http.MethodPost, "/api/send", token, map[string]string{
		"recipient": unlisted,
		"message":   "top secret unlisted payload",
	}))
	if rec2.Code != http.StatusAccepted {
		t.Fatalf("unlisted send status = %d, want 202; body=%s", rec2.Code, rec2.Body.String())
	}
	if sentCount.Load() != 1 {
		t.Fatalf("unlisted send must not execute before approval; sentCount=%d", sentCount.Load())
	}
	var pending ApprovalPendingResponse
	if err := json.Unmarshal(rec2.Body.Bytes(), &pending); err != nil {
		t.Fatalf("decode pending response: %v", err)
	}
	if pending.Success || pending.Status != "pending_approval" || !approvalIDPattern.MatchString(pending.ApprovalID) {
		t.Fatalf("unexpected pending response: %+v", pending)
	}

	// Notification must carry metadata only — NEVER message body.
	mu.Lock()
	if len(notifyEvents) != 1 {
		mu.Unlock()
		t.Fatalf("notify events = %d, want 1", len(notifyEvents))
	}
	if strings.Contains(notifyEvents[0], "top secret") {
		mu.Unlock()
		t.Fatalf("notification leaked message content: %q", notifyEvents[0])
	}
	mu.Unlock()

	// TCP mux must NOT expose /ops/approvals.
	tcpOpsRec := httptest.NewRecorder()
	mux.ServeHTTP(tcpOpsRec, authJSONRequest(t, http.MethodGet, "/ops/approvals", token, nil))
	if tcpOpsRec.Code != http.StatusNotFound {
		t.Fatalf("TCP /ops/approvals status = %d, want 404", tcpOpsRec.Code)
	}

	// 3. Ops handler lists item with preview, then approves once (concurrent race test).
	opsHandler := newOpsHandler(queue)
	listRec := httptest.NewRecorder()
	opsHandler.ServeHTTP(listRec, httptest.NewRequest(http.MethodGet, "/ops/approvals", nil))
	if listRec.Code != http.StatusOK {
		t.Fatalf("ops list status = %d", listRec.Code)
	}
	var listed ApprovalListResponse
	if err := json.Unmarshal(listRec.Body.Bytes(), &listed); err != nil {
		t.Fatalf("decode list: %v", err)
	}
	if len(listed.Pending) != 1 || listed.Pending[0].ID != pending.ApprovalID || !strings.Contains(listed.Pending[0].Preview, "top secret") {
		t.Fatalf("unexpected pending list: %+v", listed.Pending)
	}

	var wg sync.WaitGroup
	codes := make([]int, 2)
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			r := httptest.NewRecorder()
			opsHandler.ServeHTTP(r, authJSONRequest(t, http.MethodPost, "/ops/approvals/approve", "", ApprovalDecisionRequest{ID: pending.ApprovalID}))
			codes[idx] = r.Code
		}(i)
	}
	wg.Wait()
	if sentCount.Load() != 2 {
		t.Fatalf("concurrent double-approve sent %d times, want exactly 2 total (1 approved)", sentCount.Load())
	}
	if !((codes[0] == http.StatusOK && codes[1] == http.StatusNotFound) || (codes[1] == http.StatusOK && codes[0] == http.StatusNotFound)) {
		t.Fatalf("expected one 200 and one 404 on concurrent approve, got %v", codes)
	}
	mu.Lock()
	gotRecipient := lastRecipient
	mu.Unlock()
	if gotRecipient != unlisted {
		t.Fatalf("lastRecipient = %q, want %q", gotRecipient, unlisted)
	}
}

func TestApprovalQueueRechecksLivePolicyOnApprove(t *testing.T) {
	token := strings.Repeat("e", 64)
	unlisted := "15550000009@s.whatsapp.net"
	envPath := writeTempPolicyFile(t, ""+
		"WHATSAPP_MCP_BRIDGE_TOKEN="+token+"\n"+
		"WHATSAPP_MCP_ENABLE_TEXT_SEND=1\n"+
		"WHATSAPP_MCP_APPROVAL_QUEUE=1\n"+
		"WHATSAPP_MCP_NOTIFY=0\n", 0o600)
	t.Setenv(envFileVarName, envPath)

	var sent atomic.Int32
	queue := newApprovalQueue(func(string, string, string) {})
	mux := http.NewServeMux()
	registerRESTRoutesWithReactions(mux, func(ctx context.Context, recipient, text, replyTo string, _ bool) (bool, string, string, error) {
		sent.Add(1)
		return true, "Message sent", "M1", nil
	}, nil, queue)

	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, authJSONRequest(t, http.MethodPost, "/api/send", token, map[string]string{
		"recipient": unlisted,
		"message":   "should be blocked if policy disabled before approve",
	}))
	if rec.Code != http.StatusAccepted {
		t.Fatalf("queue status = %d, want 202", rec.Code)
	}
	var pending ApprovalPendingResponse
	_ = json.Unmarshal(rec.Body.Bytes(), &pending)

	// Operator disables text sending before approval executes.
	if err := os.WriteFile(envPath, []byte("WHATSAPP_MCP_BRIDGE_TOKEN="+token+"\nWHATSAPP_MCP_ENABLE_TEXT_SEND=0\nWHATSAPP_MCP_APPROVAL_QUEUE=1\n"), 0o600); err != nil {
		t.Fatalf("rewrite env file: %v", err)
	}
	resp, status := queue.approve(context.Background(), pending.ApprovalID)
	if status != http.StatusForbidden || resp.Success || sent.Load() != 0 {
		t.Fatalf("expected 403 and zero sends after capability disabled; got status=%d resp=%+v sent=%d", status, resp, sent.Load())
	}
}

func TestApprovalQueueExpiryDenyCapAndValidation(t *testing.T) {
	token := strings.Repeat("f", 64)
	unlisted := "15550000010@s.whatsapp.net"
	t.Setenv(envFileVarName, "")
	t.Setenv("WHATSAPP_MCP_BRIDGE_TOKEN", token)
	t.Setenv("WHATSAPP_MCP_ENABLE_TEXT_SEND", "1")
	t.Setenv(approvalQueueEnvName, "1")
	t.Setenv(notifyEnvName, "0")

	now := time.Date(2026, 12, 18, 2, 0, 0, 0, time.UTC)
	queue := newApprovalQueue(func(string, string, string) {})
	queue.now = func() time.Time { return now }

	var sent atomic.Int32
	mux := http.NewServeMux()
	registerRESTRoutesWithReactions(mux, func(ctx context.Context, recipient, text, replyTo string, _ bool) (bool, string, string, error) {
		sent.Add(1)
		return true, "Message sent", "M1", nil
	}, nil, queue)

	// Invalid payload returns 400 and does NOT enqueue.
	badRec := httptest.NewRecorder()
	mux.ServeHTTP(badRec, authJSONRequest(t, http.MethodPost, "/api/send", token, map[string]string{
		"recipient": unlisted,
		"message":   "   ",
	}))
	if badRec.Code != http.StatusBadRequest || len(queue.list()) != 0 {
		t.Fatalf("empty message status=%d queue=%d, want 400 and 0", badRec.Code, len(queue.list()))
	}

	// Deny removes pending request.
	rec1 := httptest.NewRecorder()
	mux.ServeHTTP(rec1, authJSONRequest(t, http.MethodPost, "/api/send", token, map[string]string{
		"recipient": unlisted,
		"message":   "deny me",
	}))
	var p1 ApprovalPendingResponse
	_ = json.Unmarshal(rec1.Body.Bytes(), &p1)
	denyResp, denyStatus := queue.deny(p1.ApprovalID)
	if denyStatus != http.StatusOK || !denyResp.Success || denyResp.Status != "denied" {
		t.Fatalf("deny failed: status=%d resp=%+v", denyStatus, denyResp)
	}
	if _, st := queue.approve(context.Background(), p1.ApprovalID); st != http.StatusNotFound {
		t.Fatalf("approve after deny status=%d, want 404", st)
	}

	// Expiry rejects with 410 Gone and never sends.
	rec2 := httptest.NewRecorder()
	mux.ServeHTTP(rec2, authJSONRequest(t, http.MethodPost, "/api/send", token, map[string]string{
		"recipient": unlisted,
		"message":   "expire me",
	}))
	var p2 ApprovalPendingResponse
	_ = json.Unmarshal(rec2.Body.Bytes(), &p2)
	now = now.Add(approvalTTL + time.Second)
	expResp, expStatus := queue.approve(context.Background(), p2.ApprovalID)
	if expStatus != http.StatusGone || expResp.Success || sent.Load() != 0 {
		t.Fatalf("expired approve got status=%d resp=%+v sent=%d", expStatus, expResp, sent.Load())
	}

	// Cap at maxPendingApprovals returns 429.
	for i := 0; i < maxPendingApprovals; i++ {
		r := httptest.NewRecorder()
		mux.ServeHTTP(r, authJSONRequest(t, http.MethodPost, "/api/send", token, map[string]string{
			"recipient": unlisted,
			"message":   "msg",
		}))
		if r.Code != http.StatusAccepted {
			t.Fatalf("enqueue #%d got %d, want 202", i, r.Code)
		}
	}
	overflowRec := httptest.NewRecorder()
	mux.ServeHTTP(overflowRec, authJSONRequest(t, http.MethodPost, "/api/send", token, map[string]string{
		"recipient": unlisted,
		"message":   "overflow",
	}))
	if overflowRec.Code != http.StatusTooManyRequests {
		t.Fatalf("overflow status = %d, want 429", overflowRec.Code)
	}
}

func TestApprovalQueueCoversActionsAndReactions(t *testing.T) {
	token := strings.Repeat("1", 64)
	unlisted := "15550000011@s.whatsapp.net"
	t.Setenv(envFileVarName, "")
	t.Setenv("WHATSAPP_MCP_BRIDGE_TOKEN", token)
	t.Setenv("WHATSAPP_MCP_ENABLE_REACTION_SEND", "1")
	t.Setenv("WHATSAPP_MCP_ENABLE_MESSAGE_EDIT", "1")
	t.Setenv("WHATSAPP_MCP_ENABLE_MESSAGE_REVOKE", "1")
	t.Setenv("WHATSAPP_MCP_ENABLE_MARK_READ", "1")
	t.Setenv(approvalQueueEnvName, "1")
	t.Setenv(notifyEnvName, "0")

	var reactCalls, editCalls, revokeCalls, readCalls atomic.Int32
	reactions := &reactionService{
		lookup: func(chatJID, messageID string) (ReactionTarget, error) {
			return ReactionTarget{Sender: unlisted, IsFromMe: false}, nil
		},
		send: func(ctx context.Context, chat types.JID, messageID string, target ReactionTarget, emoji string) (bool, string) {
			reactCalls.Add(1)
			return true, "Reaction sent"
		},
	}
	actions := &actionService{
		lookupEdit: func(ctx context.Context, chatJID, messageID string) (actionTarget, error) {
			return actionTarget{Content: "old", IsFromMe: true}, nil
		},
		edit: func(ctx context.Context, chat types.JID, messageID, newText string) (bool, string) {
			editCalls.Add(1)
			return true, "Message edited"
		},
		lookupRevoke: func(ctx context.Context, chatJID, messageID string) (actionTarget, error) {
			return actionTarget{Content: "old", IsFromMe: true}, nil
		},
		revoke: func(ctx context.Context, chat types.JID, messageID string) (bool, string) {
			revokeCalls.Add(1)
			return true, "Message revoked"
		},
		lookupMarkRead: func(ctx context.Context, chat types.JID, ids []string) ([]markReadTarget, error) {
			return []markReadTarget{{ID: ids[0]}}, nil
		},
		markRead: func(ctx context.Context, ids []types.MessageID, timestamp time.Time, chat, sender types.JID) error {
			readCalls.Add(1)
			return nil
		},
	}

	queue := newApprovalQueue(func(string, string, string) {})
	mux := http.NewServeMux()
	registerRESTRoutesWithReactions(mux, func(context.Context, string, string, string, bool) (bool, string, string, error) {
		return true, "ok", "m", nil
	}, reactions, actions, queue)

	cases := []struct {
		path string
		body any
	}{
		{"/api/react", map[string]string{"chat_jid": unlisted, "message_id": "M1", "emoji": "👍"}},
		{"/api/edit", map[string]string{"chat_jid": unlisted, "message_id": "M2", "message": "updated"}},
		{"/api/revoke", map[string]string{"chat_jid": unlisted, "message_id": "M3"}},
		{"/api/mark-read", map[string]any{"chat_jid": unlisted, "message_ids": []string{"M4"}}},
	}
	for _, tc := range cases {
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, authJSONRequest(t, http.MethodPost, tc.path, token, tc.body))
		if rec.Code != http.StatusAccepted {
			t.Fatalf("%s status=%d, want 202; body=%s", tc.path, rec.Code, rec.Body.String())
		}
		var pending ApprovalPendingResponse
		_ = json.Unmarshal(rec.Body.Bytes(), &pending)
		resp, status := queue.approve(context.Background(), pending.ApprovalID)
		if status != http.StatusOK || !resp.Success {
			t.Fatalf("approve %s failed: status=%d resp=%+v", tc.path, status, resp)
		}
	}
	if reactCalls.Load() != 1 || editCalls.Load() != 1 || revokeCalls.Load() != 1 || readCalls.Load() != 1 {
		t.Fatalf("expected 1 call each; got react=%d edit=%d revoke=%d read=%d", reactCalls.Load(), editCalls.Load(), revokeCalls.Load(), readCalls.Load())
	}
}

func captureDesktopNotify(t *testing.T, action, recipient, id string) []string {
	t.Helper()
	dir := t.TempDir()
	out := filepath.Join(dir, "argv.txt")
	script := "#!/bin/sh\n" +
		"out=\"$FAKE_NOTIFY_OUT\"\n" +
		"payload=\"\"\n" +
		"for arg in \"$@\"; do\n" +
		"  payload=\"${payload}${arg}\n__ARG_END__\n\"\n" +
		"done\n" +
		"printf '%s' \"$payload\" > \"$out\"\n"
	if err := os.WriteFile(filepath.Join(dir, "notify-send"), []byte(script), 0o700); err != nil {
		t.Fatalf("write fake notify-send: %v", err)
	}
	t.Setenv("PATH", dir)
	t.Setenv("FAKE_NOTIFY_OUT", out)

	defaultDesktopNotify(action, recipient, id)
	deadline := time.Now().Add(2 * time.Second)
	for {
		data, err := os.ReadFile(out)
		if err == nil && strings.HasSuffix(string(data), "__ARG_END__\n") {
			parts := strings.Split(string(data), "\n__ARG_END__\n")
			if len(parts) < 2 || parts[len(parts)-1] != "" {
				t.Fatalf("unexpected fake notify-send output %q", data)
			}
			return parts[:len(parts)-1]
		}
		if time.Now().After(deadline) {
			t.Fatalf("fake notify-send did not run; last read error = %v", err)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func wantDesktopNotifyArgs(title, body string) []string {
	return []string{
		"--app-name=whatsapp-mcp",
		"--icon=mail-message-new",
		"--urgency=normal",
		"--",
		title,
		body,
	}
}

func TestDefaultDesktopNotifyUsesPrivacyPreservingApprovalLayout(t *testing.T) {
	const recipient = "fixture-recipient@s.whatsapp.net"
	const approvalID = "apr_0123456789abcdef"
	args := captureDesktopNotify(t, "send_text", recipient, approvalID)
	want := wantDesktopNotifyArgs(
		"WhatsApp · Approval needed",
		"Text message pending · Expires in 10 min\nReview: whatsapp-ops pending",
	)
	if !slices.Equal(args, want) {
		t.Fatalf("notify-send args = %q, want %q", args, want)
	}
	for _, arg := range args {
		if strings.Contains(arg, recipient) || strings.Contains(arg, approvalID) {
			t.Fatalf("notify-send argv leaked recipient or approval ID: %q", args)
		}
		if strings.Contains(arg, "whatsapp-ops approve") || strings.Contains(arg, "--action") {
			t.Fatalf("notify-send argv includes an approve action or command: %q", args)
		}
	}
}

func TestDefaultDesktopNotifyActionLabelsAndUnknownFallback(t *testing.T) {
	const title = "WhatsApp · Approval needed"
	cases := []struct {
		action string
		label  string
	}{
		{"send_text", "Text message pending"},
		{"send_media", "Media message pending"},
		{"react", "Reaction pending"},
		{"edit", "Message edit pending"},
		{"revoke", "Message revoke pending"},
		{"mark_read", "Mark read pending"},
		{"download", "Media download pending"},
	}
	for _, tc := range cases {
		t.Run(tc.action, func(t *testing.T) {
			args := captureDesktopNotify(t, tc.action, "fixture-recipient@s.whatsapp.net", "apr_0123456789abcdef")
			body := tc.label + " · Expires in 10 min\nReview: whatsapp-ops pending"
			want := wantDesktopNotifyArgs(title, body)
			if !slices.Equal(args, want) {
				t.Fatalf("notify-send args = %q, want %q", args, want)
			}
		})
	}
	t.Run("unknown action fallback", func(t *testing.T) {
		const unknown = "fixture_unknown_action_do_not_echo"
		const recipient = "fixture-recipient@s.whatsapp.net"
		const approvalID = "apr_0123456789abcdef"
		args := captureDesktopNotify(t, unknown, recipient, approvalID)
		want := wantDesktopNotifyArgs(title, "Approval request pending · Expires in 10 min\nReview: whatsapp-ops pending")
		if !slices.Equal(args, want) {
			t.Fatalf("notify-send args = %q, want %q", args, want)
		}
		for _, arg := range args {
			switch {
			case strings.Contains(arg, unknown):
				t.Fatalf("notify-send argv echoed unknown action: %q", args)
			case strings.Contains(arg, recipient), strings.Contains(arg, approvalID):
				t.Fatalf("notify-send argv leaked recipient or approval ID: %q", args)
			}
		}
	})
}

func TestOpsSocketPermissionsSymlinkRejectionAndRoundTrip(t *testing.T) {
	// Keep Unix socket path short under Linux 108-byte sun_path limit.
	dir, err := os.MkdirTemp("", "wa-ops-*")
	if err != nil {
		t.Fatalf("mkdirtemp: %v", err)
	}
	defer os.RemoveAll(dir)
	if err := os.Chmod(dir, 0o700); err != nil {
		t.Fatalf("chmod dir: %v", err)
	}

	// Refuse regular file at socket path.
	badPath := filepath.Join(dir, "not-a-sock")
	if err := os.WriteFile(badPath, []byte("x"), 0o600); err != nil {
		t.Fatalf("write regular file: %v", err)
	}
	if _, err := listenOpsSocket(badPath); err == nil {
		t.Fatal("expected error when regular file occupies ops socket path")
	}

	// Refuse symlink at socket path.
	linkPath := filepath.Join(dir, "link.sock")
	if err := os.Symlink(badPath, linkPath); err != nil {
		t.Fatalf("symlink: %v", err)
	}
	if _, err := listenOpsSocket(linkPath); err == nil {
		t.Fatal("expected error when symlink occupies ops socket path")
	}

	sockPath := filepath.Join(dir, "ops.sock")
	ln, err := listenOpsSocket(sockPath)
	if err != nil {
		t.Fatalf("listenOpsSocket: %v", err)
	}
	defer func() {
		_ = ln.Close()
		_ = os.Remove(sockPath)
	}()

	info, err := os.Lstat(sockPath)
	if err != nil {
		t.Fatalf("lstat sock: %v", err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("socket mode = %04o, want 0600", info.Mode().Perm())
	}

	queue := newApprovalQueue(func(string, string, string) {})
	srv := newOpsServer(queue)
	go func() { _ = srv.Serve(ln) }()
	defer srv.Close()

	client := &http.Client{
		Transport: &http.Transport{
			DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
				return (&net.Dialer{}).DialContext(ctx, "unix", sockPath)
			},
		},
	}
	resp, err := client.Get("http://unix/ops/approvals")
	if err != nil {
		t.Fatalf("GET /ops/approvals over unix socket: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}
}
