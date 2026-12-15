package main

import (
	"context"
	"errors"
	"io"
	"log/slog"

	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/types/events"
)

// Lifecycle events are a fixed vocabulary: name, level and attributes are
// constants, so an operator can alert on them and tests can prove their shape.
// They describe what this process did, not whether WhatsApp is healthy: a
// socket can connect and still be unusable, so no event claims readiness.
const (
	eventBridgeStart          = "bridge_start"
	eventPairingStart         = "pairing_start"
	eventPairingSucceeded     = "pairing_succeeded"
	eventPairingFailed        = "pairing_failed"
	eventConnectFailed        = "connect_failed"
	eventShutdownRequested    = "shutdown_requested"
	eventShutdownIncomplete   = "shutdown_incomplete"
	eventSendFailed           = "send_failed"
	eventReactionFailed       = "reaction_failed"
	eventGroupInfoFailed      = "group_info_failed"
	eventProfilePictureFailed = "profile_picture_failed"
	eventStoreFailed          = "store_failed"
	eventMediaDownloadFailed  = "media_download_failed"
	eventMessageEditFailed    = "message_edit_failed"
	eventMessageRevokeFailed  = "message_revoke_failed"
	eventMarkReadFailed       = "mark_read_failed"
	eventStreamReplaced       = "stream_replaced"
	eventLoggedOut            = "logged_out"
)

// Failure reasons are fixed codes derived from our own sentinels and context
// outcomes. SDK or HTTP error text, identifiers and paths never reach a record.
const (
	reasonQRSetup            = "qr_setup"
	reasonDial               = "dial"
	reasonChannelClosed      = "channel_closed"
	reasonCodeExpired        = "code_expired"
	reasonSDKRejected        = "sdk_rejected"
	reasonScanDeadline       = "scan_deadline"
	reasonCancelled          = "cancelled"
	reasonConnectError       = "connect_error"
	reasonStoreError         = "store_error"
	reasonMediaDownloadError = "media_download_error"
	reasonUnknown            = "unknown"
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

// emitReactionFailure writes the single reaction_failed record. It reuses the
// send_failed vocabulary so one alert covers both write paths, and a nil
// logger is a no-op for routes built without lifecycle logging.
func emitReactionFailure(logger *slog.Logger, err error) {
	if logger == nil {
		return
	}
	logger.Error(eventReactionFailed, "reason", sendFailureReason(err))
}

// emitGroupInfoFailure records a failed live group lookup. It reuses the send
// vocabulary and deliberately omits the JID, subject and participant names.
func emitGroupInfoFailure(logger *slog.Logger, err error) {
	if logger == nil {
		return
	}
	logger.Warn(eventGroupInfoFailed, "reason", sendFailureReason(err))
}

// emitStoreFailure records that a delivered message could not be written to
// the local store. The send itself already succeeded, so this event never
// changes the HTTP result; it carries no body, JID or driver text.
func emitMessageEditFailure(logger *slog.Logger, err error) {
	if logger == nil {
		return
	}
	logger.Error(eventMessageEditFailed, "reason", sendFailureReason(err))
}

func emitMessageRevokeFailure(logger *slog.Logger, err error) {
	if logger == nil {
		return
	}
	logger.Error(eventMessageRevokeFailed, "reason", sendFailureReason(err))
}

func emitMarkReadFailure(logger *slog.Logger, err error) {
	if logger == nil {
		return
	}
	logger.Error(eventMarkReadFailed, "reason", sendFailureReason(err))
}

// emitProfilePictureFailure records a failed live metadata lookup without the
// JID, URL, image id or SDK error text.
func emitProfilePictureFailure(logger *slog.Logger, err error) {
	if logger == nil {
		return
	}
	logger.Warn(eventProfilePictureFailed, "reason", sendFailureReason(err))
}

func emitStoreFailure(logger *slog.Logger) {
	if logger == nil {
		return
	}
	logger.Warn(eventStoreFailed, "reason", reasonStoreError)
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

// Logged-out reasons are the SDK's connect-failure codes reduced to fixed
// strings. The numeric code and the SDK's message text stay out of the record,
// and an unrecognized code must not widen the vocabulary.
const (
	reasonLoggedOutFromDevice = "logged_out"
	reasonMainDeviceGone      = "main_device_gone"
	reasonUnknownLogout       = "unknown_logout"
	reasonTempBanned          = "temp_banned"
)

// loggedOutReason maps a connect failure to an allowlisted reason. Pinned SDK
// values: 401 logged out elsewhere, 403 primary device gone, 406 unknown
// logout, 402 temporarily banned.
func loggedOutReason(reason events.ConnectFailureReason) string {
	switch reason {
	case events.ConnectFailureLoggedOut:
		return reasonLoggedOutFromDevice
	case events.ConnectFailureMainDeviceGone:
		return reasonMainDeviceGone
	case events.ConnectFailureUnknownLogout:
		return reasonUnknownLogout
	case events.ConnectFailureTempBanned:
		return reasonTempBanned
	default:
		return reasonUnknown
	}
}

// handleTerminalDisconnect reports the two terminal socket events and decides
// whether this process should stop serving. It returns true only when stop was
// invoked, so callers and tests can tell "reported" from "stopped".
//
// The pinned SDK handles both events in handleStreamError/handleConnectFailure:
// it calls expectDisconnect (no auto-reconnect) and dispatches the event with
// "go cli.dispatchEvent". A replaced stream deletes nothing, so the session is
// gone from this process's point of view and only a clean shutdown is left.
// A logged-out device is different: in the same function the SDK immediately
// runs cli.Store.Delete(ctx) with the socket context, which is the context this
// process installs as BackgroundEventCtx. Canceling it here would abort that
// delete and leave a session the server already revoked, so this path reports
// the outcome and lets the SDK finish; the next start pairs again.
func handleTerminalDisconnect(lifecycle *slog.Logger, evt interface{}, stop func()) bool {
	switch v := evt.(type) {
	case *events.StreamReplaced:
		if lifecycle != nil {
			lifecycle.Warn(eventStreamReplaced)
		}
		if stop != nil {
			stop()
		}
		return true
	case *events.LoggedOut:
		onConnect, reason := false, reasonUnknown
		if v != nil {
			onConnect, reason = v.OnConnect, loggedOutReason(v.Reason)
		}
		if lifecycle != nil {
			lifecycle.Warn(eventLoggedOut, "on_connect", onConnect, "reason", reason)
		}
		return false
	default:
		return false
	}
}
