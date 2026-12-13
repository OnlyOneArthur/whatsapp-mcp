package main

import (
	"bytes"
	"context"
	"errors"
	"os"
	"strings"
	"testing"
	"time"

	"go.mau.fi/whatsmeow"
)

// awaitPairing runs pairWithQR in the background so a hang fails the test
// instead of stalling the whole package run.
func awaitPairing(t *testing.T, ctx context.Context, ch <-chan whatsmeow.QRChannelItem) ([]string, error) {
	t.Helper()
	var rendered []string
	result := make(chan error, 1)
	go func() {
		result <- pairWithQR(ctx, ch, func(code string) { rendered = append(rendered, code) })
	}()
	select {
	case err := <-result:
		return rendered, err
	case <-time.After(5 * time.Second):
		t.Fatal("pairWithQR did not return; QR wait is not bounded")
		return nil, nil
	}
}

func TestPairWithQRReportsSetupWithoutChannel(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	if _, err := awaitPairing(t, ctx, nil); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("err = %v, want deadline exceeded", err)
	}
}

func TestPairWithQRRendersRotatedCodesAndSucceeds(t *testing.T) {
	ch := make(chan whatsmeow.QRChannelItem, 4)
	ch <- whatsmeow.QRChannelItem{Event: whatsmeow.QRChannelEventCode, Code: "first"}
	ch <- whatsmeow.QRChannelItem{Event: whatsmeow.QRChannelEventCode, Code: "second"}
	ch <- whatsmeow.QRChannelSuccess
	close(ch)

	ctx := context.Background()
	rendered, err := awaitPairing(t, ctx, ch)
	if err != nil {
		t.Fatalf("pairWithQR() = %v, want nil", err)
	}
	if got := strings.Join(rendered, ","); got != "first,second" {
		t.Errorf("rendered codes = %q, want %q", got, "first,second")
	}
	if ctx.Err() != nil {
		t.Errorf("pairing context cancelled after success: %v", ctx.Err())
	}
}

func TestPairWithQRFailsWhenChannelClosesFirst(t *testing.T) {
	ch := make(chan whatsmeow.QRChannelItem)
	close(ch)
	if _, err := awaitPairing(t, context.Background(), ch); !errors.Is(err, errQRChannelClosed) {
		t.Fatalf("err = %v, want %v", err, errQRChannelClosed)
	}
}

// A QR event error can carry server-provided detail, so the pairing failure
// must not retain it: the returned error is logged by the caller.
func TestPairWithQRReportsPairErrorWithoutLeakingCause(t *testing.T) {
	secret := "pairing-" + "detail-" + "should-not-be-logged"
	cause := errors.New(secret)
	ch := make(chan whatsmeow.QRChannelItem, 1)
	ch <- whatsmeow.QRChannelItem{Event: whatsmeow.QRChannelEventError, Error: cause}
	close(ch)

	_, err := awaitPairing(t, t.Context(), ch)
	if !errors.Is(err, errQRPairingFailed) {
		t.Fatalf("err = %v, want %v", err, errQRPairingFailed)
	}
	if errors.Is(err, cause) {
		t.Errorf("error chain exposes the raw QR event error: %v", err)
	}
	if strings.Contains(err.Error(), secret) {
		t.Errorf("error text leaks the raw QR event error: %v", err)
	}
}

func TestPairWithQRReportsUnexpectedEvents(t *testing.T) {
	for _, event := range []whatsmeow.QRChannelItem{
		whatsmeow.QRChannelErrUnexpectedEvent,
		whatsmeow.QRChannelClientOutdated,
		whatsmeow.QRChannelScannedWithoutMultidevice,
	} {
		ch := make(chan whatsmeow.QRChannelItem, 1)
		ch <- whatsmeow.QRChannelItem{Event: event.Event}
		close(ch)

		_, err := awaitPairing(t, t.Context(), ch)
		if !errors.Is(err, errQRPairingFailed) {
			t.Errorf("event %q: err = %v, want %v", event.Event, err, errQRPairingFailed)
			continue
		}
		if !strings.Contains(err.Error(), string(event.Event)) {
			t.Errorf("event %q: err = %v, want event name for diagnosis", event.Event, err)
		}
	}
}

func TestPairWithQRReportsCodeExpiry(t *testing.T) {
	ch := make(chan whatsmeow.QRChannelItem, 1)
	ch <- whatsmeow.QRChannelTimeout
	close(ch)
	if _, err := awaitPairing(t, context.Background(), ch); !errors.Is(err, errQRExpired) {
		t.Fatalf("err = %v, want %v", err, errQRExpired)
	}
}

func TestPairWithQRTimesOutOnDeadline(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	ch := make(chan whatsmeow.QRChannelItem)
	if _, err := awaitPairing(t, ctx, ch); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("err = %v, want deadline exceeded", err)
	}
}

func TestPairWithQRStopsOnCancel(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	ch := make(chan whatsmeow.QRChannelItem)
	go cancel()
	if _, err := awaitPairing(t, ctx, ch); !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want cancelled", err)
	}
}

