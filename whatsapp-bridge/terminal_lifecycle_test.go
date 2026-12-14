package main

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"go.mau.fi/whatsmeow/types/events"
)

// decodeRecord returns the single JSON record a handler emitted and its keys.
func decodeRecord(t *testing.T, buf *bytes.Buffer) (map[string]any, map[string]bool) {
	t.Helper()
	line := strings.TrimSuffix(buf.String(), "\n")
	if line == "" {
		t.Fatal("no lifecycle record emitted")
	}
	if strings.Contains(line, "\n") {
		t.Fatalf("more than one record: %q", line)
	}
	record := map[string]any{}
	if err := json.Unmarshal([]byte(line), &record); err != nil {
		t.Fatalf("record is not JSON: %v (%q)", err, line)
	}
	keys := map[string]bool{}
	for key := range record {
		keys[key] = true
	}
	return record, keys
}

func assertKeys(t *testing.T, got, want map[string]bool) {
	t.Helper()
	for key := range got {
		if !want[key] {
			t.Errorf("unexpected key %q in record", key)
		}
	}
	for key := range want {
		if !got[key] {
			t.Errorf("missing key %q in record", key)
		}
	}
}

// TestLoggedOutReasonIsAllowlisted pins the exact mapping from the SDK's
// connect-failure codes to our fixed vocabulary. Anything unmapped, including
// future codes, must collapse to unknown rather than echo SDK text.
func TestLoggedOutReasonIsAllowlisted(t *testing.T) {
	cases := []struct {
		reason events.ConnectFailureReason
		want   string
	}{
		{events.ConnectFailureLoggedOut, "logged_out"},
		{events.ConnectFailureMainDeviceGone, "main_device_gone"},
		{events.ConnectFailureUnknownLogout, "unknown_logout"},
		{events.ConnectFailureTempBanned, "temp_banned"},
		{events.ConnectFailureGeneric, reasonUnknown},
		{events.ConnectFailureClientOutdated, reasonUnknown},
		{events.ConnectFailureNotFound, reasonUnknown},
		{events.ConnectFailureReason(999), reasonUnknown},
		{events.ConnectFailureReason(0), reasonUnknown},
	}
	allowed := map[string]bool{
		"logged_out": true, "main_device_gone": true,
		"unknown_logout": true, "temp_banned": true, reasonUnknown: true,
	}
	for _, tc := range cases {
		got := loggedOutReason(tc.reason)
		if got != tc.want {
			t.Errorf("loggedOutReason(%d) = %q, want %q", int(tc.reason), got, tc.want)
		}
		if !allowed[got] {
			t.Errorf("loggedOutReason(%d) returned non-allowlisted %q", int(tc.reason), got)
		}
	}
}

// TestTerminalDisconnectStreamReplacedStopsBridge proves a replaced stream
// shuts the bridge down: one WARN record, and stop called exactly once.
func TestTerminalDisconnectStreamReplacedStopsBridge(t *testing.T) {
	var buf bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&buf, &slog.HandlerOptions{Level: slog.LevelInfo}))
	var stops atomic.Int64
	stop := func() { stops.Add(1) }

	if stopped := handleTerminalDisconnect(logger, &events.StreamReplaced{}, stop); !stopped {
		t.Error("handleTerminalDisconnect(StreamReplaced) = false, want true")
	}
	if got := stops.Load(); got != 1 {
		t.Errorf("stop calls = %d, want 1", got)
	}
	record, keys := decodeRecord(t, &buf)
	if record["msg"] != "stream_replaced" {
		t.Errorf("msg = %v, want stream_replaced", record["msg"])
	}
	if record["level"] != "WARN" {
		t.Errorf("level = %v, want WARN", record["level"])
	}
	assertKeys(t, keys, map[string]bool{"time": true, "level": true, "msg": true})
}

