[← README](../README.md) · [Русский](guide.ru.md)

# User guide

New to aq? Follow the [first run](../README.md#start-here) through a small job
that needs no project dependencies.

| I want to… | Read |
|---|---|
| Prepare the machine | [Requirements](#requirements) · [Installation](#installation) · [Changing the pool](#changing-the-pool) |
| Run a command and get the result | [Running tasks](#running-tasks) · [Waiting and exit codes](#watching-and-waiting) · [Cancellation](#cancellation) · [Help](#help-and-output) |
| Choose limits | [Profiles and estimates](#profiles-and-estimates) · [Docker reservations](#reservations) |
| Connect an agent | [Clients](../README.md#using-aq-with-coding-agents) · [Notifications](#notifications) · [Pi](#pi) · [MCP](#mcp) · [Hook](#hook) |
| Inspect resource use | [Temporary files and sessions](#temporary-files-and-session-alerts) · [Git worktrees](#git-worktrees) · [Disk writes](#disk-writes) · [Dashboard](#dashboard-snapshot) · [Retention](#retention) |
| Diagnose a problem | [Diagnostics](#diagnostics-aq-doctor) · [OOM and other failures](#oom-and-other-failures) · [Recovery](#recovery) |
| Explore the design | [Limitations](#limitations-of-the-current-version) · [Development](#development) · [Further reading](#further-reading) · [License](#license) |

## Requirements

- Linux with cgroup v2 and the `memory`, `cpu`, `pids` controllers delegated to the user;
- systemd ≥ 254 (user manager);
- Go 1.26 and [just](https://github.com/casey/just) to build.

## Installation

[Prepare the config](../README.md#start-here) in the repository checkout.
Check both pool settings before installing. `pool_memory` (default `16G`)
must leave the configured fraction of `MemTotal` free for the host (10% by
default). `pool_cpus` (default 16) cannot exceed the machine's CPU count.
Out-of-range values prevent startup (`CONFIG_INVALID`).

```sh
just install
export PATH="$HOME/.local/bin:$PATH"
aq doctor
systemctl --user status aq.service
```

The service should be active. For each `FAIL` line, read the code and hint.
Warnings need context. For example, a missing `t3` does not affect other
clients, while `TMP_LOW` can keep new jobs waiting for space. See
[diagnostics](#diagnostics-aq-doctor).

If you already followed the first run, skip reinstalling and
[run your own command](#running-tasks).

### What the installer changes

The installer builds `bin/aq`, places it in `~/.local/bin/aq` and copies
`aq.service` and `aq.slice` to `~/.config/systemd/user/`. It creates
`~/.config/agent-queue/config.toml` from the example only if the file is
missing. It checks existing configurations and leaves them unchanged.

After `systemctl --user daemon-reload`, the installer enables and restarts
`aq.service`. Run `just install` again to upgrade. If linger is off, the
service and jobs stop when your last session ends. To keep them running,
use `loginctl enable-linger $USER`.

The installer copies the [skills](../deploy/skills/) to these locations.
Set a variable to an empty string to skip that client.
[Hooks](#hook) are opt-in.

| Client | Skill directory | Installer variable |
|---|---|---|
| Claude Code | `~/.claude/skills/aq` | `CLAUDE_SKILLS` |
| OpenClaude | `~/.openclaude/skills/aq` | `OPENCLAUDE_SKILLS` |
| Codex | `~/.codex/skills/aq` | `CODEX_SKILLS` |
| OpenCode | `~/.config/opencode/skills/aq` | `OPENCODE_SKILLS` |
| Antigravity | `~/.gemini/config/skills/aq` | `AGY_SKILLS` |
| Pi | `~/.pi/agent/skills/aq` | `PI_CODING_AGENT_DIR` |

For Pi the variable sets the entire agent directory, including the
[extension](#pi) in `~/.pi/agent/extensions/agent-queue`. OpenClaude uses
the Claude Code skill.

<details>
<summary>Hints for existing agent configurations</summary>

Compare your file with the [example config](../deploy/config.example.toml).
The installer reads it the same way as the daemon. Commented entries have
no effect. `agents = []` keeps the defaults. A nonempty `[[agents]]` list
replaces them entirely. An unreadable config produces a warning during
installation and prevents the daemon from starting.

- **OpenClaude.** Without `openclaude` in `[stats] agent_processes`, aq misses
  OpenClaude sessions and can attribute jobs to `cli` or the parent session.
- **OpenCode.** Check for the `opencode` process name and exactly one adapter
  with `identity_env = "OPENCODE_SESSION_ID"` and `delivery = "client-wait"`.
  Without the process name, aq relies on environment variables and may pick
  a parent session. With the process name but no adapter, commands belong to
  `cli`. Missing or duplicate adapters prevent MCP from identifying the
  session (`session identity unknown`).
- **Pi and Antigravity.** [Pi](#pi) needs the `pi` process and an adapter
  using `PI_SESSION_ID`. Antigravity needs the `agy` process and an `agy`
  adapter using `ANTIGRAVITY_CONVERSATION_ID`. Both use `client-wait`.
- **T3 Code.** The `t3` adapter uses `T3CODE_THREAD_ID` and `push` delivery.
  The default command is `["t3", "thread", "send", "{session}", "{text}"]`.

</details>

Other [installer variables](../justfile) include `BINDIR`, `UNITDIR`,
`CONFDIR`, `STATEDIR`, `SYSTEMCTL` and `LOGINCTL`. Setting `SYSTEMCTL=true`
installs the files without managing the service. For custom config and state
paths, set `AQ_CONFIG` and `AQ_STATE_DIR` for both the daemon and CLI.

If the installed `aq` responds and the queue has tasks or reservations,
`install`, `uninstall` and `purge` first list them. A restart is safe for them:
tasks keep running, `aq wait` reconnects, and the daemon saves the in-memory run
samples and guard history on a clean stop and restores them on start.

Before the first daemon startup, expect `SLICE_MISSING`,
`KILL_DROPIN_MISSING` and `DAEMON_UNAVAILABLE`: `aq.slice` and the runtime
drop-in `$XDG_RUNTIME_DIR/systemd/user/aq-.service.d/99-aq-kill.conf` are
created by the daemon at startup. After `systemctl --user start aq.service`
these checks pass.

### Removal

`just uninstall` stops the service and removes the binary, units, skills
and Pi extension. It keeps your configuration, database and logs.

**`just purge` also deletes the database and logs** under
`~/.local/state/agent-queue`. It keeps your configuration.

## Help and output

`aq help` lists commands by group; `aq help CMD` (or `aq CMD --help`) shows the
description, flags and examples for a command. A flag error is printed once,
with a hint on where to find the help.

The output depends on who reads it:

- **a person at a terminal**: colored states, tables, memory bars in `aq top`
  and `aq status`, short IDs and durations like `3m05s`;
- **an agent or script** (stdout is not a terminal): the same plain text as
  before, with a format that does not change because skills parse it;
- `--json`: machine-readable output in any mode.

`AQ_UI=pretty` or `AQ_UI=plain` selects the mode explicitly (for example, for
`aq list | less -R`); `NO_COLOR=1` turns colors off. Wherever a command takes a
task or reservation ID, a unique prefix of at least 4 characters is enough
(`aq status 5a0e71f2`), as shown by `aq list`.

## Running tasks

Run `aq submit` from your project's working directory. Put aq options
before `--` and the command with its arguments after it. Save the ID from
stdout to check status and read logs. This example assumes pytest and
pytest-xdist are installed in `.venv`.

```sh
id=$(aq submit --memory 4G --cpus 2 --timeout 30m -- \
  bash -lc '.venv/bin/python -m pytest -n "$AQ_CPUS"')
aq status "$id"
aq wait "$id"
aq logs "$id" --tail 50
```

- `--memory` (required when there is no usable history): the hard memory limit
  of the task: `4G`, `512M`, `1024K`, `2T` (binary units); a bare number is MiB;
  the minimum is `64M`.
- `--timeout` (required): the maximum run time, for example `30m`.
- `--cpus`: how many pool CPUs to take (default 1); sets `CPUQuota`, a real
  limit: 8 workers on 1 CPU share it and run up to 8× slower. When the command
  starts more workers than that (`pytest -n N`/`auto`, `make -jN`/`-j`),
  `submit` warns on stderr (`hint: the command starts 8 workers …`, `cpu_hint`
  in `--json`); give it `-n "$AQ_CPUS"` or raise `--cpus`.
- `--priority low|normal|high`, `--name`, `--key` (idempotency: a repeated
  `submit` with the same key returns the same task), `--session`, `--env K=V`,
  `--expected` (expected consumption, default = `--memory`), `--json`.

The command is passed as argv, with no implicit shell, and systemd does not
expand variables in it. So `$AQ_CPUS` has to be expanded inside the task: running
through `bash -lc '…'` in single quotes leaves `$AQ_CPUS` untouched by your
shell, and `bash` inside the unit expands it, where the service has set
`AQ_CPUS=<--cpus>`. Without `bash -lc`, your shell would expand the variable
before `aq` starts (and get an empty string). Besides `AQ_CPUS`, the task gets
`AQ_JOB_ID`, its own `TMPDIR`/`TMP`/`TEMP`, and from the calling environment
`PATH`, `HOME`, `LANG`, `LC_*`, `VIRTUAL_ENV`. A task run with `--within` also
gets `AQ_RESERVATION_ID` and, when the reservation has one, `AQ_DOCKER_PROJECT`:
label the containers the task starts itself (testcontainers)
`com.docker.compose.project=$AQ_DOCKER_PROJECT` and aq counts them in the
stand.

### Temp files live in RAM and count as task memory

The task's `TMPDIR` is `/tmp/aq-<uid>-<slice>/<id>` (`/tmp/aq-1000-aq/<id>` by default) when `/tmp` is tmpfs (or under
`tmp_dir`, if you set it). Temp files then cost RAM instead of SSD wear: a full
pytest run can create and delete a hundred thousand files in `tmp_path`, and on
a disk each of them is a write plus a filesystem journal entry. The pages are
charged to the task, so **`--memory` must cover what the task writes under
`$TMPDIR`**, and profiles learn it with the rest of the peak. The directory is
deleted as soon as the task ends (from inside its unit, so a stopped daemon does
not leave it behind), including directories the task made read-only.

A full `/tmp` never moves temp dirs to disk: if the private root cannot be made
at start, it stays planned, the gate below holds the queue, and the next launch
makes it. Only a symlinked or foreign-owned root in a shared `/tmp` is refused
(temp dirs then go to the state dir and `aq doctor` warns). The root is checked
again at every launch; a task launched under a planted root fails with
`LAUNCH_FAILED`.

Because a full tmpfs fails tests too, the queue holds while the temp
filesystem has less than `min_tmp_free` (2G) free or fewer than
`min_tmp_inodes` (100000) free inodes: `blocked_by=tmp`. Nested tasks
(`--within`) skip this gate, like the disk gate. `aq top` shows the temp dirs'
filesystem, and `aq doctor` warns when temp dirs fall back to the state dir
(`/tmp` is not tmpfs and `tmp_dir` is unset) or the filesystem is low.

```toml
# tmp_dir = "/tmp"      # unset: /tmp if it is tmpfs, else the state dir
min_tmp_free = "2G"
min_tmp_inodes = 100000
```

## Profiles and estimates

Give recurring runs a stable `--name`, for example `tests-unit`. Without an
explicit `--profile`, the profile is `<main repository root>:<name>`; it is
shared by all worktrees. `--project` replaces the root, and `--profile P` sets
the whole name. With no name and no profile, no history is collected.

Name the workload, not the run: the same suite keeps the same name across
releases. A version, date, commit or ticket number in the name (`tests-b15`)
starts a new, empty history every time it changes; keep that context outside
aq. A different name is right when the memory shape differs (another suite,
another worker count, a matrix entry such as `tests-pg16`). Leave `--project`
unset inside a worktree, or that worktree gets its own history.

When a name has no history yet and other names of the same repository do,
`aq submit` warns on stderr (`known_names` in `--json` and MCP):

```
hint: no history for name "tests-wave2" here; names with history: tests, e2e (reuse one for the same workload)
```

The first run requires `--memory`. After at least one usable run, memory can be
omitted:

```sh
id=$(aq submit --name tests-unit --memory 2G --cpus 2 --timeout 15m -- pytest tests/unit)
aq wait "$id"
aq profile list
aq profile show tests-unit          # short name = <repository root>:tests-unit
aq submit --name tests-unit --cpus 2 --timeout 15m -- pytest tests/unit
```

Successful runs and `COMMAND_FAILED` runs with a nonzero peak and duration are
usable. OOMs, timeouts and cancellations do not raise the limit automatically.
Based on the last 10 usable runs, the limit is the maximum peak × 1.2, rounded
up to MiB (from 64 MiB up to the pool size); expected is the p90 of the
`memory.current` samples, no higher than the limit. An explicit `--memory`
always wins, and `--expected` can be overridden. The duration estimate is the
history p90, capped by `--timeout`.

Before a heavy run, find out whether you will have to wait:

```sh
aq estimate --name tests-unit --cpus 2 --timeout 15m
# queued: position 2, expected start in 12m0s
# memory: 1.2 GiB limit, 900 MiB expected
# duration: 3m0s (profile)
# blocked by: pool_memory ...
# confidence: partial
```

`aq estimate` does not queue anything. Without history you can pass `--memory`,
and without a duration estimate, `--timeout`. Confidence is one of `now`,
`history`, `partial`, `timeout` or `unknown`. `aq list` shows a `START` column,
and `aq status` shows the expected start of a waiting item.

Backfill lets a later task overtake a blocked head if it fits now and, by
estimate, will free its resources before the head starts, or fits into the free
remainder left after the head. Reservations overtake only through this
remainder: shared teardown slots can delay the release. Pressure, disk, temp
space and recovery close the overtaking; so does an unreachable head. Estimates can be
wrong, so the actual start is sometimes later than predicted. To disable it, set
`[scheduler] backfill = false`.

## Watching and waiting

```sh
aq list              # active tasks: state, memory, wait, BLOCKED_BY
aq list --all        # including finished ones
aq status <id>       # details: state, reason, memory peak, exit code
aq result <id>       # same plus paths to stdout.log/stderr.log
aq logs <id> [--stream stderr] [--tail 100] [--follow]
aq wait <id>         # waits for completion, prints the outcome and exits with a code:
```

| `aq wait` code | Meaning |
|---|---|
| 0 | `SUCCEEDED` or a reservation in `GRANTED` / `EXPIRING` |
| 1 | `COMMAND_FAILED` (the command exited with a nonzero code; it is in `aq status`) |
| 2 | `OOM`, `OOM_GROUP`, `OOM_HOST_GUARD` |
| 3 | `TIMEOUT` |
| 4 | `CANCELLED` |
| 5 | infrastructure: `LAUNCH_FAILED`, `LOST`, `STORAGE_FULL`, `REJECTED` |
| 6 | the reservation is no longer held (see "Reservations") |
| 64 | usage error |
| 69 | daemon unavailable |
| 130 | Wait interrupted. Resume with `aq wait ID`. The job was not cancelled |

For a failed task, `aq wait` also prints the last 5 lines of its stderr on
stderr (`stderr (last 5 lines):`), and `aq result` ends with them
(`stderr tail:`); `--json` has `stderr_tail`. Most failures read from there
without an `aq logs` call.

Every queued item says why it waits: `aq list`, `aq status` (`blocked by:`)
and `--json` (`blocked_by`, `blocked_detail`). The reason is its own blocker
with numbers (for example `live_memory: … need 8.1 GiB (floor 3.1 GiB +
requested 5.0 GiB)`), the head's while pressure, disk, temp space or recovery
holds the whole queue, or `queue`: it would fit now, but starting it would
delay the item at the head. `aq submit` and `aq reserve` answer after the
nearest admission pass, so they already know whether the item started; when it
did not, they print `queued: position N, blocked by …` on stderr (the stdout
line stays the same), and so does `aq wait` when it starts waiting on a queued
item.

A typical agent flow:

```sh
id=$(aq submit --memory 4G --cpus 2 --timeout 30m -- make test)
aq wait "$id"; code=$?
aq logs "$id" --tail 50
```

All viewing commands have `--json` for parsing by programs.

When a finished task's memory peak missed the expected memory you declared,
the `aq wait` line ends with feedback for the next estimate, also sent in the
`task_finished` notification and as `memory_fit` in `--json`:

```
… SUCCEEDED exit=0 waited=0s ran=4m12s memory: peak 0.8 GiB is 19% of expected 4.0 GiB (overestimated: lower --expected to 983 MiB, keep --memory as the limit)
```

It appears when the peak is above 110% or below 50% of the expected memory and
at least 256 MiB away from it. An overestimate is reported only for a run that
went to the end (`SUCCEEDED` or `COMMAND_FAILED`): a timeout or cancel cuts the
peak short. An overestimate is fixed with `--expected`, which is what the pool
is charged: `--memory` stays the kill limit, and one run's peak is no safe
limit for the next. Memory taken from a profile gets no feedback: aq corrects
its own estimate from the history.

`aq top` (or `--json`) shows a single snapshot: memory/PSI/swap, the
non-overlapping physical categories agents / run by agents / docker / tasks /
other, and separately the commitments of tasks/stands/budgets and the reasons
the head is delayed. These two views do not add up to each other. If "everything
is slow", start with this snapshot. "Agents" are the agent processes themselves
(`[stats] agent_processes`); "run by agents" is what they started outside aq and
docker, such as a test suite or a build run directly (`spawned` in `--json`, per
agent); "other" is the rest: the system, a terminal multiplexer, the kernel.
`aq stats` keeps the same split over time in "Host memory" (area `memory`).

`aq top` also shows the number of sampled agent sessions, their total agent
and child-process memory, and up to three sessions idle for
`[sessions] idle_after` or longer (12 hours by default). `aq top --sessions` shows every
session's name (or PID), client, project directory, agent memory, child-process
memory, swap and idle time. A dash means idle time is unknown. If the process
scan fails, the text view prints the error and exits with code 69. JSON output
carries the error in `physical.error`.

### Temporary files and session alerts

The `aq top` inventory summary includes orphan and candidate totals and up to
three of the largest scanned entries. It appears on the `tmp:` line when task
temp dirs share the scan filesystem, or on a `tmp scan:` line with the scan
filesystem's own usage figures. `aq tmp` shows filesystem usage, both totals,
scan age, the number of partial items, and the 30 largest entries. Counts and
bytes per state cover the whole inventory. Entries marked `*` were partly
scanned. Use `aq tmp --all` to show every entry or `aq tmp --json` for the full
report. The JSON `fs` field contains the scan root's size and free bytes, inode
counts and tmpfs flag. It is `null` when usage is unavailable.
The daemon scans every 10 minutes by default. `aq tmp --rescan` joins a running
scan if there is one. Otherwise it reuses a report under one minute old or
starts a scan if the report is older or absent.

Preview which entries aq would remove or skip. This command leaves files in place.

```sh
aq tmp clean --orphans --dry-run
```

If the plan looks right, run `aq tmp clean --orphans` and confirm.
For a single directory, use a path such as `aq tmp clean /tmp/old-dir`.
The `--yes` flag skips confirmation. Combining it with `--force-git`
can delete unpublished changes.

`aq tmp clean` never removes entries in state `aq_task`, `in_use`, or `live`.
By default cleanup is manual-only; you can enable automatic orphan cleanup by
setting `enabled = true` under `[tmp.auto_clean]`, which supports a dual
trigger: a cron schedule (`cron`, default `"0 4 * * *"` in local time; `""`
disables it) and/or a size threshold (`min_orphans`, default `"2G"`, triggered
after a complete scheduled scan once orphan bytes reach the threshold; `"0"`
disables it), plus `force_git = true` (default `false`) to allow automatic
removal of dirty or unpushed git repositories/worktrees. `--orphans` selects
only `orphan` entries; explicit paths may select `orphan`, `candidate`, or
`recent` entries under the scan root. By default any git repository or linked
worktree (at root or nested) with uncommitted or untracked changes, stashes,
local-only commits, or no remote tracking branches is skipped; pass
`--force-git` for manual runs (or set `[tmp.auto_clean] force_git = true` for
automatic runs) to include them. Before executing the batch, the daemon
re-scans `/tmp` across all same-UID processes and nested mount points, verifies
each entry's device/inode, ownership, last-write time, active processes, and
state, then deletes through open directory descriptors without crossing mount
boundaries (and deregisters or prunes linked worktrees in their main
repository). `--all` shows every planned and skipped item instead of the 20
largest; `--json` requires `--dry-run` or `--yes`.

| State | Meaning |
|---|---|
| `aq_task` | Owned by an aq task. |
| `in_use` | A process is using the entry, or the scan was partial. |
| `live` | A recent scratchpad for a live Claude project. |
| `candidate` | An older scratchpad for a live Claude project with no process using the entry. |
| `orphan` | An older entry with no process using it and no known live owner. |
| `recent` | Any other entry with an mtime or ctime within `[tmp] orphan_after` (24 hours by default), including timestamps of entries inside a directory. |

| Open event | All-clear event | Default threshold |
|---|---|---|
| `tmp_full` | `tmp_full_normal` | 70% of /tmp bytes or inodes in use. |
| `swap_full` | `swap_full_normal` | 75% of swap in use. |
| `sessions_heavy` | `sessions_heavy_normal` | 6 GiB of combined agent and child-process memory. |
| `sessions_idle` | `sessions_idle_normal` | Three sessions idle for `[sessions] idle_after` or longer. |
| `tmp_orphans` | `tmp_orphans_normal` | 2 GiB of orphan and candidate entries combined. |

The first four alerts open when the average over `[alerts] window` (10 minutes
by default) reaches the threshold and clear when it drops below half. At least
half the samples expected at `[stats] sample_interval` must be present.
`tmp_orphans` uses two consecutive complete scheduled scans to open or clear.
When an alert is active, `aq top` shows its name, start time and value on the
`alerts:` line. `aq top --json` includes the active episodes in `alerts`.
If an item exceeds its scan time budget, the header shows
`incomplete pass: tmp_orphans paused`. The alert retains its last complete
value. Unreadable entries count as partial and leave the pass complete. If
`claude-<uid>` cannot be listed or searched, it appears as one partial `in_use`
entry and the rest of the inventory is still scanned.
A threshold of zero disables its alert. The operator webhook receives one
notification when an alert opens and one when it clears.

### Dashboard snapshot

For panels and status bars, `aq dashboard` prints one JSON document (`version`
1): host memory and the pressure and guard flags, the pool's commitments, the
queue counts, every item not finished yet in queue order (with `position`,
`blocked_by` and `expected_start` while queued, and `memory_current`, what it
uses now, while running or held), the items that ended in the last 24 hours
(`recent`, at most 20) and that day's task outcomes (`day`: finished,
succeeded, failed, cancelled, OOM, timeout, median and longest wait). Items have
the fields of `aq list --json`. The daemon keeps the same document in
`$XDG_RUNTIME_DIR/agent-queue/dashboard.json` (tmpfs, so no disk writes). It
rewrites the file at once when an item changes state or place or an alert opens
or clears, at most every 10 seconds when only figures move, and at least every
30 seconds. On a clean stop it removes the file. A panel can watch that file instead of polling: if the file
is missing, the daemon is not running, and an `at` older than a minute means it
died.

- `sessions` appears after the first successful sample. It contains the
  `agent_bytes` and `run_bytes` totals and per-session `items`, including swap
  and idle time when known.
- `tmp` appears after the first successful inventory. It contains filesystem
  usage (`fs`), `scanned_at`, `orphan_bytes`, `candidate_bytes`, and up to 50
  of the largest `items`. `complete` reports whether all items stayed within the
  time budget. `partial_items` counts partial items across the full scan.
- `alerts` lists open episodes with `name`, `since`, `value`, and `threshold`.
  It is an empty array when no episodes are open.

The host fields need care. `guard_active` only says that the host guard holds
the slice ceiling below the pool; with a pool close to the host's memory that is
true whenever other programs use more than a little, so it is no warning.
`guard_ceiling` is the ceiling the guard last wrote (0 before its first write),
and `guard_cutting` is true when that ceiling is below what aq promised to the
work in its slice: running tasks' expected memory plus reservations' task
budgets. Then a task can be killed before it reaches the memory it was admitted
with; that is the flag a panel should warn on.

```sh
aq stats                      # one-screen overview and "Worth a look"
aq stats disk                 # one area in detail
aq stats --all --since 7d     # every section, untruncated
aq stats --since 30d --profile /path/to/repo:tests-unit --json
aq stats export --since 7d --format jsonl
aq stats export --since 7d --format csv --table host
```

`aq stats` alone prints an overview that fits one screen: queue, outcomes,
memory, disk and agents for the period, then a short "Worth a look" list. Each
item names the area to open. `aq stats AREA` prints that area's tables cut to the
top rows (`N more: aq stats AREA --all`); the areas are `tasks`, `profiles`,
`disk`, `memory`, `reservations`, `notify` and `incidents`. `aq stats --all`
prints every section in full. `--json` is always the whole summary, whatever the
area. The summaries cover task outcomes and waiting, profile accuracy, queue and
host, disk writes, reservations, delivery, hook hits and OOM/PSI incidents. A
profile filter returns only the items and runs of that profile. Export tables are `items`,
`runs`, `host`, `incidents`, `events`, `disk`, `hook`; CSV requires `--table`
(`disk` holds the hourly writes by source, see "Disk writes"). Commands,
environment, cwd, session identifiers and delivery error texts are not included
in statistics or exports.

For example, part of an overview:

```
Disk       3.0 TiB written (20.0 GiB/h) · aq tasks 2%
           top: session:session-3.scope 1.0 TiB (≈ claude ~/src/shop)
...
Worth a look
  ! disk          session:session-3.scope wrote 1.0 TiB, ≈ all of it claude ~/src/shop
  ! reservations  e2e-stand held 7 GiB·h it never used
```

"Reservation fit" compares each reservation name's recorded peaks with what it
declared: the stand against `--memory` (only with `--docker-project`, otherwise
it is not measured) and the busiest moment of its nested tasks against
`--task-memory`, as p50/p90 of peak/declared. `UNUSED GiB·h` sums the declared
memory above the peak times the time it was held: memory the queue was kept
from while nobody used it. Names with the most come first. Peaks are recorded
when a reservation is released or its teardown starts; a daemon restart while
it is held loses the peaks seen before it.

Kernel OOM kills outside aq are split by the cgroup they happened in: a slice of
the user manager (`app.slice`, a test suite's own slice), a login session where
agents run their own commands (`session-3.scope`) or `system.slice` (services
and docker containers), e.g. `kernel OOM kills outside aq: 134 (aqtest.slice
120, ended cgroups 9, app.slice 2)`. `ended cgroups` are the user's cgroups
removed before aq could name them, such as a test suite's slice that came and
went between two samples (every 10 s). Kills left unnamed happened elsewhere,
outside the user's slice and `system.slice`.

### Disk writes

A finished task records the bytes it wrote to and read from physical disks
(`disk:` in `aq result`, `io_write_bytes`/`io_read_bytes` in `--json`).
`aq stats` lists the profiles that wrote the most, with totals, the median and
the maximum per run, and `aq profile show` gives the median write per run. A
test suite that writes gigabytes per run wears the SSD and slows everyone's
I/O: it is usually a database without `fsync=off`, an uncached dependency
install or a build into a fresh directory every time.

The numbers come from the task's `io.stat` (device-mapper, md, loop and zram
are skipped so nothing is counted twice; writes still in the page cache when
the task ends are not counted). They need the `io` controller delegated to the
user manager, which systemd does not do by default; without it the fields are
absent (unknown, not zero) and `aq doctor` shows `IO_NOT_DELEGATED` as a
warning. To enable:

```sh
sudo mkdir -p /etc/systemd/system/user@.service.d
printf '[Service]\nDelegate=cpu cpuset io memory pids\n' | sudo tee /etc/systemd/system/user@.service.d/delegate-io.conf
sudo systemctl daemon-reload
# then reboot (or systemctl --user daemon-reexec) and restart aq.service
```

#### Writes of the whole host, by source

Task counters miss most of what a machine writes. Every sample (30 s) the daemon
also reads the host's physical-disk counter and splits the bytes by who wrote
them, in two levels. The sources add up to the host figure:

- `aq`: tasks and reservations run by aq;
- `docker:PROJECT`: containers, grouped by compose project (the label a stand's
  `--docker-project` binds to its reservation);
- `system:UNIT` and `user:UNIT`: services such as journald and apps; on the
  system side every child of `system.slice` is one, so a sub-slice such as
  `system-getty.slice` (with the short-lived units inside it) or a mount is a
  source of its own;
- `session:NAME`: a login session, which is where agents run commands outside aq;
- `other`: the rest, computed for the period as the host figure minus the named
  sources, so it never double counts. It is what no source measured: the kernel
  and the filesystem journal, other users, cgroups without `io` delegation. It
  is a writer like the others: the overview's Disk row shows it as
  `unattributed N%` from 10%, it becomes a "Worth a look" item from a quarter of
  the host's bytes and 10 GiB, and the alarm names it among the top sources.

The second level names agents. Inside a source, `aq stats disk` can put
`≈ claude ~/proj` next to it: the agent process tree (`[stats] agent_processes`
and its descendants in the agent's cgroup) and its project directory. A descendant the agent once had keeps counting for
it while it lives, after the agent exits too. This is an estimate and is not part of the sum. It
counts a write when the page is dirtied, while the source is counted when the
bytes go to the device, so over seconds the two differ and over hours they
agree. Known limits: writes from descendants an agent handed to init since the
last sample are in the source but not in the agent's estimate; a deleted file's
cancelled write is charged to the process that deleted it, not the one that
wrote it; and writes made while the daemon was down are lost.

`aq stats disk` shows the period's total and rate, the sources, the heaviest
hours (each with its top writer, which can be `other`) and the tasks whose runs wrote the most; `aq stats export --table disk`
gives the hourly rows. `aq top` has a `disk:` line with the current rate and the
heaviest writer; it is marked stale when the last sample is older than 3
minutes.

Writes need the same `io` delegation as above. Hourly rows are kept as
long as task history (`history_max_age`, but not less than `logs_max_age`).

#### Disk-write alarm

The window is split into five equal parts, and each sample's bytes are spread
over the parts its interval covers; only the share inside the window counts, for
the parts, the average, the bytes and the top sources alike. When at least four parts are at or above `alert_rate`, so a single short spike does not count, aq sends one `disk_writes_high` notification through the webhook, naming the rate,
how long it lasted, the bytes and the top sources (with the agent estimate):

```
disk writes at 120 GiB/h for 10m (20 GiB): session:session-3.scope 118 GiB/h (≈ claude ~/proj)
```

It fires once per episode. When the average over a whole window falls below half the
threshold, `disk_writes_normal` follows with the episode's total and the main writer.
The operator webhook also carries the five open and five all-clear events listed in
[Temporary files and session alerts](#temporary-files-and-session-alerts).
aq only reports; it does not stop or throttle anything. Set it in `config.toml`:

```toml
[disk]
alert_rate = "50G"     # bytes per hour; "0" turns the alarm off
alert_window = "10m"   # at least 5 x stats.sample_interval
```

Without `alert_window` the window is 10 minutes, or five sample intervals when
`stats.sample_interval` is longer than 2 minutes. With the alarm off the window
is not checked.

## Git worktrees

`aq worktrees` (short form `aq wt`) lists linked Git worktrees. By default aq
looks for repositories in task and reservation history, live agent sessions,
known agent worktree directories, and any extra scan roots you configure. Git's
registry supplies the linked paths, even when the worktrees live outside those
directories. Use `--repo PATH` to scan one repository.

```sh
aq wt
aq wt --repo ~/projects/example --state stale --size
aq wt --rescan
```

Plain output shows up to 30 entries unless you pass `--all`. `--json` returns
all matching rows. Disk usage is opt-in with `--size`, which can take longer on
large trees. The default report is cached for up to a minute. `--rescan`
bypasses the cache and joins a scan only if one is already running. A scan that
runs out of time can return an incomplete report. Bulk cleanup requires a
complete scan.

Each linked worktree gets the first applicable state in this table.

| State | Meaning |
|---|---|
| `in_use` | A process, active aq task or reservation, or running Docker bind mount uses it. |
| `unknown` | A required check could not be completed, or cleanup inspection found a nested Git repository, populated submodule or mount point. |
| `locked` | Git marks it locked, even if its directory is missing. |
| `prunable` | Git marks it prunable, the unlocked directory is confirmed missing, and its remaining Git metadata passed the safety checks. |
| `dirty` | It has uncommitted or untracked changes, index entries marked `assume-unchanged` or `skip-worktree`, a Git operation in progress, or a stash associated with its branch or HEAD. |
| `unpushed` | Its branch has no initial commit, its HEAD is neither merged into a designated integration ref nor on a remote-tracking branch, or its detached HEAD is unreachable from local and remote-tracking branches. |
| `recent` | It is clean, its commits are reachable as required, and the estimated inactivity is below the threshold or unavailable. |
| `stale` | It is clean, its commits are reachable as required, and it has reached the inactivity threshold. |

`LastActive` (`last_active` in JSON) is an estimate based on the directory,
Git index and HEAD modification times and the current commit's committer date.
Editing an existing file in a subdirectory without staging it may leave
these times unchanged. Merge checks use commit ancestry and locally known refs.
The integration refs are the target of `origin/HEAD`, `origin/main`,
`origin/master`, and local `main` and `master`, excluding the checked-out
branch's own local ref. A squash merge alone does not establish that the
original commits are reachable.

### Preview and remove worktrees

```sh
aq wt clean --stale --dry-run
aq wt clean --prunable --repo ~/projects/example --dry-run
aq wt clean --dry-run --delete-branch=false /path/to/linked-worktree
aq wt clean --delete-branch=false /path/to/linked-worktree
```

`aq wt clean` requires a path, `--stale`, or `--prunable`. Choose a path to
remove a `recent`, `stale` or `prunable` worktree. Bulk selectors only pick
their matching state. `--force` can include a named `dirty`, `unpushed` or
`locked` worktree. The main checkout and any `in_use` or `unknown` worktree
are always protected. For missing paths outside a complete scan, pass
`--repo PATH` to identify the owning repository.

**Removing a worktree deletes its entire directory, including Git-ignored
files** such as `.env`, local databases and build caches. Every cleanup
preview includes that notice and marks targets selected for branch deletion.
Use `--dry-run` to review the plan and estimated disk space. A live run asks for confirmation unless
you pass `--yes`, and reports how much space was freed when cleanup completes. With `--json`, supply either `--dry-run` or `--yes`.
aq checks each target again immediately before removal and skips it if the
checks or plan identity no longer match. A partially failed removal is
reported separately and produces a nonzero exit status.
Git opens the path by name after the final check, leaving a short window in
which another process with the same UID can replace it.
[Security policy](../SECURITY.md#trust-model)

Local branches are kept by default. When enabled with `--delete-branch`
or configuration, aq only deletes a local branch after successful worktree
removal and renewed checks that the branch still points to the planned commit,
is merged into a designated integration ref, and is checked out nowhere else.
Integration branches themselves are protected. Pass `--delete-branch=false`
to keep branches regardless of the configured default.

### Worktree configuration

```toml
[worktrees]
scan_roots = []
stale_after = "7d"
delete_merged_branches = false
```

`scan_roots` adds directories to search to depth two. Use absolute paths,
`~` or paths starting with `~/`. `stale_after` must be a positive duration.
`delete_merged_branches` sets the default for `aq wt clean`. Cleanup is manual.
Existing configs without `[worktrees]` use these defaults. Remove the section
before downgrading to a binary that predates it, because older binaries reject
unknown keys.

### Recommended rules for coding agents

Copy this into your repository's `AGENTS.md` or `CLAUDE.md`.

```markdown
## Worktree hygiene

- You may remove a temporary Git worktree you created for the task without asking.
  Once authorized work is preserved and all dependent aq tasks and reservations
  have finished, move your shell outside the worktree and run
  `git worktree remove <path>` or `aq wt clean --delete-branch=false <path>`.
  Always pass `--delete-branch=false` to aq cleanup unless the user explicitly
  authorized branch deletion.
- Do not commit, push, or merge unasked just to make a worktree cleanable.
- Ask the user before removing a worktree you did not create, executing bulk
  cleanup (`--stale`, `--prunable`), using `--force`, or enabling
  `--delete-branch`. Inspect with `aq wt` or show the plan with
  `aq wt clean --stale --dry-run` before asking.
```

## Retention

Every 10 minutes and after recovery, the daemon deletes the logs of finished
items older than 7 days, including reservation teardown logs. The total limit
for `jobs/` is 5 GiB: when it is exceeded, the oldest finished items are
deleted. Active items, including `TEARDOWN_FAILED/UNKNOWN`, are kept. After
deletion `logs_pruned = true`, `aq logs` answers `removed by retention`, and
`aq result` does not show paths. Orphans with no DB row and inactive temporary
directories are removed after an hour.

Item history, their events/runs, incidents and rotated hook files are kept for
90 days. The host is measured every 30 seconds and kept for 30 days; for data
older than 2 days, the first row of each 10-minute bucket with a span of 600 s
remains.

New keys (a full example is in `deploy/config.example.toml`):

```toml
[profiles]
window = 10
memory_percentile = 90
duration_percentile = 90
limit_margin = 1.2
[scheduler]
backfill = true
[retention]
logs_max_age = "7d"
logs_max_total = "5G"
history_max_age = "90d"
samples_max_age = "30d"
samples_full_res = "2d"
[stats]
sample_interval = "30s"
agent_processes = ["claude", "openclaude", "codex", "opencode", "pi", "agy"]
```

Config durations support days: `7d`, `1d12h`. History takes 1–100 runs,
percentiles are 50–100, limit margin is 1–4. Retention values must be positive,
`samples_full_res < samples_max_age`, the total log limit is at least 256 MiB,
the host interval is from 5 s to 5 min; process names are non-empty and contain
no `/`. The names are the processes aq counts as agents when it measures memory,
in `aq top --sessions` and when it looks for the agent process a command was
started from (`openclaude` is OpenClaude, `opencode` is OpenCode, `pi` is Pi,
and `agy` is Antigravity). OpenClaude
gives its process this name through the terminal title; with
`CLAUDE_CODE_DISABLE_TERMINAL_TITLE` set the process stays `node`, and aq does
not count it as an agent. OpenCode V2 runs one shared background service for
the tools of all its sessions, and each terminal app is a process of its own.
In `aq top --sessions` the service is a single row (its own memory plus
everything it started) and each terminal app not started from another agent is
a row of its own; these rows show a PID and no session id, status or idle time,
because OpenCode keeps no session file. `opencode-pty` is not an agent (the
match is exact) and counts as run by the service while it is its child. The
memory of these rows counts toward `[sessions] alert_memory`; `sessions_idle`
does not see them, since their idle time is unknown. `opencode` is the name of
the native binary: an OpenCode started through a JS runtime under another name
is not counted until that name is added here. Both `openclaude` and `opencode`
are in the default list; a config written by an earlier version keeps its own
list, so add them there — the installer prints a hint while one is missing.

## Diagnostics: `aq doctor`

`aq doctor` checks cgroup v2, controller delegation, the presence of the slice,
that `MemoryMax` is really applied (a probe unit at 64M), the config, free
space, daemon availability, the systemd version and the runtime drop-in for
stopping tasks. Each error is marked with a code (`CGROUP_V2_MISSING`,
`CONTROLLER_MISSING`, `SLICE_MISSING`, `PROBE_FAILED`, `CONFIG_INVALID`,
`DISK_LOW`, `DAEMON_UNAVAILABLE`, `SYSTEMD_TOO_OLD`, `KILL_DROPIN_MISSING`) and
a hint. `IO_NOT_DELEGATED` is a warning, not a failure: tasks run, but record no
[disk writes](#disk-writes). `TMP_ON_DISK` (temp dirs fell back to the state
dir) and `TMP_LOW` (the queue holds for temp space) are warnings too.

For `ADAPTER_UNAVAILABLE`, check which client is affected. For example,
`adapter:codex` reports `FAIL` if the daemon cannot find `codex` on its `PATH`.
If you use Codex, set an absolute path in `command`. Otherwise you can omit
its block from an explicit `[[agents]]` list while keeping the adapters
you need. A missing optional `t3` produces a warning. After
[restarting the daemon](#changing-the-pool), run `aq doctor` again.
See [notifications](#notifications).

## Changing the pool

Edit `~/.config/agent-queue/config.toml` (`pool_memory`, `pool_cpus`,
`reserve_floor_percent`, etc.; all keys are described in
`deploy/config.example.toml`) and restart the daemon:

```sh
systemctl --user restart aq.service
```

Running tasks are not interrupted when the daemon restarts: they are separate
systemd units, and the new daemon picks up their state and results. A waiting
`aq wait` reconnects for up to 10 minutes (it prints
`aq: lost the daemon (restart?); reconnecting` to stderr) and then reports the
result as usual. On a clean stop the daemon saves the run samples of running
tasks and the guard history, and restores them on start; after a crash they are
lost. Each restart is an operator event `daemon_restarted` (version, clean or
not, what was picked up), sent to the webhook if one is configured.

## OOM and other failures

If a task exceeds `--memory`, the kernel kills it inside its cgroup, and
`aq wait` exits with code 2. Details:

```sh
aq status <id>                    # OOM reason, memory peak
journalctl --user -u aq-<id>      # the task unit's journal (systemd: oom-kill, etc.)
aq logs <id> --stream stderr
```

`OOM_GROUP` means the task was killed by the pool limit (`aq.slice`): increase
`--memory` or reduce the command's parallelism. `OOM_HOST_GUARD` means the host
guard, which temporarily lowered the slice ceiling because the machine was short
of memory, usually because of something outside aq: a larger `--memory` does
not help, run it again once memory is back. Each time the guard's ceiling makes
the kernel kill in the slice, aq records who held memory then (at most every 5
minutes; a ceiling below the pool that kills nothing is not recorded): the largest cgroups
and processes (with the agent that started each, if any) and the memory in no
cgroup (kernel, drivers, zram). `aq stats`
shows the count and the latest three under Incidents ("host guard cut the aq
slice N times"), `aq stats export --table incidents` all of them as
`guard_engaged`.

## Cancellation

```sh
aq cancel <id> [--reason "..."]
```

A queued task is removed immediately. For a running task, the whole unit is
stopped: systemd sends SIGTERM, and after `cancel_grace` (default 10 s) SIGKILL
to all processes in the cgroup, including those that went into `setsid` and
daemonized descendants.

## Reservations

A reservation is needed when the memory is taken not by the command itself but
by something that outlives it or lives outside its cgroup: a compose stand
(database, broker, application services) or containers that tests start through
testcontainers. Containers run in the dockerd cgroup, the task's limits do not
apply to them, and without a reservation the pool does not know about them. A
reservation takes the stand's memory (and CPU, if needed) in the pool in advance
for a given time, along with a budget for the tasks that will work with the
stand.

```sh
cat > teardown.sh <<'EOF'
docker compose -p myapp-e2e down -v --remove-orphans
EOF

out=$(aq reserve --memory 6G --cpus 2 --task-memory 4G --task-cpus 4 \
  --ttl 2h --teardown teardown.sh --docker-project myapp-e2e)
# out: "<id> GRANTED" or "<id> QUEUED position=… blocked_by=…"
id=${out%% *}
aq wait "$id"                      # waits for the grant; code 0 = GRANTED/EXPIRING
docker compose -p myapp-e2e up -d  # bring the stand up only after the grant
```

- `--memory` (required): the stand's memory; `--cpus`: the stand's CPU
  (default 0).
- `--task-memory` and `--task-cpus`: the budget for nested tasks
  (`submit --within`); they are set only together: minimum `64M` and 1 CPU.
- `--ttl` (required): the reservation lifetime, counted from the grant; no more
  than `max_ttl` (24 h).
- `--teardown` (required): the teardown script file (up to 64 KiB).
- `--docker-project`: the stand's compose project. Every 5 s the daemon
  measures, through `/var/run/docker.sock`, the memory of containers labeled
  `com.docker.compose.project=<project>` and counts as not yet used only the
  difference between the declared and the measured amount. Without
  `--docker-project`, the stand's whole `--memory` counts as unused for the
  entire life of the reservation: this is safe, but memory is underused. One
  project can belong to only one unfinished reservation (until it is
  `TORN_DOWN`, `RELEASED` or `CANCELLED`). If the stand exceeded the declared
  amount, a notification is recorded, with the measured amount as a percentage
  of the declared one and the three largest containers (by compose service or
  name). A container counts its `memory.current` minus inactive file cache.
- `--name`, `--key`, `--session`, `--priority`, `--env K=V`, `--json`: as for
  `submit`. `--name` also keys the reservation's history (`<repo root>:<name>`,
  shared by worktrees), see below.

The stand and the task budget together occupy the pool until the reservation is
released. With a stable `--name`, a reservation is charged what its earlier
reservations of that name used, as a task is charged from its profile: the
highest measured stand peak (only with `--docker-project`) and the highest
memory its nested tasks used at once, each over the last `[profiles] window`
(10) reservations that recorded it, × `limit_margin` (1.2), never more than
declared. `--memory` and `--task-memory` stay the ceilings: nested tasks are
admitted within the declared budget, and `stand_over_declared` compares with
`--memory`. `aq status` shows `(charged … by history)` on the `stand:` and
`budget:` lines, `--json` has `memory_expected` and `task_memory_expected`. A reservation is queued the same way as a task, and `aq reserve`
answers after the nearest admission pass: `GRANTED` right away if it fit,
otherwise `QUEUED` with the position and the reason for waiting.

### The teardown script

On `reserve`, the client sends the contents of the script, and the daemon keeps
a copy in `jobs/<id>/teardown.sh`. When the lifetime ends, the daemon runs
`bash <copy>` as a separate unit `aq-teardown-<id>.service` in the slice
`aqtd.slice`: outside the pool, with the limits `teardown_memory`, 1 CPU and
`teardown_timeout` (default 5 min). The script must be:

- **self-contained**: it must not depend on files in the working directory,
  because the worktree may be deleted by the time of teardown. The script's cwd
  is the reservation's original directory if it still exists, otherwise the
  empty service directory `jobs/<id>/teardown-<n>/cwd`; the original path is
  passed in `AQ_ORIGINAL_CWD`, and the reservation id in `AQ_RESERVATION_ID`;
- **idempotent**: running it again is safe: `docker compose -p <project>
  down`, not "delete what I created".

The script's environment is captured at `reserve`: the same as for `submit`,
plus `DOCKER_HOST`, `DOCKER_CONTEXT`, `DOCKER_CONFIG` and `--env`.

### Tasks on a stand: `submit --within`

pytest against a stand, like tests that start containers themselves through
testcontainers, run inside a reservation:

```sh
aq submit --within "$id" --memory 3G --cpus 4 --timeout 30m -- \
  bash -lc 'pytest -n "$AQ_CPUS" tests/e2e'
```

A nested task does not go through admission to the pool again and does not wait
in the queue: it starts immediately, within the reservation's budget. If the sum
of `expected` of the unfinished nested tasks together with the new one exceeds
`--task-memory`, or the sum of their CPUs exceeds `--task-cpus`, `submit`
refuses at once (`REJECTED`, "task budget", code 5). This way two agents that
each got a reservation do not block each other. Containers started by the task
itself live in the dockerd cgroup, not the task's: include their memory in the
reservation's `--memory` (the `--docker-project` measurement sees only the
containers of the compose project), and have the teardown script remove them
too.

### Extending and releasing

```sh
aq extend "$id" --ttl 1h   # expiry will be no earlier than 1 h from now
aq release "$id"           # the agent shut the stand down itself: release without the script
```

`extend` does not add to the lifetime; it sets "no earlier than now + D", so
repeating it is safe; you can extend in `GRANTED` and `EXPIRING`. `release`
releases a granted reservation if it has no unfinished nested tasks, and cancels
a queued reservation (`CANCELLED`). `aq cancel` on a reservation works only
while it is queued. `release` also prints how the peaks compared with what was
declared, by the same thresholds as for tasks: the stand's measured peak against
`--memory` (with `--docker-project`) and the most its nested tasks used at once
against `--task-memory`, with the amount to declare next time (peak × 1.2):
`… RELEASED stand peak 1.1 GiB is 32% of declared 3.4 GiB (overestimated: next
time --memory 1.3 GiB); task budget peak 1.0 GiB is 25% of declared 4.0 GiB
(overestimated: next time --task-memory 1.2 GiB)`. It stays in the diagnostic of `aq result`, and `aq status`
shows both peaks on the `stand:` and `budget:` lines.

### Containers outside a compose project

aq measures a stand by the label `com.docker.compose.project`, which compose
sets and other tools do not:

- **testcontainers** and other test code that starts containers: run it with
  `aq submit --within RES_ID` of a reservation with `--docker-project`, and give
  each container the label `com.docker.compose.project=$AQ_DOCKER_PROJECT` (the
  container request's labels). If the containers cannot be labeled, size the
  reservation's `--memory` for them and leave `--docker-project` out: the whole
  stand then counts as in use.
- **`docker build`** runs in dockerd/buildkit, not in the task's cgroup, so the
  task's peak shows a few MiB whatever the build uses. Reserve the build's memory
  as a stand without `--docker-project` and run the build with
  `aq submit --within RES_ID`.

### Idle reservations

A granted reservation with `--docker-project` that for `[reservations]
idle_after` (10 minutes; `"0s"` turns it off) has run no nested task while its
docker project had no running container gets a `reservation_idle` event, for
the session and the operator: `reservation … holds 1.5 GiB stand + 256 MiB task
budget and 2 cpus, but for 10m0s no nested task ran and docker project … had no
container; aq release … if you no longer need it`. It comes once per idle
stretch and again after the next one; it also wakes `aq wait --until expiring`.
Release a reservation between batches of work and reserve again for the next
one: the history keeps the next reservation cheap. A reservation without a
docker project is not watched, since aq cannot tell whether its stand is up.

### Expiry and failed teardown

- `expiry_warning` (15 min) before the end of the lifetime, the reservation
  moves to `EXPIRING`, and a warning is recorded: "extend or it will be torn
  down".
- When the lifetime ends, the reservation moves to `TEARING_DOWN` and the
  teardown script runs (no more than `teardown_concurrency` at a time; the rest
  wait for a slot in `EXPIRING`). Exit code 0 → `TORN_DOWN`, the memory returns
  to the pool.
- If nested tasks are still running in the reservation, it is not torn down: the
  lifetime is pushed to their deadline (`started_at + timeout + 2 ×
  cancel_grace`), `aq status` shows `ttl held: yes`, and new `--within`
  submissions are rejected. As soon as the last nested task has finished, the
  reservation is torn down immediately, without waiting for the pushed lifetime.
- A nonzero exit code, timeout or OOM of the script → `TEARDOWN_FAILED`; the
  teardown unit disappeared without a result → `TEARDOWN_UNKNOWN`. In both cases
  the reservation **stays accounted in the pool**, and there are no automatic
  retries. Sort out the stand (`aq logs <id> --stream stderr` shows the logs of
  the last attempt; all attempts are in `jobs/<id>/teardown-<n>/`) and choose:

```sh
aq teardown --retry "$id"  # run the teardown script again
aq release --force "$id"   # the stand was removed by hand: release without the script
```

A crash or restart of the daemon does not interrupt teardown: the unit runs on
its own, and the new daemon picks up its result.

`aq wait` codes for a reservation (returned as soon as the reservation leaves
the queue):

| Code | Meaning |
|---|---|
| 0 | `GRANTED`, `EXPIRING`: the reservation is granted |
| 4 | `CANCELLED` |
| 5 | `REJECTED` |
| 6 | the reservation is no longer held: `RELEASED`, `TEARING_DOWN`, `TORN_DOWN`, `TEARDOWN_FAILED`, `TEARDOWN_UNKNOWN` |

Notifications about a grant from the queue, expiry and exceeding the declared
amount go to the owner; expiry, holds by tasks, the outcome and forced teardown
go to the operator (see below).

## Notifications

Start with the [client table](../README.md#using-aq-with-coding-agents).
With `client-wait` the client runs `aq wait ID`. With `push` the daemon
runs a delivery command. Check the `adapter:NAME` line in `aq doctor`.
If a command is missing, check the service's `PATH` or use an absolute
path in `command`. For a new client, see the
[sample adapter](../CONTRIBUTING.md#adding-an-agent-client).

### How aq identifies a session

The client detects the session from the agent process aq was started from (a
process named in `stats.agent_processes`: Codex, Claude Code, OpenClaude,
OpenCode, Pi, Antigravity). First the agent's own identity variable, absent from the agent's
start environment or different there (Codex `CODEX_THREAD_ID`, Claude
`CLAUDE_CODE_SESSION_ID`, OpenCode `OPENCODE_SESSION_ID`, Antigravity
`ANTIGRAVITY_CONVERSATION_ID`), then that agent's
session file (`~/.claude/sessions/<pid>.json`,
`~/.openclaude/sessions/<pid>.json`), which is how OpenClaude is recognized: it
exports no variable; OpenCode and Antigravity have no aq session file. The files are looked for
under the command's `HOME`, then under the home the agent itself was started
with, so a command run with `env -i` still finds them. Without an agent among
the ancestors (a plain shell, tmux, a systemd unit) the variables of the
configured adapters decide as before, and several non-empty ones are ambiguous:
submit/reserve exit with code 64, and MCP requires explicit `client` and
`session_id`. `AQ_NO_PARENT_SESSION=1` turns the ancestor lookup off.
`--client NAME --session S` set them explicitly and turn the lookup off;
`--no-notify` on submit/reserve turns off only session notifications. Without a
detected session the CLI works as `cli`. A push adapter that is named but has
no session is an error; a delivery command missing from the daemon's PATH
rejects the request before it is saved. The service PATH includes
`%h/.local/bin:/usr/local/bin:/usr/bin:/bin`.

OpenCode gives every tool shell `OPENCODE_SESSION_ID`, and a subagent's shell
the subagent's own id: a subagent's tasks are filed under the subagent's
session, which the parent's `aq list --mine` does not show. For a command from
OpenCode the nearest agent is its shared background service (`opencode-pty` in
between is not an agent). While the config holds both the `opencode` process
name and the `opencode` adapter (the defaults), a command with the variable
belongs to its OpenCode session and a command without it to `cli`, never to
another agent's session; with only one of the two entries this does not
hold, see [Installation](#installation). If aq still cannot tell,
`--client NAME --session "$OPENCODE_SESSION_ID"` sets the session (`NAME` is
the adapter's name in the config, `opencode` unless renamed); in MCP
OpenCode names the calling session in the request itself, see [MCP](#mcp).

A Codex multi-agent v2 sub-agent has its own `CODEX_THREAD_ID`, but Codex
refuses `codex queue` into a sub-agent's thread. When the session (detected or
given with `--session`) is such a sub-agent, aq records the thread above it in
the sub-agent tree instead, read from the `session_meta` line of its rollout in
`$CODEX_HOME/sessions` (default `~/.codex`). The parent session then receives
the item's notifications; `aq list --mine` and `aq list --session` from the
sub-agent find its items under that thread, alongside the parent's own. A
sub-agent that needs the outcome before it finishes waits with `aq wait ID`.
When the rollout cannot be read the id is kept as given.

A custom adapter can deliver notifications through a command you provide:

```toml
[[agents]]
name = "example-agent"
identity_env = "EXAMPLE_AGENT_SESSION_ID"
delivery = "push"
command = ["/path/to/send-notification", "{session}", "{text}"]
```

If there is at least one `[[agents]]`, the list **replaces** the defaults
entirely: `t3` and `codex` (push), `claude`, `opencode`, `pi` and `agy` (`client-wait`). A config
with its own list needs entries for T3 Code (`identity_env = "T3CODE_THREAD_ID"`,
`delivery = "push"`, `command = ["t3", "thread", "send", "{session}", "{text}"]`),
OpenCode (`identity_env = "OPENCODE_SESSION_ID"`, `delivery = "client-wait"`),
Pi (`PI_SESSION_ID`) and Antigravity (`ANTIGRAVITY_CONVERSATION_ID`); the installer prints a
hint while any is missing. The command is argv with no shell; `{event_id}`,
`{item_id}`, `{kind}` are also supported. `delivery = "client-wait"` requires an
empty command.

Inside T3 Code (`T3CODE_THREAD_ID` set), the `t3` adapter takes precedence over
the hosted agent's own variable or session file so the daemon wakes the T3 Code
thread directly via `t3 thread send` (including Codex, where `codex queue`
targets the standalone Codex daemon rather than T3 Code's managed server, and
client-wait agents such as Pi or Antigravity when T3 Code exposes
`T3CODE_THREAD_ID`). A standalone agent started manually inside a T3 agent's
shell keeps its own identity. The default `t3` command targets the single
default `~/.t3` instance; for a non-default `T3CODE_HOME`, add `"--base-dir",
"/path/to/t3-home"` to the adapter's `command`, and use an absolute path if
`t3` is outside the service `PATH`. On hosts without `t3` installed, `aq
doctor` reports the missing `t3` adapter as a warning rather than a failure,
while actual `t3` submissions are still rejected until `t3` is available.

Outside T3 Code, after submit/reserve Claude starts `aq wait ID` with `run_in_background` and
ends its turn; OpenCode does the same with its `shell` tool (`background:
true`) and Antigravity (`agy`) with `run_command` (`WaitMsBeforeAsync: 500`,
using `BypassSandbox: true` when the terminal sandbox blocks the daemon socket);
none of them uses push delivery; Codex gets a ping automatically. `aq wait
RES_ID --until expiring` waits for the warning about expiry, about the stand
exceeding its declared amount, or about the reservation sitting idle. If it
returned with `GRANTED`/`stand_over_declared`/`reservation_idle`, handle and
acknowledge the event, then start this waiter again in the background for the
future expiry.

```sh
aq list --mine             # own active items + finished ones with unacknowledged events
aq list --session SESSION  # explicit filter
aq result ITEM_ID
aq ack EVENT_ID            # after the result is written to a checkpoint
```

An event is saved atomically together with the state change. Push/webhook are
retried with backoff and jitter until delivery succeeds (sent); sent without an
ack does not wake the session again. A daemon crash can produce a duplicate with
the same event_id: check the receipt and skip events that were already handled.
An ack before the event is picked up cancels the delivery; after pickup, a ping
may still arrive. A message delivered a minute or more after its event says so
on its second line (`delayed 6m0s (delivery was retried): the event is from …;
check aq result before acting on it`). `aq wait` shows the delivered event IDs; an interrupted waiter
can be started again.

Operator alerts are enabled through the config:

```toml
[webhook]
url = "https://hooks.example.org/aq"
token_file = "/absolute/path/to/token"
timeout = "10s"
```

A POST with `Content-Type: application/json`, `Idempotency-Key: EVENT_ID`, and
with a token, `Authorization: Bearer TOKEN`. The token is re-read on every
attempt. The body contains `event_id, kind, audience, item_id, item_kind, item_name, state,
reason, project, session_id, client_type, detail, text, created_at` (RFC3339).
Notifications contain no env values, teardown script or logs; the text is
limited to 8 KiB. Without a URL, operator events are saved as skipped. After
`give_up_after`, a failed delivery becomes failed; a session delivery failure
creates `delivery_failed` for the operator, an operator delivery failure is only
logged. Thresholds and timeouts are in `[notify]` of the example config.
`aq doctor` shows `ADAPTER_UNAVAILABLE`, `WEBHOOK_FAILING`, and also a disabled
webhook.

To get the alerts in Telegram, run [Gong](https://github.com/creatorofuniverses/gong)
with its own bot and set `format = "gong"`: aq then sends Gong's `/notify`
request instead of its own JSON — an HTML message (kind, item, state, detail and
`aq result ID`) led by a status mark (✅ done, ❌ failed, ⚠️ needs a look,
⏸️ admission closed, ⏳ expiring or held, ❓ unknown, 🔄 daemon restarted),
`level` by severity (`error` for failed teardowns and
infrastructure failures, `warning` for closed admission, forced releases,
oversized stands and disk, temporary storage, swap and session alerts, `info`
for their all-clears) and the event kind as `category`. Put Gong's `api_token` in
`token_file`.

```toml
[webhook]
url = "http://127.0.0.1:8082/notify"
token_file = "/home/USER/.config/agent-queue/gong-token"
format = "gong"
```

The daemon sends operator events for high `/tmp` usage, high swap usage,
agent session memory, idle sessions, and orphan or candidate items in `/tmp`.
The first four alarms use the average over `[alerts].window`. The `/tmp` usage
alarm uses the larger of the byte and inode percentages. An episode opens
at the configured threshold and clears below half of it. The orphan alarm
requires two complete scheduled scans to open or clear. Set an individual threshold
to zero to disable its alarm. The `[tmp]`, `[host]`, and `[sessions]` tables
in the example config list the thresholds.

If a `/tmp` scan stays in progress for two scan intervals, the daemon logs
one warning for that scan. The interval is set by `tmp.scan_interval`.

## Pi

Install [Pi](https://pi.dev/) separately. The aq installer puts the skill in
`~/.pi/agent/skills/aq` and the session extension in
`~/.pi/agent/extensions/agent-queue`. Start a new Pi session or run
`/reload` so Pi loads the files.

The default aq config includes Pi. If your config explicitly lists
`stats.agent_processes`, add `"pi"` to it. If it defines its own
`[[agents]]` list, add this entry at the top level, before the next
unrelated table:

```toml
[[agents]]
name = "pi"
identity_env = "PI_SESSION_ID"
delivery = "client-wait"
```

If your config already uses `name = "pi"` for a custom adapter, choose an unused
name for the new entry. If the old entry is the former `PI_SESSION` push example
and you no longer use it, replace it with this entry.

With the extension active, `aq top --sessions` shows session information
alongside Pi's memory and swap. The extension records only the current
session's ID, name, cwd and activity status along with its process identity
in `pi-sessions/` next to the aq socket. Without the extension Pi still
counts toward agent memory. The session extension uses `AQ_RUNTIME_DIR`
or defaults to `$XDG_RUNTIME_DIR/agent-queue`.

Run aq commands from Pi's shell as usual. `aq submit` and `aq reserve`
associate items with the current session, and `aq list --mine` shows them.
Use `aq wait ID` to collect the result. Pi's client-wait delivery does not
start a new Pi turn.

To use Pi's builtin MCP client, register aq and let it access the same
config and runtime directory as the shell. With direct exposure, tools
include `mcp__aq__queue_submit`. The same session extension identifies
both CLI and MCP requests. If a command or MCP call reports a missing session,
check that `/reload` loads the aq session extension and that aq has the `pi`
process name and an adapter on `PI_SESSION_ID`.

```sh
pi mcp add aq --exposure direct -- "$HOME/.local/bin/aq" mcp
```

## MCP

The same binary works as a stdio MCP server; the daemon must be started
separately. Connection examples (run them yourself):

```sh
claude mcp add --transport stdio aq -- /home/USER/.local/bin/aq mcp
openclaude mcp add --transport stdio aq -- /home/USER/.local/bin/aq mcp
opencode mcp add aq --global -- /home/USER/.local/bin/aq mcp
```

`opencode mcp add` writes the server into the global OpenCode config, updating
an existing `~/.config/opencode/opencode.jsonc` in place.

In the Codex config:

```toml
[mcp_servers.aq]
command = "/home/USER/.local/bin/aq"
args = ["mcp"]
env_vars = ["XDG_RUNTIME_DIR"]
```

Or set `[mcp_servers.aq.env] AQ_RUNTIME_DIR = "/run/user/1000/agent-queue"`
(for your own UID); with non-standard paths, also AQ_STATE_DIR and AQ_CONFIG.
Codex 0.164 filters the MCP environment: the session is not passed automatically.
For `queue_submit`/`queue_reserve`, pass the **client and session_id** of the
current session explicitly, or deliberately `no_notify: true`. An unknown
identity is an error, not a silent disabling of notifications. If the launcher
passed the correct session variable in the MCP env explicitly, aq will detect
it.

OpenCode needs neither: it names the session a call is made for in the request
metadata (`_meta["ai.opencode/sessionID"]`), and aq uses it for
`queue_submit`, `queue_reserve` and `queue_list` with `mine` when the config
holds exactly one adapter with `identity_env = "OPENCODE_SESSION_ID"`. The
order is: explicit arguments, then the call's metadata, then the process. With
usable metadata aq does not look at the process at all: a `client` naming the
OpenCode adapter takes its session from `session_id`, else from the call;
`session_id` without `client` belongs to OpenCode; a `client` naming another
adapter (`codex`, `claude`) needs an explicit `session_id`, otherwise the
answer is `session identity unknown`, whatever `no_notify` says, because that
adapter's variable in the environment of `aq mcp` may be one the OpenCode
service inherited from an outer agent. `client: "cli"` is still the explicit
"no session": without `no_notify: true` it is refused as before. Calls without
the metadata behave as before, so Claude Code and Codex are not affected.

Tools: queue_submit, queue_reserve, queue_extend, queue_release,
queue_cancel, queue_status, queue_result, queue_list, queue_ack, queue_logs, queue_estimate.
In OpenCode they arrive as `tools.aq.queue_submit(…)` through `execute` in Code
Mode (the default) or, with the server registered as `"codemode": false`, as
direct tools `aq_queue_submit` …; pass neither `client` nor `session_id`.
OpenCode can leave the metadata out, and its key can change with an update: if
a call is still answered `session identity unknown`, `queue_submit` and
`queue_reserve` take `client` with the name of the OpenCode adapter from the
config (`opencode` by default) and `session_id` from the tool shell's
`$OPENCODE_SESSION_ID`; `queue_list` has no `client`, pass `session_id` alone.
`cwd` and `teardown_file` are absolute; queue_logs: tail 1..2000 (default 200),
no follow. After an MCP submission, Claude Code, OpenCode and Antigravity
start `aq wait ID` in the background. In Pi, run `aq wait ID` from its shell
to collect the result. Codex receives a push from the daemon.

## Hook

`aq hook pretooluse` gently reminds about a heavy command run outside aq:
pytest with `-n`, compose up/run, docker run. It does not contact the daemon,
does not block, and stays silent on error. Patterns are in `[hook].patterns`;
segments already run through `aq` and the bodies of here-documents (text a
command writes, such as a file that mentions `pytest -n 8`) are skipped.
The hook-hits.jsonl counter records only the time, the pattern index and the
client, without the command text; it rotates after 1 MiB.

Installation does not change hook settings. Merge the fragment you need,
[Claude](../deploy/hooks/claude-settings.json) or [Codex](../deploy/hooks/codex-hooks.json),
into the client's settings by hand (do not overwrite existing hooks). The
Claude fragment also suits OpenClaude (`~/.openclaude/settings.json`, same
format). There is no hook for OpenCode (it has plugins, not `settings.json`
hooks) or Antigravity (its `PreToolUse` hook requires a permission decision
rather than an advisory-only context note), and aq ships none for them. Pi
uses the aq skill for queueing guidance. The matcher is `Bash` in both hook
fragments.
Codex requires you to trust the new definition through `/hooks`.
The aq skill ([Claude](../deploy/skills/claude/aq/SKILL.md),
[Codex](../deploy/skills/codex/aq/SKILL.md),
[OpenCode](../deploy/skills/opencode/aq/SKILL.md),
[Pi](../deploy/skills/pi/aq/SKILL.md),
[Antigravity](../deploy/skills/agy/aq/SKILL.md))
describes how an agent should work with aq: what counts as heavy, how to
estimate memory, when to `submit` and when to `reserve` with a stand, how to get
the result and clean up after itself. OpenCode also reads `~/.claude/skills`,
but for the same skill id its own `~/.config/opencode/skills` wins, so it gets
its own copy there, written for its tools.

## Recovery

- If the daemon crashed or was restarted, tasks keep running on their own; at
  startup the daemon reconciles the DB with systemd and collects the results of
  tasks that finished (the task unit's `ExecStopPost` writes them to
  `jobs/<id>/result.json`). A task whose unit disappeared without a result gets
  `LOST`.
- `systemd` restarts a crashed daemon by itself (`Restart=on-failure`).
- `aq wait` survives a restart: it reconnects and reports the result. Operator
  alerts get a `daemon_restarted` event saying whether the stop was clean.
- While the daemon is recovering, new tasks do not start.

## Limitations of the current version

- The death of a reservation's owner session is not detected; there is no
  automatic teardown on that basis.
- Estimates do not guarantee a start time; per-second CPU samples of tasks are
  not collected yet.
- Linux with systemd and cgroup v2 only, user mode only.

## Development

Run tests as an unprivileged user. The `just test-install` recipe needs
ripgrep (`rg`). See [Contributing](../CONTRIBUTING.md#adding-an-agent-client)
to add a client and verify that events reach the right session.

```sh
just build              # bin/aq
just test               # go test -race ./...
just test-integration   # go test -tags integration -p 1 ./... (real systemd)
just test-install       # install/uninstall recipes into a temporary directory
```

The integration and e2e tests (`test/e2e/`) start real units in separate slices
`aqtest.slice` and `aqe2e.slice` with a 1 GiB pool (reservation teardowns go in
`aqtesttd.slice` and `aqe2etd.slice`) and stop them afterwards; the installed
`aq.service` is not needed for them.

## Further reading

- [docs/architecture.md](architecture.md) — how aq works and why: execution
  model, admission and backfill, reservations, profiles, notifications,
  recovery, design decisions and known limitations.
- [CONTRIBUTING.md](../CONTRIBUTING.md) — development setup and change guidelines.

## License

[MIT](../LICENSE)
