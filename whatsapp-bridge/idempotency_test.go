package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"go.mau.fi/whatsmeow"
)

func idempotentSendRequest(t *testing.T, token, key string, body map[string]any) *http.Request {
	t.Helper()
	req := authJSONRequest(t, http.MethodPost, "/api/send", token, body)
	if key != "" {
		req.Header.Set("Idempotency-Key", key)
	}
	return req
}

func TestIdempotencyReplayConflictAndUnkeyedUnchanged(t *testing.T) {
	token := strings.Repeat("a", 64)
	trusted := "100@g.us"
	otherTrusted := "200@g.us"
	t.Setenv(envFileVarName, "")
	t.Setenv("WHATSAPP_MCP_BRIDGE_TOKEN", token)
	t.Setenv("WHATSAPP_MCP_ENABLE_TEXT_SEND", "1")
	t.Setenv("WHATSAPP_MCP_ALLOWED_RECIPIENTS", trusted+","+otherTrusted)
	t.Setenv(approvalQueueEnvName, "0")

	var calls atomic.Int32
	mux := http.NewServeMux()
	registerRESTRoutesWithReactions(mux, func(context.Context, string, string, string, bool) (bool, string, string, error) {
		n := calls.Add(1)
		return true, fmt.Sprintf("Message sent %d", n), fmt.Sprintf("MSG-%d", n), nil
	}, nil)

	key := "idem_key_1234567890"
	body := map[string]any{"recipient": trusted, "message": "hello fixture"}

	first := httptest.NewRecorder()
	mux.ServeHTTP(first, idempotentSendRequest(t, token, key, body))
	if first.Code != http.StatusOK || calls.Load() != 1 {
		t.Fatalf("first send status/calls = %d/%d, want 200/1; body=%s", first.Code, calls.Load(), first.Body.String())
	}

	// Replay with the same header key and identical payload.
	replay := httptest.NewRecorder()
	mux.ServeHTTP(replay, idempotentSendRequest(t, token, key, body))
	if replay.Code != first.Code || replay.Body.String() != first.Body.String() || calls.Load() != 1 {
		t.Fatalf("replay status/body/calls = %d/%q/%d, want %d/%q/1", replay.Code, replay.Body.String(), calls.Load(), first.Code, first.Body.String())
	}

	// Same key with a different message is a conflict and must not send.
	conflict := httptest.NewRecorder()
	mux.ServeHTTP(conflict, idempotentSendRequest(t, token, key, map[string]any{"recipient": trusted, "message": "different"}))
	var conflictJSON map[string]any
	if err := json.Unmarshal(conflict.Body.Bytes(), &conflictJSON); err != nil {
		t.Fatalf("decode conflict: %v; body=%s", err, conflict.Body.String())
	}
	if conflict.Code != http.StatusConflict || conflictJSON["status"] != "idempotency_conflict" || conflictJSON["success"] != false || calls.Load() != 1 {
		t.Fatalf("conflict status/body/calls = %d/%s/%d", conflict.Code, conflict.Body.String(), calls.Load())
	}

	// Same key with a different recipient is also a conflict.
	conflictRecipient := httptest.NewRecorder()
	mux.ServeHTTP(conflictRecipient, idempotentSendRequest(t, token, key, map[string]any{"recipient": otherTrusted, "message": "hello fixture"}))
	if conflictRecipient.Code != http.StatusConflict || !strings.Contains(conflictRecipient.Body.String(), "idempotency_conflict") || calls.Load() != 1 {
		t.Fatalf("recipient conflict status/body/calls = %d/%s/%d", conflictRecipient.Code, conflictRecipient.Body.String(), calls.Load())
	}

	// Malformed header keys are rejected without sending.
	for name, headerKey := range map[string]string{
		"too short": "short",
		"bad chars": "idem.key.1234567890",
		"too long":  strings.Repeat("a", 65),
	} {
		t.Run(name, func(t *testing.T) {
			res := httptest.NewRecorder()
			mux.ServeHTTP(res, idempotentSendRequest(t, token, headerKey, map[string]any{"recipient": trusted, "message": "invalid key"}))
			if res.Code != http.StatusBadRequest || calls.Load() != 1 {
				t.Fatalf("status/calls = %d/%d, want 400/1; body=%s", res.Code, calls.Load(), res.Body.String())
			}
		})
	}

	// Unplanned JSON body keys are rejected by the strict request decoder.
	bodyOnlyKey := httptest.NewRecorder()
	mux.ServeHTTP(bodyOnlyKey, idempotentSendRequest(t, token, "", map[string]any{
		"recipient": trusted, "message": "hello fixture", "idempotency_key": key,
	}))
	if bodyOnlyKey.Code != http.StatusBadRequest || calls.Load() != 1 {
		t.Fatalf("body-only key status/calls = %d/%d, want 400/1; body=%s", bodyOnlyKey.Code, calls.Load(), bodyOnlyKey.Body.String())
	}

	// Legacy unkeyed requests still send every time.
	for range 2 {
		res := httptest.NewRecorder()
		mux.ServeHTTP(res, idempotentSendRequest(t, token, "", map[string]any{"recipient": trusted, "message": "unkeyed"}))
		if res.Code != http.StatusOK {
			t.Fatalf("unkeyed status = %d; body=%s", res.Code, res.Body.String())
		}
	}
	if calls.Load() != 3 {
		t.Fatalf("calls after unkeyed sends = %d, want 3", calls.Load())
	}
}

