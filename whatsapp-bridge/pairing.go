package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"time"

	"github.com/mattn/go-isatty"
	"github.com/mdp/qrterminal"
	"go.mau.fi/whatsmeow"
)

// qrPairingTimeout bounds how long the bridge waits for a terminal pairing
// result after the dial returns. That scan deadline is created only once
// client.Connect has returned, so a slow dial cannot consume the window, and a
// channel that never reports a result ends in a logged stop instead of an
// unbounded wait. It does not bound the dial or the QR channel setup; see
// pairNewClient and the call site for the split.
const qrPairingTimeout = 3 * time.Minute

var (
	errQRChannelClosed = errors.New("QR pairing channel closed without a result")
	errQRExpired       = errors.New("QR code expired before it was scanned")
	// errQRPairingFailed covers QR event errors. The event's own error is not
	// wrapped: it can carry server-provided detail and the caller logs the
	// returned error, so only the stable event name is kept for diagnosis.
	errQRPairingFailed = errors.New("QR pairing failed")
	errQRSetup         = errors.New("start QR pairing")
	errQRDial          = errors.New("connect to WhatsApp")
)

// pairNewClient wires a new pairing session. The QR channel is opened on a
// cancelable context that the SDK keeps for teardown, the dial runs on the
// client's own long-lived context, and the scan deadline is created only after
// the dial returns. Arming it earlier would let a slow dial consume the scan
// window and leave no time to scan.
func pairNewClient(
	ctx context.Context,
	openQR func(context.Context) (<-chan whatsmeow.QRChannelItem, error),
	connect func() error,
	timeout time.Duration,
	render func(code string),
) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	qrCtx, stopQR := context.WithCancel(ctx)
	defer stopQR()

	qrChan, err := openQR(qrCtx)
	if err != nil {
		return fmt.Errorf("%w: %w", errQRSetup, err)
	}

	if err := connect(); err != nil {
		return fmt.Errorf("%w: %w", errQRDial, err)
	}

	scanCtx, stopScan := context.WithTimeout(qrCtx, timeout)
	defer stopScan()

	if err := pairWithQR(scanCtx, qrChan, render); err != nil {
		return err
	}
	// Success keeps the socket. stopScan cancels the scan wait now, and the
	// deferred stopQR cancels qrCtx when this function returns; neither
	// disconnects the session. qrCtx cancellation is inert here because the
	// SDK marks its QR channel closed before it emits success at the pinned
	// commit, so there is nothing left for the teardown branch to close. The
	// socket itself lives on the client's long-lived context, not on qrCtx.
	stopScan()
	return nil
}

// pairWithQR drives the QR channel until it reports a terminal item. It never
// cancels ctx: the caller owns the deadline, and the socket that survives a
// successful pairing is created by client.Connect with the client's long-lived
// context instead of this one.
func pairWithQR(ctx context.Context, qrChan <-chan whatsmeow.QRChannelItem, render func(code string)) error {
	for {
		select {
		case <-ctx.Done():
			return fmt.Errorf("QR pairing stopped: %w", ctx.Err())
		case item, ok := <-qrChan:
			if !ok {
				return errQRChannelClosed
			}
			switch item.Event {
			case whatsmeow.QRChannelEventCode:
				render(item.Code)
			case whatsmeow.QRChannelSuccess.Event:
				return nil
			case whatsmeow.QRChannelTimeout.Event:
				return errQRExpired
			case whatsmeow.QRChannelEventError,
				whatsmeow.QRChannelErrUnexpectedEvent.Event,
				whatsmeow.QRChannelClientOutdated.Event,
				whatsmeow.QRChannelScannedWithoutMultidevice.Event:
				return fmt.Errorf("%w (event %q)", errQRPairingFailed, item.Event)
			}
		}
	}
}

const qrPrompt = "\nScan this QR code with your WhatsApp app:"

// renderQRCode draws the current code on stdout, but only when stdout is an
// interactive terminal. Piped or redirected output gets no QR bytes at all.
func renderQRCode(code string) {
	renderQRCodeFor(os.Stdout, stdoutIsInteractive(), code)
}

func renderQRCodeFor(out io.Writer, interactive bool, code string) {
	if !interactive {
		return
	}
	fmt.Fprintln(out, qrPrompt)
	qrterminal.GenerateHalfBlock(code, qrterminal.L, out)
}

// stdoutIsInteractive reports whether QR output can be drawn on stdout. The
// isatty check also covers Cygwin-style terminals, matching qrterminal's own
// output assumptions.
func stdoutIsInteractive() bool { return stdoutIsInteractiveFor(os.Stdout) }

func stdoutIsInteractiveFor(f *os.File) bool {
	return isatty.IsTerminal(f.Fd()) || isatty.IsCygwinTerminal(f.Fd())
}
