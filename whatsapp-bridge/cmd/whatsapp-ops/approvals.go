package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

const (
	opsSocketFilename = "ops.sock"
	opsSocketEnvName  = "WHATSAPP_MCP_OPS_SOCKET"
)

var opsApprovalIDPattern = regexp.MustCompile(`^apr_[0-9a-f]{16}$`)

type opsApprovalView struct {
	ID        string `json:"id"`
	Action    string `json:"action"`
	Recipient string `json:"recipient"`
	Preview   string `json:"preview"`
	CreatedAt string `json:"created_at"`
	ExpiresAt string `json:"expires_at"`
}

type opsApprovalListResponse struct {
	Pending []opsApprovalView `json:"pending"`
}

type opsDecisionResponse struct {
	Success              bool   `json:"success"`
	Status               string `json:"status"`
	ID                   string `json:"id"`
	Action               string `json:"action,omitempty"`
	Recipient            string `json:"recipient,omitempty"`
	Message              string `json:"message"`
	MessageID            string `json:"message_id,omitempty"`
	Path                 string `json:"path,omitempty"`
	RecipientAllowlisted bool   `json:"recipient_allowlisted,omitempty"`
}

func resolveOpsSocketForCLI(socketFlag, dataDirFlag, envFileFlag string) (string, error) {
	if s := strings.TrimSpace(socketFlag); s != "" {
		return validateOpsSocketFile(s)
	}
	if s := strings.TrimSpace(os.Getenv(opsSocketEnvName)); s != "" {
		return validateOpsSocketFile(s)
	}
	var doc *envDocument
	if envPath, err := resolvePolicyEnvFile(envFileFlag); err == nil {
		doc, _ = loadEnvDocument(envPath, true)
	}
	dataDir, err := resolveDefaultDataDir(dataDirFlag, doc)
	if err != nil {
		return "", err
	}
	return validateOpsSocketFile(filepath.Join(dataDir, opsSocketFilename))
}

func validateOpsSocketFile(sockPath string) (string, error) {
	if !filepath.IsAbs(sockPath) {
		return "", errors.New("ops socket path must be absolute")
	}
	info, err := os.Lstat(sockPath)
	if err != nil {
		if os.IsNotExist(err) {
			return "", fmt.Errorf("bridge ops socket not found at %s (is whatsapp-bridge running?)", sockPath)
		}
		return "", err
	}
	if info.Mode()&os.ModeSymlink != 0 || info.Mode()&os.ModeSocket == 0 {
		return "", errors.New("ops socket path is not a unix socket")
	}
	return sockPath, nil
}

func newUnixHTTPClient(sockPath string) *http.Client {
	return &http.Client{
		Timeout: 35 * time.Second,
		Transport: &http.Transport{
			DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
				return (&net.Dialer{Timeout: 5 * time.Second}).DialContext(ctx, "unix", sockPath)
			},
		},
	}
}

