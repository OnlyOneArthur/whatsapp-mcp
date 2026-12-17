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
