package main

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	waProto "go.mau.fi/whatsmeow/binary/proto"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
	waLog "go.mau.fi/whatsmeow/util/log"
	"google.golang.org/protobuf/proto"
)

const fixtureToken = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"

func TestRESTRoutesRequireAuthenticationBeforeDecoding(t *testing.T) {
	t.Setenv("WHATSAPP_MCP_BRIDGE_TOKEN", fixtureToken)
	mux := http.NewServeMux()
	registerRESTRoutesWithReactions(mux, nil, nil)
	for _, route := range []string{"/api/send", "/api/download"} {
		for _, auth := range []string{"", "Bearer " + strings.Repeat("0", 64)} {
			req := httptest.NewRequest(http.MethodPost, route, strings.NewReader("not JSON"))
			if auth != "" {
				req.Header.Set("Authorization", auth)
			}
			res := httptest.NewRecorder()
			mux.ServeHTTP(res, req)
			if res.Code != http.StatusUnauthorized {
				t.Errorf("%s: status = %d, want %d", route, res.Code, http.StatusUnauthorized)
			}
		}
	}
}

func TestRESTTextPolicy(t *testing.T) {
	const allowed = `{"recipient":"100@g.us","message":"Fixture"}`
	for _, tc := range []struct {
		name, token, enabled, route, body string
		status                            int
	}{
		{"no token configured", "", "1", "/api/send", allowed, http.StatusUnauthorized},
		{"invalid token config", "invalid", "1", "/api/send", allowed, http.StatusUnauthorized},
		{"read only", fixtureToken, "", "/api/send", allowed, http.StatusForbidden},
		{"unknown recipient", fixtureToken, "1", "/api/send", `{"recipient":"200@g.us","message":"Fixture"}`, http.StatusForbidden},
		{"no alias", fixtureToken, "1", "/api/send", `{"recipient":"100","message":"Fixture"}`, http.StatusForbidden},
		{"media send", fixtureToken, "1", "/api/send", `{"recipient":"100@g.us","message":"Fixture","media_path":"fixture.png"}`, http.StatusForbidden},
		{"media download", fixtureToken, "1", "/api/download", `{"message_id":"fixture-message","chat_jid":"100@g.us"}`, http.StatusForbidden},
		{"unknown field", fixtureToken, "1", "/api/send", `{"recipient":"100@g.us","message":"Fixture","extra":true}`, http.StatusBadRequest},
		{"oversized request", fixtureToken, "1", "/api/send", strings.Repeat(" ", 64<<10) + allowed, http.StatusRequestEntityTooLarge},
		{"empty message", fixtureToken, "1", "/api/send", `{"recipient":"100@g.us","message":" "}`, http.StatusBadRequest},
		{"allowed text", fixtureToken, "1", "/api/send", allowed, http.StatusOK},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("WHATSAPP_MCP_BRIDGE_TOKEN", tc.token)
			t.Setenv("WHATSAPP_MCP_ENABLE_TEXT_SEND", tc.enabled)
			t.Setenv("WHATSAPP_MCP_ALLOWED_RECIPIENTS", " 100@g.us , 300@s.whatsapp.net, 100 ")
			calls := 0
			mux := http.NewServeMux()
			registerRESTRoutesWithReactions(mux, func(_ context.Context, recipient, text, _ string, _ bool) (bool, string, string, error) {
				calls++
				if recipient != "100@g.us" || text != "Fixture" {
					t.Errorf("unexpected send: %q, %q", recipient, text)
				}
				return true, "Sent", "", nil
			}, nil)
			req := httptest.NewRequest(http.MethodPost, tc.route, strings.NewReader(tc.body))
			req.Header.Set("Authorization", "Bearer "+fixtureToken)
			res := httptest.NewRecorder()
			mux.ServeHTTP(res, req)
			wantCalls := 0
			if tc.status == http.StatusOK {
				wantCalls = 1
			}
			if res.Code != tc.status || calls != wantCalls {
				t.Fatalf("status/calls = %d/%d, want %d/%d", res.Code, calls, tc.status, wantCalls)
			}
		})
	}
}

