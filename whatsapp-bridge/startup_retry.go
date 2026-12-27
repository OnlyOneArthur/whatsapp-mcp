package main

import (
	"context"
	"errors"
	"log/slog"
	"math"
	"net"
	"sync/atomic"
	"time"

	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/socket"
	"go.mau.fi/whatsmeow/store"
)

const (
	startupConnectMaxAttempts = 4
	startupConnectBaseDelay   = 1 * time.Second
	startupConnectMaxDelay    = 8 * time.Second
)

const (
	eventConnectRetry               = "connect_retry"
	eventRuntimeReconnectRetry      = "reconnect_retry"
	eventRuntimeReconnectStopped    = "reconnect_stopped"
	reconnectReasonCancelled        = "cancelled"
	reconnectReasonDeviceDeleted    = "device_deleted"
	reconnectReasonLoggedOut        = "logged_out"
	reconnectReasonUnauthorized     = "unauthorized"
	reconnectReasonForbidden        = "forbidden"
	reconnectReasonDialFailed       = "dial_failed"
	reconnectReasonHandshakeTimeout = "handshake_timeout"
	reconnectReasonSocketClosed     = "socket_closed"
	reconnectReasonTimeout          = "timeout"
	reconnectReasonHTTPStatus       = "http_status"
	reconnectReasonUnknown          = "unknown"
)

func retryNotice(lifecycle *slog.Logger) func(attempt, maxAttempts int) {
	return func(attempt, maxAttempts int) {
		lifecycle.Warn(eventConnectRetry, "attempt", attempt, "max_attempts", maxAttempts)
	}
}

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

func hasHandshakeStatus(err error) bool {
	var statusErr socket.ErrWithStatusCode
	return errors.As(err, &statusErr)
}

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

func isTimeoutError(err error) bool {
	var netErr net.Error
	// whatsmeow wraps websocket.Dial through socket.ErrDialFailed and
	// coder/websocket/net/http %w wrappers; errors.As traverses those to the
	// underlying net.Error (for example *url.Error wrapping a per-dial
	// context.DeadlineExceeded).
	return errors.As(err, &netErr) && netErr.Timeout()
}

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

// runtimeReconnectHook returns a hook intended for whatsmeow's
// Client.AutoReconnectHook. The SDK owns the established-session reconnect
// loop and its linear delay (AutoReconnectErrors * 2s, reset after an
// authenticated connect in the SDK); this hook neither starts another loop nor
// changes that delay. It keeps transient failures retryable without an
// arbitrary attempt limit, so a long ordinary outage can encounter the SDK's
// growing unbounded delay: that is an SDK limitation this hook cannot cap or
// jitter without replacing the SDK loop. Terminal auth/logout/forbidden,
// device-deleted errors and cancellation stop the SDK loop and invoke stop once
// (for cancellation, stop is also safe when the bridge is already shutting
// down). Events contain only an allowlisted reason, never raw SDK errors.
func runtimeReconnectHook(ctx context.Context, lifecycle *slog.Logger, stop func()) func(error) bool {
	if ctx == nil {
		ctx = context.Background()
	}
	var stopped atomic.Bool
	return func(err error) bool {
		if stopped.Load() {
			return false
		}
		terminal, reason := classifyRuntimeReconnectError(ctx, err)
		if terminal {
			if !stopped.CompareAndSwap(false, true) {
				return false
			}
			logRuntimeReconnectEvent(lifecycle, eventRuntimeReconnectStopped, reason)
			if stop != nil {
				stop()
			}
			return false
		}
		logRuntimeReconnectEvent(lifecycle, eventRuntimeReconnectRetry, reason)
		return true
	}
}

func logRuntimeReconnectEvent(lifecycle *slog.Logger, event, reason string) {
	if lifecycle == nil {
		return
	}
	lifecycle.Warn(event, "reason", reason)
}

func classifyRuntimeReconnectError(ctx context.Context, err error) (terminal bool, reason string) {
	if ctx != nil && ctx.Err() != nil {
		return true, reconnectReasonCancelled
	}
	switch {
	case errors.Is(err, store.ErrDeviceDeleted):
		return true, reconnectReasonDeviceDeleted
	case errors.Is(err, whatsmeow.ErrNotLoggedIn):
		return true, reconnectReasonLoggedOut
	case errors.Is(err, whatsmeow.ErrIQNotAuthorized):
		return true, reconnectReasonUnauthorized
	case errors.Is(err, whatsmeow.ErrIQForbidden):
		return true, reconnectReasonForbidden
	}
	if code, ok := runtimeReconnectStatusCode(err); ok {
		switch code {
		case 401:
			return true, reconnectReasonUnauthorized
		case 403:
			return true, reconnectReasonForbidden
		default:
			return false, reconnectReasonHTTPStatus
		}
	}
	switch {
	case isTimeoutError(err), errors.Is(err, context.DeadlineExceeded):
		return false, reconnectReasonTimeout
	case errors.Is(err, socket.ErrDialFailed):
		return false, reconnectReasonDialFailed
	case errors.Is(err, whatsmeow.ErrHandshakeTimeout):
		return false, reconnectReasonHandshakeTimeout
	case errors.Is(err, socket.ErrSocketClosed):
		return false, reconnectReasonSocketClosed
	default:
		return false, reconnectReasonUnknown
	}
}

func runtimeReconnectStatusCode(err error) (int, bool) {
	var statusErr socket.ErrWithStatusCode
	if errors.As(err, &statusErr) {
		return statusErr.StatusCode, true
	}
	return 0, false
}
