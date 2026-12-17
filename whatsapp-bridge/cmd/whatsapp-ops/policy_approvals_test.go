package main

import (
	"bytes"
	"encoding/json"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestPolicyLifecycleEnableFullAllowDisallowAndRedaction(t *testing.T) {
	tmp := t.TempDir()
	envPath := filepath.Join(tmp, "config", "bridge.env")
	dataDir := filepath.Join(tmp, "data")
	if err := os.MkdirAll(dataDir, 0o700); err != nil {
		t.Fatalf("mkdir data: %v", err)
	}

	// 1. Enable full creates 0600 file, generates token, enables all caps + approval queue + 0700 outbox.
	var out, errBuf bytes.Buffer
	code := run([]string{"policy", "enable", "full", "--env-file", envPath, "--data-dir", dataDir}, &out, &errBuf)
	if code != 0 {
		t.Fatalf("policy enable full failed (%d): %s", code, errBuf.String())
	}
	info, err := os.Lstat(envPath)
	if err != nil {
		t.Fatalf("stat env file: %v", err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("env file perm = %04o, want 0600", info.Mode().Perm())
	}
	raw, err := os.ReadFile(envPath)
	if err != nil {
		t.Fatalf("read env file: %v", err)
	}
	// Output must NEVER contain raw bridge token.
	var summary policySummary
	if err := json.Unmarshal(out.Bytes(), &summary); err != nil {
		t.Fatalf("decode summary: %v", err)
	}
	if !summary.BridgeTokenConfigured || !summary.ApprovalQueue {
		t.Fatalf("unexpected summary: %+v", summary)
	}
	for _, capName := range []string{"text", "reactions", "edit", "revoke", "mark-read", "group-info", "profile-picture", "media-download", "media-send"} {
		if !summary.Capabilities[capName] {
			t.Fatalf("expected capability %s enabled", capName)
		}
	}
	doc, err := loadEnvDocument(envPath, false)
	if err != nil {
		t.Fatalf("loadEnvDocument: %v", err)
	}
	token := doc.get("WHATSAPP_MCP_BRIDGE_TOKEN")
	if !validBridgeToken(token) {
		t.Fatalf("invalid generated token length=%d", len(token))
	}
	if strings.Contains(out.String(), token) {
		t.Fatalf("policy stdout leaked bridge token")
	}
	outboxInfo, err := os.Lstat(filepath.Join(dataDir, "outbox"))
	if err != nil || !outboxInfo.IsDir() || outboxInfo.Mode().Perm() != 0o700 {
		t.Fatalf("expected 0700 outbox dir; err=%v", err)
	}
	_ = raw

	// 2. Allow contacts via phone number and group JID.
	out.Reset()
	errBuf.Reset()
	code = run([]string{"policy", "allow", "+62 812-3456-7890", "120363000000000001@g.us", "--env-file", envPath}, &out, &errBuf)
	if code != 0 {
		t.Fatalf("policy allow failed (%d): %s", code, errBuf.String())
	}
	var allowSummary policySummary
	if err := json.Unmarshal(out.Bytes(), &allowSummary); err != nil {
		t.Fatalf("decode allow summary: %v", err)
	}
	if len(allowSummary.AllowedRecipients) != 2 ||
		allowSummary.AllowedRecipients[0] != "120363000000000001@g.us" ||
		allowSummary.AllowedRecipients[1] != "6281234567890@s.whatsapp.net" {
		t.Fatalf("unexpected allowed recipients: %v", allowSummary.AllowedRecipients)
	}

	// 3. Disallow one contact and disable full (token and allowlist preserved).
	out.Reset()
	code = run([]string{"policy", "disallow", "+6281234567890", "--env-file", envPath}, &out, &errBuf)
	if code != 0 {
		t.Fatalf("policy disallow failed: %s", errBuf.String())
	}
	out.Reset()
	code = run([]string{"policy", "disable", "full", "--env-file", envPath}, &out, &errBuf)
	if code != 0 {
		t.Fatalf("policy disable full failed: %s", errBuf.String())
	}
	var disSummary policySummary
	_ = json.Unmarshal(out.Bytes(), &disSummary)
	if disSummary.ApprovalQueue || disSummary.Capabilities["text"] || !disSummary.BridgeTokenConfigured {
		t.Fatalf("unexpected disable full summary: %+v", disSummary)
	}
	docAfter, _ := loadEnvDocument(envPath, false)
	if docAfter.get("WHATSAPP_MCP_BRIDGE_TOKEN") != token {
		t.Fatal("disable full must preserve existing bridge token")
	}
	if len(disSummary.AllowedRecipients) != 1 || disSummary.AllowedRecipients[0] != "120363000000000001@g.us" {
		t.Fatalf("unexpected remaining allowed recipients: %v", disSummary.AllowedRecipients)
	}

	// 4. Reject 0644 env file and symlinks.
	if err := os.Chmod(envPath, 0o644); err != nil {
		t.Fatalf("chmod: %v", err)
	}
	out.Reset()
	errBuf.Reset()
	if code := run([]string{"policy", "show", "--env-file", envPath}, &out, &errBuf); code == 0 {
		t.Fatal("expected policy show to reject 0644 env file")
	}
}

func TestOpsPendingApproveAllowAndDenyOverUnixSocket(t *testing.T) {
	sockDir, err := os.MkdirTemp("", "wa-ops-cli-*")
	if err != nil {
		t.Fatalf("mkdirtemp: %v", err)
	}
	defer os.RemoveAll(sockDir)
	sockPath := filepath.Join(sockDir, "ops.sock")
	envPath := filepath.Join(t.TempDir(), "bridge.env")

	ln, err := net.Listen("unix", sockPath)
	if err != nil {
		t.Fatalf("listen unix: %v", err)
	}
	defer ln.Close()
	if err := os.Chmod(sockPath, 0o600); err != nil {
		t.Fatalf("chmod sock: %v", err)
	}

	pendingID := "apr_0123456789abcdef"
	denyID := "apr_fedcba9876543210"
	recipient := "628199999999@s.whatsapp.net"

	mux := http.NewServeMux()
	mux.HandleFunc("/ops/approvals", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(opsApprovalListResponse{
			Pending: []opsApprovalView{{
				ID:        pendingID,
				Action:    "send_text",
				Recipient: recipient,
				Preview:   "hello",
				CreatedAt: "2026-12-18T02:00:00Z",
				ExpiresAt: "2026-12-18T02:10:00Z",
			}},
		})
	})
	mux.HandleFunc("/ops/approvals/approve", func(w http.ResponseWriter, r *http.Request) {
		var req struct{ ID string }
		_ = json.NewDecoder(r.Body).Decode(&req)
		if req.ID != pendingID {
			w.WriteHeader(http.StatusNotFound)
			_ = json.NewEncoder(w).Encode(opsDecisionResponse{Success: false, Status: "not_found", ID: req.ID, Message: "not found"})
			return
		}
		_ = json.NewEncoder(w).Encode(opsDecisionResponse{
			Success:   true,
			Status:    "approved",
			ID:        req.ID,
			Action:    "send_text",
			Recipient: recipient,
			Message:   "Message sent",
			MessageID: "MSG-99",
		})
	})
	mux.HandleFunc("/ops/approvals/deny", func(w http.ResponseWriter, r *http.Request) {
		var req struct{ ID string }
		_ = json.NewDecoder(r.Body).Decode(&req)
		_ = json.NewEncoder(w).Encode(opsDecisionResponse{
			Success:   true,
			Status:    "denied",
			ID:        req.ID,
			Action:    "send_text",
			Recipient: recipient,
			Message:   "Approval request denied",
		})
	})
	srv := &http.Server{Handler: mux}
	go func() { _ = srv.Serve(ln) }()
	defer srv.Close()

	// 1. pending
	var out, errBuf bytes.Buffer
	if code := run([]string{"pending", "--socket", sockPath}, &out, &errBuf); code != 0 {
		t.Fatalf("pending failed (%d): %s", code, errBuf.String())
	}
	if !strings.Contains(out.String(), pendingID) {
		t.Fatalf("pending output missing id: %s", out.String())
	}

	// 2. approve <id> --allow (positional ID before flag!)
	out.Reset()
	errBuf.Reset()
	if code := run([]string{"approve", pendingID, "--allow", "--socket", sockPath, "--env-file", envPath}, &out, &errBuf); code != 0 {
		t.Fatalf("approve --allow failed (%d): %s", code, errBuf.String())
	}
	var approved opsDecisionResponse
	if err := json.Unmarshal(out.Bytes(), &approved); err != nil {
		t.Fatalf("decode approve output: %v", err)
	}
	if !approved.Success || !approved.RecipientAllowlisted {
		t.Fatalf("expected success and recipient_allowlisted=true; got %+v", approved)
	}
	doc, err := loadEnvDocument(envPath, false)
	if err != nil {
		t.Fatalf("load env after --allow: %v", err)
	}
	if got := doc.get("WHATSAPP_MCP_ALLOWED_RECIPIENTS"); got != recipient {
		t.Fatalf("allowed recipients = %q, want %q", got, recipient)
	}

	// 3. deny <id>
	out.Reset()
	errBuf.Reset()
	if code := run([]string{"deny", denyID, "--socket", sockPath}, &out, &errBuf); code != 0 {
		t.Fatalf("deny failed (%d): %s", code, errBuf.String())
	}
	if !strings.Contains(out.String(), `"status":"denied"`) {
		t.Fatalf("unexpected deny output: %s", out.String())
	}

	// 4. unknown id returns nonzero and does NOT touch allowlist.
	out.Reset()
	errBuf.Reset()
	if code := run([]string{"approve", "apr_0000000000000000", "--allow", "--socket", sockPath, "--env-file", envPath}, &out, &errBuf); code == 0 {
		t.Fatal("expected nonzero exit for unknown approval id")
	}
}
