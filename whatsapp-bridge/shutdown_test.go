package main

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"go.mau.fi/whatsmeow"
)

func TestR08StartupCancellation(t *testing.T) {
	t.Run("before dial", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		err := withStartupCancellation(ctx, func() {}, func() error {
			t.Error("started a dial after cancellation")
			return nil
		})
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("startup error = %v, want cancellation", err)
		}
	})
	t.Run("during dial", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			socket, stopSocket := context.WithCancel(t.Context())
			defer stopSocket()
			err := withStartupCancellation(ctx, stopSocket, func() error {
				if _, ok := socket.Deadline(); ok {
					t.Error("dial inherited a deadline that could kill the running socket")
				}
				cancel()
				select {
				case <-socket.Done():
				case <-time.After(time.Second):
					t.Error("startup signal did not cancel the dial")
				}
				return errors.New("synthetic handshake error")
			})
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("startup error = %v, want cancellation", err)
			}
		})
	})
	t.Run("after successful handoff", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			socket, stopSocket := context.WithCancel(t.Context())
			defer stopSocket()
			if err := withStartupCancellation(ctx, stopSocket, func() error { return nil }); err != nil {
				t.Fatal(err)
			}
			cancel()
			synctest.Wait()
			if socket.Err() != nil {
				t.Fatal("signal killed the running socket before HTTP/app drain")
			}
		})
	})
}

func TestR08CancelsQRWait(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		err := pairNewClient(ctx, func(context.Context) (<-chan whatsmeow.QRChannelItem, error) {
			return make(chan whatsmeow.QRChannelItem), nil
		}, func() error {
			go func() { time.Sleep(time.Millisecond); cancel() }()
			return nil
		}, time.Minute, func(string) { t.Error("unexpected QR code") })
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("pairing error = %v, want cancellation", err)
		}
	})
}

func TestR08LivenessDuringStartupAndStop(t *testing.T) {
	ctx, stop := context.WithTimeout(t.Context(), 5*time.Second)
	defer stop()
	work := newBridgeWork()
	workCtx, cancelWork := context.WithCancel(t.Context())
	defer cancelWork()
	srv := newRESTServer(0, http.NewServeMux())
	srv.Handler = work.admitHTTP(srv.Handler)
	srv.BaseContext = func(net.Listener) context.Context { return workCtx }
	ln, err := net.Listen("tcp4", srv.Addr)
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	defer srv.Close()
	serveResult := make(chan error, 1)
	go func() { serveResult <- srv.Serve(ln) }()

	socket, cancelSocket := context.WithCancel(t.Context())
	defer cancelSocket()
	dialStarted, dialResult := make(chan struct{}), make(chan error, 1)
	go func() {
		dialResult <- withStartupCancellation(ctx, cancelSocket, func() error {
			close(dialStarted)
			<-socket.Done()
			return socket.Err()
		})
	}()
	select {
	case <-dialStarted:
	case <-ctx.Done():
		t.Fatal("synthetic startup did not begin")
	}

	client := &http.Client{Transport: &http.Transport{DisableKeepAlives: true}, Timeout: time.Second}
	url := "http://" + ln.Addr().String()
	for _, tc := range []struct {
		method, path string
		status       int
	}{
		{http.MethodGet, "/livez?fixture=ignored", http.StatusNoContent},
		{http.MethodHead, "/livez", http.StatusNoContent},
		{http.MethodPost, "/livez", http.StatusMethodNotAllowed},
		{http.MethodGet, "/readyz", http.StatusServiceUnavailable},
		{http.MethodPost, "/api/send", http.StatusNotFound},
		{http.MethodPost, "/api/download", http.StatusNotFound},
	} {
		req, err := http.NewRequestWithContext(ctx, tc.method, url+tc.path, nil)
		if err != nil {
			t.Fatal(err)
		}
		res, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		body, err := io.ReadAll(res.Body)
		res.Body.Close()
		if err != nil {
			t.Fatal(err)
		}
		if res.StatusCode != tc.status {
			t.Errorf("%s %s: status %d, want %d", tc.method, tc.path, res.StatusCode, tc.status)
		}
		if tc.status == http.StatusNoContent && (len(body) != 0 || res.Header.Get("Cache-Control") != "no-store") {
			t.Errorf("%s %s: liveness must return an empty, non-cacheable response", tc.method, tc.path)
		}
	}

	stop()
	budget, expire := context.WithTimeout(t.Context(), time.Second)
	defer expire()
	select {
	case err := <-dialResult:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("synthetic startup returned %v, want cancellation", err)
		}
	case <-budget.Done():
		t.Fatal("shutdown did not cancel synthetic startup")
	}
	if err := drainBridge(budget, srv, work, cancelWork, func() error { return nil }); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-serveResult:
		if !errors.Is(err, http.ErrServerClosed) {
			t.Fatalf("HTTP server returned %v, want shutdown", err)
		}
	case <-budget.Done():
		t.Fatal("liveness server outlived shutdown")
	}
	if res, err := client.Get(url + "/livez"); err == nil {
		res.Body.Close()
		t.Fatal("liveness still reachable after shutdown")
	}
	rebound, err := net.Listen("tcp4", ln.Addr().String())
	if err != nil {
		t.Fatalf("loopback address not released after shutdown: %v", err)
	}
	rebound.Close()
}

