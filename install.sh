#!/usr/bin/env bash
set -euo pipefail

usage() {
  cat <<'EOF'
Usage: ./install.sh

Build and install whatsapp-bridge, whatsapp-ops, and whatsapp-mcp-server into
user-local directories so the installed binaries and MCP server keep working
even if this repository checkout is removed later.

Optional environment overrides (must be absolute paths):
  WHATSAPP_MCP_BIN_DIR   Install binaries/command (default: $HOME/.local/bin)
  WHATSAPP_MCP_VENV_DIR  Install Python runtime  (default: $HOME/.local/lib/whatsapp-mcp/venv)
  WHATSAPP_MCP_DATA_DIR  Private data directory  (default: $HOME/.local/share/whatsapp-mcp)
  WHATSAPP_MCP_PYTHON    Python version for uv   (default: 3.11)
EOF
}

die() {
  printf 'install.sh: %s\n' "$*" >&2
  exit 1
}

if [[ $# -eq 1 && ( "$1" == "-h" || "$1" == "--help" ) ]]; then
  usage
  exit 0
elif [[ $# -gt 0 ]]; then
  usage >&2
  exit 2
fi

command -v go >/dev/null 2>&1 || die "go is required (Go 1.26+ with CGO and a C compiler)"
command -v uv >/dev/null 2>&1 || die "uv is required (https://docs.astral.sh/uv/)"
[[ -n "${HOME:-}" ]] || die "HOME must be set"

BIN_DIR="${WHATSAPP_MCP_BIN_DIR:-$HOME/.local/bin}"
VENV_DIR="${WHATSAPP_MCP_VENV_DIR:-$HOME/.local/lib/whatsapp-mcp/venv}"
DATA_DIR="${WHATSAPP_MCP_DATA_DIR:-$HOME/.local/share/whatsapp-mcp}"
PYTHON_VERSION="${WHATSAPP_MCP_PYTHON:-3.11}"

for pair in \
  "WHATSAPP_MCP_BIN_DIR:$BIN_DIR" \
  "WHATSAPP_MCP_VENV_DIR:$VENV_DIR" \
  "WHATSAPP_MCP_DATA_DIR:$DATA_DIR"; do
  name="${pair%%:*}"
  value="${pair#*:}"
  [[ "$value" == /* ]] || die "$name must be an absolute path"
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

printf 'Installed:\n'
printf '  %s\n' "$BIN_DIR/whatsapp-bridge" "$BIN_DIR/whatsapp-ops" "$BIN_DIR/whatsapp-mcp-server"
printf 'Private data directory:\n  %s\n\n' "$DATA_DIR"
printf 'MCP client config snippet (read-only by default):\n'
"$VENV_DIR/bin/python" -I -c '
import json, sys
print(json.dumps({
    "mcpServers": {
        "whatsapp": {
            "command": sys.argv[1],
            "env": {"WHATSAPP_MCP_DATA_DIR": sys.argv[2]},
        }
    }
}, indent=2))
' "$BIN_DIR/whatsapp-mcp-server" "$DATA_DIR"
