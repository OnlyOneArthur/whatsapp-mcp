package main

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"
)

const (
	doctorReadyzURL = "http://127.0.0.1:8080/readyz"
	doctorTimeout   = 2 * time.Second
)

var errDoctorUnhealthy = errors.New("doctor found unhealthy checks")

type doctorBridgeProbe func() (reachable, ready bool)

type doctorReport struct {
	DataDir           bool `json:"data_dir"`
	DataDirPrivate    bool `json:"data_dir_private"`
	MessagesDB        bool `json:"messages_db"`
	MessagesDBPrivate bool `json:"messages_db_private"`
	PolicyConfigured  bool `json:"policy_configured"`
	PolicyValid       bool `json:"policy_valid"`
	Reachable         bool `json:"reachable"`
	Ready             bool `json:"ready"`
	Healthy           bool `json:"healthy"`
}

func runDoctor(args []string, stdout io.Writer) error {
	return runDoctorWithProbe(args, stdout, probeDoctorBridgeReadyz)
}

func runDoctorWithProbe(args []string, stdout io.Writer, probe doctorBridgeProbe) error {
	flags := newFlagSet("doctor")
	dataDirFlag := flags.String("data-dir", "", "WhatsApp data directory")
	envFileFlag := flags.String("env-file", "", "policy env file path")
	if err := flags.Parse(args); err != nil || flags.NArg() != 0 {
		return errInvalidFlags
	}

	var report doctorReport
	report.DataDir, report.DataDirPrivate, report.MessagesDB, report.MessagesDBPrivate = doctorStorageState(*dataDirFlag)
	report.PolicyConfigured, report.PolicyValid = doctorPolicyState(*envFileFlag)
	if probe != nil {
		report.Reachable, report.Ready = probe()
	}
	report.Healthy = report.DataDir && report.DataDirPrivate &&
		report.MessagesDB && report.MessagesDBPrivate &&
		report.PolicyValid && report.Reachable && report.Ready

	if err := writeAudit(stdout, report); err != nil {
		return err
	}
	if !report.Healthy {
		return errDoctorUnhealthy
	}
	return nil
}

func doctorStorageState(dataDirFlag string) (dataDir, dataDirPrivate, messagesDB, messagesDBPrivate bool) {
	dataDirPath, err := resolveDataDir(dataDirFlag)
	if err != nil {
		return false, false, false, false
	}
	info, err := os.Lstat(dataDirPath)
	if err != nil || !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return false, false, false, false
	}
	dataDir = true
	dataDirPrivate = doctorPrivateMetadata(info, true)

	dbPath := filepath.Join(dataDirPath, "messages.db")
	dbInfo, err := os.Lstat(dbPath)
	if err != nil || dbInfo.Mode()&os.ModeSymlink != 0 || !dbInfo.Mode().IsRegular() {
		return dataDir, dataDirPrivate, false, false
	}
	return dataDir, dataDirPrivate, true, doctorPrivateMetadata(dbInfo, false)
}

func doctorPrivateMetadata(info os.FileInfo, directory bool) bool {
	if info == nil || info.Mode()&os.ModeSymlink != 0 {
		return false
	}
	perm := info.Mode().Perm()
	if perm&0o077 != 0 {
		return false
	}
	if directory {
		if !info.IsDir() || perm&0o700 != 0o700 {
			return false
		}
	} else {
		if !info.Mode().IsRegular() || perm&0o600 != 0o600 {
			return false
		}
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok || int(stat.Uid) != os.Geteuid() {
		return false
	}
	if !directory && stat.Nlink != 1 {
		return false
	}
	return true
}

func doctorPolicyState(envFileFlag string) (configured, valid bool) {
	flagPath := strings.TrimSpace(envFileFlag)
	envPath := strings.TrimSpace(os.Getenv("WHATSAPP_MCP_ENV_FILE"))
	explicit := flagPath != "" || envPath != ""

	path, err := resolvePolicyEnvFile(envFileFlag)
	if err != nil {
		return explicit, false
	}
	if !explicit {
		if _, err := os.Lstat(path); err != nil {
			if os.IsNotExist(err) {
				return false, true
			}
			return true, false
		}
	}
	doc, err := loadEnvDocument(path, false)
	if err != nil {
		return true, false
	}
	return true, doctorPolicyDocumentValid(doc)
}

func doctorPolicyDocumentValid(doc *envDocument) bool {
	if _, ok := doc.index["WHATSAPP_MCP_BRIDGE_TOKEN"]; ok && !validBridgeToken(doc.get("WHATSAPP_MCP_BRIDGE_TOKEN")) {
		return false
	}
	if value := doc.get("WHATSAPP_MCP_DATA_DIR"); value != "" && !filepath.IsAbs(value) {
		return false
	}
	if value := doc.get("WHATSAPP_MCP_MEDIA_SEND_DIR"); value != "" && !filepath.IsAbs(value) {
		return false
	}
	for _, entry := range strings.Split(doc.get("WHATSAPP_MCP_ALLOWED_RECIPIENTS"), ",") {
		jid := strings.TrimSpace(entry)
		if jid != "" && !policyJIDPattern.MatchString(jid) {
			return false
		}
	}
	return true
}

func newDoctorHTTPClient() *http.Client {
	return &http.Client{
		Timeout: doctorTimeout,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
		Transport: &http.Transport{
			Proxy: nil,
			DialContext: (&net.Dialer{
				Timeout: doctorTimeout,
			}).DialContext,
			DisableKeepAlives: true,
		},
	}
}

func probeDoctorBridge(client *http.Client) (reachable, ready bool) {
	if client == nil {
		client = newDoctorHTTPClient()
	}
	ctx, cancel := context.WithTimeout(context.Background(), doctorTimeout)
	defer cancel()
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, doctorReadyzURL, nil)
	if err != nil {
		return false, false
	}
	response, err := client.Do(request)
	if err != nil || response == nil {
		return false, false
	}
	if response.Body != nil {
		_ = response.Body.Close()
	}
	return true, response.StatusCode == http.StatusNoContent
}

func probeDoctorBridgeReadyz() (bool, bool) {
	return probeDoctorBridge(newDoctorHTTPClient())
}