func TestBridgeReadinessTracksRoutesConnectionAndLogout(t *testing.T) {
	readiness := newBridgeReadiness()
	var connected atomic.Bool
	connected.Store(true)
	readiness.setConnected(func() bool { return connected.Load() })

	mux := http.NewServeMux()
	srv := newRESTServer(0, mux, readiness)
	ln, err := net.Listen("tcp4", srv.Addr)
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	defer srv.Close()
	go func() { _ = srv.Serve(ln) }()

	client := &http.Client{Transport: &http.Transport{DisableKeepAlives: true}, Timeout: time.Second}
	url := "http://" + ln.Addr().String()
	check := func(method string, wantStatus int) {
		t.Helper()
		req, err := http.NewRequest(method, url+"/readyz", nil)
		if err != nil {
			t.Fatal(err)
		}
		res, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		body, err := io.ReadAll(res.Body)
		res.Body.Close()
		if err != nil {
			t.Fatal(err)
		}
		if res.StatusCode != wantStatus {
			t.Fatalf("%s /readyz: status %d, want %d", method, res.StatusCode, wantStatus)
		}
		if res.Header.Get("Cache-Control") != "no-store" {
			t.Fatalf("%s /readyz: Cache-Control = %q, want no-store", method, res.Header.Get("Cache-Control"))
		}
		if len(body) != 0 {
			t.Fatalf("%s /readyz: body = %q, want empty", method, body)
		}
	}

	check(http.MethodGet, http.StatusServiceUnavailable)
	readiness.markRoutesRegistered()
	check(http.MethodGet, http.StatusNoContent)
	check(http.MethodHead, http.StatusNoContent)

	connected.Store(false)
	check(http.MethodGet, http.StatusServiceUnavailable)
	connected.Store(true)
	check(http.MethodGet, http.StatusNoContent)

	readiness.markLoggedOut()
	check(http.MethodGet, http.StatusServiceUnavailable)
	connected.Store(false)
	connected.Store(true)
	check(http.MethodGet, http.StatusServiceUnavailable)
}

func TestBridgeReadinessConcurrentAccess(t *testing.T) {
	readiness := newBridgeReadiness()
	var connected atomic.Bool
	readiness.setConnected(func() bool { return connected.Load() })
	readiness.markRoutesRegistered()

	mux := http.NewServeMux()
	srv := newRESTServer(0, mux, readiness)
	server := httptest.NewServer(srv.Handler)
	defer server.Close()

	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		for i := 0; i < 200; i++ {
			connected.Store(i%2 == 0)
			readiness.setConnected(func() bool { return connected.Load() })
			if i%10 == 0 {
				readiness.markRoutesRegistered()
			}
			if i == 150 {
				readiness.markLoggedOut()
			}
		}
	}()
	go func() {
		defer wg.Done()
		client := &http.Client{Timeout: time.Second}
		for i := 0; i < 100; i++ {
			res, err := client.Get(server.URL + "/readyz")
			if err != nil {
				t.Errorf("GET /readyz: %v", err)
				return
			}
			_, _ = io.Copy(io.Discard, res.Body)
			res.Body.Close()
			if res.StatusCode != http.StatusNoContent && res.StatusCode != http.StatusServiceUnavailable {
				t.Errorf("GET /readyz: status %d, want 204 or 503", res.StatusCode)
				return
			}
		}
	}()
	wg.Wait()
}

