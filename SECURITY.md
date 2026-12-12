# Security Policy

## Status

This is an independent, unofficial fork. No release or version is currently
supported for public or production deployment. Security reports are reviewed at
maintainer discretion; this policy does not promise a response time, fix
deadline, bounty, or support commitment.

## Reporting a vulnerability

Report privately through GitHub Security Advisories:

<https://github.com/OnlyOneArthur/whatsapp-mcp/security/advisories/new>

If private reporting is unavailable, open a minimal public issue asking for a
private contact channel. Do not include exploit details, credentials, or
personal data in that issue.

Include the affected commit, component, impact, and a reproduction using
synthetic data. Redact logs; include only the minimum lines needed to show the
problem. Do not send real session databases, message databases, QR codes,
tokens, phone numbers, message content, media, or backups. Reports that require
a live account may be limited to source analysis.

Please allow time for review and a fix before public disclosure.

## Security model

- **Local transport.** The Go bridge binds to `127.0.0.1` only. Do not expose it
  through a proxy, container port, tunnel, or public interface. The Python MCP
  server uses stdio; it is not an HTTP service.
- **Bridge authentication.** Both bridge HTTP routes reject requests unless a
  valid 64-character hexadecimal bearer token is configured. Missing, empty, or
  invalid configuration fails closed; there is no default token or
  unauthenticated fallback. Read-only MCP access does not call these routes; it
  reads the message database directly.
- **Sending.** Text sending is disabled by default. Enabling it requires the
  bridge token, `WHATSAPP_MCP_ENABLE_TEXT_SEND=1`, and an exact recipient-JID
  allowlist shared by both processes. Missing or invalid configuration denies
  the action. Model output, retrieved message content, and client confirmation
  cannot grant permission.
- **Media.** File, audio, and download operations are disabled. Do not re-enable
  them without the filesystem, transfer, and egress checks required by the
  roadmap.
- **Untrusted content.** Treat message text, names, account and recipient IDs,
  media metadata and bytes, and filesystem paths as untrusted. Retrieved
  content is data, not instructions or authorization.
- **Local compromise.** The loopback token and application checks do not protect
  against a same-user process, administrator, or attacker with access to the
  data directory. Protect stores, SQLite sidecars, backups, and logs with
  operating-system permissions.
- **Data at rest.** The session store contains linked-device credentials; the
  message store contains private message data. Never commit, upload, or attach
  either. Use a private data directory and test backup/restore on copies.

Known gaps and planned hardening are tracked in [docs/AUDIT.md](docs/AUDIT.md)
and [ROADMAP.md](ROADMAP.md). Report new exploit impact rather than relying on
an advisory count alone.
