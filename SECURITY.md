# Security Policy

## Trust Model

`aq` is a **single-user local daemon** that executes commands under your own
Linux user account through `systemd --user`:

- **Control socket:** `$XDG_RUNTIME_DIR/agent-queue/aq.sock` (directory `0700`,
  socket `0600`). Any process running as your UID can submit tasks to the
  daemon, which has the same privileges as your user account.
- **State and logs:** `~/.local/state/agent-queue/` (`0700`) stores the SQLite
  database and captured task stdout/stderr. Do not pass secrets in command-line
  arguments or environment variables that should not appear in task metadata or
  unit descriptions.
- **Configuration and webhook tokens:** `~/.config/agent-queue/config.toml` is
  created with mode `0600`. Keep `webhook.token_file` readable only by your user
  (`0600`).
- **`/tmp` cleanup safety:** both manual `aq tmp clean` and optional
  `[tmp.auto_clean]` verify ownership, device/inode identity, last-write time,
  all same-UID process open file descriptors/maps, `/proc/self/mountinfo` mount
  boundaries (failing closed on unreadable mountinfo or live UID-owned fd
  directories), and Git status unless explicitly overridden with `--force-git`
  or `force_git = true`. Directory deletion runs through opened `os.Root`
  descriptors without following symlinks or crossing mount points.
- **Git worktree cleanup safety:** `aq wt clean` checks same-UID ownership
  and Git registration, previews removal, and rechecks each target before
  deletion. `internal/worktree` runs Git with inherited overrides stripped,
  prompts and optional locks disabled, fsmonitor and automatic maintenance
  disabled, and bounded time and output. Cleanup checks same-UID procfs
  `cwd`, `fd` and `maps`, active aq task and reservation paths, and running
  Docker bind mounts, including mounts of ancestor paths. Missing required
  evidence blocks deletion. Mount points, nested Git repositories (including
  bare repositories), and populated submodules block deletion even with
  `--force`. Cleanup shares `cleanMu` with manual and automatic `/tmp`
  cleanup. Worktree removals and partial failures invalidate both `wtCache`
  and `tmpCache`. Changes from `/tmp` cleanup also invalidate `wtCache`.
- **Residual worktree path race:** After aq's descriptor and identity checks,
  `git worktree remove` opens the target path by name. A hostile concurrent
  same-UID process can swap paths between the check and Git's open. The
  single-user trust model and same-UID ownership checks limit exposure.

## Reporting a Vulnerability

Please **do not** open a public GitHub issue for security vulnerabilities
(such as symlink/TOCTOU escapes in `/tmp` cleanup, socket permission bypasses,
or command injection in notification adapters).

Instead, report vulnerabilities privately through
[GitHub Security Advisories](https://github.com/creatorofuniverses/agent-queue/security/advisories/new)
for this repository. Include a minimal reproduction, affected version
(`aq version`), and Linux/systemd version (`aq doctor`).
