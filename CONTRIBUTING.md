# Contributing to aq

A useful first contribution can be a correction to the
[first run](README.md#start-here), a [bug report](#reporting-bugs) or an
[example for another agent](#adding-an-agent-client). For changes to scheduling,
reservations or recovery, read the [architecture](docs/architecture.md) first.

## Adding an agent client

If your agent can run shell commands, try the [first job](README.md#3-run-your-first-job)
with `--client cli` and collect its output with `aq wait` and `aq logs`.
An [MCP client](docs/guide.md#mcp) can use `aq mcp` instead. Neither path
requires a new built-in adapter to try the queue.

To [propose support](https://github.com/creatorofuniverses/agent-queue/issues/new),
include the client name and version, how it runs commands, where it loads
instructions, and how it identifies a session. Can it wait for a background
command or receive a message addressed to one session? Share variable names
and a redacted example. Leave out tokens, actual session IDs and transcripts.

### Try a configuration first

Suppose a client exports `EXAMPLE_SESSION_ID` to its shell and can wait for
a command. In an isolated test configuration, keep the adapters you use from
[the example config](deploy/config.example.toml) and append this block.
**A nonempty `[[agents]]` list replaces all default adapters.**

```toml
[[agents]]
name = "example"
identity_env = "EXAMPLE_SESSION_ID"
delivery = "client-wait"
```

With the test daemon and CLI using that configuration, run this in the
client's shell. The explicit flags test routing independently of detection.

```sh
id=$(aq submit --client example --session "${EXAMPLE_SESSION_ID:?missing session ID}" \
  --memory 64M --timeout 1m -- /usr/bin/printf 'hello\n')
aq wait "$id"
aq logs "$id"
```

Expect `hello`. Then omit `--client` and `--session` to check detection.
Use `aq list --mine` in two different sessions before acknowledging the
event. Only the submitting session should see the job. For push delivery,
see [notifications](docs/guide.md#notifications) and test with a local
recording stub so no messages reach real threads.

### What belongs in a pull request?

- **Instructions only.** A tested config snippet or a short client workflow
  in both [English](docs/guide.md) and [Russian](docs/guide.ru.md) is useful
  on its own. Describe how you verified it.
- **Bundled skill.** Start from [an existing skill](deploy/skills/). Explain
  submission, waiting, recovering an interrupted wait and acknowledging results.
  Wire the destination and removal into [justfile](justfile). Isolate every
  new destination in [the install test](test/install_test.sh) before running
  `just test-install`.
- **Built-in support.** Check [config defaults](internal/config/config.go),
  [session detection](internal/client/), [notification routing](internal/notify/)
  and [installer hints](internal/cli/installhints.go) as applicable. Keep the
  example config and both README client tables in sync. Cover missing,
  ambiguous and inherited identities in tests. Add [MCP tests](internal/mcp/)
  if the client passes per-call session metadata.

## Setup

- Linux with systemd 254 or later (user manager) and cgroup v2.
  Running aq requires the `memory`, `cpu` and `pids` controllers delegated to
  your user. Run unit tests as an unprivileged user so file permission checks
  behave as they do for a real session.
- Go 1.26 and [just](https://github.com/casey/just).
- ripgrep (`rg`) for `just test-install`.
- Docker, only for the integration tests that exercise reservations.

```sh
just build              # bin/aq
just test               # unit tests: go test -race ./...
just test-install       # install/uninstall recipes into a temporary tree
just test-integration   # integration and e2e tests against the real systemd user manager
```

Unit tests use in-memory fakes of systemd, the host and the clock
(`internal/platform/fake`) and must not touch the machine. Integration and e2e
tests (build tag `integration`) start real transient units under a temporary
state directory and slice; they clean up after themselves. The e2e harness
removes agent session variables from the daemon's environment, so a test never
notifies the session that runs it. Leave `AQ_E2E_CODEX_THREAD` unset. The
opt-in `TestE2ERealCodexQueue` sends a real message to a Codex thread.

Never run `just install`, `just uninstall` or `just purge` to test a change on a
machine whose aq is in use: they restart or stop the live daemon. Use
`just test-install`, or point every destination at a temporary directory
(see the variables at the top of the [justfile](justfile)).

## Change guidelines

- **Tests first.** A behaviour change comes with a test that fails without it.
  Scheduler and admission logic is pure where possible (`admission.PlanPass`,
  `admission.Schedule`); test it there rather than through the daemon.
- **Before sending:** `gofmt`, `go vet ./...` and `just test` are clean; run
  `just test-integration` when you touch the executor, the daemon lifecycle,
  recovery or the store.
- **Dependencies.** The module has three direct dependencies (TOML, x/sys and a
  pure-Go SQLite). Adding one needs a strong reason: aq is a single static binary
  that must build without cgo.
- **Agent-facing output is a contract.** Agents read the plain text of
  `aq wait`, `aq result`, `aq list`, `aq reserve` and `aq submit` (non-TTY stdout) and the
  `--json` output. Do not change those formats casually; human-only styling goes
  in the TTY renderers (`internal/cli/pretty.go`). The agent skills in
  `deploy/skills/` describe the workflow; update them with any change an agent
  would notice.
- **Database.** Schema changes are new numbered migrations in
  `internal/store/migrations/`; never edit an applied one.
- **Comments and naming** follow the surrounding code: short doc comments that
  explain why, not what.

## Reporting bugs

Include `aq version`, `aq doctor --json`, the command you ran, and for a task
`aq result ID --json` plus the relevant part of `aq logs ID`. For scheduling
questions `aq top --json` taken at the time helps. Do not paste task
environments or logs that may contain secrets.

## License

By contributing you agree that your contributions are licensed under the
[MIT License](LICENSE).
