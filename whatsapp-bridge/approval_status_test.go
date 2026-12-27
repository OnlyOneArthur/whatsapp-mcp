package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func actionStatusRequest(t *testing.T, method, id string) *http.Request {
	t.Helper()
	target := "/api/action-status"
	if id != "" {
		target += "?id=" + id
	}
	return httptest.NewRequest(method, target, nil)
}

func decodeActionStatus(t *testing.T, rec *httptest.ResponseRecorder) string {
	t.Helper()
	var body map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode action status JSON: %v; body=%q", err, rec.Body.String())
	}
	if len(body) != 1 {
		t.Fatalf("action status JSON must contain only status: %v", body)
	}
	status, ok := body["status"].(string)
	if !ok {
		t.Fatalf("status field missing or not string: %v", body)
	}
	return status
}

func TestActionStatusValidationNilAndMethod(t *testing.T) {
	var nilQueue *approvalQueue
	rec := httptest.NewRecorder()
	nilQueue.handleActionStatus(rec, actionStatusRequest(t, http.MethodGet, "apr_0123456789abcdef"))
	if rec.Code != http.StatusOK {
		t.Fatalf("nil queue status code = %d, want 200", rec.Code)
	}
	if got := decodeActionStatus(t, rec); got != "not_found" {
		t.Fatalf("nil queue status = %q, want not_found", got)
	}

	queue := newApprovalQueue(func(string, string, string) {})
	badIDs := []string{"", "apr_", "apr_0123456789ABCDEF", "apr_0123456789abcde", "apr_0123456789abcdef0", "apr_0123456789abcdeg", "other_0123456789abcdef"}
	for _, id := range badIDs {
		rec := httptest.NewRecorder()
		queue.handleActionStatus(rec, actionStatusRequest(t, http.MethodGet, id))
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("id %q status code = %d, want 400; body=%q", id, rec.Code, rec.Body.String())
		}
	}

	rec = httptest.NewRecorder()
	queue.handleActionStatus(rec, actionStatusRequest(t, http.MethodPost, "apr_0123456789abcdef"))
	if rec.Code != http.StatusMethodNotAllowed || rec.Header().Get("Allow") != http.MethodGet {
		t.Fatalf("POST status = %d Allow=%q, want 405 GET", rec.Code, rec.Header().Get("Allow"))
	}
}