func TestIdempotencyConcurrentSameKeyReturnsInProgress(t *testing.T) {
	token := strings.Repeat("b", 64)
	trusted := "100@g.us"
	t.Setenv(envFileVarName, "")
	t.Setenv("WHATSAPP_MCP_BRIDGE_TOKEN", token)
	t.Setenv("WHATSAPP_MCP_ENABLE_TEXT_SEND", "1")
	t.Setenv("WHATSAPP_MCP_ALLOWED_RECIPIENTS", trusted)

	started := make(chan struct{})
	release := make(chan struct{})
	var calls atomic.Int32
	var once sync.Once
	mux := http.NewServeMux()
	registerRESTRoutesWithReactions(mux, func(ctx context.Context, _, _, _ string, _ bool) (bool, string, string, error) {
		calls.Add(1)
		once.Do(func() { close(started) })
		select {
		case <-release:
			return true, "Message sent", "MSG-CONCURRENT", nil
		case <-ctx.Done():
			return false, "Delivery unknown", "", ctx.Err()
		}
	}, nil)

	key := "concurrent_key_123456"
	body := map[string]any{"recipient": trusted, "message": "concurrent fixture"}

	firstDone := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, idempotentSendRequest(t, token, key, body))
		firstDone <- rec
	}()
	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("first send did not start")
	}

	second := httptest.NewRecorder()
	mux.ServeHTTP(second, idempotentSendRequest(t, token, key, body))
	var secondJSON map[string]any
	if err := json.Unmarshal(second.Body.Bytes(), &secondJSON); err != nil {
		t.Fatalf("decode in-progress: %v; body=%s", err, second.Body.String())
	}
	if second.Code != http.StatusConflict || secondJSON["status"] != "in_progress" || secondJSON["success"] != false || calls.Load() != 1 {
		t.Fatalf("second status/body/calls = %d/%s/%d", second.Code, second.Body.String(), calls.Load())
	}

	close(release)
	first := <-firstDone
	if first.Code != http.StatusOK || calls.Load() != 1 {
		t.Fatalf("first status/calls = %d/%d; body=%s", first.Code, calls.Load(), first.Body.String())
	}

	replay := httptest.NewRecorder()
	mux.ServeHTTP(replay, idempotentSendRequest(t, token, key, body))
	if replay.Code != first.Code || replay.Body.String() != first.Body.String() || calls.Load() != 1 {
		t.Fatalf("replay status/body/calls = %d/%q/%d", replay.Code, replay.Body.String(), calls.Load())
	}
}

