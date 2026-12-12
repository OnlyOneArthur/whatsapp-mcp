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

### Changed

- Read-only operation is the default. Text sending is opt-in and requires a
  bridge token plus an exact recipient allowlist.
- The Go bridge binds to loopback and requires bearer authentication on both
  HTTP routes.
- File, audio, and download operations are disabled.
- Go and Python dependencies are pinned by the checked-in module and lock files.
