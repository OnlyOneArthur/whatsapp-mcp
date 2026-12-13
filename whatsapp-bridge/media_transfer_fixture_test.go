package main

// R09 feasibility fixture: pin the SDK's transfer/verification behavior with
// synthetic bytes and a transport that cannot dial. No bridge handler uses
// this staging code, and this does not validate the live CDN or cache policy.

import (
	"bytes"
	"context"
	"crypto/hkdf"
	"crypto/sha256"
	"errors"
	"io"
	"net/http"
	"os"
	"testing"
	"time"

	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/store"
	"go.mau.fi/whatsmeow/util/cbcutil"
)

const fixtureMediaURL = "https://media.example.invalid/fixture?signature=synthetic"

var errFixtureWireLimit = errors.New("fixture exceeds wire budget")

type fixtureRoundTrip func(*http.Request) (*http.Response, error)

func (f fixtureRoundTrip) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

type fixtureMediaBody struct {
	ctx       context.Context
	data      *bytes.Reader
	afterRead func()
	read      int
	closed    bool
}

func (b *fixtureMediaBody) Read(p []byte) (int, error) {
	if err := b.ctx.Err(); err != nil {
		return 0, err
	}
	n, err := b.data.Read(p[:min(len(p), 8)])
	b.read += n
	if n > 0 && b.afterRead != nil {
		b.afterRead()
		b.afterRead = nil
	}
	return n, err
}

func (b *fixtureMediaBody) Close() error {
	b.closed = true
	return nil
}

type fixtureWireBody struct {
	io.ReadCloser
	remaining *int64
	refused   bool
}

func (b *fixtureWireBody) Read(p []byte) (int, error) {
	if b.refused {
		return 0, errFixtureWireLimit
	}
	if len(p) == 0 {
		return 0, nil
	}
	if *b.remaining == 0 {
		// Distinguish exactly at the limit from overflow. Never write the probe byte.
		n, err := b.ReadCloser.Read(p[:1])
		if n > 0 {
			b.refused = true
			return 0, errFixtureWireLimit
		}
		return 0, err
	}
	if int64(len(p)) > *b.remaining {
		p = p[:*b.remaining]
	}
	n, err := b.ReadCloser.Read(p)
	*b.remaining -= int64(n)
	return n, err
}

// stageFixtureMedia uses the SDK's exact decrypt-to-file path without acquiring
// a device session or issuing the media-connection IQ used by DownloadToFile.
func stageFixtureMedia(ctx context.Context, root string, transport fixtureRoundTrip, limit int64, key, encHash, plainHash []byte) (data []byte, err error) {
	file, err := os.CreateTemp(root, "transfer-*")
	if err != nil {
		return nil, err
	}
	defer func() {
		if cleanup := errors.Join(file.Close(), os.Remove(file.Name())); cleanup != nil {
			data, err = nil, errors.Join(err, cleanup)
		}
	}()
	remaining := limit
	client := whatsmeow.NewClient(&store.Device{}, nil)
	client.SetMediaHTTPClient(&http.Client{Transport: fixtureRoundTrip(func(req *http.Request) (*http.Response, error) {
		resp, err := transport.RoundTrip(req)
		if err != nil {
			return nil, err
		}
		// Refuse on body read, not as a retryable HTTP transport error. Ignore
		// Content-Length for allocation; cap the stream even if it was understated.
		resp.Body = &fixtureWireBody{ReadCloser: resp.Body, remaining: &remaining, refused: resp.ContentLength > remaining}
		resp.ContentLength = -1
		return resp, nil
	})})
	if err := client.DangerousInternals().DownloadAndDecryptToFile(
		ctx, fixtureMediaURL, key, whatsmeow.MediaImage, encHash, plainHash, file,
	); err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if _, err := file.Seek(0, io.SeekStart); err != nil {
		return nil, err
	}
	return io.ReadAll(file)
}

func TestR09FixtureTransfer(t *testing.T) {
	key := []byte("0123456789abcdef0123456789abcdef")
	plain := []byte("synthetic media fixture")
	keys, err := hkdf.Key(sha256.New, key, nil, string(whatsmeow.MediaImage), 112)
	if err != nil {
		t.Fatal(err)
	}
	var encrypted bytes.Buffer
	if _, _, _, _, err := cbcutil.EncryptStream(keys[16:48], keys[:16], keys[48:80], bytes.NewReader(plain), &encrypted); err != nil {
		t.Fatal(err)
	}
	wire := encrypted.Bytes()
	wireHash, plainHash := sha256.Sum256(wire), sha256.Sum256(plain)
	wrongMAC := bytes.Clone(wire)
	wrongMAC[len(wrongMAC)-1] ^= 1
	wrongMACHash := sha256.Sum256(wrongMAC)
	tooLong := append(bytes.Clone(wire), 1)
	limit := int64(len(wire))

	for _, tc := range []struct {
		name             string
		data, enc, plain []byte
		length           int64
		cancel           bool
		wantErr          error
		wantRead         int
	}{
		{"exact cap, unknown length", wire, wireHash[:], plainHash[:], -1, false, nil, len(wire)},
		{"declared overflow", tooLong, wireHash[:], plainHash[:], limit + 1, false, errFixtureWireLimit, 0},
		{"streamed overflow", tooLong, wireHash[:], plainHash[:], -1, false, errFixtureWireLimit, len(wire) + 1},
		{"short advertised length", tooLong, wireHash[:], plainHash[:], 1, false, errFixtureWireLimit, len(wire) + 1},
		{"encrypted hash mismatch", wrongMAC, wireHash[:], plainHash[:], limit, false, whatsmeow.ErrInvalidMediaEncSHA256, len(wire)},
		{"MAC mismatch", wrongMAC, wrongMACHash[:], plainHash[:], limit, false, whatsmeow.ErrInvalidMediaHMAC, len(wire)},
		{"plaintext hash mismatch", wire, wireHash[:], wireHash[:], limit, false, whatsmeow.ErrInvalidMediaSHA256, len(wire)},
		{"canceled mid-body", wire, wireHash[:], plainHash[:], limit, true, context.Canceled, 8},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
			defer cancel()
			body := &fixtureMediaBody{data: bytes.NewReader(tc.data)}
			if tc.cancel {
				body.afterRead = cancel
			}
			calls := 0
			transport := fixtureRoundTrip(func(req *http.Request) (*http.Response, error) {
				calls++
				if req.Method != http.MethodGet || req.URL.String() != fixtureMediaURL {
					t.Fatalf("unexpected fixture request: %s %s", req.Method, req.URL)
				}
				body.ctx = req.Context()
				return &http.Response{StatusCode: http.StatusOK, ContentLength: tc.length, Body: body}, nil
			})
			root := t.TempDir()
			got, err := stageFixtureMedia(ctx, root, transport, limit, key, tc.enc, tc.plain)
			if !errors.Is(err, tc.wantErr) {
				t.Errorf("transfer error = %v, want %v", err, tc.wantErr)
			}
			if tc.wantErr == nil && !bytes.Equal(got, plain) || tc.wantErr != nil && got != nil {
				t.Error("released wrong payload or released it despite failure")
			}
			if calls != 1 || body.read != tc.wantRead || !body.closed {
				t.Errorf("response calls/bytes/closed = %d/%d/%t, want 1/%d/true", calls, body.read, body.closed, tc.wantRead)
			}
			if entries, err := os.ReadDir(root); err != nil || len(entries) != 0 {
				t.Errorf("staging entries after return = %d, read error = %v", len(entries), err)
			}
		})
	}
}
