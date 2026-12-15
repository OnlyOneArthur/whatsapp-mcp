package main

import (
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"
	"time"
)

func TestCheckLivezStatus(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name   string
		status int
		wantOK bool
	}{
		{name: "no content", status: http.StatusNoContent, wantOK: true},
		{name: "service unavailable", status: http.StatusServiceUnavailable},
		{name: "not found", status: http.StatusNotFound},
	}
	for _, test := range tests {
		test := test
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(test.status)
			}))
			defer server.Close()
			err := checkLivez(server.URL, &http.Client{Timeout: time.Second})
			if test.wantOK && err != nil {
				t.Fatalf("checkLivez returned %v, want success", err)
			}
			if !test.wantOK && err == nil {
				t.Fatal("checkLivez succeeded, want a non-nil error")
			}
		})
	}
}

func TestCheckLivezRefused(t *testing.T) {
	t.Parallel()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	address := listener.Addr().String()
	if err := listener.Close(); err != nil {
		t.Fatal(err)
	}
	if err := checkLivez("http://"+address+"/livez", &http.Client{Timeout: time.Second}); err == nil {
		t.Fatal("checkLivez succeeded against a refused connection")
	}
}

func TestLivezURLIsLoopbackOnly(t *testing.T) {
	t.Parallel()
	parsed, err := url.Parse(livezURL)
	if err != nil {
		t.Fatal(err)
	}
	if parsed.Scheme != "http" || parsed.Host != "127.0.0.1:8080" || parsed.Path != "/livez" {
		t.Fatalf("livezURL = %q, want a fixed loopback /livez target", livezURL)
	}
}