func TestIdempotencyQueuedReplayDoesNotDuplicateApproval(t *testing.T) {
	token := strings.Repeat("c", 64)
	unlisted := "15550000002@s.whatsapp.net"
	t.Setenv(envFileVarName, "")
	t.Setenv("WHATSAPP_MCP_BRIDGE_TOKEN", token)
	t.Setenv("WHATSAPP_MCP_ENABLE_TEXT_SEND", "1")
	t.Setenv("WHATSAPP_MCP_ALLOWED_RECIPIENTS", "15550000001@s.whatsapp.net")
	t.Setenv(approvalQueueEnvName, "1")
	t.Setenv(notifyEnvName, "0")

	var calls atomic.Int32
	queue := newApprovalQueue(func(string, string, string) {})
	mux := http.NewServeMux()
	registerRESTRoutesWithReactions(mux, func(context.Context, string, string, string, bool) (bool, string, string, error) {
		calls.Add(1)
		return true, "Message sent", "MSG", nil
	}, nil, queue)

	key := "queued_key_1234567890"
	body := map[string]any{"recipient": unlisted, "message": "queued fixture"}

	first := httptest.NewRecorder()
	mux.ServeHTTP(first, idempotentSendRequest(t, token, key, body))
	if first.Code != http.StatusAccepted || calls.Load() != 0 || len(queue.list()) != 1 {
		t.Fatalf("first queued status/calls/queue = %d/%d/%d; body=%s", first.Code, calls.Load(), len(queue.list()), first.Body.String())
	}
	var pending ApprovalPendingResponse
	if err := json.Unmarshal(first.Body.Bytes(), &pending); err != nil {
		t.Fatalf("decode pending: %v", err)
	}

	replay := httptest.NewRecorder()
	mux.ServeHTTP(replay, idempotentSendRequest(t, token, key, body))
	if replay.Code != http.StatusAccepted || replay.Body.String() != first.Body.String() || calls.Load() != 0 || len(queue.list()) != 1 {
		t.Fatalf("queued replay status/body/calls/queue = %d/%q/%d/%d", replay.Code, replay.Body.String(), calls.Load(), len(queue.list()))
	}

	conflict := httptest.NewRecorder()
	mux.ServeHTTP(conflict, idempotentSendRequest(t, token, key, map[string]any{"recipient": unlisted, "message": "changed"}))
	if conflict.Code != http.StatusConflict || !strings.Contains(conflict.Body.String(), "idempotency_conflict") || len(queue.list()) != 1 {
		t.Fatalf("queued conflict status/body/queue = %d/%s/%d", conflict.Code, conflict.Body.String(), len(queue.list()))
	}
	if !approvalIDPattern.MatchString(pending.ApprovalID) {
		t.Fatalf("pending approval id = %q", pending.ApprovalID)
	}
}

func TestIdempotencyUncertainSendReplaysWithoutResend(t *testing.T) {
	token := strings.Repeat("d", 64)
	trusted := "100@g.us"
	t.Setenv(envFileVarName, "")
	t.Setenv("WHATSAPP_MCP_BRIDGE_TOKEN", token)
	t.Setenv("WHATSAPP_MCP_ENABLE_TEXT_SEND", "1")
	t.Setenv("WHATSAPP_MCP_ALLOWED_RECIPIENTS", trusted)

	var calls atomic.Int32
	mux := http.NewServeMux()
	registerRESTRoutesWithReactions(mux, func(context.Context, string, string, string, bool) (bool, string, string, error) {
		calls.Add(1)
		return false, "Delivery unknown", "", nil
	}, nil)

	key := "uncertain_key_1234567"
	body := map[string]any{"recipient": trusted, "message": "uncertain fixture"}

	first := httptest.NewRecorder()
	mux.ServeHTTP(first, idempotentSendRequest(t, token, key, body))
	if first.Code != http.StatusBadGateway || calls.Load() != 1 {
		t.Fatalf("first uncertain status/calls = %d/%d; body=%s", first.Code, calls.Load(), first.Body.String())
	}
	replay := httptest.NewRecorder()
	mux.ServeHTTP(replay, idempotentSendRequest(t, token, key, body))
	if replay.Code != first.Code || replay.Body.String() != first.Body.String() || calls.Load() != 1 {
		t.Fatalf("uncertain replay status/body/calls = %d/%q/%d", replay.Code, replay.Body.String(), calls.Load())
	}
}

