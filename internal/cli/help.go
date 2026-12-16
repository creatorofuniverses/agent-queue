package cli

import (
	"flag"
	"fmt"
	"io"
	"strings"
)

// cmdHelp is the help text of one command; flags come from its FlagSet.
type cmdHelp struct {
	usage, summary, details string
	examples                []string
}

var helpGroups = []struct {
	title string
	cmds  []string
}{
	{"Tasks", []string{"submit", "wait", "status", "result", "logs", "cancel", "list"}},
	{"Reservations (docker stands and other long-lived memory)", []string{"reserve", "extend", "release", "teardown"}},
	{"Planning and insight", []string{"top", "tmp", "worktrees", "dashboard", "estimate", "profile", "stats"}},
	{"Setup and integration", []string{"doctor", "daemon", "ack", "hook", "mcp", "version", "help"}},
}

var worktreesHelp = cmdHelp{
	"aq worktrees [--repo PATH] [--state STATE] [--size] [--rescan] [--all] [--json]",
	"inspect linked Git worktrees (alias: wt)",
	"Shows 30 worktrees ordered by state and oldest activity. --all shows every entry.\n--json returns the full report. --size measures disk usage and --rescan requests a fresh scan.\nRun 'aq help worktrees clean' for cleanup options.",
	[]string{"aq wt", "aq wt --repo ~/projects/example", "aq worktrees --state stale --size"},
}

var worktreesCleanHelp = cmdHelp{
	"aq worktrees clean [PATH...] [--stale] [--prunable] [--repo PATH] [--delete-branch] [--force] [--dry-run] [--yes] [--all] [--json]",
	"remove selected linked Git worktrees",
	"Select worktrees by path, --stale or --prunable. --force can include explicitly named dirty,\nunpushed or locked worktrees. The daemon checks each target again before removal.\nRemoving a worktree also deletes Git-ignored files inside it, such as .env and build caches.\n--delete-branch enables deletion of eligible merged branches. --delete-branch=false keeps\nbranches. With the flag omitted, [worktrees] delete_merged_branches sets the policy.\nUse --dry-run to preview or --yes to skip confirmation. --json requires one of those flags.\nA partial removal is reported separately and causes a nonzero exit status.",
	[]string{"aq wt clean --stale --dry-run", "aq wt clean --prunable --repo ~/projects/example --dry-run", "aq wt clean ./old-worktree --delete-branch=false"},
}

