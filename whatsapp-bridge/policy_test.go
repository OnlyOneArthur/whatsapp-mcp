package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func writeTempPolicyFile(t *testing.T, content string, perm os.FileMode) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "bridge.env")
	if err := os.WriteFile(path, []byte(content), perm); err != nil {
		t.Fatalf("write policy file: %v", err)
	}
	if err := os.Chmod(path, perm); err != nil {
		t.Fatalf("chmod policy file: %v", err)
	}
	return path
}

func TestRuntimePolicyEnvFallbackWhenUnset(t *testing.T) {
	t.Setenv(envFileVarName, "")
	t.Setenv("WHATSAPP_MCP_ENABLE_TEXT_SEND", "1")
	t.Setenv("WHATSAPP_MCP_ALLOWED_RECIPIENTS", "15551234567@s.whatsapp.net, bad-jid")
	t.Setenv("WHATSAPP_MCP_BRIDGE_TOKEN", strings.Repeat("a", 64))

	p := loadRuntimePolicy()
	if !p.capabilityEnabled("WHATSAPP_MCP_ENABLE_TEXT_SEND") {
		t.Fatal("expected text send enabled from env")
	}
	if !p.recipientAllowed("15551234567@s.whatsapp.net") {
		t.Fatal("expected allowlisted JID allowed")
	}
	if p.recipientAllowed("bad-jid") {
		t.Fatal("expected invalid JID rejected")
	}
	if !p.validBridgeAuth([]string{"Bearer " + strings.Repeat("a", 64)}) {
		t.Fatal("expected valid bridge auth")
	}
}

func TestRuntimePolicyLiveReloadAndNoStaleEnvFallback(t *testing.T) {
	tokenA := strings.Repeat("a", 64)
	tokenB := strings.Repeat("b", 64)
	path := writeTempPolicyFile(t, ""+
		"# comment line\n"+
		"WHATSAPP_MCP_BRIDGE_TOKEN="+tokenA+"\n"+
		"WHATSAPP_MCP_ENABLE_TEXT_SEND=1\n"+
		"WHATSAPP_MCP_ALLOWED_RECIPIENTS=15551234567@s.whatsapp.net\n"+
		"WHATSAPP_MCP_APPROVAL_QUEUE=1\n", 0o600)

	// Stale process env should be ignored when WHATSAPP_MCP_ENV_FILE is active.
	t.Setenv(envFileVarName, path)
	t.Setenv("WHATSAPP_MCP_ENABLE_MESSAGE_REVOKE", "1")
	t.Setenv("WHATSAPP_MCP_ENABLE_TEXT_SEND", "0")

	p1 := loadRuntimePolicy()
	if !p1.capabilityEnabled("WHATSAPP_MCP_ENABLE_TEXT_SEND") {
		t.Fatal("expected text send enabled from policy file")
	}
	if p1.capabilityEnabled("WHATSAPP_MCP_ENABLE_MESSAGE_REVOKE") {
		t.Fatal("expected missing key in policy file to fail closed instead of falling back to process env")
	}
	if !p1.approvalQueueEnabled() {
		t.Fatal("expected approval queue enabled from policy file")
	}
	if !p1.validBridgeAuth([]string{"Bearer " + tokenA}) {
		t.Fatal("expected tokenA accepted")
	}

	// Update file on disk and confirm immediate live reload.
	if err := os.WriteFile(path, []byte(""+
		"WHATSAPP_MCP_BRIDGE_TOKEN="+tokenB+"\n"+
		"WHATSAPP_MCP_ENABLE_TEXT_SEND=0\n"+
		"WHATSAPP_MCP_ALLOWED_RECIPIENTS=\n"), 0o600); err != nil {
		t.Fatalf("rewrite policy file: %v", err)
	}
	p2 := loadRuntimePolicy()
	if p2.capabilityEnabled("WHATSAPP_MCP_ENABLE_TEXT_SEND") {
		t.Fatal("expected text send disabled immediately after rewrite")
	}
	if p2.recipientAllowed("15551234567@s.whatsapp.net") {
		t.Fatal("expected recipient disallowed after rewrite")
	}
	if p2.validBridgeAuth([]string{"Bearer " + tokenA}) || !p2.validBridgeAuth([]string{"Bearer " + tokenB}) {
		t.Fatal("expected rotated tokenB accepted and tokenA rejected")
	}
}

func TestRuntimePolicyFailsClosedOnUnsafeEnvFile(t *testing.T) {
	token := strings.Repeat("c", 64)
	validBody := "WHATSAPP_MCP_BRIDGE_TOKEN=" + token + "\nWHATSAPP_MCP_ENABLE_TEXT_SEND=1\nWHATSAPP_MCP_ALLOWED_RECIPIENTS=15551234567@s.whatsapp.net\n"

	// 1. Relative path
	t.Run("relative path", func(t *testing.T) {
		t.Setenv(envFileVarName, "relative/bridge.env")
		p := loadRuntimePolicy()
		if p.capabilityEnabled("WHATSAPP_MCP_ENABLE_TEXT_SEND") || p.validBridgeAuth([]string{"Bearer " + token}) {
			t.Fatal("relative env file must fail closed")
		}
	})

	// 2. Group/world readable permissions
	t.Run("world readable", func(t *testing.T) {
		path := writeTempPolicyFile(t, validBody, 0o644)
		t.Setenv(envFileVarName, path)
		p := loadRuntimePolicy()
		if p.capabilityEnabled("WHATSAPP_MCP_ENABLE_TEXT_SEND") || p.validBridgeAuth([]string{"Bearer " + token}) {
			t.Fatal("0644 env file must fail closed")
		}
	})

	// 3. Symlink rejected
	t.Run("symlink", func(t *testing.T) {
		target := writeTempPolicyFile(t, validBody, 0o600)
		link := filepath.Join(t.TempDir(), "link.env")
		if err := os.Symlink(target, link); err != nil {
			t.Fatalf("symlink: %v", err)
		}
		t.Setenv(envFileVarName, link)
		p := loadRuntimePolicy()
		if p.capabilityEnabled("WHATSAPP_MCP_ENABLE_TEXT_SEND") {
			t.Fatal("symlink env file must fail closed")
		}
	})

	// 4. Malformed line rejected
	t.Run("malformed line", func(t *testing.T) {
		path := writeTempPolicyFile(t, validBody+"NOT_A_VALID_LINE\n", 0o600)
		t.Setenv(envFileVarName, path)
		p := loadRuntimePolicy()
		if p.capabilityEnabled("WHATSAPP_MCP_ENABLE_TEXT_SEND") {
			t.Fatal("malformed env file must fail closed")
		}
	})

	// 5. Oversized file rejected
	t.Run("oversized", func(t *testing.T) {
		path := writeTempPolicyFile(t, "# "+strings.Repeat("x", maxPolicyEnvBytes+10)+"\n"+validBody, 0o600)
		t.Setenv(envFileVarName, path)
		p := loadRuntimePolicy()
		if p.capabilityEnabled("WHATSAPP_MCP_ENABLE_TEXT_SEND") {
			t.Fatal("oversized env file must fail closed")
		}
	})
}
