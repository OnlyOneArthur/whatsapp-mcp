# Changelog

Notable changes to this unofficial fork. Entries describe repository state, not
a release schedule or support commitment. This project is not affiliated with
WhatsApp or Meta.

## Unreleased

### Added

- Contributor and security policies, environment example, and issue and
  pull-request templates.
- Synthetic fixture coverage for storage, migration, authentication, and
  transport policy.
- Environment-based data directory selection and documented backup/restore and
  rollback paths.
- Typed output schemas and structured results for all 12 stdio tools. Legacy
  text blocks remain available.
- `list_messages` accepts an exact message type filter.
- Selected bridge lifecycle events emit redacted JSON on stderr.

### Changed

- Read-only operation is the default. Text sending is opt-in and requires a
  bridge token plus an exact recipient allowlist.
- The Go bridge binds to loopback and requires bearer authentication on both
  HTTP routes.
- File, audio, and download operations are disabled.
- Message reads use deterministic ordering, UTC date filters, and batched
  sender-name lookups. Duplicate message IDs require a chat JID for
  unambiguous context lookup.
- The bridge prints the QR code only to interactive stdout and limits the
  scan wait to three minutes after the connection call returns.
- `list_messages` batches neighbouring-context reads per page, with a preflight
  cap and per-target fallback above it. The read connection runs in autocommit,
  so a page cannot pin a bridge writer during the read.
- The 64 KiB tool-result budget counts both legacy and structured content.
  Requests that no longer fit can use smaller pages or less context.
- Go and Python dependencies are pinned by the checked-in module and lock files.
