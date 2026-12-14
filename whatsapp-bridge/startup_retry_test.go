package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/socket"
	"go.mau.fi/whatsmeow/store"
)

type timeoutError struct{ timeout bool }

func (e timeoutError) Error() string   { return "dial tcp: synthetic" }
func (e timeoutError) Timeout() bool   { return e.timeout }
func (e timeoutError) Temporary() bool { return e.timeout }

var _ net.Error = timeoutError{}

// multiWrap mirrors the shape fmt.Errorf("%w: %w", a, b) produces: an error
// carrying several wrapped operands. It is spelled out because the pinned SDK
// keeps ErrWithStatusCode's embedded error field unexported, so an external
// package cannot build a populated instance, and formatting that zero value
// through fmt would call its promoted Error method on a nil interface.
type multiWrap struct {
	first, second error
}

func (m multiWrap) Error() string   { return "synthetic dial failure" }
func (m multiWrap) Unwrap() []error { return []error{m.first, m.second} }

// TestIsRetryableStartupConnectError pins which dial failures a bounded
// startup retry may repeat. The wrapped-status case is the load-bearing one:
// the pinned frame socket wraps ErrWithStatusCode inside ErrDialFailed, so a
// 403 would be retried if the status check ran after the sentinel check.
func TestIsRetryableStartupConnectError(t *testing.T) {
	status := func(code int) error {
		return socket.ErrWithStatusCode{StatusCode: code}
	}
	dialWrapped := func(inner error) error {
		return multiWrap{socket.ErrDialFailed, inner}
	}
	cases := []struct {
		name string
		err  error
		want bool
	}{
		{"dial failed", socket.ErrDialFailed, true},
		{"handshake timeout", whatsmeow.ErrHandshakeTimeout, true},
		{"socket closed", socket.ErrSocketClosed, true},
		{"network timeout", timeoutError{timeout: true}, true},
		{"wrapped 408", status(408), true},
		{"wrapped 500", status(500), true},
		{"wrapped 501", status(501), true},
		{"wrapped 502", status(502), true},
		{"wrapped 503", status(503), true},
		{"wrapped 504", status(504), true},
		{"dial failed wrapping 503", dialWrapped(status(503)), true},
		{"dial failed wrapping 403", dialWrapped(status(403)), false},
		{"dial failed wrapping 401", dialWrapped(status(401)), false},
		{"dial failed wrapping 404", dialWrapped(status(404)), false},
		{"dial failed wrapping 405", dialWrapped(status(405)), false},
		{"dial failed wrapping 409", dialWrapped(status(409)), false},
		{"bare 403", status(403), false},
		{"device deleted", store.ErrDeviceDeleted, false},
		{"already connected", whatsmeow.ErrAlreadyConnected, false},
		{"client nil", whatsmeow.ErrClientIsNil, false},
		{"context canceled", context.Canceled, false},
		{"context deadline", context.DeadlineExceeded, false},
		{"network error without timeout", timeoutError{timeout: false}, false},
		{"unknown", errors.New("synthetic failure"), false},
		{"nil", nil, false},
	}
	for _, tc := range cases {
		if got := isRetryableStartupConnectError(tc.err); got != tc.want {
			t.Errorf("%s: isRetryableStartupConnectError(%v) = %v, want %v", tc.name, tc.err, got, tc.want)
		}
	}
}

// TestRetryBackoffDelayIsBoundedEqualJitter pins the delay shape and the
// guards that keep it safe for absurd attempts and out-of-range randomness.
func TestRetryBackoffDelayIsBoundedEqualJitter(t *testing.T) {
	base, maxDelay := time.Second, 8*time.Second
	cases := []struct {
		name    string
		attempt int
		rnd     float64
		want    time.Duration
	}{
		{"first attempt low", 1, 0, 500 * time.Millisecond},
		{"first attempt high", 1, 1, time.Second},
		{"second attempt low", 2, 0, time.Second},
		{"second attempt high", 2, 1, 2 * time.Second},
		{"third attempt high", 3, 1, 4 * time.Second},
		{"fourth attempt high", 4, 1, 8 * time.Second},
		{"capped", 12, 1, 8 * time.Second},
		{"shift overflow attempt", 200, 1, 8 * time.Second},
		{"negative attempt", 0, 1, time.Second},
		{"rand below range", 3, -5, 2 * time.Second},
		{"rand above range", 3, 5, 4 * time.Second},
	}
	for _, tc := range cases {
		got := retryBackoffDelay(tc.attempt, base, maxDelay, func() float64 { return tc.rnd })
		if got != tc.want {
			t.Errorf("%s: retryBackoffDelay(%d, rnd=%v) = %v, want %v", tc.name, tc.attempt, tc.rnd, got, tc.want)
		}
		if got < 0 || got > maxDelay {
			t.Errorf("%s: delay %v outside [0, %v]", tc.name, got, maxDelay)
		}
	}
	if got := retryBackoffDelay(1, base, maxDelay, func() float64 { return 0.5 }); got != 750*time.Millisecond {
		t.Errorf("midpoint jitter = %v, want 750ms", got)
	}
}

