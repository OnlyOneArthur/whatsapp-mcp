package main

import (
	"context"
	"errors"
	"io"
	"log/slog"

	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/types/events"
)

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

const (
	reasonNotConnected           = "not_connected"
	reasonNotLoggedIn            = "not_logged_in"
	reasonRecipientNotOnWhatsApp = "recipient_not_on_whatsapp"
	reasonSendTimeout            = "send_timeout"
	reasonIQTimeout              = "iq_timeout"
)

func newLifecycleLogger(w io.Writer) *slog.Logger {
	return slog.New(slog.NewJSONHandler(w, &slog.HandlerOptions{Level: slog.LevelInfo}))
}

func emitPairingFailure(logger *slog.Logger, err error) {
	logger.Error(eventPairingFailed, "reason", pairingFailureReason(err))
}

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

func emitSendFailure(logger *slog.Logger, err error) {
	if logger == nil {
		return
	}
	logger.Error(eventSendFailed, "reason", sendFailureReason(err))
}

func emitReactionFailure(logger *slog.Logger, err error) {
	if logger == nil {
		return
	}
	logger.Error(eventReactionFailed, "reason", sendFailureReason(err))
}

func emitGroupInfoFailure(logger *slog.Logger, err error) {
	if logger == nil {
		return
	}
	logger.Warn(eventGroupInfoFailed, "reason", sendFailureReason(err))
}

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

const (
	reasonLoggedOutFromDevice = "logged_out"
	reasonMainDeviceGone      = "main_device_gone"
	reasonUnknownLogout       = "unknown_logout"
	reasonTempBanned          = "temp_banned"
)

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
