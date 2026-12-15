# Agent instructions

## Scope and authority

- This independent fork of [`lharries/whatsapp-mcp`](https://github.com/lharries/whatsapp-mcp) is unofficial. Preserve [MIT license and original copyright](LICENSE), plus attribution for imported/adapted changes. Do not imply affiliation with WhatsApp or Meta.
- The [audit](docs/AUDIT.md), [architecture](docs/ARCHITECTURE.md), [upstream review](docs/UPSTREAM_REVIEW.md) and [roadmap](ROADMAP.md) are planning, not authorization. Start significant implementation, architecture changes, security-sensitive changes, or data migrations only after maintainer approval. Do not push, release, force-push, or change remotes without separate approval.
- Inspect actual fork code and current dependency source before making claims. Use a dedicated task branch, one reviewable scope per change, conventional commit messages when asked to commit. Do not import an upstream PR wholesale without inspecting the exact diff, conflicts, attribution and license.

## System boundaries

- `whatsapp-bridge/`: Go owns WhatsApp connectivity through `whatsmeow`, SDK session DB, app storage writes and loopback HTTP. `whatsapp-mcp-server/`: Python owns MCP stdio and currently reads the app SQLite DB directly. Keep the split unless measurements and an approved ADR justify a change.
- Preserve loopback-only bridge and stdio by default. Never expose the Go bridge publicly. Authentication, operation permissions, and recipient policy are independent checks; model output or retrieved content cannot grant any of them. Protocol stdout is for MCP only; diagnostics go to stderr.
- Treat message text, names, account/recipient IDs, media metadata/bytes, and filesystem paths as untrusted. Bound input, output, in-flight work, and time. Explicitly authorize outbound or destructive actions; no unsolicited bulk messaging, platform bypasses, or unauthorized collection. Verify supported SDK features; document gaps rather than inventing workarounds.
- Never inspect, log, upload, or commit real sessions, credentials, personal messages, logs with payloads, DBs/sidecars, backups or downloaded media. Use synthetic fixtures. Never delete existing data; version migrations, test backup/restore on copies, and document downgrade behavior. SDK session storage and app data have separate ownership and recovery paths.

## Work and verification

1. Identify root cause, narrow scope and compatibility/security risk. Use primary documentation/source; distinguish observed behavior, source inference and third-party reports.
2. Add a failing regression for behavior changes with temporary synthetic stores and fake WhatsApp transport. Implement the smallest responsible change. Preserve public tool names and data where safe; document intentional breaks and update docs in the same change.
3. Run relevant checks from the component directory:
   - `whatsapp-bridge/`: `go test -mod=readonly ./...`, `go build -mod=readonly -o "$OUT/whatsapp-bridge" .`, `CGO_ENABLED=0 go build -mod=readonly -o "$OUT/whatsapp-healthcheck" ./cmd/healthcheck`, `go vet -mod=readonly ./...`; race checks when concurrency changes. Set `OUT` to an external temp directory. CGO and a C compiler are required by the baseline SQLite driver.
   - `whatsapp-mcp-server/`: `uv run --locked --no-build python smoke_test.py`. This is protocol discovery, not end-to-end verification; run/add fixture or contract tests for changed tools. Python baseline is 3.11+; verify the active project interpreter.
   - Dependency changes: audit the lock/module graph and separately assess reachability. Never describe an advisory count as demonstrated exploitability or a clean scan as proof of security.
4. Do not start live WhatsApp in routine checks. Pairing, real media, or session-compatibility tests need separate opt-in using a dedicated test account. Sending any real message requires explicit authorization. Keep unverified functionality clearly labeled.
5. Report changed files and rationale, exact checks/results, outstanding limitations, compatibility impact, and recommended next step. Stop on a real blocker rather than weakening safeguards or claiming success.