func runPending(args []string, stdout io.Writer) error {
	flags := newFlagSet("pending")
	dataDirFlag := flags.String("data-dir", "", "WhatsApp data directory")
	envFileFlag := flags.String("env-file", "", "policy env file path")
	socketFlag := flags.String("socket", "", "bridge ops unix socket path")
	reordered := reorderFlagsFirst(args, map[string]bool{"data-dir": true, "env-file": true, "socket": true})
	if err := flags.Parse(reordered); err != nil || flags.NArg() != 0 {
		return errInvalidFlags
	}
	sockPath, err := resolveOpsSocketForCLI(*socketFlag, *dataDirFlag, *envFileFlag)
	if err != nil {
		return err
	}
	client := newUnixHTTPClient(sockPath)
	resp, err := client.Get("http://unix/ops/approvals")
	if err != nil {
		return fmt.Errorf("could not reach bridge ops socket: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("bridge rejected pending lookup (HTTP %d)", resp.StatusCode)
	}
	var payload opsApprovalListResponse
	if err := json.NewDecoder(io.LimitReader(resp.Body, 256<<10)).Decode(&payload); err != nil {
		return errors.New("invalid response from bridge")
	}
	if payload.Pending == nil {
		payload.Pending = []opsApprovalView{}
	}
	return writeAudit(stdout, struct {
		Command string            `json:"command"`
		Count   int               `json:"count"`
		Pending []opsApprovalView `json:"pending"`
	}{"pending", len(payload.Pending), payload.Pending})
}

func runApprove(args []string, stdout io.Writer) error {
	flags := newFlagSet("approve")
	allowFlag := flags.Bool("allow", false, "also add recipient to WHATSAPP_MCP_ALLOWED_RECIPIENTS")
	dataDirFlag := flags.String("data-dir", "", "WhatsApp data directory")
	envFileFlag := flags.String("env-file", "", "policy env file path")
	socketFlag := flags.String("socket", "", "bridge ops unix socket path")
	reordered := reorderFlagsFirst(args, map[string]bool{"data-dir": true, "env-file": true, "socket": true})
	if err := flags.Parse(reordered); err != nil || flags.NArg() != 1 {
		return errors.New("usage: whatsapp-ops approve <approval-id> [--allow]")
	}
	id := strings.TrimSpace(flags.Arg(0))
	if !opsApprovalIDPattern.MatchString(id) {
		return errors.New("invalid approval id")
	}
	sockPath, err := resolveOpsSocketForCLI(*socketFlag, *dataDirFlag, *envFileFlag)
	if err != nil {
		return err
	}
	body, err := json.Marshal(struct {
		ID string `json:"id"`
	}{ID: id})
	if err != nil {
		return err
	}
	client := newUnixHTTPClient(sockPath)
	resp, err := client.Post("http://unix/ops/approvals/approve", "application/json", bytes.NewReader(body))
	if err != nil {
		return fmt.Errorf("could not reach bridge ops socket: %w", err)
	}
	defer resp.Body.Close()
	var result opsDecisionResponse
	if err := json.NewDecoder(io.LimitReader(resp.Body, 64<<10)).Decode(&result); err != nil {
		return fmt.Errorf("bridge returned invalid response (HTTP %d)", resp.StatusCode)
	}
	if !result.Success || resp.StatusCode != http.StatusOK {
		if result.Message != "" {
			return errors.New(result.Message)
		}
		return fmt.Errorf("approval failed (HTTP %d)", resp.StatusCode)
	}
	if *allowFlag && result.Recipient != "" {
		envPath, err := resolvePolicyEnvFile(*envFileFlag)
		if err != nil {
			return fmt.Errorf("approved send succeeded, but failed to resolve policy file for --allow: %w", err)
		}
		if _, err := addAllowedRecipientToFile(envPath, result.Recipient); err != nil {
			return fmt.Errorf("approved send succeeded, but failed to update allowlist: %w", err)
		}
		result.RecipientAllowlisted = true
	}
	return writeAudit(stdout, result)
}

func runDeny(args []string, stdout io.Writer) error {
	flags := newFlagSet("deny")
	dataDirFlag := flags.String("data-dir", "", "WhatsApp data directory")
	envFileFlag := flags.String("env-file", "", "policy env file path")
	socketFlag := flags.String("socket", "", "bridge ops unix socket path")
	reordered := reorderFlagsFirst(args, map[string]bool{"data-dir": true, "env-file": true, "socket": true})
	if err := flags.Parse(reordered); err != nil || flags.NArg() != 1 {
		return errors.New("usage: whatsapp-ops deny <approval-id>")
	}
	id := strings.TrimSpace(flags.Arg(0))
	if !opsApprovalIDPattern.MatchString(id) {
		return errors.New("invalid approval id")
	}
	sockPath, err := resolveOpsSocketForCLI(*socketFlag, *dataDirFlag, *envFileFlag)
	if err != nil {
		return err
	}
	body, err := json.Marshal(struct {
		ID string `json:"id"`
	}{ID: id})
	if err != nil {
		return err
	}
	client := newUnixHTTPClient(sockPath)
	resp, err := client.Post("http://unix/ops/approvals/deny", "application/json", bytes.NewReader(body))
	if err != nil {
		return fmt.Errorf("could not reach bridge ops socket: %w", err)
	}
	defer resp.Body.Close()
	var result opsDecisionResponse
	if err := json.NewDecoder(io.LimitReader(resp.Body, 64<<10)).Decode(&result); err != nil {
		return fmt.Errorf("bridge returned invalid response (HTTP %d)", resp.StatusCode)
	}
	if !result.Success || resp.StatusCode != http.StatusOK {
		if result.Message != "" {
			return errors.New(result.Message)
		}
		return fmt.Errorf("deny failed (HTTP %d)", resp.StatusCode)
	}
	return writeAudit(stdout, result)
}
