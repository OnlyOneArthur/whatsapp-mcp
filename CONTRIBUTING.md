# Contributing

This is an independent, unofficial fork of
[`lharries/whatsapp-mcp`](https://github.com/lharries/whatsapp-mcp). It is not
affiliated with WhatsApp or Meta. Contributions are reviewed at maintainer
discretion; this guide does not promise support, response times, release dates,
or platform support.

Read [README.md](README.md), [SECURITY.md](SECURITY.md), and
[docs/ARCHITECTURE.md](docs/ARCHITECTURE.md) before changing behavior. For
substantial, security-sensitive, or data-model changes, agree on scope before
implementation.

## Setup

Install from a checkout; there is no published package or installer. Use the
checked-in `go.mod`, `go.sum`, `pyproject.toml`, and `uv.lock` rather than
substituting newer dependencies.

```bash
git clone https://github.com/OnlyOneArthur/whatsapp-mcp.git
cd whatsapp-mcp
```

Prerequisites are the Go version declared in `whatsapp-bridge/go.mod`, CGO with
a C compiler, Python 3.11 or newer, and `uv`. Do not use a substitute toolchain
for a compatibility claim without recording it.

## Checks

Run the component checks that apply to your change and include the exact
commands and results in the pull request. `v0.1.0` CI verifies Linux amd64
only; macOS and Windows are out of scope for `v0.1.0` and remain unverified.

```bash
cd whatsapp-bridge
go test -mod=readonly -count=1 ./...
go vet -mod=readonly ./...
go test -mod=readonly -race -count=1 ./...
OUT="$(mktemp -d)"
go build -mod=readonly -o "$OUT/whatsapp-bridge" .
```

The race test does not by itself prove every lifecycle or concurrency path.
Add a focused test for the behavior you change.

```bash
cd whatsapp-mcp-server
uv lock --check --offline
uv run --locked --no-build --python 3.11 python -m unittest -q test_store test_r16_contract
uv run --locked --no-build --python 3.11 python smoke_test.py
```

`smoke_test.py` checks stdio discovery and calls against synthetic fixtures. It
cannot establish live WhatsApp behavior. Add a fixture or contract test for
changed tools.

When dependencies change, run the audit commands against current advisory data:

```bash
cd whatsapp-bridge
go run golang.org/x/vuln/cmd/govulncheck@v1.11.0 ./...
go run golang.org/x/vuln/cmd/govulncheck@v1.11.0 -scan=module

cd ../whatsapp-mcp-server
uv audit --locked --python-version 3.11
```

These commands need network access to fetch modules or advisory data. Record
reviewed exceptions in the pull request. A clean scan is not proof that the
project is vulnerability-free, and Go scans do not cover the bundled C SQLite
library.

Run `git diff --check` before committing.

## Tests and data

- Start behavior changes with a failing regression using temporary synthetic
  stores and a fake WhatsApp transport. Then make the smallest responsible
  change.
- Do not use a live WhatsApp session, real QR code, personal messages, real
  media, or a production store in routine tests.
- Never commit or attach session databases, message databases or sidecars,
  credentials, tokens, QR images, message exports, downloaded media, or logs
  containing payloads. Use synthetic fixtures and redact diagnostics.
- Text-send tests must use a fake transport. Sending a real message requires
  explicit maintainer approval and a dedicated test account.
- Media operations are disabled in this baseline. Do not re-enable a file,
  audio, or download path without the containment and transfer checks required
  by the roadmap.
- Bound input, output, in-flight work, and time. Keep protocol stdout clean;
  send diagnostics to stderr.

## Branches and commits

Work on a task branch. Do not commit to `main`, `master`, or the default branch.
Keep one reviewable scope per change and use a conventional commit message when
committing. Do not push, publish packages or releases, or change remotes
without separate maintainer approval.

## Pull requests

Use the pull-request template and include:

- the problem and the reason for the chosen fix;
- exact checks run, their results, and checks not run;
- compatibility impact and a rollback path;
- security and data-handling impact;
- remaining limitations or unverified behavior.

Preserve public tool names and stored data where safe. Document intentional
breaks and update affected docs in the same change. Do not describe an
unverified platform, live-account, or delivery result as tested.

## License and attribution

Contributions are accepted under the [MIT License](LICENSE). Keep the original
copyright and license notice, and attribute imported or adapted work. Do not
imply affiliation with WhatsApp or Meta.
