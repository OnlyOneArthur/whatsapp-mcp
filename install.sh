#!/usr/bin/env bash
set -euo pipefail

usage() {
  cat <<'EOF'
Usage: ./install.sh [--no-pair]

Build and install whatsapp-bridge, whatsapp-ops, and whatsapp-mcp-server into
user-local directories so the installed binaries and MCP server keep working
even if this repository checkout is removed later.

In an interactive terminal, prompts to pair a WhatsApp account now and enable
the background systemd --user service, then prints the MCP client JSON config.
Pass --no-pair to skip the interactive pairing prompt.

Optional environment overrides (must be absolute paths):
  WHATSAPP_MCP_BIN_DIR      Install binaries/command (default: $HOME/.local/bin)
  WHATSAPP_MCP_VENV_DIR     Install Python runtime   (default: $HOME/.local/lib/whatsapp-mcp/venv)
  WHATSAPP_MCP_DATA_DIR     Private data directory   (default: $HOME/.local/share/whatsapp-mcp)
  WHATSAPP_MCP_CONFIG_DIR   Bridge env directory     (default: $HOME/.config/whatsapp-mcp)
  WHATSAPP_MCP_SYSTEMD_DIR  systemd user unit dir    (default: $HOME/.config/systemd/user)
  WHATSAPP_MCP_PYTHON       Python version for uv    (default: 3.11)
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
command -v uv >/dev/null 2>&1 || die "uv is required (https://docs.astral.sh/uv/)"
[[ -n "${HOME:-}" ]] || die "HOME must be set"

BIN_DIR="${WHATSAPP_MCP_BIN_DIR:-$HOME/.local/bin}"
VENV_DIR="${WHATSAPP_MCP_VENV_DIR:-$HOME/.local/lib/whatsapp-mcp/venv}"
DATA_DIR="${WHATSAPP_MCP_DATA_DIR:-$HOME/.local/share/whatsapp-mcp}"
CONFIG_DIR="${WHATSAPP_MCP_CONFIG_DIR:-$HOME/.config/whatsapp-mcp}"
SYSTEMD_DIR="${WHATSAPP_MCP_SYSTEMD_DIR:-$HOME/.config/systemd/user}"
PYTHON_VERSION="${WHATSAPP_MCP_PYTHON:-3.11}"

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

norm_venv="${VENV_DIR%/}"
norm_data="${DATA_DIR%/}"
[[ -n "$norm_venv" ]] || die "WHATSAPP_MCP_VENV_DIR must not be /"
[[ -n "$norm_data" ]] || die "WHATSAPP_MCP_DATA_DIR must not be /"
if [[ "$norm_venv" == "$norm_data" || "$norm_venv" == "$norm_data"/* || "$norm_data" == "$norm_venv"/* ]]; then
  die "WHATSAPP_MCP_VENV_DIR and WHATSAPP_MCP_DATA_DIR must not overlap"
fi

REPO_ROOT="$(CDPATH='' cd -- "$(dirname -- "$0")" && pwd)"
TMP_DIR="$(mktemp -d)"
trap 'rm -rf "$TMP_DIR"' EXIT

(
  cd "$REPO_ROOT/whatsapp-bridge"
  CGO_ENABLED=1 go build -mod=readonly -trimpath -ldflags="-s -w" \
    -o "$TMP_DIR/whatsapp-bridge" .
  CGO_ENABLED=1 go build -mod=readonly -trimpath -ldflags="-s -w" \
    -o "$TMP_DIR/whatsapp-ops" ./cmd/whatsapp-ops
)

mkdir -p "$(dirname "$VENV_DIR")"
(
  cd "$REPO_ROOT/whatsapp-mcp-server"
  uv build --no-sources --python "$PYTHON_VERSION" --out-dir "$TMP_DIR/dist"
  UV_PROJECT_ENVIRONMENT="$VENV_DIR" uv sync --locked --no-build --python "$PYTHON_VERSION"
  uv pip install --no-deps --reinstall --python "$VENV_DIR/bin/python" "$TMP_DIR"/dist/*.whl
)

[[ -x "$VENV_DIR/bin/whatsapp-mcp-server" ]] || die "missing installed whatsapp-mcp-server entrypoint"

mkdir -p "$BIN_DIR"
if [[ ! -d "$DATA_DIR" ]]; then
  install -d -m 0700 "$DATA_DIR"
fi
install -m 0700 "$TMP_DIR/whatsapp-bridge" "$BIN_DIR/whatsapp-bridge"
install -m 0700 "$TMP_DIR/whatsapp-ops" "$BIN_DIR/whatsapp-ops"
ln -sfn "$VENV_DIR/bin/whatsapp-mcp-server" "$BIN_DIR/whatsapp-mcp-server"

write_systemd_unit() {
  local unit_src="$REPO_ROOT/docs/systemd/whatsapp-bridge.service"
  local unit_dst="$SYSTEMD_DIR/whatsapp-bridge.service"
  mkdir -p "$SYSTEMD_DIR"
  if [[ "$BIN_DIR" == "$HOME/.local/bin" && "$CONFIG_DIR" == "$HOME/.config/whatsapp-mcp" && "$DATA_DIR" == "$HOME/.local/share/whatsapp-mcp" ]]; then
    install -m 0644 "$unit_src" "$unit_dst"
    return
  fi
  "$VENV_DIR/bin/python" -I -c '
import pathlib, sys

src, dst, bin_dir, config_dir, data_dir = sys.argv[1:6]
def fmt_path(p: str) -> str:
    if any(ch in p for ch in " \t\"\\"):
        return "\"" + p.replace("\\", "\\\\").replace("\"", "\\\"") + "\""
    return p

lines = pathlib.Path(src).read_text(encoding="utf-8").splitlines()
out = []
for line in lines:
    if line.startswith("ExecStart="):
        out.append("ExecStart=" + fmt_path(bin_dir + "/whatsapp-bridge"))
    elif line.startswith("Environment=WHATSAPP_MCP_ENV_FILE="):
        out.append("Environment=" + fmt_path("WHATSAPP_MCP_ENV_FILE=" + config_dir + "/bridge.env"))
    elif line.startswith("EnvironmentFile="):
        out.append("EnvironmentFile=" + fmt_path(config_dir + "/bridge.env"))
    elif line.startswith("WorkingDirectory="):
        out.append("WorkingDirectory=" + fmt_path(data_dir))
    else:
        out.append(line)
pathlib.Path(dst).write_text("\n".join(out) + "\n", encoding="utf-8")
' "$unit_src" "$TMP_DIR/whatsapp-bridge.service" "$BIN_DIR" "$CONFIG_DIR" "$DATA_DIR"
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

printf '\nInstalled:\n'
printf '  %s\n' "$BIN_DIR/whatsapp-bridge" "$BIN_DIR/whatsapp-ops" "$BIN_DIR/whatsapp-mcp-server"
printf 'Private data directory:\n  %s\n\n' "$DATA_DIR"
printf 'MCP client config snippet (read-only by default):\n'
"$VENV_DIR/bin/python" -I -c '
import json, sys
print(json.dumps({
    "mcpServers": {
        "whatsapp": {
            "command": sys.argv[1],
            "env": {
                "WHATSAPP_MCP_DATA_DIR": sys.argv[2],
                "WHATSAPP_MCP_ENV_FILE": sys.argv[3],
            },
        }
    }
}, indent=2))
' "$BIN_DIR/whatsapp-mcp-server" "$DATA_DIR" "$CONFIG_DIR/bridge.env"
