package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"strings"
	"testing"

	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/types"
)

// TestPairingFailureRecordIsFixedAndRedacted drives the same emission path
// main uses: every wrapped cause (SDK event text, JID, path) must collapse to
// an allowlisted reason code, and the record must carry nothing else.
func TestPairingFailureRecordIsFixedAndRedacted(t *testing.T) {
	const secret = "15551234567@s.whatsapp.net"
	leak := fmt.Errorf("store at /home/operator/private/probe.db: %s", secret)
	cases := []struct {
		err  error
		want string
	}{
		{fmt.Errorf("%w: %w", errQRSetup, leak), reasonQRSetup},
		{fmt.Errorf("%w: %w", errQRDial, leak), reasonDial},
		{fmt.Errorf("%w: %w", errQRChannelClosed, leak), reasonChannelClosed},
		{fmt.Errorf("%w: %w", errQRExpired, leak), reasonCodeExpired},
		{fmt.Errorf("%w (event %q)", errQRPairingFailed, "QRChannelEventError"), reasonSDKRejected},
		{fmt.Errorf("%w: %w", errQRChannelClosed, context.DeadlineExceeded), reasonChannelClosed},
		{fmt.Errorf("%w: %w", errQRPairingFailed, context.DeadlineExceeded), reasonScanDeadline},
		{fmt.Errorf("%w: %w", errQRPairingFailed, context.Canceled), reasonCancelled},
		{fmt.Errorf("raw sdk text %s", secret), reasonUnknown},
	}
	allowed := map[string]bool{"time": true, "level": true, "msg": true, "reason": true}
	for _, tc := range cases {
		var buf bytes.Buffer
		emitPairingFailure(slog.New(slog.NewJSONHandler(&buf, nil)), tc.err)

		line := strings.TrimSuffix(buf.String(), "\n")
		if strings.Contains(line, "\n") {
			t.Fatalf("%v: more than one record: %q", tc.err, line)
		}
		var record map[string]any
		if err := json.Unmarshal([]byte(line), &record); err != nil {
			t.Fatalf("%v: record is not JSON: %q", tc.err, line)
		}
		for key := range record {
			if !allowed[key] {
				t.Errorf("%v: unexpected key %q", tc.err, key)
			}
		}
		if record["msg"] != eventPairingFailed {
			t.Errorf("%v: msg = %v, want %q", tc.err, record["msg"], eventPairingFailed)
		}
		if record["level"] != slog.LevelError.String() {
			t.Errorf("%v: level = %v, want ERROR", tc.err, record["level"])
		}
		if got := record["reason"]; got != tc.want {
			t.Errorf("%v: reason = %v, want %q", tc.err, got, tc.want)
		}
		for _, forbidden := range []string{secret, "/home/", "probe.db", "raw sdk text", "QRChannelEventError"} {
			if strings.Contains(line, forbidden) {
				t.Errorf("%v: record leaked %q: %s", tc.err, forbidden, line)
			}
		}
	}
}

// TestSendFailureReasonIsAllowlistedAndRedacted classifies every wired SDK
// sentinel together with hostile wrapped text. The classifier must map to a
// fixed code and never surface the wrapped cause.
func TestSendFailureReasonIsAllowlistedAndRedacted(t *testing.T) {
	const secret = "15551234567@s.whatsapp.net"
	leak := fmt.Errorf("send to %s with body %q at /home/operator/private/probe.db", secret, "private body")
	cases := []struct {
		name string
		err  error
		want string
	}{
		{"not_connected", fmt.Errorf("%w: %w", whatsmeow.ErrNotConnected, leak), reasonNotConnected},
		{"not_logged_in", fmt.Errorf("%w: %w", whatsmeow.ErrNotLoggedIn, leak), reasonNotLoggedIn},
		{"recipient_not_on_whatsapp", fmt.Errorf("%w: %w", whatsmeow.ErrRecipientNotOnWhatsApp, leak), reasonRecipientNotOnWhatsApp},
		{"message_timed_out", fmt.Errorf("%w: %w", whatsmeow.ErrMessageTimedOut, leak), reasonSendTimeout},
		{"iq_timed_out", fmt.Errorf("%w: %w", whatsmeow.ErrIQTimedOut, leak), reasonIQTimeout},
		{"deadline", fmt.Errorf("%w: %w", context.DeadlineExceeded, leak), reasonSendTimeout},
		{"cancelled", fmt.Errorf("%w: %w", context.Canceled, leak), reasonCancelled},
		{"nil", nil, reasonUnknown},
		{"unknown", fmt.Errorf("raw sdk text %s", secret), reasonUnknown},
	}
	allowed := map[string]bool{
		reasonNotConnected: true, reasonNotLoggedIn: true, reasonRecipientNotOnWhatsApp: true,
		reasonSendTimeout: true, reasonIQTimeout: true, reasonCancelled: true, reasonUnknown: true,
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := sendFailureReason(tc.err)
			if got != tc.want {
				t.Fatalf("reason = %q, want %q", got, tc.want)
			}
			if !allowed[got] {
				t.Fatalf("reason %q is not in the fixed vocabulary", got)
			}
			for _, forbidden := range []string{secret, "private body", "/home/", "probe.db", "send to"} {
				if strings.Contains(got, forbidden) {
					t.Fatalf("reason leaked %q: %q", forbidden, got)
				}
			}
		})
	}
}