var helps = map[string]cmdHelp{
	"worktrees":       worktreesHelp,
	"wt":              worktreesHelp,
	"worktrees clean": worktreesCleanHelp,
	"wt clean":        worktreesCleanHelp,

	"submit": {"aq submit [flags] -- COMMAND [ARGS...]", "queue a command with a memory and CPU budget",
		"The command waits in the queue until its memory fits, then runs in its own systemd unit with that\nlimit. Prints the task ID; when it cannot start at once, stderr says why it waits\n(queued: position N, blocked by …), and warns when the command starts more workers than --cpus\n(pytest -n, make -j): --cpus is a CPUQuota, size workers with \"$AQ_CPUS\".\nWith --name the memory can come from the history of earlier runs\n(the profile <repo root>:<name>); otherwise --memory is required. Name the workload, not the run:\nkeep the name the same across releases (no version, date or commit in it) so the history adds up;\na new name in a repo whose other names have history prints a hint listing them.\n$TMPDIR is a private dir on tmpfs: temp files count against --memory and go away with the task.",
		[]string{"aq submit --memory 4G --timeout 30m --name tests -- pytest -n 8", "aq submit --name tests --timeout 30m -- pytest -n 8   # memory from history", "aq submit --within RES_ID --memory 2G --timeout 10m -- make e2e"}},
	"wait": {"aq wait [--until expiring] ID", "block until a task ends or a reservation is granted",
		"Prints one line with the outcome. Exit codes: 0 success, granted or expiry warning; 1 the command\nfailed; 2 OOM; 3 timeout; 4 cancelled; 5 infrastructure or rejected; 6 reservation no longer\nheld; 64 usage; 69 daemon not running; 130 interrupted.\nIf a task's memory peak missed --expected (or --memory), the line ends with \"memory: peak …\n(underestimated|overestimated: …)\": adjust --expected; --memory stays the kill limit.\nA failed task also prints the last lines of its stderr on stderr (stderr_tail in --json).\nFor a reservation, --until expiring returns when its TTL is about to run out, or early on a\nstand_over_declared or reservation_idle warning.",
		[]string{"aq wait 5a0e71f2-6f3d-45a0-b6a5-291c7af58dca", "aq wait RES_ID --until expiring"}},
	"status": {"aq status [--json] ID", "show one task or reservation", "A queued item shows its position, expected start and why it waits (blocked by:).", []string{"aq status ID"}},
	"result": {"aq result [--json] ID", "show a finished item with its exit code and log paths", "Includes memory peak and, when the io controller is delegated, the bytes the task wrote\nto and read from physical disks (disk: line, io_write_bytes/io_read_bytes in --json).", []string{"aq result ID"}},
	"logs": {"aq logs [--stream stdout|stderr] [--tail N] [--follow] ID", "print a task's output", "",
		[]string{"aq logs ID --tail 50", "aq logs ID --stream stderr --follow"}},
	"cancel": {"aq cancel [--reason TEXT] ID", "cancel a queued or running task", "", []string{"aq cancel ID --reason 'wrong branch'"}},
	"list": {"aq list [--all] [--mine | --session ID] [--json]", "list the queue and running items",
		"Without --all only items that are not finished yet. --mine limits to the current agent session and\nalso shows its unacknowledged events.",
		[]string{"aq list", "aq list --all", "aq list --mine"}},
	"reserve": {"aq reserve --memory SIZE --ttl DURATION --teardown FILE [flags]", "hold memory for a stand (docker compose) and an optional task budget",
		"The reservation is granted when its memory fits and is held for --ttl. Nested tasks run inside it\nwith aq submit --within. On expiry the teardown script stops the stand; aq release frees the memory\nwithout running it, so shut the stand down first. With a stable --name, the pool is charged what\nearlier reservations of that name used (peaks × 1.2), never more than declared.",
		[]string{"aq reserve --memory 6G --ttl 2h --docker-project mystand --teardown ./stand-down.sh", "aq reserve --memory 4G --task-memory 4G --task-cpus 4 --ttl 1h --teardown ./down.sh"}},
	"extend":   {"aq extend --ttl DURATION ID", "extend a reservation's TTL", "", []string{"aq extend RES_ID --ttl 1h"}},
	"release":  {"aq release [--force] ID", "free a reservation whose stand you have shut down (no teardown script runs)", "With --docker-project, prints the stand's measured peak against --memory when it missed.", []string{"aq release RES_ID"}},
	"teardown": {"aq teardown --retry ID", "run a failed teardown again", "", []string{"aq teardown --retry RES_ID"}},
	"top": {"aq top [--json] [--sessions]", "host memory, agent sessions, temp space, aq commitments and active alerts",
		"The summary shows sessions idle for [sessions] idle_after or longer. --sessions shows the full\nagent session table with project, memory, swap and known idle time. If sampling fails, the text\nview prints the error and exits with code 69. JSON reports the error in physical.error.\nActive alerts appear on an alerts: line. If the scan root is on a different filesystem from task\ntemp dirs, the inventory summary and scan-root usage appear on a tmp scan: line.", []string{"aq top", "aq top --sessions"}},
	"tmp": {"aq tmp [--all] [--json] [--rescan] | aq tmp clean [PATH...] [--orphans] [--force-git] [--dry-run] [--yes] [--all] [--json]", "inspect /tmp usage and clean orphaned entries",
		"Shows the 30 largest items and counts and bytes for each state across the whole scan. States\nare aq_task, in_use, live, candidate, orphan and recent. An inaccessible claude-<uid> directory\nappears as one partial in_use item. --all shows every item and --json returns the full scan report\nwith scan-root filesystem usage in fs. --rescan joins a running scan. When no scan is running,\nit reuses a report under one minute old or starts a new scan. Only scheduled scans feed the\ntmp_orphans alert. Run `aq help tmp clean` for cleanup options.", []string{"aq tmp", "aq tmp --all", "aq tmp --rescan --json", "aq tmp clean --orphans --dry-run"}},
	"tmp clean": {"aq tmp clean [PATH...] [--orphans] [--force-git] [--dry-run] [--yes] [--all] [--json]", "safely remove orphaned or selected /tmp entries",
		"Runs a fresh inventory scan, shows what will be removed and skipped, and asks for confirmation\nunless --yes or --dry-run is given. --orphans selects every entry in state orphan; explicit PATH\narguments may select orphan, candidate or recent entries. Entries in state aq_task, in_use or\nlive are never removed. Before executing a batch, the daemon re-scans /tmp across all same-UID\nprocesses and mount points, verifies device/inode, ownership, last-write time and active processes,\nand removes directories through open directory descriptors without crossing mount boundaries.\nAny git repository or worktree (at root or nested) is skipped if it has uncommitted/untracked\nchanges, stashes, local-only commits or no remote tracking branches, unless --force-git is passed.\nLinked worktrees are removed via `git worktree remove` or pruned in their main repository.\nAutomatic orphan cleanup can be enabled in config under [tmp.auto_clean] (enabled = true, cron\nand/or min_orphans, and optional force_git = true).",
		[]string{"aq tmp clean --orphans --dry-run", "aq tmp clean --orphans", "aq tmp clean --orphans --force-git --yes", "aq tmp clean /tmp/old-dir"}},
	"dashboard": {"aq dashboard [--json]", "the queue, what it uses now and the last day, as JSON for panels",
		"Always JSON (version 1): host and pool, queue counts, items not finished yet in queue order\n(memory_current for running ones), items ended in the last 24 h (recent, at most 20) and the\nday's task outcomes. Also includes sessions (memory totals and items), tmp (filesystem usage,\nscan time, orphan and candidate bytes, complete, partial_items and up to 50 items) and active alerts.\nThe daemon writes $XDG_RUNTIME_DIR/agent-queue/dashboard.json (tmpfs) at once when an item changes\nstate or an alert opens or clears, at most every 10 s when only figures move, and at least every\n30 s. It removes the file when the daemon stops.",
		[]string{"aq dashboard | jq .day"}},
	"estimate": {"aq estimate [flags]", "forecast when a task would start, without submitting it", "",
		[]string{"aq estimate --memory 8G --timeout 1h", "aq estimate --name tests --timeout 30m"}},
	"profile": {"aq profile list | aq profile show NAME", "memory and duration history of named tasks",
		"NAME is a task name from this repository (resolved like aq submit --name) or a full profile key.",
		[]string{"aq profile list", "aq profile show tests"}},
	"stats": {"aq stats [AREA] [--all] [--since 7d] [--profile P] [--json] | aq stats export --format jsonl|csv [--table T]", "usage history: a one-screen overview, per-area detail, everything with --all", "Without arguments aq stats prints an overview of the period (queue, outcomes, memory, disk, agents)\nand a short Worth a look list; each item names the area to open. AREA is one of tasks, profiles,\ndisk, memory, reservations, notify or incidents and prints that area's tables, cut to the top rows\n(\"N more: aq stats AREA --all\"). --all prints every section in full. --json is always the whole\nsummary, whatever the area.\nDisk shows what the host disks were written and by whom: sources (aq, docker projects, system and\nuser units, sessions), the heaviest hours, and the tasks whose runs wrote the most. The agent named\nnext to a source (\"≈ claude ~/proj\") is an estimate and not part of the sum.\nIncidents name who held memory each time the host guard cut the aq slice (OOM_HOST_GUARD).\nReservation fit compares the recorded stand and task-budget peaks of each reservation name\nwith --memory and --task-memory; UNUSED GiB·h is the declared memory above the peak times\nthe time it was held, the names that kept the most from the queue first.",
		[]string{"aq stats", "aq stats disk", "aq stats profiles --all", "aq stats --since 1d", "aq stats export --format csv --table items > items.csv"}},
	"doctor":  {"aq doctor [--json]", "check that the host, systemd and the daemon are set up", "A warn line is not a failure: IO_NOT_DELEGATED means tasks run but record no disk bytes;\nTMP_ON_DISK means temp dirs fell back to the state dir; TMP_LOW means the queue holds for temp space;\nADAPTER_UNAVAILABLE on t3 means T3 Code is not installed on this host.", []string{"aq doctor"}},
	"daemon":  {"aq daemon", "run the scheduler daemon (normally started by systemd)", "", nil},
	"ack":     {"aq ack [--json] EVENT_ID", "acknowledge a session event", "", nil},
	"hook":    {"aq hook pretooluse", "agent PreToolUse hook: hints to queue heavy commands", "", nil},
	"mcp":     {"aq mcp", "serve the aq tools to an agent over MCP stdio", "Pi uses the aq extension's record to identify its session. With Pi's builtin MCP,\nregister aq with: pi mcp add aq --exposure direct -- \"$HOME/.local/bin/aq\" mcp", nil},
	"version": {"aq version", "print the version", "", nil},
	"help":    {"aq help [COMMAND]", "show help", "", nil},
}

