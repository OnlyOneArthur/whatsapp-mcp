package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"strings"
	"testing"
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
