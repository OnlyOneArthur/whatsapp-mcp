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

const qrPairingTimeout = 3 * time.Minute

var (
	errQRChannelClosed = errors.New("QR pairing channel closed without a result")
	errQRExpired       = errors.New("QR code expired before it was scanned")
	errQRPairingFailed = errors.New("QR pairing failed")
	errQRSetup         = errors.New("start QR pairing")
	errQRDial          = errors.New("connect to WhatsApp")
)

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
	stopScan()
	return nil
}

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

func stdoutIsInteractive() bool { return stdoutIsInteractiveFor(os.Stdout) }

func stdoutIsInteractiveFor(f *os.File) bool {
	return isatty.IsTerminal(f.Fd()) || isatty.IsCygwinTerminal(f.Fd())
}
