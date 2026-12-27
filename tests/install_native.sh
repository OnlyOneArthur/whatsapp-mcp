#!/usr/bin/env bash
set -euo pipefail

fail() {
  printf 'install_native test: %s\n' "$*" >&2
  exit 1
}

SCRIPT_DIR="$(CDPATH='' cd -- "$(dirname -- "$0")" && pwd)"
REPO_ROOT="$(CDPATH='' cd -- "$SCRIPT_DIR/.." && pwd)"
INSTALL="$REPO_ROOT/install.sh"

TEST_ROOT="$(mktemp -d -p "$HOME" install-native-test.XXXXXX)"
mkdir -p "$TEST_ROOT/tmp" "$TEST_ROOT/go-cache" "$TEST_ROOT/go-modcache" "$TEST_ROOT/cargo-home"

bash -n "$INSTALL"

# Exercise the systemd path formatter directly in isolation; never source the
# full installer or invoke pairing/service code here.
systemd_formatter="$TEST_ROOT/format_systemd_path.sh"
sed -n '/^format_systemd_path() {/,/^}/p' "$INSTALL" > "$systemd_formatter"
[[ -s "$systemd_formatter" ]] || fail "could not extract format_systemd_path"
check_systemd_format() {
  local input="$1" expected="$2" actual
  actual="$(. "$systemd_formatter"; format_systemd_path "$input")"
  [[ "$actual" == "$expected" ]] || fail \
    "format_systemd_path mismatch for $(printf '%q' "$input"): got $(printf '%q' "$actual"), expected $(printf '%q' "$expected")"
}
check_systemd_format '/plain/path' '/plain/path'
check_systemd_format '/a b' '"/a b"'
check_systemd_format '/a"b' '"/a\"b"'
check_systemd_format '/a\b' '"/a\\b"'
check_systemd_format '/50%/x' '/50%%/x'
check_systemd_format '/a b "q" \ 100%' '"/a b \"q\" \\ 100%%"'
check_systemd_format $'/a\tb' $'"/a\tb"'

help_out="$("$INSTALL" --help)"
[[ "$help_out" == *"whatsapp-fts"* ]] || fail "install.sh help does not mention native whatsapp-fts"
[[ "$help_out" == *"--no-pair"* ]] || fail "install.sh help does not preserve --no-pair"
[[ "$help_out" != *"WHATSAPP_MCP_PYTHON"* ]] || fail "install.sh help still advertises Python/uv"

# Use a special-character HOME with no path overrides. This exercises the
# default directory layout and the JSON escaping of those default paths.
TEST_HOME="$TEST_ROOT/home \"quoted\" \\ path"
BIN_DIR="$TEST_HOME/.local/bin"
VENV_DIR="$TEST_HOME/.local/lib/whatsapp-mcp/venv"
DATA_DIR="$TEST_HOME/.local/share/whatsapp-mcp"
CONFIG_DIR="$TEST_HOME/.config/whatsapp-mcp"
SYSTEMD_DIR="$TEST_HOME/.config/systemd/user"
mkdir -p -- "$BIN_DIR" "$VENV_DIR/bin"

legacy_target="$VENV_DIR/bin/whatsapp-mcp-server"
legacy_marker="$VENV_DIR/legacy-sentinel"
printf 'legacy python server marker\n' > "$legacy_target"
printf 'legacy venv sentinel\n' > "$legacy_marker"
chmod 0700 "$legacy_target" "$legacy_marker"
ln -s "$legacy_target" "$BIN_DIR/whatsapp-mcp-server"

legacy_stat_before="$(stat -c '%F|%a|%s|%i' "$legacy_target")"
legacy_sum_before="$(sha256sum "$legacy_target" | awk '{print $1}')"
marker_stat_before="$(stat -c '%F|%a|%s|%i' "$legacy_marker")"
marker_sum_before="$(sha256sum "$legacy_marker" | awk '{print $1}')"

