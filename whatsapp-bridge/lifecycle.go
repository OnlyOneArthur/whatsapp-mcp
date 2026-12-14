package main

import (
	"context"
	"errors"
	"io"
	"log/slog"

	"go.mau.fi/whatsmeow"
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
	eventSendFailed         = "send_failed"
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

// Send failure reasons come from exported whatsmeow sentinels plus context
// outcomes. A 502 is otherwise indistinguishable to an operator.
const (
	reasonNotConnected           = "not_connected"
	reasonNotLoggedIn            = "not_logged_in"
	reasonRecipientNotOnWhatsApp = "recipient_not_on_whatsapp"
	reasonSendTimeout            = "send_timeout"
	reasonIQTimeout              = "iq_timeout"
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

// emitSendFailure writes the single send_failed record. A nil logger is a
// no-op: send paths can run before lifecycle logging is wired.
func emitSendFailure(logger *slog.Logger, err error) {
	if logger == nil {
		return
	}
	logger.Error(eventSendFailed, "reason", sendFailureReason(err))
}

// sendFailureReason classifies a send failure into an allowlisted code. It
// discards the wrapped cause, which can carry SDK text, JIDs, message bodies
// or paths; only the fixed vocabulary leaves this function.
func sendFailureReason(err error) string {
	switch {
	case err == nil:
		return reasonUnknown
	case errors.Is(err, whatsmeow.ErrNotConnected):
		return reasonNotConnected
	case errors.Is(err, whatsmeow.ErrNotLoggedIn):
		return reasonNotLoggedIn
	case errors.Is(err, whatsmeow.ErrRecipientNotOnWhatsApp):
		return reasonRecipientNotOnWhatsApp
	case errors.Is(err, whatsmeow.ErrMessageTimedOut):
		return reasonSendTimeout
	case errors.Is(err, whatsmeow.ErrIQTimedOut):
		return reasonIQTimeout
	case errors.Is(err, context.DeadlineExceeded):
		return reasonSendTimeout
	case errors.Is(err, context.Canceled):
		return reasonCancelled
	default:
		return reasonUnknown
	}
}
