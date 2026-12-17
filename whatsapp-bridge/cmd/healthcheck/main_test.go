package main

import (
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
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

func TestCheckReadyzStatus(t *testing.T) {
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
			err := checkReadyz(server.URL, &http.Client{Timeout: time.Second})
			if test.wantOK && err != nil {
				t.Fatalf("checkReadyz returned %v, want success", err)
			}
			if !test.wantOK && err == nil {
				t.Fatal("checkReadyz succeeded, want a non-nil error")
			}
		})
	}
}

func TestHealthcheckTargets(t *testing.T) {
	t.Parallel()
	label, target := healthTarget(false)
	if label != "livez" || target != livezURL {
		t.Fatalf("liveness target = %q/%q, want livez/%q", label, target, livezURL)
	}
	label, target = healthTarget(true)
	if label != "readyz" || target != readyzURL {
		t.Fatalf("readiness target = %q/%q, want readyz/%q", label, target, readyzURL)
	}
	parsed, err := url.Parse(readyzURL)
	if err != nil {
		t.Fatal(err)
	}
	if parsed.Scheme != "http" || parsed.Host != "127.0.0.1:8080" || parsed.Path != "/readyz" {
		t.Fatalf("readyzURL = %q, want a fixed loopback /readyz target", readyzURL)
	}
}

func TestParseHealthcheckArgs(t *testing.T) {
	t.Parallel()
	cases := []struct {
		args     []string
		want     bool
		wantErr  bool
	}{
		{nil, false, false},
		{[]string{"-ready"}, true, false},
		{[]string{"--ready"}, true, false},
		{[]string{"-bogus"}, false, true},
		{[]string{"extra"}, false, true},
		{[]string{"-ready", "extra"}, false, true},
	}
	for _, tc := range cases {
		got, err := parseHealthcheckArgs(tc.args)
		if (err != nil) != tc.wantErr {
			t.Errorf("parseHealthcheckArgs(%v) error = %v, wantErr %v", tc.args, err, tc.wantErr)
		}
		if got != tc.want {
			t.Errorf("parseHealthcheckArgs(%v) = %v, want %v", tc.args, got, tc.want)
		}
	}
}

func TestCheckEndpointTimeout(t *testing.T) {
	t.Parallel()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		time.Sleep(100 * time.Millisecond)
		w.WriteHeader(http.StatusNoContent)
	}))
	defer server.Close()
	err := checkReadyz(server.URL, &http.Client{Timeout: 10 * time.Millisecond})
	if err == nil || !strings.Contains(err.Error(), "readyz request failed") {
		t.Fatalf("checkReadyz timeout error = %v, want readiness request failure", err)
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