install_out="$TEST_ROOT/install.out"
install_err="$TEST_ROOT/install.err"
if ! env HOME="$TEST_HOME" TMPDIR="$TEST_ROOT/tmp" \
    GOCACHE="$TEST_ROOT/go-cache" GOMODCACHE="$TEST_ROOT/go-modcache" \
    CARGO_HOME="$TEST_ROOT/cargo-home" \
    "$INSTALL" --no-pair >"$install_out" 2>"$install_err"; then
  cat "$install_err" >&2
  cat "$install_out" >&2
  fail "install.sh --no-pair failed in isolated HOME"
fi

for command in whatsapp-bridge whatsapp-ops whatsapp-mcp-server whatsapp-fts; do
  [[ -x "$BIN_DIR/$command" ]] || fail "missing installed command: $BIN_DIR/$command"
done
[[ -f "$BIN_DIR/whatsapp-mcp-server" && ! -L "$BIN_DIR/whatsapp-mcp-server" ]] \
  || fail "whatsapp-mcp-server is not a regular installed native file"
[[ "$(head -c 4 -- "$BIN_DIR/whatsapp-mcp-server")" == $'\177ELF' ]] \
  || fail "installed whatsapp-mcp-server is not a native ELF binary"
[[ "$(head -c 4 -- "$BIN_DIR/whatsapp-fts")" == $'\177ELF' ]] \
  || fail "installed whatsapp-fts is not a native ELF binary"

[[ -f "$legacy_target" ]] || fail "legacy venv command was removed"
[[ "$(stat -c '%F|%a|%s|%i' "$legacy_target")" == "$legacy_stat_before" ]] \
  || fail "legacy venv command metadata changed"
[[ "$(sha256sum "$legacy_target" | awk '{print $1}')" == "$legacy_sum_before" ]] \
  || fail "legacy venv command content changed"
[[ -f "$legacy_marker" ]] || fail "legacy venv sentinel was removed"
[[ "$(stat -c '%F|%a|%s|%i' "$legacy_marker")" == "$marker_stat_before" ]] \
  || fail "legacy venv sentinel metadata changed"
[[ "$(sha256sum "$legacy_marker" | awk '{print $1}')" == "$marker_sum_before" ]] \
  || fail "legacy venv sentinel content changed"

[[ -d "$DATA_DIR" ]] || fail "default data directory was not created"
[[ "$(stat -c '%a' "$DATA_DIR")" == "700" ]] || fail "default data directory is not 0700"
[[ ! -e "$CONFIG_DIR/bridge.env" ]] || fail "--no-pair created bridge.env"
[[ ! -e "$CONFIG_DIR" ]] || fail "--no-pair unexpectedly created the config directory"
[[ ! -e "$SYSTEMD_DIR" ]] || fail "--no-pair unexpectedly created the systemd directory"
! grep -q "Background service enabled" "$install_out" \
  || fail "--no-pair unexpectedly enabled a background service"

fts_help="$("$BIN_DIR/whatsapp-fts" --help)"
[[ "$fts_help" == *"Manage the opt-in local FTS5 index"* ]] \
  || fail "installed whatsapp-fts --help output is unexpected"