func TestCaptionWithoutMediaRespectsTextSendGate(t *testing.T) {
	for _, tc := range []struct {
		name, enabled, recipient, message string
		status                            int
	}{
		{"disabled", "0", "100@g.us", "Text sending is disabled", http.StatusForbidden},
		{"enabled", "1", "100@g.us", "Caption requires media_path", http.StatusBadRequest},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("WHATSAPP_MCP_BRIDGE_TOKEN", fixtureToken)
			t.Setenv("WHATSAPP_MCP_ENABLE_TEXT_SEND", tc.enabled)
			t.Setenv("WHATSAPP_MCP_ALLOWED_RECIPIENTS", "100@g.us")
			calls := 0
			mux := http.NewServeMux()
			registerRESTRoutesWithReactions(mux, func(context.Context, string, string, string, bool) (bool, string, string, error) {
				calls++
				return true, "Sent", "", nil
			}, nil)
			req := httptest.NewRequest(http.MethodPost, "/api/send", strings.NewReader(`{"recipient":"`+tc.recipient+`","caption":"orphan"}`))
			req.Header.Set("Authorization", "Bearer "+fixtureToken)
			res := httptest.NewRecorder()
			mux.ServeHTTP(res, req)
			if res.Code != tc.status || !strings.Contains(res.Body.String(), tc.message) || calls != 0 {
				t.Fatalf("status/calls = %d/%d, want %d/0; body %s", res.Code, calls, tc.status, res.Body.String())
			}
		})
	}
}

func TestRESTSendCancellation(t *testing.T) {
	t.Setenv("WHATSAPP_MCP_BRIDGE_TOKEN", fixtureToken)
	t.Setenv("WHATSAPP_MCP_ENABLE_TEXT_SEND", "1")
	t.Setenv("WHATSAPP_MCP_ALLOWED_RECIPIENTS", "100@g.us")
	started, finished := make(chan struct{}), make(chan struct{})
	mux := http.NewServeMux()
	registerRESTRoutesWithReactions(mux, func(ctx context.Context, _, _, _ string, _ bool) (bool, string, string, error) {
		defer close(finished)
		defer close(started)
		if deadline, ok := ctx.Deadline(); !ok || time.Until(deadline) > 20*time.Second {
			t.Error("send has no bridge deadline")
		}
		select {
		case <-ctx.Done():
			return false, "Delivery unknown", "", nil
		case <-time.After(time.Second):
			t.Error("request cancellation did not reach the send")
			return false, "Delivery unknown", "", nil
		}
	}, nil)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	req := httptest.NewRequest(http.MethodPost, "/api/send", strings.NewReader(`{"recipient":"100@g.us","message":"Fixture"}`)).WithContext(ctx)
	req.Header.Set("Authorization", "Bearer "+fixtureToken)
	handled := make(chan struct{})
	go func() {
		defer close(handled)
		mux.ServeHTTP(httptest.NewRecorder(), req)
	}()
	cancel()
	select {
	case <-handled:
	case <-time.After(2 * time.Second):
		t.Fatal("request handler did not return")
	}
	<-started
	<-finished
}

func TestPrivateStoreAndOfflineRestore(t *testing.T) {
	root := t.TempDir()
	data := filepath.Join(root, "store % #")
	t.Setenv("WHATSAPP_MCP_DATA_DIR", data)
	for _, tc := range []struct {
		file, value string
	}{{"messages.db", "synthetic message"}, {"whatsapp.db", "synthetic session"}} {
		dsn, err := storeDSN(tc.file)
		if err != nil {
			t.Fatal(err)
		}
		db, err := sql.Open("sqlite3", dsn)
		if err != nil {
			t.Fatal(err)
		}
		if _, err = db.Exec("CREATE TABLE fixture (value TEXT); INSERT INTO fixture VALUES (?)", tc.value); err != nil {
			db.Close()
			t.Fatal(err)
		}
		if err := db.Close(); err != nil {
			t.Fatal(err)
		}
	}
	if runtime.GOOS != "windows" {
		for _, path := range []string{data, filepath.Join(data, "messages.db"), filepath.Join(data, "whatsapp.db")} {
			info, err := os.Stat(path)
			if err != nil {
				t.Fatal(err)
			}
			if info.Mode().Perm()&0077 != 0 {
				t.Fatalf("new path is not private: %v", info.Mode())
			}
		}
	}
	restored := t.TempDir()
	for _, name := range []string{"messages.db", "whatsapp.db"} {
		contents, err := os.ReadFile(filepath.Join(data, name))
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(restored, name), contents, 0600); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("WHATSAPP_MCP_DATA_DIR", restored)
	for _, tc := range []struct {
		file, want string
	}{{"messages.db", "synthetic message"}, {"whatsapp.db", "synthetic session"}} {
		dsn, err := storeDSN(tc.file)
		if err != nil {
			t.Fatal(err)
		}
		db, err := sql.Open("sqlite3", dsn)
		if err != nil {
			t.Fatal(err)
		}
		var got, integrity string
		err = db.QueryRow("SELECT value FROM fixture").Scan(&got)
		check := db.QueryRow("PRAGMA integrity_check").Scan(&integrity)
		db.Close()
		if err != nil || check != nil || integrity != "ok" || got != tc.want {
			t.Fatalf("restored %s: value=%q, integrity=%q, errors=%v/%v", tc.file, got, integrity, err, check)
		}
	}
}

