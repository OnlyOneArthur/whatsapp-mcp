# Pull request

## Summary

Describe the problem and the reason for this change.

## Scope

- [ ] One reviewable change, with related docs updated in the same pull request.
- [ ] Public tool names and stored data are preserved, or the intentional break
      is documented.

## Verification

List exact commands and results. Run the checks that apply; state which were not
run.

```bash
git diff --check
```

- [ ] Go tests, vet, race checks, and build from `whatsapp-bridge/`.
- [ ] `uv lock --check --offline` and the locked Python smoke or contract tests
      from `whatsapp-mcp-server/`.
- [ ] Dependency audits run against current advisory data, with any reviewed
      exceptions recorded.
- [ ] New behavior has a failing-before regression or an equivalent fixture
      check.

## Compatibility and rollback

Describe migration, downgrade, and rollback behavior. If no migration is
involved, say so.

## Security and data handling

- [ ] Tests use synthetic fixtures and a fake WhatsApp transport.
- [ ] No real session or message databases, sidecars, credentials, tokens, QR
      codes, message exports, media, or logs with payloads are included.
- [ ] The bridge remains loopback-only; no public listener, auth fallback, or
      media path is re-enabled.
- [ ] No real WhatsApp session or message was used without separate approval.

## Limitations

List unverified behavior, unsupported platforms, and remaining follow-up work.
