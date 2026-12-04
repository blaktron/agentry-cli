# agentry: the Agentry CLI

`agentry` is the command-line client for [Agentry](https://secureagentry.net).
It installs, runs, publishes and drafts QuickAgents, and it contains the local
runner that executes a QuickAgent under the capabilities its manifest
declares. Every install checks the archive digest and the DSSE signature
before anything lands on the machine.

This repository holds the CLI and the runner. It depends on the core module
[`github.com/blaktron/agentry`](https://github.com/blaktron/agentry) for the
package format (`pkg/manifest`), the scanners (`pkg/rules`, `pkg/ruleset`),
deterministic archives (`pkg/archive`), attestation verification
(`pkg/attest`) and the generated API client (`pkg/apiclient`).

## Prerequisites

- Go, at the version named by the `go` line of `go.mod`.
- A container engine for `agentry run` with the default container adapter: Docker Engine, Docker Desktop or podman (podman with gVisor holds the sandbox too). See https://docs.secureagentry.net/runner/#container-engines.
- `golangci-lint`, optional: `make lint` runs it when it is installed.

## Build, test, lint

```bash
make build    # bin/agentry, with the version taken from git describe
make test     # go test -race ./...
make lint     # gofmt -l, go vet ./..., golangci-lint run ./...
make check    # lint, test and build
make dist     # the five release binaries into dist/
make clean    # remove bin/
make workflows-check  # no fork-reachable workflow job on a self-hosted runner (python3 with PyYAML)
```

`make dist` builds `linux/amd64`, `linux/arm64`, `darwin/amd64`,
`darwin/arm64` and `windows/amd64` with `CGO_ENABLED=0`, unsigned.
`DIST_VERSION` sets the version string, `AGENTRY_DEFAULT_REGISTRY` bakes in
the registry the binary falls back to when none is configured (a source build
falls back to `http://localhost:8080`), and `EXTRA_LDFLAGS` adds linker flags.
A source build carries no OAuth client metadata document, so a sign-in to an
MCP server registers a client with the vendor or asks for your own, and
`agentry connect huggingface` needs `AGENTRY_HF_CLIENT_ID`.

`make accept-runner` runs the runner acceptance scripts under
`scripts/acceptance/`. The first two need no Docker; the third needs a Docker
daemon and `ANTHROPIC_API_KEY`, and skips itself without them.

### The scripted model

`cmd/scripted-model` serves the Anthropic Messages API, Chat Completions, the
OpenAI Responses API and the Gemini API for a check of a run's plumbing. A
request whose system text or first user message carries
`scripted-model:<name>` is answered from `<name>.yaml` in its scripts
directory, one step for each model turn; the turn is counted from the
request, so concurrent conversations never share a position. Every other
request is passed through to the model server named by `-upstream` (Chat
Completions, the Responses API and Anthropic Messages only), or refused without
one. `-upstream` needs `-key-env`, so the endpoint never spends the upstream's
key for a client that does not hold its own.

```yaml
# scripts/triage.yaml
steps:
  - tool_calls:
      - name: write_report          # matched against the end of the offered tool names
        arguments: {path: report.md, content: "fixed"}
  - text: "Done."
    hold: 90s                       # held, with a keep-alive delta every 20 s when streamed
    usage: {input: 100, output: 10}
then: "Finish now."                 # every turn past the last step
```

```bash
go build -o bin/scripted-model ./cmd/scripted-model
SCRIPTED_MODEL_KEY=… UPSTREAM_KEY=… bin/scripted-model -scripts ./scripts \
  -key-env SCRIPTED_MODEL_KEY -upstream http://model-server:8000/v1 \
  -upstream-model my-model -upstream-key-env UPSTREAM_KEY
go test ./internal/scriptedservice/ ./cmd/scripted-model/
```

Keys are read from the environment variables the flags name. A passed-through
request carries the upstream's key and only the headers that describe it, never
the client's key, its query string or a redirect to another address. `-record-listen` (default `127.0.0.1:8081`)
serves `GET /requests`, the recent requests with the script, turn, offered
tool names and status of each, and no header or conversation text.

## Layout

| Path | Contents |
|---|---|
| `cmd/agentry` | The `agentry` command and its subcommands. |
| `cmd/scripted-model` | A model endpoint for live checks that must not depend on a real model (below). It is not part of a release. |
| `pkg/runner` | The runner: it compiles a run plan from a release's declared capabilities, drives the Docker engine, hosts the harness adapters and the MCP gateway, decodes input files, applies the operator policy and writes the receipt. |
| `runnerimage` | The runner image: the in-container tools server, the socket filter, the network proxy, the decoders, the host link, the app link and the desktop link. |
| `pkg/drafter`, `pkg/examiner`, `pkg/knowledge/creator`, `pkg/voice/writer`, `pkg/reportdesigner` | The built-in QuickAgents the binary embeds. |
| `pkg/trust`, `pkg/installed`, `pkg/schedule`, `pkg/tui` and the other `pkg/` packages | Key pinning, the local install store, scheduling, the terminal UI and the helpers around them. |
| `internal/` | Packages private to the CLI. |
| `scripts/` | Image verification, pin and lock checks, the workflow fork-guard check, and acceptance scripts. |
| `testdata/` | QuickAgent fixtures the runner tests use. |

## Downloads

Signed builds of each release are published as this repository's GitHub
Releases, with `SHA256SUMS`, its signature `SHA256SUMS.minisig` and
`BUILD-INFO`. How to install and check them:
<https://docs.secureagentry.net/agentry/downloads/>.

## Using it

- Install and download the CLI: <https://docs.secureagentry.net/agentry/downloads/>
- Every command, the runner, the operator policy and exit codes:
  <https://docs.secureagentry.net/runner/>
- The QuickAgent package format: <https://docs.secureagentry.net/quickagents/>
- Run `agentry --help` for the command list.

To start a new QuickAgent, use the
[template](https://github.com/blaktron/agentry-template).

## Security

See [SECURITY.md](SECURITY.md) to report a vulnerability.

## Licence

MIT. See [LICENSE](LICENSE). The licences of the third-party modules built into
the binaries are in [THIRD_PARTY_NOTICES](THIRD_PARTY_NOTICES), generated by
`scripts/notices/generate.sh` (`make notices`); `make check` fails when it is
out of date.