func TestIngestionDoesNotLogContent(t *testing.T) {
	root := t.TempDir()
	t.Setenv("WHATSAPP_MCP_DATA_DIR", root)
	store, err := NewMessageStore(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	output, err := os.CreateTemp(root, "log")
	if err != nil {
		t.Fatal(err)
	}
	defer output.Close()
	stdout := os.Stdout
	os.Stdout = output
	defer func() { os.Stdout = stdout }()
	const text = "private-fixture-content"
	jid := types.NewJID("100", types.DefaultUserServer)
	if _, err := store.db.Exec("INSERT INTO chats VALUES (?, ?, ?)", jid.String(), "private-fixture-name", time.Now()); err != nil {
		t.Fatal(err)
	}
	handleMessage(t.Context(), nil, store, ownAccount(types.JID{}), &events.Message{
		Info:    types.MessageInfo{ID: "fixture", Timestamp: time.Now(), MessageSource: types.MessageSource{Chat: jid, Sender: jid}},
		Message: &waProto.Message{Conversation: proto.String(text)},
	}, waLog.Stdout("test", "INFO", false))
	var stored string
	if err := store.db.QueryRow("SELECT content FROM messages WHERE id='fixture'").Scan(&stored); err != nil || stored != text {
		t.Fatalf("fixture not stored: %v", err)
	}
	logs, err := os.ReadFile(output.Name())
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(logs), text) || strings.Contains(string(logs), jid.String()) || strings.Contains(string(logs), "private-fixture-name") {
		t.Fatal("ingestion logged private fixture data")
	}
}

func TestRunCanceledContextReturnsCleanStatus(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	dataDir := filepath.Join(t.TempDir(), "unused")
	t.Setenv("WHATSAPP_MCP_DATA_DIR", dataDir)
	if status := run(ctx); status != 0 {
		t.Fatalf("run(canceled) = %d, want 0", status)
	}
	if _, err := os.Stat(dataDir); !os.IsNotExist(err) {
		t.Fatalf("run(canceled) created data directory: %v", err)
	}
}

func TestFatalStartupErrorReturnsNonzero(t *testing.T) {
	if os.Getenv("WHATSAPP_MCP_TEST_RUN_MAIN") == "1" {
		os.Args = []string{os.Args[0]}
		main()
		return
	}
	cmd := exec.Command(os.Args[0], "-test.run=^TestFatalStartupErrorReturnsNonzero$")
	env := make([]string, 0, len(os.Environ())+2)
	for _, entry := range os.Environ() {
		if strings.HasPrefix(entry, "WHATSAPP_MCP_") {
			continue
		}
		env = append(env, entry)
	}
	env = append(env, "WHATSAPP_MCP_TEST_RUN_MAIN=1", "WHATSAPP_MCP_DATA_DIR=relative-invalid-store")
	cmd.Env = env
	output, err := cmd.CombinedOutput()
	if err == nil {
		t.Fatalf("bridge fatal startup exited zero; output: %s", output)
	}
	exitErr, ok := err.(*exec.ExitError)
	if !ok || exitErr.ExitCode() == 0 {
		t.Fatalf("bridge fatal startup error = %v, want nonzero exit; output: %s", err, output)
	}
	if !strings.Contains(string(output), "Failed to prepare session store") {
		t.Fatalf("bridge fatal startup did not reach the synthetic data-dir failure; output: %s", output)
	}
}

func TestRESTServerBindsIPv4Loopback(t *testing.T) {
	server := newRESTServer(8080, http.NewServeMux())
	if server.Addr != "127.0.0.1:8080" {
		t.Fatalf("REST server bind address = %q, want 127.0.0.1:8080", server.Addr)
	}
}

func TestParseBridgeArgs(t *testing.T) {
	opts, err := parseBridgeArgs(nil)
	if err != nil || opts.pairOnly {
		t.Fatalf("parseBridgeArgs(nil) = (%+v, %v), want ({pairOnly:false}, nil)", opts, err)
	}
	opts, err = parseBridgeArgs([]string{"--pair-only"})
	if err != nil || !opts.pairOnly {
		t.Fatalf("parseBridgeArgs(--pair-only) = (%+v, %v), want ({pairOnly:true}, nil)", opts, err)
	}
	for _, bad := range [][]string{{"--unknown"}, {"extra"}, {"--pair-only", "extra"}} {
		if _, err := parseBridgeArgs(bad); err == nil {
			t.Fatalf("parseBridgeArgs(%v) succeeded, want error", bad)
		}
	}
}