// TestSendFailureRecordIsFixedAndRedacted drives the emission path: each
// wrapped cause must collapse to one allowlisted record with no extra fields.
func TestSendFailureRecordIsFixedAndRedacted(t *testing.T) {
	const secret = "15551234567@s.whatsapp.net"
	leak := fmt.Errorf("send to %s with body %q at /home/operator/private/probe.db", secret, "private body")
	cases := []struct {
		err  error
		want string
	}{
		{fmt.Errorf("%w: %w", whatsmeow.ErrNotConnected, leak), reasonNotConnected},
		{fmt.Errorf("%w: %w", whatsmeow.ErrNotLoggedIn, leak), reasonNotLoggedIn},
		{fmt.Errorf("%w: %w", whatsmeow.ErrRecipientNotOnWhatsApp, leak), reasonRecipientNotOnWhatsApp},
		{fmt.Errorf("%w: %w", whatsmeow.ErrMessageTimedOut, leak), reasonSendTimeout},
		{fmt.Errorf("%w: %w", whatsmeow.ErrIQTimedOut, leak), reasonIQTimeout},
		{fmt.Errorf("%w: %w", context.DeadlineExceeded, leak), reasonSendTimeout},
		{fmt.Errorf("%w: %w", context.Canceled, leak), reasonCancelled},
		{nil, reasonUnknown},
		{fmt.Errorf("raw sdk text %s", secret), reasonUnknown},
	}
	allowed := map[string]bool{"time": true, "level": true, "msg": true, "reason": true}
	for _, tc := range cases {
		var buf bytes.Buffer
		emitSendFailure(slog.New(slog.NewJSONHandler(&buf, nil)), tc.err)

		line := strings.TrimSuffix(buf.String(), "\n")
		if strings.Contains(line, "\n") {
			t.Fatalf("%v: more than one record: %q", tc.err, line)
		}
		var record map[string]any
		if err := json.Unmarshal([]byte(line), &record); err != nil {
			t.Fatalf("%v: record is not JSON: %q", tc.err, line)
		}
		for key := range record {
			if !allowed[key] {
				t.Errorf("%v: unexpected key %q", tc.err, key)
			}
		}
		if record["msg"] != eventSendFailed {
			t.Errorf("%v: msg = %v, want %q", tc.err, record["msg"], eventSendFailed)
		}
		if record["level"] != slog.LevelError.String() {
			t.Errorf("%v: level = %v, want ERROR", tc.err, record["level"])
		}
		if got := record["reason"]; got != tc.want {
			t.Errorf("%v: reason = %v, want %q", tc.err, got, tc.want)
		}
		for _, forbidden := range []string{secret, "private body", "/home/", "probe.db", "raw sdk text"} {
			if strings.Contains(line, forbidden) {
				t.Errorf("%v: record leaked %q: %s", tc.err, forbidden, line)
			}
		}
	}
}

// TestSendPathEmitsDisconnectedFailure exercises the emission from the send
// path itself: a client that reports no socket must still produce exactly one
// fixed record and keep the existing HTTP-facing message untouched.
func TestSendPathEmitsDisconnectedFailure(t *testing.T) {
	var buf bytes.Buffer
	ok, message, messageID := sendWhatsAppMessage(context.Background(), nil, nil, nil, types.JID{}, "hello", nil, slog.New(slog.NewJSONHandler(&buf, nil)))
	if ok || message != "Not connected to WhatsApp" || messageID != "" {
		t.Fatalf("send = (%v, %q), want (false, %q)", ok, message, "Not connected to WhatsApp")
	}
	lines := strings.Split(strings.TrimSuffix(buf.String(), "\n"), "\n")
	if len(lines) != 1 {
		t.Fatalf("records = %d, want 1: %q", len(lines), buf.String())
	}
	var record map[string]any
	if err := json.Unmarshal([]byte(lines[0]), &record); err != nil {
		t.Fatalf("record is not JSON: %q", lines[0])
	}
	if record["msg"] != eventSendFailed || record["reason"] != reasonNotConnected {
		t.Fatalf("record = %v, want msg=%q reason=%q", record, eventSendFailed, reasonNotConnected)
	}
	for _, forbidden := range []string{"hello", "s.whatsapp.net"} {
		if strings.Contains(lines[0], forbidden) {
			t.Fatalf("record leaked %q: %s", forbidden, lines[0])
		}
	}
}

// TestEmitSendFailureToleratesNilLogger keeps the helper safe when a caller
// has no lifecycle logger wired.
func TestEmitSendFailureToleratesNilLogger(t *testing.T) {
	emitSendFailure(nil, whatsmeow.ErrNotConnected)
}
