package main

import (
	"crypto/subtle"
	"encoding/hex"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"syscall"
)

const (
	envFileVarName       = "WHATSAPP_MCP_ENV_FILE"
	maxPolicyEnvBytes    = 64 << 10
	approvalQueueEnvName = "WHATSAPP_MCP_APPROVAL_QUEUE"
	notifyEnvName        = "WHATSAPP_MCP_NOTIFY"
)

var managedPolicyKeys = map[string]bool{
	"WHATSAPP_MCP_BRIDGE_TOKEN":           true,
	"WHATSAPP_MCP_ALLOWED_RECIPIENTS":     true,
	"WHATSAPP_MCP_MEDIA_SEND_DIR":         true,
	"WHATSAPP_MCP_ENABLE_TEXT_SEND":       true,
	"WHATSAPP_MCP_ENABLE_REACTION_SEND":   true,
	"WHATSAPP_MCP_ENABLE_MEDIA_SEND":      true,
	"WHATSAPP_MCP_ENABLE_MEDIA_DOWNLOAD":  true,
	"WHATSAPP_MCP_ENABLE_GROUP_INFO":      true,
	"WHATSAPP_MCP_ENABLE_PROFILE_PICTURE": true,
	"WHATSAPP_MCP_ENABLE_MESSAGE_EDIT":    true,
	"WHATSAPP_MCP_ENABLE_MESSAGE_REVOKE":  true,
	"WHATSAPP_MCP_ENABLE_MARK_READ":       true,
	agentTokenEnvName:                     true,
	agentContactsEnvName:                  true,
	agentAutoEnvName:                      true,
	agentInboxEnvName:                     true,
	approvalQueueEnvName:                  true,
	notifyEnvName:                         true,
}

type runtimePolicy struct {
	values  map[string]string
	fromEnv bool
	invalid bool
}

func loadRuntimePolicy() runtimePolicy {
	envFile := strings.TrimSpace(os.Getenv(envFileVarName))
	if envFile == "" {
		return runtimePolicy{fromEnv: true}
	}
	values, err := readStrictPolicyEnvFile(envFile)
	if err != nil {
		return runtimePolicy{invalid: true}
	}
	return runtimePolicy{values: values}
}

func readStrictPolicyEnvFile(path string) (map[string]string, error) {
	if !filepath.IsAbs(path) {
		return nil, errors.New("policy env file must be absolute")
	}
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return nil, err
	}
	defer f.Close()

	info, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, errors.New("policy env file must be a regular file")
	}
	if info.Mode().Perm()&0o077 != 0 {
		return nil, errors.New("policy env file must not be group or world accessible")
	}
	if stat, ok := info.Sys().(*syscall.Stat_t); ok && int(stat.Uid) != os.Geteuid() {
		return nil, errors.New("policy env file must be owned by current user")
	}
	if info.Size() > maxPolicyEnvBytes {
		return nil, errors.New("policy env file is too large")
	}
	raw, err := io.ReadAll(io.LimitReader(f, maxPolicyEnvBytes+1))
	if err != nil {
		return nil, err
	}
	if len(raw) > maxPolicyEnvBytes {
		return nil, errors.New("policy env file is too large")
	}
	return parsePolicyEnv(string(raw))
}

func parsePolicyEnv(content string) (map[string]string, error) {
	values := make(map[string]string)
	for _, rawLine := range strings.Split(content, "\n") {
		line := strings.TrimRight(rawLine, "\r")
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			continue
		}
		eq := strings.IndexByte(line, '=')
		if eq <= 0 {
			return nil, errors.New("invalid env line")
		}
		key := strings.TrimSpace(line[:eq])
		val := strings.TrimSpace(line[eq+1:])
		if !validEnvKey(key) || containsControlChar(val) {
			return nil, errors.New("invalid env entry")
		}
		if managedPolicyKeys[key] {
			values[key] = val
		}
	}
	return values, nil
}

func validEnvKey(key string) bool {
	if key == "" {
		return false
	}
	for i := 0; i < len(key); i++ {
		c := key[i]
		isUpper := c >= 'A' && c <= 'Z'
		isDigit := c >= '0' && c <= '9'
		if !isUpper && c != '_' && !(i > 0 && isDigit) {
			return false
		}
	}
	return true
}

func containsControlChar(s string) bool {
	for _, r := range s {
		if r < 0x20 || r == 0x7f {
			return true
		}
	}
	return false
}

func (p runtimePolicy) get(key string) string {
	if p.invalid {
		return ""
	}
	if p.fromEnv {
		return os.Getenv(key)
	}
	return p.values[key]
}

func (p runtimePolicy) validBridgeAuth(authValues []string) bool {
	token := p.get("WHATSAPP_MCP_BRIDGE_TOKEN")
	if len(token) != 64 {
		return false
	}
	if _, err := hex.DecodeString(token); err != nil {
		return false
	}
	if len(authValues) != 1 || p.agentTokenCollidesWithBridge(token) {
		return false
	}
	expected := []byte("Bearer " + token)
	return subtle.ConstantTimeCompare([]byte(authValues[0]), expected) == 1
}

func (p runtimePolicy) capabilityEnabled(envKey string) bool {
	return p.get(envKey) == "1"
}

func (p runtimePolicy) rawAllowedRecipients() map[string]bool {
	allowed := make(map[string]bool)
	for _, entry := range strings.Split(p.get("WHATSAPP_MCP_ALLOWED_RECIPIENTS"), ",") {
		if jid := strings.TrimSpace(entry); jid != "" {
			allowed[jid] = true
		}
	}
	return allowed
}

func (p runtimePolicy) allowedRecipients() map[string]bool {
	allowed := make(map[string]bool)
	for _, entry := range strings.Split(p.get("WHATSAPP_MCP_ALLOWED_RECIPIENTS"), ",") {
		jid := strings.TrimSpace(entry)
		if textRecipientJID.MatchString(jid) {
			allowed[jid] = true
		}
	}
	return allowed
}

func (p runtimePolicy) recipientAllowed(jid string) bool {
	return textRecipientJID.MatchString(jid) && p.allowedRecipients()[jid]
}

func (p runtimePolicy) approvalQueueEnabled() bool {
	return p.get(approvalQueueEnvName) == "1"
}

func (p runtimePolicy) notifyEnabled() bool {
	return p.get(notifyEnvName) != "0"
}

func (p runtimePolicy) mediaSendDir() string {
	return p.get("WHATSAPP_MCP_MEDIA_SEND_DIR")
}
