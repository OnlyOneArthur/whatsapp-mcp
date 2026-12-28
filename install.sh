#!/usr/bin/env bash
set -euo pipefail

usage() {
  cat <<'EOF'
Usage: ./install.sh [--no-pair]

Build and install whatsapp-bridge, whatsapp-ops, whatsapp-mcp-server,
whatsapp-fts, and whatsapp-agent into user-local directories so the installed
binaries keep working even if this repository checkout is removed later.

The Go bridge and operator CLI are built from whatsapp-bridge; the native MCP
server, FTS helper, and isolated WhatsApp reply runner are built from
whatsapp-mcp-rs.

In an interactive terminal, prompts to pair a WhatsApp account now and enable
the background systemd --user service, then prints the MCP client JSON config.
Pass --no-pair to skip the interactive pairing prompt.

Optional environment overrides (must be absolute paths):
  WHATSAPP_MCP_BIN_DIR      Install binaries/command (default: $HOME/.local/bin)
  WHATSAPP_MCP_VENV_DIR     Legacy virtualenv, left untouched (default: $HOME/.local/lib/whatsapp-mcp/venv)
  WHATSAPP_MCP_DATA_DIR     Private data directory   (default: $HOME/.local/share/whatsapp-mcp)
  WHATSAPP_MCP_CONFIG_DIR   Bridge env directory     (default: $HOME/.config/whatsapp-mcp)
  WHATSAPP_MCP_SYSTEMD_DIR  systemd user unit dir    (default: $HOME/.config/systemd/user)
EOF
}

die() {
  printf 'install.sh: %s\n' "$*" >&2
  exit 1
}

SKIP_PAIR=0
while [[ $# -gt 0 ]]; do
  case "$1" in
    -h|--help)
      usage
      exit 0
      ;;
    --no-pair)
      SKIP_PAIR=1
      shift
      ;;
    *)
      usage >&2
      exit 2
      ;;
  esac
done

command -v go >/dev/null 2>&1 || die "go is required (Go 1.26+ with CGO and a C compiler)"
command -v cargo >/dev/null 2>&1 || die "cargo is required (Rust edition 2024 with a C compiler for bundled SQLite)"
[[ -n "${HOME:-}" ]] || die "HOME must be set"

BIN_DIR="${WHATSAPP_MCP_BIN_DIR:-$HOME/.local/bin}"
VENV_DIR="${WHATSAPP_MCP_VENV_DIR:-$HOME/.local/lib/whatsapp-mcp/venv}"
DATA_DIR="${WHATSAPP_MCP_DATA_DIR:-$HOME/.local/share/whatsapp-mcp}"
CONFIG_DIR="${WHATSAPP_MCP_CONFIG_DIR:-$HOME/.config/whatsapp-mcp}"
SYSTEMD_DIR="${WHATSAPP_MCP_SYSTEMD_DIR:-$HOME/.config/systemd/user}"