// sleepRecorder records each backoff the retry loop asked for.
type sleepRecorder struct {
	delays []time.Duration
	err    error
	ctx    context.Context
}

func (s *sleepRecorder) sleep(ctx context.Context, d time.Duration) error {
	s.delays = append(s.delays, d)
	s.ctx = ctx
	return s.err
}

// TestConnectWithRetrySucceedsImmediately pins the no-retry fast path.
func TestConnectWithRetrySucceedsImmediately(t *testing.T) {
	var calls atomic.Int64
	recorder := &sleepRecorder{}
	retries := 0
	err := connectWithRetry(context.Background(), func() error { calls.Add(1); return nil }, 4,
		time.Second, 8*time.Second, func() float64 { return 1 }, recorder.sleep,
		func(int, int) { retries++ })
	if err != nil {
		t.Fatalf("connectWithRetry: %v", err)
	}
	if calls.Load() != 1 || len(recorder.delays) != 0 || retries != 0 {
		t.Fatalf("calls=%d sleeps=%d retries=%d, want 1/0/0", calls.Load(), len(recorder.delays), retries)
	}
}

// TestConnectWithRetryRetriesTransientUntilSuccess pins attempt counting, the
// jittered backoff sequence and the retry event contents.
func TestConnectWithRetryRetriesTransientUntilSuccess(t *testing.T) {
	var buf bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&buf, &slog.HandlerOptions{Level: slog.LevelInfo}))
	secret := "https://web.whatsapp.com/ws/chat 15551234567@s.whatsapp.net"
	var calls atomic.Int64
	recorder := &sleepRecorder{}
	err := connectWithRetry(context.Background(), func() error {
		if calls.Add(1) < 3 {
			return fmt.Errorf("%w: %s", socket.ErrDialFailed, secret)
		}
		return nil
	}, startupConnectMaxAttempts, startupConnectBaseDelay, startupConnectMaxDelay,
		func() float64 { return 1 }, recorder.sleep, retryNotice(logger))
	if err != nil {
		t.Fatalf("connectWithRetry: %v", err)
	}
	if calls.Load() != 3 {
		t.Fatalf("connect calls = %d, want 3", calls.Load())
	}
	if want := []time.Duration{time.Second, 2 * time.Second}; len(recorder.delays) != 2 || recorder.delays[0] != want[0] || recorder.delays[1] != want[1] {
		t.Fatalf("delays = %v, want %v", recorder.delays, want)
	}
	lines := strings.Split(strings.TrimSuffix(buf.String(), "\n"), "\n")
	if len(lines) != 2 {
		t.Fatalf("retry records = %d, want 2 (%q)", len(lines), buf.String())
	}
	for i, line := range lines {
		for _, banned := range []string{"http", "s.whatsapp.net", "15551234567", "dial"} {
			if strings.Contains(line, banned) {
				t.Errorf("record %d leaked %q: %s", i, banned, line)
			}
		}
		if !strings.Contains(line, `"msg":"`+eventConnectRetry+`"`) || !strings.Contains(line, `"level":"WARN"`) {
			t.Errorf("record %d shape: %s", i, line)
		}
	}
	if !strings.Contains(lines[0], `"attempt":2`) || !strings.Contains(lines[0], `"max_attempts":4`) {
		t.Errorf("first retry record = %s, want attempt 2 of 4", lines[0])
	}
	if !strings.Contains(lines[1], `"attempt":3`) {
		t.Errorf("second retry record = %s, want attempt 3", lines[1])
	}
}

