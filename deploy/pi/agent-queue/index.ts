import { randomUUID } from "node:crypto";
import { mkdirSync, readFileSync, renameSync, rmSync, writeFileSync } from "node:fs";
import { join } from "node:path";
import type { ExtensionAPI, ExtensionContext } from "@earendil-works/pi-coding-agent";

export default function (pi: ExtensionAPI) {
	const runtimeDir = process.env.AQ_RUNTIME_DIR ||
		(process.env.XDG_RUNTIME_DIR && join(process.env.XDG_RUNTIME_DIR, "agent-queue"));
	if (process.platform !== "linux" || !runtimeDir) return;

	const stat = readFileSync("/proc/self/stat", "utf8");
	// Field 22 follows the parenthesized comm, which may contain spaces or parentheses.
	const procStart = stat.slice(stat.lastIndexOf(")") + 1).trim().split(/\s+/)[19];
	if (!procStart || !/^\d+$/.test(procStart)) return;

	const dir = join(runtimeDir, "pi-sessions");
	const path = join(dir, `${process.pid}.json`);
	let status = "idle";
	let statusUpdatedAt = Date.now();

	function publish(ctx: ExtensionContext) {
		const record = {
			pid: process.pid,
			procStart,
			sessionId: ctx.sessionManager.getSessionId(),
			name: ctx.sessionManager.getSessionName(),
			cwd: ctx.cwd,
			status,
			statusUpdatedAt,
		};
		mkdirSync(dir, { recursive: true, mode: 0o700 });
		const partial = join(dir, `.${process.pid}-${randomUUID()}`);
		try {
			writeFileSync(partial, JSON.stringify(record), { mode: 0o600, flag: "wx" });
			renameSync(partial, path);
		} finally {
			rmSync(partial, { force: true });
		}
	}

	function transition(next: string, ctx: ExtensionContext) {
		if (status !== next) {
			status = next;
			statusUpdatedAt = Date.now();
		}
		publish(ctx);
	}

	pi.on("session_start", (_event, ctx) => publish(ctx));
	pi.on("session_info_changed", (_event, ctx) => publish(ctx));
	pi.on("agent_start", (_event, ctx) => transition("busy", ctx));
	pi.on("agent_settled", (_event, ctx) => transition("idle", ctx));
	pi.on("session_shutdown", () => { rmSync(path, { force: true }); });
}