func TestIdempotencyRejectedForMediaSend(t *testing.T) {
	token := strings.Repeat("e", 64)
	store := mediaFixtureStore(t)
	sendDir := t.TempDir()
	service := fakeMediaService(store)
	var uploads atomic.Int32
	service.upload = func(context.Context, []byte, whatsmeow.MediaType) (whatsmeow.UploadResponse, error) {
		uploads.Add(1)
		return whatsmeow.UploadResponse{}, fmt.Errorf("must not upload")
	}
	t.Setenv(envFileVarName, "")
	t.Setenv("WHATSAPP_MCP_BRIDGE_TOKEN", token)
	t.Setenv("WHATSAPP_MCP_ALLOWED_RECIPIENTS", mediaChat)
	t.Setenv("WHATSAPP_MCP_ENABLE_MEDIA_SEND", "1")
	t.Setenv("WHATSAPP_MCP_MEDIA_SEND_DIR", sendDir)
	if err := os.WriteFile(filepath.Join(sendDir, "photo.png"), pngFixture, 0600); err != nil {
		t.Fatal(err)
	}

	mux := http.NewServeMux()
	registerRESTRoutesWithReactions(mux, nil, nil, service)

	for name, req := range map[string]*http.Request{
		"body key rejected": idempotentSendRequest(t, token, "", map[string]any{
			"recipient": mediaChat, "media_path": "photo.png", "idempotency_key": "media_key_1234567890",
		}),
		"header key": idempotentSendRequest(t, token, "media_key_1234567890", map[string]any{
			"recipient": mediaChat, "media_path": "photo.png",
		}),
	} {
		t.Run(name, func(t *testing.T) {
			res := httptest.NewRecorder()
			mux.ServeHTTP(res, req)
			if res.Code != http.StatusBadRequest || uploads.Load() != 0 {
				t.Fatalf("status/uploads = %d/%d, want 400/0; body=%s", res.Code, uploads.Load(), res.Body.String())
			}
		})
	}
}

func TestIdempotencyStoreCapacityAndExpiryAfterCompletion(t *testing.T) {
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	store := newIdempotencyStore()
	store.now = func() time.Time { return now }

	digest := [32]byte{1}
	for i := range maxIdempotencyKeys {
		key := fmt.Sprintf("capacity_key_%010d", i)
		res := store.begin(key, digest)
		if res.state != idempotencyProceed {
			t.Fatalf("begin key %d state = %v, want proceed", i, res.state)
		}
		store.finish(res.entry, idempotentResponse{status: http.StatusOK, body: []byte("ok")})
	}
	full := store.begin("capacity_key_over", digest)
	if full.state != idempotencyFull {
		t.Fatalf("over capacity state = %v, want full", full.state)
	}

	// Existing unexpired entries still replay and conflict normally when full.
	replay := store.begin("capacity_key_0000000000", digest)
	if replay.state != idempotencyReplay {
		t.Fatalf("existing replay state = %v, want replay", replay.state)
	}
	conflict := store.begin("capacity_key_0000000000", [32]byte{2})
	if conflict.state != idempotencyConflict {
		t.Fatalf("existing conflict state = %v, want conflict", conflict.state)
	}

	// Just before ten minutes after completion, entries remain and capacity stays full.
	now = now.Add(idempotencyRetention - time.Second)
	if res := store.begin("capacity_key_over", digest); res.state != idempotencyFull {
		t.Fatalf("before expiry state = %v, want full", res.state)
	}
	// At ten minutes after completion, expired completed entries are reclaimed.
	now = now.Add(time.Second)
	if res := store.begin("capacity_key_over", digest); res.state != idempotencyProceed {
		t.Fatalf("at expiry state = %v, want proceed", res.state)
	}
}