discovery_in="$TEST_ROOT/discovery.in"
discovery_out="$TEST_ROOT/discovery.out"
discovery_err="$TEST_ROOT/discovery.err"
cat > "$discovery_in" <<'EOF'
{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-11-25","capabilities":{},"clientInfo":{"name":"install-native-test","version":"1"}}}
{"jsonrpc":"2.0","method":"notifications/initialized"}
{"jsonrpc":"2.0","id":2,"method":"tools/list","params":{}}
EOF
if ! env HOME="$TEST_HOME" WHATSAPP_MCP_DATA_DIR="$DATA_DIR" \
    WHATSAPP_MCP_ENV_FILE="$CONFIG_DIR/bridge.env" \
    timeout 15 "$BIN_DIR/whatsapp-mcp-server" \
    <"$discovery_in" >"$discovery_out" 2>"$discovery_err"; then
  cat "$discovery_err" >&2
  cat "$discovery_out" >&2
  fail "installed whatsapp-mcp-server discovery failed"
fi
grep -q '"serverInfo"' "$discovery_out" || fail "initialize response missing serverInfo"
grep -q '"whatsapp-mcp-server"' "$discovery_out" || fail "initialize response missing native server name"
grep -q '"list_chats"' "$discovery_out" || fail "tools/list response missing list_chats"
grep -q '"list_unread_chats"' "$discovery_out" || fail "tools/list response missing list_unread_chats"

# Extract the printed snippet and parse it with a temporary stdlib-only Go
# helper, so paths containing spaces, quotes and backslashes are tested.
config_json="$TEST_ROOT/config.json"
awk 'found { print } /^MCP client config snippet \(read-only by default\):$/ { found = 1 }' \
  "$install_out" > "$config_json"
[[ -s "$config_json" ]] || fail "MCP client config snippet was not printed"

cat > "$TEST_ROOT/check_config.go" <<'EOF'
package main

import (
	"encoding/json"
	"fmt"
	"os"
)

type config struct {
	MCPServers map[string]struct {
		Command string            `json:"command"`
		Env     map[string]string `json:"env"`
	} `json:"mcpServers"`
}

func main() {
	data, err := os.ReadFile(os.Args[1])
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	var got config
	if err := json.Unmarshal(data, &got); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	server, ok := got.MCPServers["whatsapp"]
	if !ok {
		fmt.Fprintln(os.Stderr, "missing whatsapp server entry")
		os.Exit(1)
	}
	if server.Command != os.Args[2] {
		fmt.Fprintf(os.Stderr, "command mismatch: %q != %q\n", server.Command, os.Args[2])
		os.Exit(1)
	}
	if server.Env["WHATSAPP_MCP_DATA_DIR"] != os.Args[3] {
		fmt.Fprintf(os.Stderr, "data dir mismatch: %q != %q\n", server.Env["WHATSAPP_MCP_DATA_DIR"], os.Args[3])
		os.Exit(1)
	}
	if server.Env["WHATSAPP_MCP_ENV_FILE"] != os.Args[4] {
		fmt.Fprintf(os.Stderr, "env file mismatch: %q != %q\n", server.Env["WHATSAPP_MCP_ENV_FILE"], os.Args[4])
		os.Exit(1)
	}
}
EOF
(
  cd "$TEST_ROOT"
  go run check_config.go "$config_json" \
    "$BIN_DIR/whatsapp-mcp-server" \
    "$DATA_DIR" \
    "$CONFIG_DIR/bridge.env"
)

INVALID_HOME="$TEST_ROOT/invalid-home"
mkdir -p -- "$INVALID_HOME"
expect_invalid() {
  local name="$1" pattern="$2"
  shift 2
  local out="$TEST_ROOT/invalid-$name.out"
  if env HOME="$INVALID_HOME" "$@" "$INSTALL" --no-pair >"$out" 2>&1; then
    fail "invalid case unexpectedly succeeded: $name"
  fi
  grep -q "$pattern" "$out" || {
    cat "$out" >&2
    fail "invalid case did not report expected error: $name"
  }
}

expect_invalid relative-bin "must be an absolute path" WHATSAPP_MCP_BIN_DIR=relative/bin
expect_invalid relative-data "must be an absolute path" WHATSAPP_MCP_DATA_DIR=relative/data
expect_invalid newline-config "must not contain newlines" WHATSAPP_MCP_CONFIG_DIR=$'/tmp/a\nb'
expect_invalid root-venv "WHATSAPP_MCP_VENV_DIR must not be /" WHATSAPP_MCP_VENV_DIR=/
expect_invalid overlap "must not overlap" \
  WHATSAPP_MCP_VENV_DIR="$INVALID_HOME/shared" \
  WHATSAPP_MCP_DATA_DIR="$INVALID_HOME/shared/data"

printf 'install_native test: PASS\n'