// TestConnectWithRetryStopsAtMaxAttempts pins the bound: no fifth dial, and
// the caller keeps the last error.
func TestConnectWithRetryStopsAtMaxAttempts(t *testing.T) {
	var calls atomic.Int64
	recorder := &sleepRecorder{}
	sentinel := fmt.Errorf("%w: synthetic", socket.ErrSocketClosed)
	err := connectWithRetry(context.Background(), func() error { calls.Add(1); return sentinel }, 4,
		time.Second, 8*time.Second, func() float64 { return 0 }, recorder.sleep, nil)
	if !errors.Is(err, sentinel) {
		t.Fatalf("err = %v, want %v", err, sentinel)
	}
	if calls.Load() != 4 || len(recorder.delays) != 3 {
		t.Fatalf("calls=%d sleeps=%d, want 4/3", calls.Load(), len(recorder.delays))
	}
	if want := []time.Duration{500 * time.Millisecond, time.Second, 2 * time.Second}; fmt.Sprint(recorder.delays) != fmt.Sprint(want) {
		t.Fatalf("delays = %v, want %v", recorder.delays, want)
	}
}

// TestConnectWithRetryDoesNotRetryTerminalErrors covers the status-code
// regression: a 403 wrapped in ErrDialFailed must fail after one dial.
func TestConnectWithRetryDoesNotRetryTerminalErrors(t *testing.T) {
	forbidden := multiWrap{socket.ErrDialFailed, socket.ErrWithStatusCode{StatusCode: 403}}
	for _, tc := range []struct {
		name string
		err  error
	}{
		{"wrapped 403 in ErrDialFailed", forbidden},
		{"device deleted", store.ErrDeviceDeleted},
		{"already connected", whatsmeow.ErrAlreadyConnected},
		{"canceled", context.Canceled},
		{"unknown", errors.New("synthetic unknown")},
	} {
		var calls atomic.Int64
		recorder := &sleepRecorder{}
		retries := 0
		err := connectWithRetry(context.Background(), func() error { calls.Add(1); return tc.err }, 4,
			time.Second, 8*time.Second, func() float64 { return 1 }, recorder.sleep, func(int, int) { retries++ })
		if !errors.Is(err, tc.err) {
			t.Errorf("%s: err = %v, want %v", tc.name, err, tc.err)
		}
		if calls.Load() != 1 || len(recorder.delays) != 0 || retries != 0 {
			t.Errorf("%s: calls=%d sleeps=%d retries=%d, want 1/0/0", tc.name, calls.Load(), len(recorder.delays), retries)
		}
	}
}

// TestConnectWithRetryStopsWhenCanceledDuringBackoff pins cancellation
// mid-backoff: the loop returns the context error and never dials again.
func TestConnectWithRetryStopsWhenCanceledDuringBackoff(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var calls atomic.Int64
	recorder := &sleepRecorder{}
	recorder.err = context.Canceled
	err := connectWithRetry(ctx, func() error {
		calls.Add(1)
		cancel()
		return socket.ErrDialFailed
	}, 4, time.Second, 8*time.Second, func() float64 { return 1 }, recorder.sleep, nil)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want context.Canceled", err)
	}
	if calls.Load() != 1 {
		t.Fatalf("dial attempts = %d, want 1", calls.Load())
	}
}

// TestConnectWithRetryRefusesCanceledContext pins the preflight check: a
// canceled context must not dial at all.
func TestConnectWithRetryRefusesCanceledContext(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	var calls atomic.Int64
	err := connectWithRetry(ctx, func() error { calls.Add(1); return nil }, 4,
		time.Second, 8*time.Second, func() float64 { return 1 }, (&sleepRecorder{}).sleep, nil)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want context.Canceled", err)
	}
	if calls.Load() != 0 {
		t.Fatalf("dial attempts = %d, want 0", calls.Load())
	}
}

// TestWaitBackoffHonorsCancellation keeps the real sleep helper honest.
func TestWaitBackoffHonorsCancellation(t *testing.T) {
	if err := waitBackoff(context.Background(), time.Millisecond); err != nil {
		t.Fatalf("waitBackoff: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := waitBackoff(ctx, time.Hour); !errors.Is(err, context.Canceled) {
		t.Fatalf("waitBackoff(canceled) = %v, want context.Canceled", err)
	}
}
