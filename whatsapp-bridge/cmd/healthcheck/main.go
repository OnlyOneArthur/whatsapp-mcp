package main

import (
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"time"
)

const livezURL = "http://127.0.0.1:8080/livez"

// checkLivez probes the bridge's unauthenticated liveness endpoint. It is
// deliberately loopback-only and accepts exactly 204 No Content.
func checkLivez(url string, client *http.Client) error {
	if client == nil {
		client = &http.Client{Timeout: 2 * time.Second}
	}
	response, err := client.Get(url)
	if err != nil {
		return fmt.Errorf("livez request failed: %w", err)
	}
	defer func() { _ = response.Body.Close() }()
	_, _ = io.Copy(io.Discard, io.LimitReader(response.Body, 1024))
	if response.StatusCode != http.StatusNoContent {
		return fmt.Errorf("livez returned HTTP %d", response.StatusCode)
	}
	return nil
}

func main() {
	if err := checkLivez(livezURL, nil); err != nil {
		log.Print("healthcheck: ", err)
		os.Exit(1)
	}
}
