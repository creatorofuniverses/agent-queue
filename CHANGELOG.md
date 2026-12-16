# Changelog

All notable changes to `aq` are documented in this file.

## [Unreleased]

### Core Dispatcher & Resource Isolation
- Single static Linux binary (`CGO_ENABLED=0`) providing CLI, `systemd --user`
  daemon, and stdio MCP server (`aq mcp`).
- Shared memory/CPU queue with EASY backfill, priorities, timeouts, idempotent
  submission, and per-task cgroup v2 isolation (`MemoryMax`, `CPUQuota`,
  `TasksMax`, `IOAccounting=yes`).
- Named workload profiles (`--name`) learning memory and duration percentiles
  from completed runs.
- Reservations (`aq reserve`, `extend`, `release`, `teardown`) for Docker
  Compose stands and nested tasks (`--within`) with idle/expiry warnings and
  stand memory metering.
- Host memory guard (dynamic `aq.slice` ceiling) and PSI memory-pressure
  admission gate.

### SSD Protection, Host Observability & `/tmp` Cleanup
- Private per-task `$TMPDIR` on tmpfs (`/tmp/aq-<uid>-<slice>/<id>`) charged to
  task cgroup memory, plus a free-space/inode admission gate.
- Per-task and host-wide physical disk-write accounting (`aq stats disk`,
  `aq top`, high-write operator alerts).
- Agent session tracking (`aq top --sessions`), `/tmp` inventory (`aq tmp`),
  operator alerts (`tmp_full`, `tmp_orphans`, `swap_full`, `sessions_heavy`,
  `sessions_idle`), and live `dashboard.json` snapshot (`aq dashboard`).
- Safe manual `/tmp` cleanup (`aq tmp clean`) and optional automatic cleanup
  (`[tmp.auto_clean]`) with dual size + 5-field cron triggers, `force_git`
  config flag, all-same-UID-process fd verification, and mount-boundary
  protection.
- On-demand Git worktree inventory (`aq worktrees`, alias `aq wt`) with
  optional disk-size measurement and manual cleanup (`aq wt clean`) with a
  preview and per-target rechecks. Branches are kept by default. See the
  [worktrees guide](docs/guide.md#git-worktrees) for configuration and cleanup
  rules.

### Coding Agent Integrations
- Bundled skills for Claude Code / OpenClaude, Codex, OpenCode, Pi (plus
  session extension), and Antigravity (`agy`), with worktree hygiene guidance.
- Push and client-wait completion delivery adapters, including Codex and T3 Code
  (`t3`), plus operator webhooks (`aq` JSON and `gong` formats) and opt-in
  PreToolUse reminder hooks.