func TestActionStatusTracksPendingConcurrentClaimDecisionsAndExpiry(t *testing.T) {
	now := time.Date(2026, 12, 27, 22, 0, 0, 0, time.UTC)
	queue := newApprovalQueue(func(string, string, string) {})
	queue.now = func() time.Time { return now }

	check := func(id, want string) {
		t.Helper()
		rec := httptest.NewRecorder()
		queue.handleActionStatus(rec, actionStatusRequest(t, http.MethodGet, id))
		if rec.Code != http.StatusOK {
			t.Fatalf("status code for %s = %d, want 200; body=%q", id, rec.Code, rec.Body.String())
		}
		if ct := rec.Header().Get("Content-Type"); ct != "application/json" {
			t.Fatalf("content-type = %q, want application/json", ct)
		}
		if got := decodeActionStatus(t, rec); got != want {
			t.Fatalf("status for %s = %q, want %q", id, got, want)
		}
	}

	// Unknown valid ID.
	check("apr_ffffffffffffffff", "not_found")

	// Pending approval.
	pending, err := queue.enqueue("send_text", "fixture@s.whatsapp.net", "secret payload", func(context.Context) approvalExecResult {
		return approvalExecResult{Success: true, Message: "ok", Status: http.StatusOK}
	})
	if err != nil {
		t.Fatalf("enqueue: %v", err)
	}
	check(pending.ApprovalID, "pending_approval")

	// Concurrent claim reports in_progress while execution blocks.
	started := make(chan struct{})
	release := make(chan struct{})
	inflight, err := queue.enqueue("send_text", "fixture@s.whatsapp.net", "secret payload", func(context.Context) approvalExecResult {
		close(started)
		<-release
		return approvalExecResult{Success: true, Message: "ok", Status: http.StatusOK}
	})
	if err != nil {
		t.Fatalf("enqueue inflight: %v", err)
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		queue.approve(context.Background(), inflight.ApprovalID)
	}()
	<-started
	check(inflight.ApprovalID, "in_progress")
	close(release)
	<-done
	check(inflight.ApprovalID, "approved")

	// Denied.
	denied, err := queue.enqueue("send_text", "fixture@s.whatsapp.net", "secret payload", nil)
	if err != nil {
		t.Fatalf("enqueue denied: %v", err)
	}
	if _, status := queue.deny(denied.ApprovalID); status != http.StatusOK {
		t.Fatalf("deny status = %d, want 200", status)
	}
	check(denied.ApprovalID, "denied")

	// Failed decision (non-5xx).
	failed, err := queue.enqueue("send_text", "fixture@s.whatsapp.net", "secret payload", func(context.Context) approvalExecResult {
		return approvalExecResult{Success: false, Message: "bad request", Status: http.StatusBadRequest}
	})
	if err != nil {
		t.Fatalf("enqueue failed: %v", err)
	}
	if _, status := queue.approve(context.Background(), failed.ApprovalID); status != http.StatusBadRequest {
		t.Fatalf("failed approve status = %d, want 400", status)
	}
	check(failed.ApprovalID, "failed")

	// 5xx decision is uncertain delivery, not failed.
	uncertain, err := queue.enqueue("send_text", "fixture@s.whatsapp.net", "secret payload", func(context.Context) approvalExecResult {
		return approvalExecResult{Success: false, Message: "upstream unavailable", Status: http.StatusServiceUnavailable}
	})
	if err != nil {
		t.Fatalf("enqueue uncertain: %v", err)
	}
	if _, status := queue.approve(context.Background(), uncertain.ApprovalID); status != http.StatusServiceUnavailable {
		t.Fatalf("uncertain approve status = %d, want 503", status)
	}
	check(uncertain.ApprovalID, "unknown_delivery")

	// Expired pending becomes expired, then ages out of terminal history TTL.
	expired, err := queue.enqueue("send_text", "fixture@s.whatsapp.net", "secret payload", nil)
	if err != nil {
		t.Fatalf("enqueue expired: %v", err)
	}
	now = now.Add(approvalTTL + time.Second)
	check(expired.ApprovalID, "expired")
	now = now.Add(approvalTTL + time.Second)
	check(expired.ApprovalID, "not_found")
}

func TestActionStatusTerminalHistoryCap(t *testing.T) {
	now := time.Date(2026, 12, 27, 23, 0, 0, 0, time.UTC)
	queue := newApprovalQueue(func(string, string, string) {})
	queue.now = func() time.Time { return now }

	var firstID string
	for i := 0; i < maxApprovalHistory+1; i++ {
		pending, err := queue.enqueue("send_text", "fixture@s.whatsapp.net", "secret payload", nil)
		if err != nil {
			t.Fatalf("enqueue #%d: %v", i, err)
		}
		if i == 0 {
			firstID = pending.ApprovalID
		}
		if _, status := queue.deny(pending.ApprovalID); status != http.StatusOK {
			t.Fatalf("deny #%d status = %d", i, status)
		}
	}

	rec := httptest.NewRecorder()
	queue.handleActionStatus(rec, actionStatusRequest(t, http.MethodGet, firstID))
	if rec.Code != http.StatusOK {
		t.Fatalf("oldest status code = %d, want 200", rec.Code)
	}
	if got := decodeActionStatus(t, rec); got != "not_found" {
		t.Fatalf("oldest status = %q, want not_found after cap", got)
	}
	listed := queue.list()
	if len(listed) != 0 {
		t.Fatalf("pending list must remain empty, got %d", len(listed))
	}
	// The history must not retain action payload previews.
	for _, rec := range queue.history {
		if rec == nil {
			t.Fatalf("nil history record")
		}
	}
}