for pair in \
  "WHATSAPP_MCP_BIN_DIR:$BIN_DIR" \
  "WHATSAPP_MCP_VENV_DIR:$VENV_DIR" \
  "WHATSAPP_MCP_DATA_DIR:$DATA_DIR" \
  "WHATSAPP_MCP_CONFIG_DIR:$CONFIG_DIR" \
  "WHATSAPP_MCP_SYSTEMD_DIR:$SYSTEMD_DIR"; do
  name="${pair%%:*}"
  value="${pair#*:}"
  [[ "$value" == /* ]] || die "$name must be an absolute path"
  [[ "$value" != *$'\n'* && "$value" != *$'\r'* ]] || die "$name must not contain newlines"
done

# VENV_DIR is retained only for validation compatibility with existing installs;
# the legacy virtualenv is never created, modified, or removed by this script.
norm_venv="${VENV_DIR%/}"
norm_data="${DATA_DIR%/}"
[[ -n "$norm_venv" ]] || die "WHATSAPP_MCP_VENV_DIR must not be /"
[[ -n "$norm_data" ]] || die "WHATSAPP_MCP_DATA_DIR must not be /"
if [[ "$norm_venv" == "$norm_data" || "$norm_venv" == "$norm_data"/* || "$norm_data" == "$norm_venv"/* ]]; then
  die "WHATSAPP_MCP_VENV_DIR and WHATSAPP_MCP_DATA_DIR must not overlap"
fi

REPO_ROOT="$(CDPATH='' cd -- "$(dirname -- "$0")" && pwd)"
TMP_DIR="$(mktemp -d -p "$HOME" whatsapp-mcp-install.XXXXXX)"
trap 'rm -rf "$TMP_DIR"' EXIT

(
  cd "$REPO_ROOT/whatsapp-bridge"
  CGO_ENABLED=1 go build -mod=readonly -trimpath -ldflags="-s -w" \
    -o "$TMP_DIR/whatsapp-bridge" .
  CGO_ENABLED=1 go build -mod=readonly -trimpath -ldflags="-s -w" \
    -o "$TMP_DIR/whatsapp-ops" ./cmd/whatsapp-ops
)

mkdir -p "$TMP_DIR/cargo-target" "$TMP_DIR/tmp"
(
  cd "$REPO_ROOT/whatsapp-mcp-rs"
  TMPDIR="$TMP_DIR/tmp" cargo build --locked --release --bins \
    --target-dir "$TMP_DIR/cargo-target"
)
[[ -x "$TMP_DIR/cargo-target/release/whatsapp-mcp-server" ]] \
  || die "missing built whatsapp-mcp-server"
[[ -x "$TMP_DIR/cargo-target/release/whatsapp-fts" ]] \
  || die "missing built whatsapp-fts"
[[ -x "$TMP_DIR/cargo-target/release/whatsapp-agent" ]] \
  || die "missing built whatsapp-agent"

mkdir -p "$BIN_DIR"
if [[ ! -d "$DATA_DIR" ]]; then
  install -d -m 0700 "$DATA_DIR"
fi
install -m 0700 "$TMP_DIR/whatsapp-bridge" "$BIN_DIR/whatsapp-bridge"
install -m 0700 "$TMP_DIR/whatsapp-ops" "$BIN_DIR/whatsapp-ops"

install_native_command() {
  local source="$1" destination="$2"
  if [[ -d "$destination" && ! -L "$destination" ]]; then
    die "install destination is a directory: $destination"
  fi
  if [[ -L "$destination" ]]; then
    rm -f -- "$destination"
  fi
  install -m 0700 "$source" "$destination"
}

install_native_command "$TMP_DIR/cargo-target/release/whatsapp-mcp-server" "$BIN_DIR/whatsapp-mcp-server"
install_native_command "$TMP_DIR/cargo-target/release/whatsapp-fts" "$BIN_DIR/whatsapp-fts"
install_native_command "$TMP_DIR/cargo-target/release/whatsapp-agent" "$BIN_DIR/whatsapp-agent"

format_systemd_path() {
  local path="$1"
  path="${path//%/%%}"
  if [[ "$path" == *" "* || "$path" == *$'\t'* || "$path" == *'"'* || "$path" == *\\* ]]; then
    path="${path//\\/\\\\}"
    path="${path//\"/\\\"}"
    printf '"%s"' "$path"
  else
    printf '%s' "$path"
  fi
}

write_systemd_unit() {
  local unit_src="$REPO_ROOT/systemd/whatsapp-bridge.service"
  local unit_dst="$SYSTEMD_DIR/whatsapp-bridge.service"
  local line
  mkdir -p "$SYSTEMD_DIR"
  if [[ "$BIN_DIR" == "$HOME/.local/bin" && "$CONFIG_DIR" == "$HOME/.config/whatsapp-mcp" && "$DATA_DIR" == "$HOME/.local/share/whatsapp-mcp" ]]; then
    install -m 0644 "$unit_src" "$unit_dst"
    return
  fi
  : > "$TMP_DIR/whatsapp-bridge.service"
  while IFS= read -r line || [[ -n "$line" ]]; do
    case "$line" in
      ExecStart=*)
        printf 'ExecStart=%s\n' "$(format_systemd_path "$BIN_DIR/whatsapp-bridge")" >> "$TMP_DIR/whatsapp-bridge.service"
        ;;
      Environment=WHATSAPP_MCP_ENV_FILE=*)
        printf 'Environment=%s\n' "$(format_systemd_path "WHATSAPP_MCP_ENV_FILE=$CONFIG_DIR/bridge.env")" >> "$TMP_DIR/whatsapp-bridge.service"
        ;;
      EnvironmentFile=*)
        printf 'EnvironmentFile=%s\n' "$(format_systemd_path "$CONFIG_DIR/bridge.env")" >> "$TMP_DIR/whatsapp-bridge.service"
        ;;
      WorkingDirectory=*)
        printf 'WorkingDirectory=%s\n' "$(format_systemd_path "$DATA_DIR")" >> "$TMP_DIR/whatsapp-bridge.service"
        ;;
      *)
        printf '%s\n' "$line" >> "$TMP_DIR/whatsapp-bridge.service"
        ;;
    esac
  done < "$unit_src"
  install -m 0644 "$TMP_DIR/whatsapp-bridge.service" "$unit_dst"
}

if [[ "$SKIP_PAIR" -eq 0 && -t 0 && -t 1 ]]; then
  printf '\nPair a WhatsApp account now and enable the background service? [y/N] '
  read -r pair_answer || pair_answer=""
  if [[ "$pair_answer" =~ ^[Yy]([Ee][Ss])?$ ]]; then
    has_systemd_user=0
    if command -v systemctl >/dev/null 2>&1 && systemctl --user show-environment >/dev/null 2>&1; then
      has_systemd_user=1
      systemctl --user stop whatsapp-bridge.service >/dev/null 2>&1 || true
    fi

    printf '\nStarting interactive WhatsApp pairing (Ctrl+C to cancel)...\n'
    if ! WHATSAPP_MCP_DATA_DIR="$DATA_DIR" "$BIN_DIR/whatsapp-bridge" --pair-only; then
      die "pairing did not complete; background service was not enabled"
    fi

    if [[ ! -d "$CONFIG_DIR" ]]; then
      install -d -m 0700 "$CONFIG_DIR"
    fi
    if [[ ! -f "$CONFIG_DIR/bridge.env" ]]; then
      (
        umask 077
        printf 'WHATSAPP_MCP_DATA_DIR=%s\n' "$DATA_DIR" > "$CONFIG_DIR/bridge.env"
      )
    fi

    write_systemd_unit
    if [[ "$has_systemd_user" -eq 1 ]]; then
      systemctl --user daemon-reload
      systemctl --user enable --now whatsapp-bridge.service
      printf '\nBackground service enabled and started: whatsapp-bridge.service\n'
      printf 'Check status: systemctl --user status whatsapp-bridge.service\n'
      printf 'View logs:    journalctl --user -u whatsapp-bridge.service -f\n'
    else
      printf '\nSession paired. systemd --user is unavailable in this session; unit saved to:\n  %s\n' \
        "$SYSTEMD_DIR/whatsapp-bridge.service"
      printf 'Start the bridge manually with:\n  WHATSAPP_MCP_DATA_DIR=%q %q\n' \
        "$DATA_DIR" "$BIN_DIR/whatsapp-bridge"
    fi
  fi
fi

write_mcp_config() {
  local helper="$TMP_DIR/print_mcp_config.go"
  cat > "$helper" <<'EOF'
package main

import (
	"encoding/json"
	"os"
)

type serverConfig struct {
	Command string            `json:"command"`
	Env     map[string]string `json:"env"`
}

type clientConfig struct {
	MCPServers map[string]serverConfig `json:"mcpServers"`
}

func main() {
	config := clientConfig{
		MCPServers: map[string]serverConfig{
			"whatsapp": {
				Command: os.Args[1],
				Env: map[string]string{
					"WHATSAPP_MCP_DATA_DIR": os.Args[2],
					"WHATSAPP_MCP_ENV_FILE": os.Args[3],
				},
			},
		},
	}
	encoder := json.NewEncoder(os.Stdout)
	encoder.SetEscapeHTML(false)
	encoder.SetIndent("", "  ")
	if err := encoder.Encode(config); err != nil {
		os.Exit(1)
	}
}
EOF
  (
    cd "$TMP_DIR"
    go run "$helper" "$BIN_DIR/whatsapp-mcp-server" "$DATA_DIR" "$CONFIG_DIR/bridge.env"
  )
}

printf '\nInstalled:\n'
printf '  %s\n' "$BIN_DIR/whatsapp-bridge" "$BIN_DIR/whatsapp-ops" "$BIN_DIR/whatsapp-mcp-server" "$BIN_DIR/whatsapp-fts" "$BIN_DIR/whatsapp-agent"
printf 'Private data directory:\n  %s\n\n' "$DATA_DIR"
printf 'MCP client config snippet (read-only by default):\n'
write_mcp_config
