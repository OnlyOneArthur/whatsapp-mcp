package main

import (
	"flag"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"time"
)

const (
	livezURL           = "http://127.0.0.1:8080/livez"
	readyzURL          = "http://127.0.0.1:8080/readyz"
	healthcheckTimeout = 2 * time.Second
)

func checkEndpoint(label, url string, client *http.Client) error {
	if client == nil {
		client = &http.Client{Timeout: healthcheckTimeout}
	}
	response, err := client.Get(url)
	if err != nil {
		return fmt.Errorf("%s request failed: %w", label, err)
	}
	defer func() { _ = response.Body.Close() }()
	_, _ = io.Copy(io.Discard, io.LimitReader(response.Body, 1024))
	if response.StatusCode != http.StatusNoContent {
		return fmt.Errorf("%s returned HTTP %d", label, response.StatusCode)
	}
	return nil
}

func checkLivez(url string, client *http.Client) error {
	return checkEndpoint("livez", url, client)
}

func checkReadyz(url string, client *http.Client) error {
	return checkEndpoint("readyz", url, client)
}

func healthTarget(ready bool) (string, string) {
	if ready {
		return "readyz", readyzURL
	}
	return "livez", livezURL
}

func parseHealthcheckArgs(args []string) (bool, error) {
	flags := flag.NewFlagSet("healthcheck", flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	ready := flags.Bool("ready", false, "check bridge readiness")
	if err := flags.Parse(args); err != nil {
		return false, err
	}
	if flags.NArg() != 0 {
		return false, fmt.Errorf("unexpected arguments")
	}
	return *ready, nil
}

func run(args []string, client *http.Client) error {
	ready, err := parseHealthcheckArgs(args)
	if err != nil {
		return err
	}
	label, url := healthTarget(ready)
	return checkEndpoint(label, url, client)
}

func main() {
	if err := run(os.Args[1:], nil); err != nil {
		log.Print("healthcheck: ", err)
		os.Exit(1)
	}
}
