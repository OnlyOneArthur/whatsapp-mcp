package main

import (
	"context"
	"errors"
	"log/slog"
	"math"
	"net"
	"time"

	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/socket"
	"go.mau.fi/whatsmeow/store"
)

// Startup dial policy. Four attempts with equal-jitter backoff from 1s up to a
// 8s ceiling cover a transient handshake wobble without turning a real
// misconfiguration into a long hang. The pairing path is deliberately
// single-shot: a failed pairing already has QR expiry semantics and retrying
// would re-request codes the operator is looking at.
const (
	startupConnectMaxAttempts = 4
	startupConnectBaseDelay   = 1 * time.Second
	startupConnectMaxDelay    = 8 * time.Second
)

const eventConnectRetry = "connect_retry"

// retryNotice reports a pending retry with the attempt that is about to run.
// It carries no error text: dial errors can embed URLs, JIDs and handshake
// status payloads, and a lifecycle record must stay redaction-safe.
func retryNotice(lifecycle *slog.Logger) func(attempt, maxAttempts int) {
	return func(attempt, maxAttempts int) {
		lifecycle.Warn(eventConnectRetry, "attempt", attempt, "max_attempts", maxAttempts)
	}
}

// isRetryableStartupConnectError reports whether a failed initial dial is
// plausibly transient.
//
// The handshake status check must run before the sentinel checks: the frame
// socket wraps ErrWithStatusCode inside ErrDialFailed, so checking the
// sentinels first would treat a terminal 403 as a transient dial failure and
// retry it.
func isRetryableStartupConnectError(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return false
	}
	if errors.Is(err, store.ErrDeviceDeleted) ||
		errors.Is(err, whatsmeow.ErrAlreadyConnected) ||
		errors.Is(err, whatsmeow.ErrClientIsNil) {
		return false
	}
	if isRetryableHandshakeStatus(err) {
		return true
	}
	if hasHandshakeStatus(err) {
		return false
	}
	if isTimeoutError(err) {
		return true
	}
	return errors.Is(err, socket.ErrDialFailed) ||
		errors.Is(err, whatsmeow.ErrHandshakeTimeout) ||
		errors.Is(err, socket.ErrSocketClosed)
}

// hasHandshakeStatus distinguishes "the server answered with a status" from
// "no status was involved" so that the retryable-status decision is final.
func hasHandshakeStatus(err error) bool {
	var statusErr socket.ErrWithStatusCode
	return errors.As(err, &statusErr)
}

// isRetryableHandshakeStatus retries only the status codes the pinned SDK
// itself classifies as transient (whatsmeow client.go isRetryableConnectError).
func isRetryableHandshakeStatus(err error) bool {
	var statusErr socket.ErrWithStatusCode
	if !errors.As(err, &statusErr) {
		return false
	}
	switch statusErr.StatusCode {
	case 408, 500, 501, 502, 503, 504:
		return true
	default:
		return false
	}
}

// isTimeoutError narrows net.Error to genuine timeouts: a refused or malformed
// connection is a configuration signal, not something a retry fixes.
func isTimeoutError(err error) bool {
	var netErr net.Error
	return errors.As(err, &netErr) && netErr.Timeout()
}

// retryBackoffDelay returns the equal-jitter delay before a retry: the ceiling
// doubles per attempt from base up to maxDelay, and the delay lands uniformly
// within [ceiling/2, ceiling]. Out-of-range or NaN randomness is clamped so a
// bad source cannot produce a negative or unbounded sleep. The doubling loop
// saturates at maxDelay, so absurd attempt counts stay O(1) and cannot
// overflow the shift.
func retryBackoffDelay(attempt int, base, maxDelay time.Duration, randFloat64 func() float64) time.Duration {
	if base <= 0 {
		return 0
	}
	if maxDelay < base {
		maxDelay = base
	}
	ceiling := base
	for i := 1; i < attempt && ceiling < maxDelay; i++ {
		if ceiling > maxDelay/2 {
			ceiling = maxDelay
			break
		}
		ceiling *= 2
	}
	if ceiling > maxDelay {
		ceiling = maxDelay
	}
	half := ceiling / 2
	span := ceiling - half
	r := 0.0
	if randFloat64 != nil {
		r = randFloat64()
	}
	switch {
	case math.IsNaN(r) || r < 0:
		r = 0
	case r > 1:
		r = 1
	}
	return half + time.Duration(r*float64(span))
}

// connectWithRetry runs the initial dial at most maxAttempts times, retrying
// only transient failures. It stops immediately on cancellation, on a terminal
// error, and once the attempt budget is spent, returning the last error so the
// caller reports what actually happened. onRetry receives the number of the
// attempt that is about to run.
func connectWithRetry(
	ctx context.Context,
	connect func() error,
	maxAttempts int,
	baseDelay, maxDelay time.Duration,
	randFloat64 func() float64,
	sleep func(context.Context, time.Duration) error,
	onRetry func(attempt, maxAttempts int),
) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if connect == nil {
		return errors.New("connectWithRetry: no connect function")
	}
	if maxAttempts < 1 {
		maxAttempts = 1
	}
	var err error
	for attempt := 1; attempt <= maxAttempts; attempt++ {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return ctxErr
		}
		err = connect()
		if err == nil {
			return nil
		}
		if !isRetryableStartupConnectError(err) || attempt == maxAttempts {
			return err
		}
		if onRetry != nil {
			onRetry(attempt+1, maxAttempts)
		}
		if sleep != nil {
			if sleepErr := sleep(ctx, retryBackoffDelay(attempt, baseDelay, maxDelay, randFloat64)); sleepErr != nil {
				return sleepErr
			}
		}
	}
	return err
}

// waitBackoff sleeps for d or returns early when ctx is canceled.
func waitBackoff(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return ctx.Err()
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}
