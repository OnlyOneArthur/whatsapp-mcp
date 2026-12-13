package main

import (
	"context"
	"errors"
	"io"
	"log/slog"
)

// Lifecycle events are a fixed vocabulary: name, level and attributes are
// constants, so an operator can alert on them and tests can prove their shape.
// They describe what this process did, not whether WhatsApp is healthy: a
// socket can connect and still be unusable, so no event claims readiness.
const (
	eventBridgeStart        = "bridge_start"
	eventPairingStart       = "pairing_start"
	eventPairingSucceeded   = "pairing_succeeded"
	eventPairingFailed      = "pairing_failed"
	eventConnectFailed      = "connect_failed"
	eventShutdownRequested  = "shutdown_requested"
	eventShutdownIncomplete = "shutdown_incomplete"
)

// Failure reasons are fixed codes derived from our own sentinels and context
// outcomes. SDK or HTTP error text, identifiers and paths never reach a record.
const (
	reasonQRSetup       = "qr_setup"
	reasonDial          = "dial"
	reasonChannelClosed = "channel_closed"
	reasonCodeExpired   = "code_expired"
	reasonSDKRejected   = "sdk_rejected"
	reasonScanDeadline  = "scan_deadline"
	reasonCancelled     = "cancelled"
	reasonConnectError  = "connect_error"
	reasonUnknown       = "unknown"
)

// newLifecycleLogger writes one JSON object per line to w. main passes stderr:
// protocol and QR output keep stdout, and piped stdout stays clean.
func newLifecycleLogger(w io.Writer) *slog.Logger {
	return slog.New(slog.NewJSONHandler(w, &slog.HandlerOptions{Level: slog.LevelInfo}))
}

// emitPairingFailure writes the single pairing_failed record. The wrapped
// cause is used only to classify it; the record carries the fixed code.
func emitPairingFailure(logger *slog.Logger, err error) {
	logger.Error(eventPairingFailed, "reason", pairingFailureReason(err))
}

// pairingFailureReason classifies a pairing failure into an allowlisted code.
// It deliberately discards the wrapped cause, which can carry SDK text, JIDs,
// identifiers or filesystem paths. Context outcomes are checked before the
// SDK-event sentinel because the shared-failure path wraps both.
func pairingFailureReason(err error) string {
	switch {
	case err == nil:
		return reasonUnknown
	case errors.Is(err, errQRSetup):
		return reasonQRSetup
	case errors.Is(err, errQRDial):
		return reasonDial
	case errors.Is(err, errQRChannelClosed):
		return reasonChannelClosed
	case errors.Is(err, errQRExpired):
		return reasonCodeExpired
	case errors.Is(err, context.DeadlineExceeded):
		return reasonScanDeadline
	case errors.Is(err, context.Canceled):
		return reasonCancelled
	case errors.Is(err, errQRPairingFailed):
		return reasonSDKRejected
	default:
		return reasonUnknown
	}
}
