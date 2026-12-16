---
name: aq
description: Use before running heavy work such as full test suites, builds, and Docker stands. Size the workload, submit it to the host queue, and wait for its result. Also use for Git worktree inventory and cleanup.
---

# Run heavy work through aq

Use aq for work likely to exceed about 1 GiB or a few minutes, and for work that
starts containers. Use this skill to recognize heavy work in Pi. Short
commands, focused tests and read-only Docker inventory can run directly.

Use a stable workload name such as `tests` or `build-web`. Run
`aq profile show NAME` first. With usable history, omit `--memory` to use the
profile. For new work, set a memory limit with headroom, including task
temporary files on tmpfs. Set a real CPU budget and size parallel workers
with `$AQ_CPUS`. Estimate start time with `aq estimate --name NAME` and inspect
host usage with `aq top --sessions`.

```sh
aq submit --name tests --memory 4G --cpus 4 --timeout 30m -- \
  bash -lc 'pytest -n "$AQ_CPUS" tests'
```

Record the returned item ID, purpose and next action. When running inside T3
Code with `T3CODE_THREAD_ID` and the `t3` adapter configured (`aq submit` prints
no `aq wait` hint), the daemon pushes completion and reservation warnings via
`t3 thread send` and wakes this thread automatically. Outside T3 Code, Pi uses
client-wait delivery, so finishing a task does not start a new model turn: use
`aq wait ID` when you need the result, or do independent work before waiting /
resume on the next user turn. Use `aq list --mine` to see items and
unacknowledged events for the current session. Never resubmit just because a
wait was interrupted. Use `aq result ID` and `aq logs ID --tail 100` for
details, then acknowledge handled events with `aq ack EVENT_ID`.

For Docker Compose or testcontainers reserve a separate stand budget and
task budget. Pass a unique `aq reserve --docker-project PROJECT` and ensure
the containers carry the corresponding `com.docker.compose.project` label.
Wait for the reservation to be granted before starting containers. Run tests
with `aq submit --within RES_ID`, and stop the stand before
`aq release RES_ID`. A reservation needs a self-contained, idempotent
`--teardown` script. `aq wait RES_ID --until expiring` reports expiry and
stand warnings when you are ready to wait for them.

From Pi, use the aq CLI normally. With Pi's builtin MCP server configured
for aq, the same commands are available as MCP tools. The aq extension
supplies the session identity through a PID record, so omit explicit
`client` and `session_id` for both paths. If ownership is missing, check
that `/reload` loads the aq session extension and that the aq config lists
the `pi` process and its `PI_SESSION_ID` adapter. The MCP launch must use the same
aq runtime directory as Pi.

Run `aq help CMD` for flags and examples. The CLI exits with code 69 when the daemon
is unavailable. Report that rather than starting heavy work outside the queue.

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
