# aq details

CLI and MCP use the same daemon over a local Unix socket. Sizes are binary:
`4G`, `512M`; bare numbers mean MiB. Task memory minimum is 64M. `--expected`
changes admission accounting while `--memory` remains the hard limit. CPUs are
integers. `--key` makes a repeated identical submission return the same item.
`--project` overrides the git-root/cwd project. Commands run from the submit cwd.
`TMPDIR`/`TMP`/`TEMP` point to a private `/tmp/aq-<uid>-<slice>/<id>` on tmpfs (or the
configured `tmp_dir`); it is deleted when the task ends and its files count as
task memory. While that filesystem has less than `min_tmp_free` (2G) or
`min_tmp_inodes` (100000) free, the queue holds with `blocked_by=tmp`; nested
`--within` tasks skip this gate. If `/tmp` is not tmpfs and `tmp_dir` is unset,
temp dirs fall back to the state dir and `aq doctor` warns `TMP_ON_DISK`.

`aq reserve --memory STAND --task-memory TASKS --task-cpus N --ttl D --teardown FILE`
queues a stand plus task budget. Stand CPUs default to 0; task budget fields must
be supplied together. `aq submit --within RES_ID` uses that budget immediately;
requests beyond its remaining memory or CPU budget are rejected. Containers live
outside task cgroups: budget them in the stand, even if started by test code.
TTL starts at grant. While nested tasks run, teardown is held and new nested
submissions are rejected; after the last task ends an expired held stand is
removed immediately. `extend --ttl` sets a minimum remaining lifetime without
accumulating repeats.