// cmdHelpCommand is bare "aq help"; "aq help CMD" is routed by Main to CMD --help.
func cmdHelpCommand(c *cmdCtx, args []string) error {
	printOverview(c.ui, c.stdout)
	return nil
}

func printOverview(u ui, w io.Writer) {
	fmt.Fprintf(w, "%s — local resource dispatcher: heavy commands wait for memory instead of hanging the host\n\n", u.bold("aq"))
	fmt.Fprintf(w, "%s aq <command> [flags]\n", u.bold("Usage:"))
	for _, g := range helpGroups {
		fmt.Fprintf(w, "\n%s\n", u.bold(g.title))
		for _, name := range g.cmds {
			fmt.Fprintf(w, "  %s %s\n", u.cyan(pad(name, 10)), helps[name].summary)
		}
	}
	fmt.Fprintf(w, "\nRun %s for a command's flags and examples. Add --json for machine output.\n", u.bold("aq help <command>"))
}

// commandUsage is the FlagSet.Usage of command name.
func commandUsage(u ui, w io.Writer, name string, fs *flag.FlagSet) {
	h, ok := helps[name]
	if !ok {
		h = cmdHelp{usage: "aq " + name + " [flags]"}
	}
	fmt.Fprintf(w, "%s %s\n", u.bold("Usage:"), h.usage)
	if h.summary != "" {
		fmt.Fprintf(w, "\n%s%s\n", strings.ToUpper(h.summary[:1]), h.summary[1:]+".")
	}
	if h.details != "" {
		fmt.Fprintf(w, "\n%s\n", h.details)
	}
	var flags []*flag.Flag
	fs.VisitAll(func(f *flag.Flag) { flags = append(flags, f) })
	if len(flags) > 0 {
		fmt.Fprintf(w, "\n%s\n", u.bold("Flags:"))
		for _, f := range flags {
			name, usage := flag.UnquoteUsage(f)
			left := "--" + f.Name
			if name != "" {
				left += " " + name
			}
			def := ""
			if f.DefValue != "" && f.DefValue != "false" && f.DefValue != "0" {
				def = u.dim(" (default " + f.DefValue + ")")
			}
			fmt.Fprintf(w, "  %s %s%s\n", u.cyan(pad(left, 24)), usage, def)
		}
	}
	if len(h.examples) > 0 {
		fmt.Fprintf(w, "\n%s\n", u.bold("Examples:"))
		for _, e := range h.examples {
			fmt.Fprintf(w, "  %s\n", e)
		}
	}
}
