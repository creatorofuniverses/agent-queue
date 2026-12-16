English · [Русский](README.ru.md)

# aq — a shared job queue for coding agents on Linux

[![CI](https://github.com/creatorofuniverses/agent-queue/actions/workflows/ci.yml/badge.svg)](https://github.com/creatorofuniverses/agent-queue/actions/workflows/ci.yml)
[![License: MIT](https://img.shields.io/badge/license-MIT-blue.svg)](LICENSE)
[![Platform: Linux](https://img.shields.io/badge/platform-Linux%20(systemd%20%2B%20cgroup%20v2)-informational)](docs/guide.md#installation)

![A build takes 12 GiB and lint takes 4 GiB of a 16 GiB pool. Tests need the full 16 GiB and wait.](docs/assets/aq-header.svg)

**aq helps you and your coding agents share RAM and CPUs on one machine.**
Submit a build or test run with a memory limit, CPU budget and timeout.
Jobs run in parallel when they fit. If a job has to wait, `aq list` shows why.

In the diagram, the build has 12 of the 16 GiB. Tests need all 16 GiB,
but lint fits in the remaining 4 GiB. If aq expects lint to finish before
tests can start, it lets lint go first. This is called
[backfill](docs/guide.md#profiles-and-estimates).

[Start here](#start-here) · [Connect an agent](#using-aq-with-coding-agents) · [User guide](docs/guide.md) · [Contributing](#contributing)

## Start here

You need **Linux, systemd 254 or newer, and cgroup v2** with the `memory`, `cpu`
and `pids` controllers delegated to your user. Building requires **Go 1.26** and
[just](https://github.com/casey/just). There is no macOS or Windows backend.

### 1. Size the pool

```sh
git clone https://github.com/creatorofuniverses/agent-queue.git
cd agent-queue
mkdir -p ~/.config/agent-queue
test -e ~/.config/agent-queue/config.toml || \
  cp deploy/config.example.toml ~/.config/agent-queue/config.toml
```

Open `~/.config/agent-queue/config.toml`. The defaults are **16 GiB and 16 CPUs**.
Leave at least the configured memory reserve for the host (10% by default)
and keep the CPU count within the machine's capacity. For example, on a
16 GiB machine with 8 CPUs, you could start with these values at the top
of the file.

```toml
pool_memory = "8G"
pool_cpus = 4
```

### 2. Install and check aq

```sh
just install
export PATH="$HOME/.local/bin:$PATH"
aq doctor
```

The installer starts a systemd user service and installs the agent skills.
The [installer](docs/guide.md#installation) preserves existing configuration. If you see `FAIL`, check the
[diagnostics guide](docs/guide.md#diagnostics-aq-doctor). An
`IO_NOT_DELEGATED` warning means jobs can run but aq cannot measure their disk writes.

### 3. Run your first job

```sh
id=$(aq submit --client cli --memory 64M --cpus 1 --timeout 1m -- /usr/bin/printf 'Hello from aq!\n')
aq wait "$id"
aq logs "$id"
```

`submit` returns a job ID. `wait` waits for the result and exits with code 0
on success. `logs` should print `Hello from aq!`. The explicit `--client cli`
lets you try this without notifying an agent session.

Now switch to your project's directory. If it uses Make, try this example
with limits that suit your build.

```sh
id=$(aq submit --name build --memory 4G --cpus 2 --timeout 30m -- make -j2)
aq status "$id"
aq wait "$id"
aq logs "$id" --tail 50
```

aq runs the command directly, without a shell. The CPU quota limits CPU time.
Set worker count separately, as with `-j2` above. See [running tasks](docs/guide.md#running-tasks)
to pass the count via `$AQ_CPUS`.

## Everyday commands

| What you want to do | Command |
|---|---|
| See active work and why it is waiting | `aq list` |
| Inspect one job | `aq status ID` |
| Read its output | `aq logs ID --tail 50` |
| Stop a job | `aq cancel ID` |
| See a snapshot of the machine and pool | `aq top` |
| Inspect each agent session's memory, swap and idle time | `aq top --sessions` |
| See what takes up space in `/tmp` | `aq tmp` |
| Preview orphan cleanup in `/tmp` | `aq tmp clean --orphans --dry-run` |
| List linked Git worktrees and see their state | `aq wt` |
| Preview cleanup of stale Git worktrees | `aq wt clean --stale --dry-run` |
| Feed a panel or status bar (JSON) | `aq dashboard` |
| Summarize the last week | `aq stats --since 7d` |
| See who wrote to the disk, by source | `aq stats disk` |
| Find reservations that hold memory they never use | `aq stats reservations` |
| Learn a command's options | `aq help COMMAND` |

Use `--json` on viewing commands for structured output. If a job fails, start
with `aq status ID` and `aq logs ID --stream stderr`; the guide explains
[exit codes](docs/guide.md#watching-and-waiting) and [memory failures](docs/guide.md#oom-and-other-failures).

## Using aq with coding agents

Try asking your agent to do the following.

> Run the full test suite through aq and report the result.

Check `aq list` in another terminal. The installed skills help the
agent pick limits. Commands it runs directly stay outside the queue.

| Client | Included | How the result arrives by default |
|---|---|---|
| Codex | Skill | The daemon sends a message via `codex queue` |
| Claude Code, OpenClaude, OpenCode, Antigravity | Skill | The agent starts `aq wait ID` in the background |
| [Pi](docs/guide.md#pi) | Skill and session extension | The agent calls `aq wait ID` when it needs the result |
| T3 Code | Adapter for sessions hosted in T3 | The daemon sends a message via `t3 thread send` |

Check [notification setup](docs/guide.md#notifications) for message delivery.
You can also connect [MCP](docs/guide.md#mcp) or enable [reminder hooks](docs/guide.md#hook)
for Claude Code, OpenClaude and Codex. Hooks leave the decision to the agent.
[Missing your client?](#contributing)

## What you get

One Go binary provides the CLI, daemon and MCP server. Each job runs in its
own systemd unit with cgroup v2 limits. These reduce the risk of running out
of memory, though the host can still run out.

- **Recurring jobs.** Use a stable `--name` so aq can [estimate memory and duration](docs/guide.md#profiles-and-estimates) from previous runs.
- **Docker Compose.** Containers run outside task limits. [Reserve capacity](docs/guide.md#reservations) with `aq reserve` and run tests with `--within`.
- **Memory and disk.** `aq top --sessions` shows memory per session. You can [track disk writes](docs/guide.md#disk-writes) and [configure temporary file cleanup](docs/guide.md#temporary-files-and-session-alerts).
- **Git worktrees.** `aq wt` finds linked worktrees and shows which are stale. Preview and remove selected worktrees manually with `aq wt clean`. See [Git worktrees](docs/guide.md#git-worktrees).

<details>
<summary>Example output of aq top</summary>

```text
$ aq top
Host memory
  ██████████░░░░░░░░░░░░░░░░░░░░ 10.0 GiB used of 31.1 GiB · 21.0 GiB available
  swap 2.3 GiB · pressure (PSI full avg10) 0.00

Who uses it
  claude (1)     █░░░░░░░░░░░░░░░░░░░░░░░ 312 MiB
  codex (2)      ██░░░░░░░░░░░░░░░░░░░░░░ 684 MiB
  opencode (1)   █░░░░░░░░░░░░░░░░░░░░░░░ 520 MiB
  docker         ██░░░░░░░░░░░░░░░░░░░░░░ 890 MiB
  aq tasks       ████████░░░░░░░░░░░░░░░░ 4.2 GiB

aq commitments
  memory         ██████░░░░░░░░░░░░░░░░░░ 6.0 GiB / 27.0 GiB pool
  cpus           ████░░░░░░░░░░░░░░░░░░░░ 4 / 16 cpus

Temp dirs
  space          ███████░░░░░░░░░░░░░░░░░ 4.7 GiB used of 15.5 GiB · orphans 1.8 GiB
  /tmp/aq-1000-aq · tmpfs: temp files count as task memory
```

</details>

## Contributing

If your client is missing, you can start with the CLI or MCP.
[Open an issue](https://github.com/creatorofuniverses/agent-queue/issues/new)
describing how the client runs commands, identifies a session and receives
results. A working configuration, a skill or a fix for a confusing step is
welcome. See [Adding an agent client](CONTRIBUTING.md#adding-an-agent-client)
for a sample adapter and ways to test it.

## Why aq cares about your SSD

<details>
<summary>How temporary files affect disk writes</summary>

On my workstation, a dozen coding agents running full test suites
around the clock wrote **1.2 TB to the NVMe drive in five hours**. The drive
reported 16% wear after 28 TB written: at that rate it would have reached its
rated life in about a month.

Much of the load came from small writes. Test databases call `fsync`
frequently, and pytest can create and delete tens of thousands of temporary
files per run. Several agents repeating this around the clock put a CI
server's workload on a consumer SSD.

Here's how aq helps.

- Each task gets a private `$TMPDIR`. When `/tmp` is tmpfs, files there
  [count against task memory](docs/guide.md#temp-files-live-in-ram-and-count-as-task-memory)
  by default. aq removes the directory when the task ends.
- With the `io` controller delegated, [`aq stats disk`](docs/guide.md#disk-writes)
  shows writes by task, Docker project, service and agent session.
- For sustained heavy writes, aq can [alert the operator](docs/guide.md#disk-write-alarm)
  through a configured webhook.

For disposable test databases only, you can trade durability for fewer writes.
Keep durability settings enabled for any data you need to recover.

</details>

## Results on a real workstation

<details>
<summary>Six days of use, 1,061 tasks and 263 reservations</summary>

Six days of everyday use, 28 October to 3 November 2026, on the workstation
from the SSD story above: an Intel Core i9-13900H (14 cores, 20 threads),
31 GiB of RAM with 8 GiB of zram swap, a 1 TB NVMe drive, Fedora with Linux
7.1. aq ran with `pool_memory = "27G"`, `pool_cpus = 16`, a 10% memory reserve
and backfill on. Claude Code and Codex sessions worked in 62 project
directories: Python, Go and Flutter test suites, Docker Compose stands with
browser tests, image and data builds. The numbers come from `aq stats`, the
kernel log and the kernel's I/O counters.

| Measurement | Result |
|---|---|
| Workload | 1,061 tasks (581 from Claude Code, 476 from Codex) and 263 reservations; 653 of the tasks ran inside a reservation. At most 8 jobs (tasks and reservations) were active at once; tasks ran 79 hours in total. |
| Outcomes | 617 tasks succeeded and 362 failed on their own (mostly failing tests). 30 were cancelled and 5 timed out. 32 were rejected at submit, mostly a second nested task sent while the reservation's task budget was in use. |
| Killed for memory | 7 tasks at their own `--memory` limit, 7 by the host guard when the machine ran short. |
| Queue wait | Tasks that went through the queue: median 2 ms, 90th percentile 42 ms; 27 of 393 waited over a minute, the longest 52 minutes. Reservations: median 5 ms, 90th percentile 3.5 minutes. The queue had work waiting 8.8 hours in all, mostly because the host itself was short of free memory, not the pool. |
| Memory | aq tasks held up to 10.3 GiB at once. The host's available memory fell to 3.5 GiB at its lowest (17.5 GiB on average) and zram swap filled up. Memory pressure closed admission twice, 2 minutes 20 seconds in total. |
| Host OOM | The kernel log shows no host-wide OOM kill: every kernel OOM kill hit a cgroup limit (aq tasks, docker containers, aq's own test suite). |
| Disk writes | aq tasks wrote 63 GiB to disk: a median run wrote 0.14 MiB, and one mobile test suite wrote 47 GiB in a single run. The drive took 3.0 TiB in the whole period, about 20 GB an hour, and aq tasks wrote about 2% of it. The rest came from work aq does not measure: commands agents ran themselves (one long agent session wrote about 1 TiB), docker containers, including those of reserved stands, and the system journal. |
| Agents nudged | The optional hook reminded agents 259 times when they started heavy work outside aq: 149 times on the worst day, about 10 a day by the end of the week. |
| Comparable run without aq | Not measured. Before aq, the drive took 1.2 TB in five hours (about 240 GB an hour). The workload differs, and some test databases moved to tmpfs with `fsync=off` in the same weeks, so the two figures are not a controlled comparison. |

In short: no host-wide OOM kill, and every job ended with a recorded outcome.
aq does not reach the work agents run around it, and most of the disk wear in
this period came from there.

`aq stats --since 7d` and `aq stats export --since 7d --format jsonl` show your
own history. Check the kernel log separately for host OOM events.

</details>

## Read more

- [User guide](docs/guide.md): installation, profiles, reservations, notifications, `/tmp` cleanup, troubleshooting, and retention.
- [Example configuration](deploy/config.example.toml): settings and their defaults (including `[tmp.auto_clean]`).
- [Architecture](docs/architecture.md): scheduling, isolation, recovery, and known limitations.
- [Changelog](CHANGELOG.md): summary of capabilities and releases.
- [Security](SECURITY.md): trust model, `/tmp` safety invariants, and vulnerability reporting.
- [Contributing](CONTRIBUTING.md): development setup, tests, and bug reports.

Licensed under [MIT](LICENSE).
