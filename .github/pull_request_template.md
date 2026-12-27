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

- [ ] Go build and vet from `whatsapp-bridge/` (`go build -mod=readonly ./...`,
      `go vet -mod=readonly ./...`).
- [ ] Rust build and embedded unit tests from `whatsapp-mcp-rs/`
      (`cargo build --locked --bins`, `cargo test --locked --lib --bins`).
- [ ] Dependency audits run against current advisory data, with any reviewed
      exceptions recorded.
- [ ] New behavior has a failing-before embedded regression or an equivalent
      synthetic fixture check.

## Compatibility and rollback

Describe migration, downgrade, and rollback behavior. If no migration is
involved, say so.

## Security and data handling

- [ ] Tests or checks use synthetic fixtures and a fake WhatsApp transport
      where applicable.
- [ ] No real session or message databases, sidecars, credentials, tokens, QR
      codes, message exports, media, or logs with payloads are included.
- [ ] The bridge remains loopback-only; no public listener, auth fallback, or
      media path is re-enabled.
- [ ] No real WhatsApp session or message was used without separate approval.

## Limitations

List unverified behavior, unsupported platforms, and remaining follow-up work.