Notification identity: `--client NAME --session S` overrides discovery and
turns the ancestor lookup off. Otherwise aq looks at the agent process it was
started from (Claude Code, OpenClaude, Codex — the names in
`stats.agent_processes`): first the agent's own identity variable, absent from
the agent's start environment or different there (Codex CODEX_THREAD_ID,
Claude CLAUDE_CODE_SESSION_ID), then that agent's verified session file
(`~/.claude/sessions/<pid>.json`, `~/.openclaude/sessions/<pid>.json`),
otherwise `cli`. OpenClaude exports no variable: aq reads its session file.
With no agent among aq's ancestors the adapter variables of the environment
decide as before; when several are set the environment is ambiguous and
submit/reserve need an explicit client. `AQ_NO_PARENT_SESSION=1` turns the
lookup off.
A Codex multi-agent v2 sub-agent's thread is replaced with the thread above it
(from the rollout's session_meta in $CODEX_HOME/sessions), because Codex refuses
`codex queue` into a sub-agent; listings by the sub-agent's thread map the same way.
Claude Code passes CLAUDE_CODE_SESSION_ID to `aq mcp` itself.
`--no-notify` suppresses session events, while operator alerts remain enabled.
Codex MCP 0.164 does not propagate session identity by default: pass `client` and
`session_id` from the invoking session, or intentionally set `no_notify`.
OpenCode exports `OPENCODE_SESSION_ID` to its tool shells (a subagent's shell
gets the subagent's own id); in MCP the session arrives in the call's metadata
(`_meta`) when the arguments do not name it.
Pi uses the aq extension's session record for both its tool shell and its
builtin MCP client. Pi can run `aq wait ID` from its shell.
Antigravity (`agy`) exports `ANTIGRAVITY_CONVERSATION_ID` to every tool shell
and uses `client-wait` delivery (background `aq wait ID` via `run_command`).
Inside T3 Code (`T3CODE_THREAD_ID` set), the `t3` push adapter (`t3 thread send`)
takes precedence over the hosted agent's inner session so the daemon wakes the
T3 Code thread directly.
MCP `cwd` and `teardown_file` must be absolute; it captures the MCP process's
environment, not a fresh shell's. `queue_logs` allows 1..2000 tail lines (default
200), without follow, and at most 256 KiB of the newest output. MCP has eleven queue tools, including `queue_estimate`.

`aq wait ID` blocks on the socket until a task is terminal or a reservation
leaves QUEUED. `aq wait RES_ID --until expiring` returns when it leaves
QUEUED/GRANTED or a client-wait stand-over-declaration warning arrives. An early
GRANTED warning consumes the waiter: handle, ack, then re-arm it. Client-wait
marks only returned matching events sent; ack remains explicit. Exit 0 for
EXPIRING and early GRANTED, 4/5 for cancelled/rejected, 6 after the stand is no
longer held. `--until expiring` on tasks is a usage error (64).

`aq list --mine` lists session items, including finished ones with unacked
session events, plus event IDs/kinds/statuses. `aq ack EVENT_ID` accepts any
status, is idempotent, and stops delivery if acknowledged before the outbox
claim. Once claimed, an in-flight ping can still arrive; deduplicate event_id.
A daemon restart can retry an in-flight delivery with the same event_id.

Operator recovery: inspect `aq result RES_ID` and `aq logs RES_ID --tail 100`.
`TEARDOWN_FAILED` / `TEARDOWN_UNKNOWN` retain resources. After diagnosing and
restoring teardown safety, an operator can use `aq teardown --retry RES_ID`;
after manually removing the stand, `aq release RES_ID --force`. No automatic
retry is performed. Normal `release` assumes you already shut the stand down.

`aq doctor` checks limits, runtime, adapter executables and webhook failures.
Only PATH/HOME/LANG/LC_*/VIRTUAL_ENV and explicit --env pairs are captured;
reserve also captures DOCKER_HOST/DOCKER_CONTEXT/DOCKER_CONFIG. Notifications
never embed env values, teardown scripts or log contents. Session death is not
detected in v1. The soft hook reminds about heavy commands; it does not block.


Profiles: `--profile P` is explicit; otherwise `--name N` derives a profile from
`--project` or the main repository root (shared across worktrees), then `:N`.
`aq profile list [--json]` and `aq profile show P [--json]` expose histories and
estimates. An initial run needs `--memory`; later runs can use history. Limits
use max usable peak × margin, expected uses pooled memory samples, duration
uses the configured percentile capped by timeout. OOM does not increase limits.

`aq estimate [--memory S] [--expected S] [--name N|--profile P] [--project P]
[--cpus N] [--priority P] [--timeout D] [--json]` forecasts without saving an item.
It reports starts_now/backfill, queue position, expected_start, blocked_by,
confidence, and the sources of memory/duration estimates. MCP `queue_estimate`
accepts memory/expected/timeout/priority/profile/name/cwd/project strings and
integer cpus, with no session identity requirement. Supply memory or a profile
with usable history; timeout is optional. Backfill uses the same admission pass.

`aq top [--json]` is one memory/pressure/queue snapshot. Physical categories
agents/docker/tasks/other and scheduler commitments are separate views.
`aq stats [AREA] [--all] [--since 7d] [--profile P] [--json]` prints a one-screen
overview; AREA (tasks, profiles, disk, memory, reservations, notify, incidents)
opens one area, `--all` everything; `--json` is always the full summary. It
includes `disk`: bytes written to physical disks per profile (runs, written,
p50, max) and by source for the whole host (aq, docker:PROJECT, system:/user:
units, session:, other; agent figures marked ≈ are estimates, not in the sum).
Finished tasks carry optional `io_write_bytes`/`io_read_bytes` (absent =
unknown: the io controller is not delegated; `aq doctor` warns
IO_NOT_DELEGATED). A reservation has no disk-write counter of its own.
`aq stats export --since 7d --format jsonl|csv [--table T]` exports raw rows
(items/runs/host/incidents/events/disk/hook). CSV requires a table. No commands,
env, cwd, session IDs or delivery error text are exported. Logs of terminal
items expire after 7d or oldest first above 5G; active logs are preserved.
A pruned item has logs_pruned=true; logs exits 1 and result reports removal.
History lasts 90d, host samples 30d (10-minute rows after 2d).

## Worktree hygiene

Use `aq wt` (alias `aq worktrees`) to inspect linked Git worktrees. Show the
cleanup plan with `aq wt clean --stale --dry-run` before asking for approval.

- **Own disposable worktrees only.** Remove a temporary worktree you created
  with `git worktree remove <path>` or `aq wt clean --delete-branch=false <path>`
  once authorized work is preserved, all dependent `aq` tasks and reservations
  have finished, and your shell is outside the worktree. Always pass
  `--delete-branch=false` to `aq wt clean` unless the user explicitly authorized
  branch deletion.
- **Never publish solely to clean up.** Do not commit, push, or merge unasked
  just to make a worktree cleanable.
- **Require user approval.** Ask before removing a worktree you did not create,
  executing bulk cleanup (`--stale`, `--prunable`), using `--force`, or enabling
  `--delete-branch`.

Inventory sizes are opt-in (`aq wt --size`). Use `aq wt --rescan` to refresh
after Git changes. Cleanup re-checks each target before removal, and removing
a worktree also deletes its Git-ignored files.