// TestTerminalDisconnectLoggedOutDoesNotStopBridge proves a logged-out device
// is reported but not drained here: the pinned SDK dispatches the event on its
// own goroutine while deleting the session store with the socket context, so
// stopping would cancel that delete.
func TestTerminalDisconnectLoggedOutDoesNotStopBridge(t *testing.T) {
	var buf bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&buf, &slog.HandlerOptions{Level: slog.LevelInfo}))
	var stops atomic.Int64
	stop := func() { stops.Add(1) }

	evt := &events.LoggedOut{OnConnect: true, Reason: events.ConnectFailureMainDeviceGone}
	if stopped := handleTerminalDisconnect(logger, evt, stop); stopped {
		t.Error("handleTerminalDisconnect(LoggedOut) = true, want false")
	}
	if got := stops.Load(); got != 0 {
		t.Errorf("stop calls = %d, want 0", got)
	}
	record, keys := decodeRecord(t, &buf)
	if record["msg"] != "logged_out" {
		t.Errorf("msg = %v, want logged_out", record["msg"])
	}
	if record["level"] != "WARN" {
		t.Errorf("level = %v, want WARN", record["level"])
	}
	if record["on_connect"] != true {
		t.Errorf("on_connect = %v, want true", record["on_connect"])
	}
	if record["reason"] != "main_device_gone" {
		t.Errorf("reason = %v, want main_device_gone", record["reason"])
	}
	assertKeys(t, keys, map[string]bool{"time": true, "level": true, "msg": true, "on_connect": true, "reason": true})
}

// TestTerminalDisconnectStreamReplacedDrainsFromCallback reproduces the real
// ordering: the handler runs inside an admitted callback slot, calls stop, and
// main's drain waits for that same slot. The callback must release it so the
// drain completes instead of deadlocking. Run under -race.
func TestTerminalDisconnectStreamReplacedDrainsFromCallback(t *testing.T) {
	var buf bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&buf, &slog.HandlerOptions{Level: slog.LevelInfo}))
	work := newBridgeWork()
	bridgeCtx, cancelBridge := context.WithCancel(context.Background())
	defer cancelBridge()
	_, cancelWork := context.WithCancel(context.Background())
	defer cancelWork()

	cleaned := make(chan struct{})
	var once sync.Once
	cleanup := func() error { once.Do(func() { close(cleaned) }); return nil }

	drained := make(chan error, 1)
	go func() {
		<-bridgeCtx.Done()
		budget, cancelBudget := context.WithTimeout(context.Background(), shutdownTimeout)
		defer cancelBudget()
		drained <- drainBridge(budget, nil, work, cancelWork, cleanup)
	}()

	if !work.begin() {
		t.Fatal("work.begin() refused before any stop")
	}
	stopped := handleTerminalDisconnect(logger, &events.StreamReplaced{}, cancelBridge)
	work.end()

	if !stopped {
		t.Error("handleTerminalDisconnect(StreamReplaced) = false, want true")
	}
	select {
	case err := <-drained:
		if err != nil {
			t.Fatalf("drainBridge: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("drainBridge did not finish; the callback slot was not released")
	}
	select {
	case <-cleaned:
	default:
		t.Error("drainBridge returned without running cleanup")
	}
	record, _ := decodeRecord(t, &buf)
	if record["msg"] != "stream_replaced" {
		t.Errorf("msg = %v, want stream_replaced", record["msg"])
	}
}

// TestTerminalDisconnectNilSafety keeps the handler panic-free on the zero
// values: no logger, no stop, no event, and a typed-nil LoggedOut.
func TestTerminalDisconnectNilSafety(t *testing.T) {
	var nilLoggedOut *events.LoggedOut
	cases := []struct {
		name   string
		logger *slog.Logger
		evt    any
		stop   func()
		want   bool
	}{
		{"nil event", slog.New(slog.NewJSONHandler(&bytes.Buffer{}, nil)), nil, func() { t.Error("nil event called stop") }, false},
		{"unknown event", slog.New(slog.NewJSONHandler(&bytes.Buffer{}, nil)), &events.Connected{}, func() { t.Error("unknown event called stop") }, false},
		{"nil logger stream replaced", nil, &events.StreamReplaced{}, func() {}, true},
		{"nil logger logged out", nil, &events.LoggedOut{}, func() { t.Error("logged out called stop") }, false},
		{"typed nil logged out", slog.New(slog.NewJSONHandler(&bytes.Buffer{}, nil)), nilLoggedOut, func() { t.Error("typed nil called stop") }, false},
	}
	for _, tc := range cases {
		got := handleTerminalDisconnect(tc.logger, tc.evt, tc.stop)
		if got != tc.want {
			t.Errorf("%s: returned %v, want %v", tc.name, got, tc.want)
		}
	}
	handleTerminalDisconnect(slog.New(slog.NewJSONHandler(&bytes.Buffer{}, nil)), &events.StreamReplaced{}, nil)
}
