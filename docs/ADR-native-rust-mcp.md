# ADR: Native Go + Rust MCP with No Python Runtime

- **Status:** Accepted — native Go + Rust is the default path; Python is retired reference only
- **Date:** 2026-12-28
- **Decision owner:** User-approved migration

## Context

The MCP server used to be Python (`whatsapp-mcp-server/`) and the WhatsApp bridge is Go
(`whatsapp-bridge/`). The accepted native deployment is the Go bridge plus the Rust stdio
MCP server in `whatsapp-mcp-rs/`, with no Python runtime required for default setup, build,
install, CI, or container operation. The Go bridge remains the sole WhatsApp connector,
SQLite writer, and loopback HTTP owner. The Python source is retained only as retired
reference and historical fixture source; it is not the default stdio entrypoint or a
default dependency.

`whatsapp-mcp-rs/contracts.json` captures the exact current MCP discovery baseline from a
one-time reference harness under a temporary directory. The harness used a synthetic
environment with `WHATSAPP_*` variables cleared, an empty absolute temporary store, and
only discovery requests (no tool calls). It verified 26 distinct tools and matching schemas
across a second independent discovery, using aliases and `exclude_none`.

## Decision

1. Keep `whatsapp-bridge/` unchanged in protocol ownership and behavior.
2. Build the replacement stdio MCP server in Rust using `rmcp`, opening the message store
   read-only and never writing to app data or bridging credentials.
3. Preserve the captured MCP contract: all 26 tools with equivalent input/output schemas,
   annotations, descriptions, resources, resource templates, prompts, and server
   instructions. Safety, permission, bounds, sanitization, and fail-closed behavior must
   match or exceed the current server.
4. Do not claim performance parity or improvement from the Python baseline. The synthetic
   latest-global baseline measurements are **100k rows: 236.51 ms** and **1M rows:
   2343.16 ms**; these are baseline observations, not Rust metrics.
5. Keep performance claims evidence-based. The synthetic baseline numbers above remain
   historical baseline observations, not measured Rust metrics; do not claim parity or an
   improvement without equivalent synthetic Rust benchmark results. Contract parity and
   safety/security checks remain required, and the native server is backed by frozen
   read-parity fixtures and synthetic contract tests rather than live account checks.
6. Make the native Rust server and `whatsapp-fts` the default binaries. `install.sh`
   (including `--no-pair`), the native Docker Compose service, and routine CI/test setup
   use locked Go and Cargo builds, install all four native binaries (`whatsapp-bridge`,
   `whatsapp-ops`, `whatsapp-mcp-server`, `whatsapp-fts`), and require no Python, `uv`, or
   virtual environment. `whatsapp-fts` manages only an explicit private derived FTS5
   index, never writes `messages.db`, rejects aliased/symlinked/hardlinked or insecure
   paths and invalid/orphan sidecars, and never deletes unknown files or source stores.

## Rollback

The native Go + Rust path is the default; the retired Python source is not part of the
default setup, CI, or runtime. Keep the previous verified native Go bridge and Rust MCP
server builds plus captured contracts and `Cargo.lock` available so the stdio entrypoint
or binaries can be reverted without touching `messages.db`, `whatsapp.db`, bridge
credentials, or Go-owned state. Stop both processes before replacing binaries or copying
data, and preserve the data directory, unknown files, additive tables, media, legacy
checkout files, and any legacy virtual environment files. Older native binaries ignore
additive tables they do not know; keep those tables and reconcile delivery state before
keyed retries. Rollback requires no Python runtime and no data migration; for linked-
device session-store rollback, use fresh copies of pre-upgrade snapshots as documented in
the README.

## Consequences

The default deployment requires no Python runtime while retaining Go-owned WhatsApp
connectivity and the existing SQLite compatibility surface. The Rust server remains
contract-driven and read-only against `messages.db`, with no live WhatsApp tests or real
store access in routine verification; its derived FTS index is separate and explicit.
Native installation, Docker packaging, and routine checks require Go and Rust/Cargo with
locked builds, not a Python virtual environment or Python packages. Python source remains
available only as historical reference or fixture source.
