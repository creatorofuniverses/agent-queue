English · [Русский](README.ru.md)

# aq — local resource broker and host guard for coding agents

[![CI](https://github.com/creatorofuniverses/agent-queue/actions/workflows/ci.yml/badge.svg)](https://github.com/creatorofuniverses/agent-queue/actions/workflows/ci.yml)
[![License: MIT](https://img.shields.io/badge/license-MIT-blue.svg)](LICENSE)
[![Platform: Linux](https://img.shields.io/badge/platform-Linux%20(systemd%20%2B%20cgroup%20v2)-informational)](docs/guide.md#installation)

![Agents and you send heavy commands to aq; it queues them and runs them on one Linux machine within its memory and CPU](docs/assets/aq-header.png)

Running tests in one terminal, building in another, and letting a handful of
coding agents work alongside you? They all share the same RAM, CPUs, NVMe drive,
and `/tmp`. Starting every heavy command at once can freeze the workstation,
trigger host-wide OOM kills, fill `/tmp`, or burn through SSD write endurance.

**aq is a local resource broker and host guard for Linux.** Submit heavy jobs
with a memory budget, CPU allocation, and timeout; reserve capacity for Docker
Compose stands; monitor agent sessions, disk writes, and `/tmp` usage; and
clean stale temporary files manually or on a schedule. One static Go binary
provides the CLI, `systemd --user` daemon, and stdio MCP server.

## What you get

- **A shared queue with EASY backfill:** tests and builds wait when the pool is full, while smaller jobs can slip ahead without delaying the queue head.
- **Hard cgroup v2 limits & host guard:** systemd enforces memory, CPU quota, and runtime per job, while a dynamic slice ceiling and PSI pressure gate protect the rest of the workstation.
- **Less repeated guesswork:** named jobs (`--name`) learn memory and duration percentiles from previous runs.
- **Room for containers:** reservations (`aq reserve`) account for Docker Compose environments and their nested test jobs (`--within`) together.
- **Gentler on your SSD:** each job gets a private `$TMPDIR` in RAM (tmpfs, charged to task memory), and `aq stats disk` attributes physical disk writes across jobs, containers, services, and agent sessions.
- **Stale `/tmp` inventory and safe cleanup:** `aq tmp` tracks who owns `/tmp` entries, `aq tmp clean` removes orphaned dirs safely (verifying all same-UID processes, mount boundaries, and Git state), and `[tmp.auto_clean]` automates cleanup by size threshold and/or cron schedule.
- **Agent integration:** bundled skills for Claude Code / OpenClaude, Codex, OpenCode, Pi (plus session extension), and Antigravity; push completion delivery for Codex and T3 Code (`t3`); client-wait and MCP stdio support; opt-in reminder hooks; and operator webhooks.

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

Tasks can run concurrently when they fit. aq helps contain resource exhaustion;
it does not guarantee that a machine can never run out of memory. Containers
started through Docker live outside a task's limits: use a reservation for them.

## Start here

You need **Linux, systemd 254 or newer, and cgroup v2** with the `memory`, `cpu`,
and `pids` controllers delegated to your user. Building requires **Go 1.26** and
[just](https://github.com/casey/just). There is no macOS or Windows backend.

From a checkout of this repository, prepare your configuration:

```sh
mkdir -p ~/.config/agent-queue
# Copy only if you do not already have a config.
test -e ~/.config/agent-queue/config.toml || \
  cp deploy/config.example.toml ~/.config/agent-queue/config.toml
```

Edit that file before installing. Set `pool_memory` and `pool_cpus` to suit your
machine: the defaults are **16 GiB and 16 CPUs**. Memory must leave at least the
configured host reserve (10% by default), and CPUs cannot exceed the machine's
CPU count. Choose a smaller pool if you want more room for other work.

Optional: delegate the `io` controller to your user as well, and aq records how
much each job writes to disk ([how](docs/guide.md#disk-writes)). Without it,
jobs run normally and the disk figures are simply absent.

```sh
just install
export PATH="$HOME/.local/bin:$PATH"
aq doctor
```

Installation starts a user service and installs the agent skills. It preserves
existing configuration. Hooks are opt-in. For custom paths, upgrades, logout
behavior, or removal, see the [installation guide](docs/guide.md#installation).

Try a small job first:

```sh
id=$(aq submit --memory 64M --cpus 1 --timeout 1m -- /usr/bin/printf 'Hello from aq!\n')
aq wait "$id"
aq logs "$id"
```

`submit` returns an ID immediately. `wait` waits for the result and exits with
code 0 on success. `logs` shows the saved output. Then try your project's build
from its working directory, choosing limits appropriate for it:

```sh
id=$(aq submit --name build --memory 4G --cpus 2 --timeout 30m -- make -j2)
aq status "$id"
aq wait "$id"
aq logs "$id" --tail 50
```

The command runs without an implicit shell. CPU quota limits CPU time; it does
not choose your build's worker count. Set that explicitly, as with `-j2` above.
For shell expansion and `$AQ_CPUS`, see [running tasks](docs/guide.md#running-tasks).

## Everyday commands

| What you want to do | Command |
|---|---|
| See active work and why it is waiting | `aq list` |
| Inspect one job | `aq status ID` |
| Read its output | `aq logs ID --tail 50` |
| Stop a job | `aq cancel ID` |
| See a snapshot of the machine and pool | `aq top` |
| Inspect each agent session's memory, swap and idle time | `aq top --sessions` |
| Inspect the latest /tmp inventory | `aq tmp [--all] [--json] [--rescan]` |
| Clean orphaned or selected /tmp entries | `aq tmp clean --orphans [--dry-run] [--force-git] [--yes]` |
| Feed a panel or status bar (JSON) | `aq dashboard` |
| Summarize the last week | `aq stats --since 7d` |
| See who wrote to the disk, by source | `aq stats disk` |
| Find reservations that hold memory they never use | `aq stats reservations` |
| Learn a command's options | `aq help COMMAND` |

Use `--json` on viewing commands for structured output. If a job fails, start
with `aq status ID` and `aq logs ID --stream stderr`; the guide explains
[exit codes](docs/guide.md#watching-and-waiting) and [memory failures](docs/guide.md#oom-and-other-failures).

## Using aq with coding agents

`just install` installs the same skill for Claude Code and OpenClaude (into
`~/.claude/skills` and `~/.openclaude/skills`), a separate skill for Codex,
one for OpenCode (into `~/.config/opencode/skills`), one for Pi
(into `~/.pi/agent/skills`) and one for Antigravity (into
`~/.gemini/config/skills`). The installer also supplies the
[Pi session extension](docs/guide.md#pi). Default notification adapters cover
push delivery for **Codex** and **T3 Code (`t3`)**, and `client-wait` delivery
for Claude Code, OpenClaude, OpenCode, Pi, and Antigravity. The skills explain
when to queue a job, when to reserve resources for a container environment, and
how to collect results. The installer never edits an existing config: when it
lacks an entry for OpenCode, Pi, Antigravity, or T3 Code, it prints a hint
instead. Optional hooks remind an agent when it starts heavy work outside aq;
they do not block commands. aq ships reminder hooks for Claude Code, OpenClaude
and Codex.

Follow the [notification setup](docs/guide.md#notifications) for completion delivery,
and the [MCP](docs/guide.md#mcp) and [hook](docs/guide.md#hook) sections if you use them.
A daemon restart preserves running jobs, and `aq wait` reconnects on its own.

## Why aq cares about your SSD

On my workstation, a dozen coding agents running full test suites
around the clock wrote **1.2 TB to the NVMe drive in five hours**. The drive
reported 16% wear after 28 TB written: at that rate it would have reached its
rated life in about a month.

The data itself was small. What wore the drive were **small forced writes**:
every `fsync` and every file created or deleted makes the filesystem write data
and journal blocks right away, instead of batching them in memory. Test suites
are full of both: test databases that commit with `fsync`, a database reset
before every test, and `pytest` temp directories with tens of thousands of
files per run. One person running tests a few times a day never notices this.
Many agents re-running everything in parallel turn a desktop into a CI farm on
consumer hardware.

So aq now:

- gives each job a private temp directory in RAM (`/tmp`, when it is tmpfs),
  where `fsync` costs nothing, and deletes it when the job ends. The pages count
  toward the job's `--memory`, and a full `/tmp` holds the queue instead of
  failing tests ([details](docs/guide.md#temp-files-live-in-ram-and-count-as-task-memory));
- records the bytes each job wrote to disk and lists the heaviest writers in
  `aq stats` ([details](docs/guide.md#disk-writes));
- shows what the whole host wrote to disk, by source (aq, docker projects,
  system services, agent sessions), and sends a notification when the host
  writes heavily, so you can stop it while it is still running.

If you run many agents on one machine, also: keep `TMPDIR` and pytest
`--basetemp` in tmpfs rather than moving them to disk when `/tmp` fills up
(raise the tmpfs inode limit instead); run test databases with `fsync=off`
(PostgreSQL) or `PRAGMA synchronous=OFF` (SQLite); and check your drive's wear
now and then with `smartctl -A`.

## Results on a real workstation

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

`aq stats --since 7d` and `aq stats export --since 7d --format jsonl` give the
same figures for your own machine.

## Read more

- [User guide](docs/guide.md): installation, profiles, reservations, notifications, `/tmp` cleanup, troubleshooting, and retention.
- [Example configuration](deploy/config.example.toml): settings and their defaults (including `[tmp.auto_clean]`).
- [Architecture](docs/architecture.md): scheduling, isolation, recovery, and known limitations.
- [Changelog](CHANGELOG.md): summary of capabilities and releases.
- [Security](SECURITY.md): trust model, `/tmp` safety invariants, and vulnerability reporting.
- [Contributing](CONTRIBUTING.md): development setup, tests, and bug reports.

Contributions and documentation fixes are welcome. Licensed under [MIT](LICENSE).