func TestPairOnlyCanceledContextReturnsNonzero(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	dataDir := filepath.Join(t.TempDir(), "unused")
	t.Setenv("WHATSAPP_MCP_DATA_DIR", dataDir)
	if status := runWithOptions(ctx, bridgeOptions{pairOnly: true}); status == 0 {
		t.Fatalf("runWithOptions(canceled, pairOnly) = 0, want nonzero")
	}
}

func TestPairOnlyRequiresInteractiveTerminalOnFreshStore(t *testing.T) {
	dataDir := filepath.Join(t.TempDir(), "fresh")
	t.Setenv("WHATSAPP_MCP_DATA_DIR", dataDir)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	status := runWithOptions(ctx, bridgeOptions{pairOnly: true, isInteractive: func() bool { return false }})
	if status == 0 {
		t.Fatalf("runWithOptions(fresh, non-interactive pairOnly) = 0, want nonzero")
	}
}

func TestPairOnlyOutcomeStatus(t *testing.T) {
	cases := []struct {
		connected bool
		loggedIn  bool
		canceled  bool
		want      int
	}{
		{true, true, false, 0},
		{true, false, false, 1},
		{false, true, false, 1},
		{true, true, true, 1},
	}
	for _, tc := range cases {
		if got := pairOnlyExitStatus(tc.connected, tc.loggedIn, tc.canceled); got != tc.want {
			t.Fatalf("pairOnlyExitStatus(%v, %v, %v) = %d, want %d", tc.connected, tc.loggedIn, tc.canceled, got, tc.want)
		}
	}
}

func TestWaitForSessionLoginWaitsAcrossReconnectUntilConnected(t *testing.T) {
	connectedCh := make(chan struct{})
	loginErrCh := make(chan error, 1)
	var ready atomic.Bool

	go func() {
		time.Sleep(40 * time.Millisecond)
		ready.Store(true)
		close(connectedCh)
	}()

	err := waitForSessionLogin(context.Background(), connectedCh, loginErrCh, ready.Load, time.Second)
	if err != nil {
		t.Fatalf("waitForSessionLogin() = %v, want nil", err)
	}
}

func TestWaitForSessionLoginImmediateWhenAlreadyReady(t *testing.T) {
	err := waitForSessionLogin(context.Background(), make(chan struct{}), make(chan error, 1), func() bool { return true }, 5*time.Millisecond)
	if err != nil {
		t.Fatalf("waitForSessionLogin(ready) = %v, want nil", err)
	}
}

func TestWaitForSessionLoginFailsFastOnLoginError(t *testing.T) {
	want := errors.New("connect failure")
	loginErrCh := make(chan error, 1)
	loginErrCh <- want

	err := waitForSessionLogin(context.Background(), make(chan struct{}), loginErrCh, func() bool { return false }, 5*time.Second)
	if !errors.Is(err, want) {
		t.Fatalf("waitForSessionLogin(error) = %v, want %v", err, want)
	}
}

func TestWaitForSessionLoginTimesOutWhenNotLoggedIn(t *testing.T) {
	err := waitForSessionLogin(context.Background(), make(chan struct{}), make(chan error, 1), func() bool { return false }, 20*time.Millisecond)
	if !errors.Is(err, errLoginTimeout) {
		t.Fatalf("waitForSessionLogin(timeout) = %v, want %v", err, errLoginTimeout)
	}
}

func TestWaitForSessionLoginRespectsContextCancel(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		time.Sleep(15 * time.Millisecond)
		cancel()
	}()
	err := waitForSessionLogin(ctx, make(chan struct{}), make(chan error, 1), func() bool { return false }, 5*time.Second)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("waitForSessionLogin(cancel) = %v, want context.Canceled", err)
	}
}

func TestWaitForSessionLoginRejectsConnectedWithoutLoggedInSession(t *testing.T) {
	connectedCh := make(chan struct{})
	close(connectedCh)
	err := waitForSessionLogin(context.Background(), connectedCh, make(chan error, 1), func() bool { return false }, time.Second)
	if err == nil {
		t.Fatal("waitForSessionLogin(connected but not ready) = nil, want error")
	}
}
