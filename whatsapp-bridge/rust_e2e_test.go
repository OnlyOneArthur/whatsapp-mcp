package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"go.mau.fi/whatsmeow"
	waProto "go.mau.fi/whatsmeow/binary/proto"
	"go.mau.fi/whatsmeow/types"
)

const (
	rustE2EDirectChat  = "15551234567@s.whatsapp.net"
	rustE2EDirectName  = "Rust MCP fixture direct"
	rustE2EOwnPN       = "15559876543"
	rustE2EOwnJID      = rustE2EOwnPN + "@s.whatsapp.net"
	rustE2EInitialID   = "3EB0RUSTMCPINIT0001"
	rustE2EInitialText = "Synthetic inbound fixture text"
	rustE2ESentID      = "3EB0RUSTMCPSENT0001"
	rustE2ESentText    = "Synthetic outgoing fixture text"
	rustE2EConflict    = "Synthetic idempotency conflict text"
)

type rustE2EDelivery struct {
	recipient string
	text      string
}

type rustE2EMCPSession struct {
	cmd      *exec.Cmd
	cancel   context.CancelFunc
	stdin    io.WriteCloser
	stdout   *bufio.Reader
	stderr   *bytes.Buffer
	finished bool
}

func startRustE2EMCPSession(t *testing.T, binary, dataDir string) *rustE2EMCPSession {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	cmd := exec.CommandContext(ctx, binary)
	// Keep the child environment synthetic-only: no inherited credentials,
	// bridge ports, or real message-store paths.
	cmd.Env = []string{"WHATSAPP_MCP_DATA_DIR=" + dataDir}
	cmd.Dir = dataDir
	stdin, err := cmd.StdinPipe()
	if err != nil {
		cancel()
		t.Fatalf("native MCP stdin pipe: %v", err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		cancel()
		t.Fatalf("native MCP stdout pipe: %v", err)
	}
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Start(); err != nil {
		cancel()
		t.Fatalf("start native MCP server %q: %v", binary, err)
	}
	session := &rustE2EMCPSession{
		cmd:    cmd,
		cancel: cancel,
		stdin:  stdin,
		stdout: bufio.NewReaderSize(stdout, 2*1024*1024),
		stderr: &stderr,
	}
	t.Cleanup(func() {
		if session.finished {
			return
		}
		_ = stdin.Close()
		if cmd.Process != nil {
			_ = cmd.Process.Kill()
		}
		_ = cmd.Wait()
		cancel()
	})
	return session
}

func (s *rustE2EMCPSession) writeMessage(t *testing.T, message any) {
	t.Helper()
	encoded, err := json.Marshal(message)
	if err != nil {
		t.Fatalf("encode MCP request: %v", err)
	}
	if _, err := s.stdin.Write(append(encoded, '\n')); err != nil {
		t.Fatalf("write MCP request: %v (server stderr: %q)", err, s.stderr.String())
	}
}

func (s *rustE2EMCPSession) request(t *testing.T, id int, method string, params any) json.RawMessage {
	t.Helper()
	s.writeMessage(t, map[string]any{
		"jsonrpc": "2.0",
		"id":      id,
		"method":  method,
		"params":  params,
	})
	for {
		line, err := s.stdout.ReadString('\n')
		if err != nil {
			t.Fatalf("read MCP response for %s id=%d: %v (server stderr: %q)", method, id, err, s.stderr.String())
		}
		var envelope struct {
			ID     json.RawMessage `json:"id"`
			Result json.RawMessage `json:"result"`
			Error  json.RawMessage `json:"error"`
		}
		if err := json.Unmarshal([]byte(strings.TrimSpace(line)), &envelope); err != nil {
			t.Fatalf("invalid MCP stdout frame %q: %v (server stderr: %q)", line, err, s.stderr.String())
		}
		if string(envelope.ID) != fmt.Sprintf("%d", id) {
			continue
		}
		if len(envelope.Error) > 0 && string(envelope.Error) != "null" {
			t.Fatalf("MCP %s id=%d returned protocol error: %s", method, id, envelope.Error)
		}
		if len(envelope.Result) == 0 {
			t.Fatalf("MCP %s id=%d returned no result: %s", method, id, line)
		}
		return envelope.Result
	}
}

func (s *rustE2EMCPSession) initialize(t *testing.T) {
	t.Helper()
	raw := s.request(t, 1, "initialize", map[string]any{
		"protocolVersion": "2025-11-25",
		"capabilities":    map[string]any{},
		"clientInfo": map[string]any{
			"name":    "go-rust-e2e",
			"version": "0.1",
		},
	})
	var initialized struct {
		ProtocolVersion string `json:"protocolVersion"`
		Instructions    string `json:"instructions"`
	}
	if err := json.Unmarshal(raw, &initialized); err != nil {
		t.Fatalf("decode initialize result: %v (%s)", err, raw)
	}
	if initialized.ProtocolVersion != "2025-11-25" {
		t.Fatalf("initialize protocolVersion = %q, want 2025-11-25", initialized.ProtocolVersion)
	}
	if !strings.Contains(strings.ToLower(initialized.Instructions), "untrusted") {
		t.Fatalf("initialize instructions missing untrusted-data guidance: %q", initialized.Instructions)
	}
	s.writeMessage(t, map[string]any{
		"jsonrpc": "2.0",
		"method":  "notifications/initialized",
	})
}

func (s *rustE2EMCPSession) callToolStructured(t *testing.T, id int, name string, arguments any) json.RawMessage {
	t.Helper()
	raw := s.request(t, id, "tools/call", map[string]any{
		"name":      name,
		"arguments": arguments,
	})
	var result struct {
		IsError           bool            `json:"isError"`
		StructuredContent json.RawMessage `json:"structuredContent"`
		Content           []struct {
			Type string `json:"type"`
			Text string `json:"text"`
		} `json:"content"`
	}
	if err := json.Unmarshal(raw, &result); err != nil {
		t.Fatalf("decode tools/call %s result: %v (%s)", name, err, raw)
	}
	if result.IsError {
		t.Fatalf("tools/call %s returned isError: %s", name, raw)
	}
	if len(result.StructuredContent) == 0 || string(result.StructuredContent) == "null" {
		t.Fatalf("tools/call %s missing structuredContent: %s", name, raw)
	}
	return result.StructuredContent
}

func (s *rustE2EMCPSession) finish(t *testing.T) {
	t.Helper()
	if err := s.stdin.Close(); err != nil {
		t.Fatalf("close native MCP stdin: %v", err)
	}
	waitErr := s.cmd.Wait()
	s.finished = true
	s.cancel()
	if waitErr != nil {
		t.Fatalf("native MCP server exited with %v; stderr=%q", waitErr, s.stderr.String())
	}
	if s.stderr.String() != "" {
		t.Fatalf("native MCP server wrote stderr: %q", s.stderr.String())
	}
}

type rustE2ESendRequest struct {
	Recipient string `json:"recipient"`
	Message   string `json:"message"`
}

type rustE2ESendResponse struct {
	Success   bool   `json:"success"`
	Message   string `json:"message"`
	MessageID string `json:"message_id"`
}

func rustE2EPostSend(t *testing.T, baseURL, token, idempotencyKey, recipient, message string) (int, []byte) {
	t.Helper()
	body, err := json.Marshal(rustE2ESendRequest{Recipient: recipient, Message: message})
	if err != nil {
		t.Fatalf("encode send request: %v", err)
	}
	reqCtx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(reqCtx, http.MethodPost, baseURL+"/send", bytes.NewReader(body))
	if err != nil {
		t.Fatalf("build HTTP send request: %v", err)
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Idempotency-Key", idempotencyKey)
	client := &http.Client{Timeout: 10 * time.Second}
	res, err := client.Do(req)
	if err != nil {
		t.Fatalf("POST ephemeral fake bridge /api/send: %v", err)
	}
	defer res.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(res.Body, 64<<10))
	if err != nil {
		t.Fatalf("read fake bridge response: %v", err)
	}
	return res.StatusCode, raw
}

func TestRustMCPNativeStdioRoundtripWithGoSyntheticBridge(t *testing.T) {
	rustBin := os.Getenv("WHATSAPP_MCP_RUST_BIN")
	if rustBin == "" {
		t.Skip("set WHATSAPP_MCP_RUST_BIN to an absolute built native whatsapp-mcp-server path")
	}
	if !filepath.IsAbs(rustBin) {
		t.Fatalf("WHATSAPP_MCP_RUST_BIN must be absolute, got %q", rustBin)
	}
	info, err := os.Stat(rustBin)
	if err != nil {
		t.Fatalf("stat WHATSAPP_MCP_RUST_BIN %q: %v", rustBin, err)
	}
	if !info.Mode().IsRegular() || info.Mode().Perm()&0111 == 0 {
		t.Fatalf("WHATSAPP_MCP_RUST_BIN %q is not an executable regular file", rustBin)
	}

	dataDir, err := filepath.Abs(t.TempDir())
	if err != nil {
		t.Fatalf("absolute temporary data dir: %v", err)
	}
	token := strings.Repeat("a", 64)
	t.Setenv("WHATSAPP_MCP_DATA_DIR", dataDir)
	t.Setenv("WHATSAPP_MCP_BRIDGE_TOKEN", token)
	t.Setenv("WHATSAPP_MCP_ENABLE_TEXT_SEND", "1")
	t.Setenv("WHATSAPP_MCP_ALLOWED_RECIPIENTS", rustE2EDirectChat)

	store, err := NewMessageStore(t.Context())
	if err != nil {
		t.Fatalf("NewMessageStore synthetic store: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })

	base := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	sentAt := time.Date(2026, 1, 2, 4, 0, 0, 0, time.UTC)
	if err := store.StoreMessage(
		t.Context(),
		rustE2EInitialID,
		rustE2EDirectChat,
		rustE2EDirectName,
		rustE2EDirectChat,
		rustE2EInitialText,
		base,
		false,
		"", "", "", nil, nil, nil, 0,
	); err != nil {
		t.Fatalf("seed synthetic inbound message: %v", err)
	}

	unread := uint32(3)
	markedUnread := false
	conversationID := rustE2EDirectChat
	conversationTS := uint64(base.Unix())
	observedBefore := time.Now().Unix()
	if err := store.storeReadStateSnapshot(t.Context(), rustE2EDirectChat, &waProto.Conversation{
		ID:                    &conversationID,
		ConversationTimestamp: &conversationTS,
		UnreadCount:           &unread,
		MarkedAsUnread:        &markedUnread,
	}); err != nil {
		t.Fatalf("seed synthetic unread snapshot: %v", err)
	}
	observedAfter := time.Now().Unix()

	own := &accountIdentity{}
	own.Set(types.NewJID(rustE2EOwnPN, types.DefaultUserServer))

	var deliveryMu sync.Mutex
	var deliveries []rustE2EDelivery
	sendText := func(ctx context.Context, recipient, text, replyTo string, mentionAll bool) (bool, string, string, error) {
		recipientJID, err := types.ParseJID(recipient)
		if err != nil {
			return false, "", "", err
		}
		if replyTo != "" || mentionAll {
			return false, "", "", fmt.Errorf("unexpected reply/mention fixture input")
		}
		msg := buildTextMessage(text, nil, nil)
		fakeTransport := func(_ context.Context, jid types.JID, message *waProto.Message, _ ...whatsmeow.SendRequestExtra) (whatsmeow.SendResponse, error) {
			captured := rustE2EDelivery{
				recipient: jid.ToNonAD().String(),
				text:      message.GetConversation(),
			}
			deliveryMu.Lock()
			deliveries = append(deliveries, captured)
			deliveryMu.Unlock()
			return whatsmeow.SendResponse{
				ID:        types.MessageID(rustE2ESentID),
				Timestamp: sentAt,
			}, nil
		}
		ok, status, messageID := deliverTextMessage(ctx, fakeTransport, store, own, recipientJID, text, msg, nil)
		return ok, status, messageID, nil
	}

	mux := http.NewServeMux()
	registerRESTRoutesWithReactions(mux, sendText, nil, store)
	baseURL := startCrossLanguageServer(t, mux)
	parsedURL, err := url.Parse(baseURL)
	if err != nil {
		t.Fatalf("parse ephemeral bridge URL %q: %v", baseURL, err)
	}
	if parsedURL.Hostname() != "127.0.0.1" || parsedURL.Port() == "" || parsedURL.Port() == "0" {
		t.Fatalf("fake bridge URL %q must use an ephemeral loopback port", baseURL)
	}
	if !strings.HasSuffix(baseURL, "/api") {
		t.Fatalf("fake bridge URL %q missing /api suffix", baseURL)
	}

	session := startRustE2EMCPSession(t, rustBin, dataDir)
	session.initialize(t)

	unreadRaw := session.callToolStructured(t, 2, "list_unread_chats", map[string]any{})
	var unreadResult struct {
		Available bool   `json:"available"`
		Source    string `json:"source"`
		Chats     []struct {
			ChatJID        string `json:"chat_jid"`
			UnreadCount    *int   `json:"unread_count"`
			MarkedUnread   *bool  `json:"marked_unread"`
			ConversationTS int64  `json:"conversation_ts"`
			ObservedAt     int64  `json:"observed_at"`
		} `json:"chats"`
	}
	if err := json.Unmarshal(unreadRaw, &unreadResult); err != nil {
		t.Fatalf("decode list_unread_chats structured result: %v (%s)", err, unreadRaw)
	}
	if !unreadResult.Available || unreadResult.Source != "history_sync" || len(unreadResult.Chats) != 1 {
		t.Fatalf("list_unread_chats = %s, want one available history_sync chat", unreadRaw)
	}
	unreadChat := unreadResult.Chats[0]
	if unreadChat.ChatJID != rustE2EDirectChat ||
		unreadChat.UnreadCount == nil || *unreadChat.UnreadCount != int(unread) ||
		unreadChat.MarkedUnread == nil || *unreadChat.MarkedUnread ||
		unreadChat.ConversationTS != base.Unix() ||
		unreadChat.ObservedAt < observedBefore || unreadChat.ObservedAt > observedAfter {
		t.Fatalf("unread snapshot mismatch: %s", unreadRaw)
	}

	const idempotencyKey = "rust_mcp_e2e_key_0001"
	firstStatus, firstRaw := rustE2EPostSend(t, baseURL, token, idempotencyKey, rustE2EDirectChat, rustE2ESentText)
	if firstStatus != http.StatusOK {
		t.Fatalf("first fake bridge send status=%d body=%s, want 200", firstStatus, firstRaw)
	}
	var firstResponse rustE2ESendResponse
	if err := json.Unmarshal(firstRaw, &firstResponse); err != nil {
		t.Fatalf("decode first fake bridge send response: %v (%s)", err, firstRaw)
	}
	if !firstResponse.Success || firstResponse.Message != "Message sent" || firstResponse.MessageID != rustE2ESentID {
		t.Fatalf("first fake bridge send response = %+v (%s)", firstResponse, firstRaw)
	}

	replayStatus, replayRaw := rustE2EPostSend(t, baseURL, token, idempotencyKey, rustE2EDirectChat, rustE2ESentText)
	if replayStatus != firstStatus || !bytes.Equal(replayRaw, firstRaw) {
		t.Fatalf("idempotent replay status/body = %d/%s, want %d/%s", replayStatus, replayRaw, firstStatus, firstRaw)
	}
	conflictStatus, conflictRaw := rustE2EPostSend(t, baseURL, token, idempotencyKey, rustE2EDirectChat, rustE2EConflict)
	if conflictStatus != http.StatusConflict {
		t.Fatalf("idempotency conflict status=%d body=%s, want 409", conflictStatus, conflictRaw)
	}
	var conflictResponse struct {
		Status  string `json:"status"`
		Success bool   `json:"success"`
	}
	if err := json.Unmarshal(conflictRaw, &conflictResponse); err != nil {
		t.Fatalf("decode idempotency conflict response: %v (%s)", err, conflictRaw)
	}
	if conflictResponse.Status != "idempotency_conflict" || conflictResponse.Success {
		t.Fatalf("idempotency conflict response = %s", conflictRaw)
	}

	deliveryMu.Lock()
	captured := append([]rustE2EDelivery(nil), deliveries...)
	deliveryMu.Unlock()
	if len(captured) != 1 {
		t.Fatalf("fake transport delivery count = %d, want exactly 1 after replay/conflict: %+v", len(captured), captured)
	}
	if captured[0].recipient != rustE2EDirectChat || captured[0].text != rustE2ESentText {
		t.Fatalf("fake transport delivery = %+v, want recipient=%s text=%q", captured[0], rustE2EDirectChat, rustE2ESentText)
	}

	sentRaw := session.callToolStructured(t, 3, "get_message_by_id", map[string]any{
		"chat_jid":   rustE2EDirectChat,
		"message_id": rustE2ESentID,
	})
	var sentResult struct {
		Result struct {
			ID        string `json:"id"`
			ChatJID   string `json:"chat_jid"`
			Sender    string `json:"sender"`
			Text      string `json:"text"`
			Timestamp string `json:"timestamp"`
			FromMe    bool   `json:"from_me"`
			MediaType string `json:"media_type"`
		} `json:"result"`
	}
	if err := json.Unmarshal(sentRaw, &sentResult); err != nil {
		t.Fatalf("decode get_message_by_id structured result: %v (%s)", err, sentRaw)
	}
	record := sentResult.Result
	if record.ID != rustE2ESentID ||
		record.ChatJID != rustE2EDirectChat ||
		record.Sender != rustE2EOwnJID ||
		record.Text != rustE2ESentText ||
		record.Timestamp != "2026-01-02T04:00:00.000000000Z" ||
		!record.FromMe ||
		record.MediaType != "" {
		t.Fatalf("persisted fake send read by native Rust MCP = %s", sentRaw)
	}

	listedRaw := session.callToolStructured(t, 4, "list_messages", map[string]any{
		"chat_jid":        rustE2EDirectChat,
		"include_context": false,
		"limit":           50,
	})
	var listed struct {
		Result string `json:"result"`
	}
	if err := json.Unmarshal(listedRaw, &listed); err != nil {
		t.Fatalf("decode list_messages structured result: %v (%s)", err, listedRaw)
	}
	for _, expected := range []string{
		"[id: " + rustE2EInitialID + "]",
		rustE2EInitialText,
		"[id: " + rustE2ESentID + "]",
		"From: Me: " + rustE2ESentText,
	} {
		if !strings.Contains(listed.Result, expected) {
			t.Fatalf("list_messages result missing %q: %q", expected, listed.Result)
		}
	}
	if strings.Contains(listed.Result, rustE2EConflict) {
		t.Fatalf("list_messages included conflicted payload that never reached transport: %q", listed.Result)
	}

	session.finish(t)
}
