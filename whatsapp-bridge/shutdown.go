package main

import (
	"context"
	"net/http"
	"sync"
	"time"
)

const (
	sendRequestTimeout = 20 * time.Second
	mirrorStoreTimeout = 5 * time.Second
	shutdownTimeout    = 30 * time.Second
)

// withStartupCancellation links signals to the SDK's cancel-only socket
// context while starting. Removing the link on handoff lets a running socket
// serve admitted work during normal drain. Never attach an attempt deadline to
// this context: the pinned SDK retains it on the live socket and its reconnects.
func withStartupCancellation(ctx context.Context, cancelSocket context.CancelFunc, start func() error) error {
	if err := ctx.Err(); err != nil {
		cancelSocket()
		return err
	}
	stop := context.AfterFunc(ctx, cancelSocket)
	err := start()
	stop()
	if ctxErr := ctx.Err(); ctxErr != nil {
		cancelSocket()
		return ctxErr
	}
	return err
}

// bridgeWork admits HTTP handlers and bridge callbacks until drain starts. The
// gate never calls into the SDK and holds no lock while running admitted work.
type bridgeWork struct {
	mu       sync.Mutex
	active   int
	stopping bool
	drained  chan struct{}
}

func newBridgeWork() *bridgeWork { return &bridgeWork{drained: make(chan struct{})} }

func (w *bridgeWork) begin() bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.stopping {
		return false
	}
	w.active++
	return true
}

func (w *bridgeWork) end() {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.active--
	if w.stopping && w.active == 0 {
		close(w.drained)
	}
}

func (w *bridgeWork) stop() {
	w.mu.Lock()
	defer w.mu.Unlock()
	if !w.stopping {
		w.stopping = true
		if w.active == 0 {
			close(w.drained)
		}
	}
}

func (w *bridgeWork) admitHTTP(next http.Handler) http.Handler {
	return http.HandlerFunc(func(response http.ResponseWriter, request *http.Request) {
		if !w.begin() {
			http.Error(response, "Bridge is shutting down", http.StatusServiceUnavailable)
			return
		}
		defer w.end()
		next.ServeHTTP(response, request)
	})
}

// drainBridge uses a fresh budget, not the already-canceled signal context.
// Keep admitted work alive on normal stop. On expiry cancel it and close HTTP
// connections, but never start store cleanup while an owner might still run.
func drainBridge(ctx context.Context, server *http.Server, work *bridgeWork, cancelWork context.CancelFunc, cleanup func() error) error {
	defer cancelWork()
	work.stop()
	if server != nil {
		if err := server.Shutdown(ctx); err != nil {
			cancelWork()
			_ = server.Close()
			return err
		}
	}
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-work.drained:
	}
	if err := ctx.Err(); err != nil {
		return err
	}

	// The SDK's Disconnect and database/sql's Close have no context. Limit
	// how long main waits; an unfinished step is left to process exit.
	done := make(chan error, 1)
	go func() {
		if err := ctx.Err(); err != nil {
			done <- err
			return
		}
		done <- cleanup()
	}()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case err := <-done:
		if ctxErr := ctx.Err(); ctxErr != nil {
			return ctxErr
		}
		return err
	}
}

func closeBridge(ctx context.Context, cancelSocket context.CancelFunc, disconnect func(), closeSession func() error, closeAppStore func() error) error {
	// A reconnect holds the SDK's socket lock across its dial. Cancel the
	// socket context before Disconnect waits for that lock.
	cancelSocket()
	disconnect()
	if err := ctx.Err(); err != nil {
		return err
	}
	sessionErr := closeSession()
	appErr := closeAppStore()
	if sessionErr != nil {
		return sessionErr
	}
	return appErr
}