func TestRenderQRCodeWritesOnlyWhenInteractive(t *testing.T) {
	var silent bytes.Buffer
	renderQRCodeFor(&silent, false, "code")
	if silent.Len() != 0 {
		t.Errorf("non-interactive stdout received %q, want no output", silent.String())
	}

	var shown bytes.Buffer
	renderQRCodeFor(&shown, true, "code")
	out := shown.String()
	if !strings.Contains(out, "Scan this QR code") {
		t.Errorf("interactive output = %q, want the scan prompt", out)
	}
	if !strings.ContainsAny(out, "▀▄█") {
		t.Errorf("interactive output = %q, want QR blocks", out)
	}
}

func TestStdoutIsInteractiveFalseForRegularFile(t *testing.T) {
	f, err := os.CreateTemp(t.TempDir(), "stdout")
	if err != nil {
		t.Fatalf("create temp file: %v", err)
	}
	defer f.Close()
	if stdoutIsInteractiveFor(f) {
		t.Errorf("regular file reported as an interactive terminal")
	}
}

func TestPairWithQRIgnoresNonTerminalEvents(t *testing.T) {
	ch := make(chan whatsmeow.QRChannelItem, 2)
	ch <- whatsmeow.QRChannelItem{Event: whatsmeow.QRChannelEventPasskeyRequest}
	ch <- whatsmeow.QRChannelSuccess
	close(ch)
	if _, err := awaitPairing(t, context.Background(), ch); err != nil {
		t.Fatalf("pairWithQR() = %v, want nil", err)
	}
}

// runPairNewClient runs pairNewClient with a watchdog so a stalled wiring
// regression fails the test instead of hanging the package run.
func runPairNewClient(t *testing.T, openQR func(context.Context) (<-chan whatsmeow.QRChannelItem, error), connect func() error, timeout time.Duration, render func(string)) error {
	t.Helper()
	result := make(chan error, 1)
	go func() { result <- pairNewClient(t.Context(), openQR, connect, timeout, render) }()
	select {
	case err := <-result:
		return err
	case <-time.After(5 * time.Second):
		t.Fatal("pairNewClient did not return")
		return nil
	}
}

// The dial must not consume the scan window. On the old ordering the scan
// context was already expired when the dial returned, so pairWithQR stopped
// before any item existed. The sender only starts after the dial signal, and
// the channel is unbuffered, so the failure never races a ready item against
// ctx.Done: old ordering fails deterministically, new ordering succeeds with
// the item arriving inside the post-dial window.
func TestPairNewClientStartsScanDeadlineAfterDial(t *testing.T) {
	const (
		dialDelay   = 150 * time.Millisecond
		scanTimeout = 100 * time.Millisecond
		sendDelay   = 50 * time.Millisecond
	)
	ch := make(chan whatsmeow.QRChannelItem) // unbuffered: no early ready item
	dialDone := make(chan struct{})
	stopSending := make(chan struct{})
	defer close(stopSending)

	openQR := func(context.Context) (<-chan whatsmeow.QRChannelItem, error) { return ch, nil }
	connect := func() error {
		time.Sleep(dialDelay)
		close(dialDone)
		return nil
	}
	go func() {
		<-dialDone
		select {
		case <-time.After(sendDelay):
		case <-stopSending:
			return
		}
		for _, item := range []whatsmeow.QRChannelItem{
			{Event: whatsmeow.QRChannelEventCode, Code: "after-dial"},
			whatsmeow.QRChannelSuccess,
		} {
			select {
			case ch <- item:
			case <-stopSending:
				return
			}
		}
	}()

	var rendered []string
	err := runPairNewClient(t, openQR, connect, scanTimeout, func(code string) {
		rendered = append(rendered, code)
	})
	if err != nil {
		t.Fatalf("pairNewClient() = %v, want success after a dial slower than the scan deadline", err)
	}
	if len(rendered) != 1 || rendered[0] != "after-dial" {
		t.Errorf("rendered = %v, want [after-dial]", rendered)
	}
}

func TestPairNewClientCancelsQRContextOnFailure(t *testing.T) {
	var qrCtx context.Context
	openQR := func(ctx context.Context) (<-chan whatsmeow.QRChannelItem, error) {
		qrCtx = ctx
		ch := make(chan whatsmeow.QRChannelItem)
		close(ch)
		return ch, nil
	}
	connect := func() error { return nil }

	err := runPairNewClient(t, openQR, connect, time.Minute, func(string) {})
	if !errors.Is(err, errQRChannelClosed) {
		t.Fatalf("err = %v, want %v", err, errQRChannelClosed)
	}
	if qrCtx == nil || qrCtx.Err() != context.Canceled {
		t.Errorf("QR context not cancelled after failure: %v", qrCtx.Err())
	}
}

func TestPairNewClientDoesNotDialWhenChannelSetupFails(t *testing.T) {
	dialed := false
	openQR := func(context.Context) (<-chan whatsmeow.QRChannelItem, error) {
		return nil, whatsmeow.ErrQRStoreContainsID
	}
	connect := func() error { dialed = true; return nil }

	err := runPairNewClient(t, openQR, connect, time.Minute, func(string) {})
	if !errors.Is(err, errQRSetup) {
		t.Fatalf("err = %v, want %v", err, errQRSetup)
	}
	if dialed {
		t.Error("dialed the client after QR channel setup failed")
	}
}