func TestIdempotencyStoreDoesNotEvictActiveEntries(t *testing.T) {
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	store := newIdempotencyStore()
	store.now = func() time.Time { return now }

	digest := [32]byte{1}
	var active *idempotencyEntry
	for i := range maxIdempotencyKeys {
		res := store.begin(fmt.Sprintf("active_key_%012d", i), digest)
		if res.state != idempotencyProceed {
			t.Fatalf("begin active %d state = %v", i, res.state)
		}
		if i == 0 {
			active = res.entry
		}
	}
	// Advancing time must not expire or evict active entries.
	now = now.Add(24 * time.Hour)
	if res := store.begin("active_key_overflow", digest); res.state != idempotencyFull {
		t.Fatalf("active overflow state = %v, want full", res.state)
	}
	store.finish(active, idempotentResponse{status: http.StatusOK, body: []byte("done")})
	// Completion starts the ten minute retention; still full immediately after.
	if res := store.begin("active_key_overflow", digest); res.state != idempotencyFull {
		t.Fatalf("after completing one active state = %v, want full", res.state)
	}
}

func TestActionStatusRequiresAuthenticationAndValidID(t *testing.T) {
	token := strings.Repeat("f", 64)
	t.Setenv(envFileVarName, "")
	t.Setenv("WHATSAPP_MCP_BRIDGE_TOKEN", token)
	mux := http.NewServeMux()
	registerRESTRoutesWithReactions(mux, nil, nil)

	validID := "apr_0123456789abcdef"
	for _, tc := range []struct {
		name   string
		method string
		target string
		auth   string
		status int
	}{
		{"no auth", http.MethodGet, "/api/action-status?id=" + validID, "", http.StatusUnauthorized},
		{"bad token", http.MethodGet, "/api/action-status?id=" + validID, "Bearer " + strings.Repeat("0", 64), http.StatusUnauthorized},
		{"bad id", http.MethodGet, "/api/action-status?id=apr_xyz", "Bearer " + token, http.StatusBadRequest},
		{"missing id", http.MethodGet, "/api/action-status", "Bearer " + token, http.StatusBadRequest},
		{"valid id", http.MethodGet, "/api/action-status?id=" + validID, "Bearer " + token, http.StatusOK},
		{"wrong method", http.MethodPost, "/api/action-status?id=" + validID, "Bearer " + token, http.StatusMethodNotAllowed},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(tc.method, tc.target, nil)
			if tc.auth != "" {
				req.Header.Set("Authorization", tc.auth)
			}
			res := httptest.NewRecorder()
			mux.ServeHTTP(res, req)
			if res.Code != tc.status {
				t.Fatalf("status = %d, want %d; body=%s", res.Code, tc.status, res.Body.String())
			}
			if tc.status == http.StatusOK {
				var payload map[string]any
				if err := json.Unmarshal(res.Body.Bytes(), &payload); err != nil {
					t.Fatalf("decode status: %v", err)
				}
				status, _ := payload["status"].(string)
				switch status {
				case "pending_approval", "in_progress", "approved", "denied", "expired", "failed", "unknown_delivery", "not_found":
				default:
					t.Fatalf("unexpected action status payload: %s", res.Body.String())
				}
			}
		})
	}
}