func TestR08HTTPDrain(t *testing.T) {
	for _, timeout := range []bool{false, true} {
		name := "admitted request finishes"
		if timeout {
			name = "deadline cancels admitted request"
		}
		t.Run(name, func(t *testing.T) {
			work := newBridgeWork()
			workCtx, cancelWork := context.WithCancel(t.Context())
			defer cancelWork()
			entered, release, exited := make(chan struct{}), make(chan struct{}), make(chan struct{})
			srv := &http.Server{Handler: work.admitHTTP(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				defer close(exited)
				close(entered)
				select {
				case <-release:
					_, _ = io.WriteString(w, "finished")
				case <-r.Context().Done():
				}
			})), BaseContext: func(net.Listener) context.Context { return workCtx }}
			ln, err := net.Listen("tcp4", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			defer ln.Close()
			defer srv.Close()
			go func() { _ = srv.Serve(ln) }()
			httpClient := &http.Client{Transport: &http.Transport{}, Timeout: 3 * time.Second}
			defer httpClient.CloseIdleConnections()
			url := "http://" + ln.Addr().String()
			response := make(chan string, 1)
			go func() {
				r, err := httpClient.Get(url)
				if err != nil {
					response <- ""
					return
				}
				defer r.Body.Close()
				body, _ := io.ReadAll(r.Body)
				response <- string(body)
			}()
			select {
			case <-entered:
			case <-time.After(3 * time.Second):
				t.Fatal("request never reached the loopback handler")
			}
			if !work.begin() {
				t.Fatal("callback was not admitted before shutdown")
			}
			stopping := make(chan struct{})
			srv.RegisterOnShutdown(func() { close(stopping) })
			budget, expire := context.WithTimeout(t.Context(), 3*time.Second)
			defer expire()
			finished := make(chan struct{}, 1)
			result := make(chan error, 1)
			go func() {
				result <- drainBridge(budget, srv, work, cancelWork, func() error {
					finished <- struct{}{}
					return nil
				})
			}()
			select {
			case <-stopping:
			case <-budget.Done():
				t.Fatal("loopback server never began shutdown")
			}
			if work.begin() {
				work.end()
				t.Error("admitted a new callback while stopping")
			}
			if conn, err := net.DialTimeout("tcp4", ln.Addr().String(), time.Second); err == nil {
				conn.Close()
				t.Error("still accepting HTTP connections while draining")
			}
			if timeout {
				expire()
				if err := <-result; !errors.Is(err, context.Canceled) {
					t.Fatalf("drain error = %v, want expired budget", err)
				}
				if workCtx.Err() == nil {
					t.Error("timeout returned without cancelling admitted work")
				}
				select {
				case <-exited:
				case <-time.After(time.Second):
					t.Fatal("stalled handler did not exit after forced close")
				}
				work.end()
				select {
				case <-finished:
					t.Error("cleanup started after the drain budget expired")
				default:
				}
				return
			}
			if workCtx.Err() != nil {
				t.Error("normal shutdown cancelled admitted work")
			}
			close(release)
			if got := <-response; got != "finished" {
				t.Fatalf("admitted response = %q, want finished", got)
			}
			select {
			case <-finished:
				t.Fatal("cleanup started with an app callback still active")
			default:
			}
			work.end()
			if err := <-result; err != nil {
				t.Fatal(err)
			}
			select {
			case <-finished:
			default:
				t.Fatal("cleanup did not run after normal drain")
			}
		})
	}
}

func TestR08CancelsReconnectBeforeDisconnect(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		budget, cancelBudget := context.WithTimeout(t.Context(), time.Second)
		defer cancelBudget()
		socketCtx, cancelSocket := context.WithCancel(t.Context())
		defer cancelSocket()
		reconnectDone := make(chan struct{})
		go func() {
			<-socketCtx.Done()
			close(reconnectDone)
		}()

		sessionClosed := make(chan struct{})
		storeClosed := make(chan struct{})
		err := drainBridge(budget, nil, newBridgeWork(), func() {}, func() error {
			return closeBridge(budget, cancelSocket, func() {
				<-reconnectDone
			}, func() error {
				close(sessionClosed)
				return nil
			}, func() error {
				close(storeClosed)
				return nil
			})
		})
		if err != nil {
			t.Fatalf("drain error = %v; in-flight reconnect must be canceled before Disconnect waits for it", err)
		}
		select {
		case <-sessionClosed:
		default:
			t.Fatal("session store did not close after Disconnect")
		}
		select {
		case <-storeClosed:
		default:
			t.Fatal("app store did not close after Disconnect")
		}
	})
}

func TestR08ExpiredDrainDoesNotStartCleanup(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, expire := context.WithCancel(t.Context())
		expire()
		workCtx, cancelWork := context.WithCancel(t.Context())
		defer cancelWork()
		if err := drainBridge(ctx, nil, newBridgeWork(), cancelWork, func() error {
			t.Error("started cleanup with an already expired budget")
			return nil
		}); !errors.Is(err, context.Canceled) {
			t.Fatalf("drain error = %v, want cancellation", err)
		}
		synctest.Wait()
		if workCtx.Err() == nil {
			t.Error("expired drain did not cancel work")
		}
	})
}
