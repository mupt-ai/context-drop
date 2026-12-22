// E2B sandboxes. The worker keeps no record of which sandbox is whose. Each is made with the org and the agent in
// its metadata and found by them again, so any instance reaches it, and E2B pauses it when it sits idle (its files
// and memory kept) and resumes it when it is connected to.
import { CommandExitError, Sandbox as Box, NotFoundError, type SandboxInfo, TimeoutError } from "e2b";
import { prepareRepos } from "./github.ts";
import { messageOf } from "../util.ts";
import { keyOf, NotFound, type Provider, type Sandbox, TimedOut, type Who } from "./types.ts";

// IDLE is how long a sandbox runs with nothing to do before E2B pauses it.
const IDLE = 10 * 60_000;

const tagsOf = ({ org, agent }: Who) => ({ "context-drop-org": org, "context-drop-agent": agent });

// known remembers the sandbox this instance last used for an agent, which a listing may not show yet just after
// it is made.
const known = new Map<string, string>();

async function find(who: Who, state: ("running" | "paused")[] = ["running", "paused"]): Promise<string[]> {
	const pages = Box.list({ apiKey: who.key, query: { metadata: tagsOf(who), state } });
	const found: SandboxInfo[] = [];
	while (pages.hasNext) found.push(...(await pages.nextItems()));
	// The oldest is the one its files are on, should two ever have been made.
	return found.sort((a, b) => a.startedAt.getTime() - b.startedAt.getTime()).map((s) => s.sandboxId);
}

// Every instance takes the oldest E2B lists that is still there, so all of them use the same one; the one this
// instance made comes after those, for while E2B does not list it yet. E2B goes on listing a killed sandbox for a
// few seconds, which connecting finds gone.
async function connect(who: Who, aliveMs: number, deadline?: number): Promise<Box> {
	// A prepaid turn can open for 20 minutes, with at most 20 more even
	// after losing the worker. Recheck after listing, before each start.
	const options = () => {
		if (who.prepaid && (!deadline || Date.now() >= deadline)) throw new Error("prepaid computer time expired");
		return { apiKey: who.key, timeoutMs: who.prepaid ? 20 * 60_000 : IDLE + aliveMs };
	};
	const key = keyOf(who);
	const ids = await find(who);
	const mine = known.get(key);
	if (mine && !ids.includes(mine)) ids.push(mine);
	for (const id of ids) {
		try {
			const box = await Box.connect(id, options());
			known.set(key, id);
			return box;
		} catch (error) {
			if (!(error instanceof NotFoundError)) throw new Error(`your computer did not start: ${messageOf(error)}`);
			if (id === known.get(key)) known.delete(key);
		}
	}
	try {
		const make = { ...options(), metadata: tagsOf(who), lifecycle: { onTimeout: "pause" as const } };
		const box = await (who.template ? Box.create(who.template, make) : Box.create(make));
		known.set(key, box.sandboxId);
		return box;
	} catch (error) {
		throw new Error(`you have no computer: ${messageOf(error)}`);
	}
}

const missing = (path: string) => (error: unknown) => {
	throw error instanceof NotFoundError ? new NotFound(path) : error;
};

const wrap = (box: Box): Sandbox => ({
	read: (path, signal) => box.files.read(path, { format: "bytes", signal }).catch(missing(path)),
	// E2B makes the folders a new file is in.
	write: async (path, data, signal) => {
		await box.files.write(path, typeof data === "string" ? data : new Blob([data as BlobPart]), { signal });
	},
	exists: (path, signal) => box.files.exists(path, { signal }),
	info: async (path, signal) => {
		const i = await box.files.getInfo(path, { signal }).catch(missing(path));
		const kind = i.symlinkTarget ? "symlink" : i.type === "dir" ? "directory" : "file";
		return { name: i.name, path: i.path, kind, size: i.size, modified: i.modifiedTime };
	},
	run: async (command, o) => {
		try {
			const res = await box.commands.run(command, {
				cwd: o.cwd,
				envs: o.env,
				timeoutMs: o.timeoutMs,
				requestTimeoutMs: 0,
				onStdout: (text) => o.onOutput?.(text, "stdout"),
				onStderr: (text) => o.onOutput?.(text, "stderr"),
				signal: o.signal,
			});
			return res.exitCode;
		} catch (error) {
			if (error instanceof CommandExitError) return error.exitCode;
			// A sandbox that is gone is also a timeout to E2B; only a command that ran out of time is one here.
			if (error instanceof TimeoutError && !(error instanceof NotFoundError)) throw new TimedOut();
			throw error;
		}
	},
});

export const e2b: Provider = {
	home: "/home/user",
	// Listing is the least an account lets a key do: one page, of whatever sandboxes it has.
	check: async (key) => {
		await Box.list({ apiKey: key, limit: 1 }).nextItems();
	},
	open: async (who, aliveMs, deadline) => {
		const box = await connect(who, aliveMs, deadline);
		const sandbox = wrap(box);
		if (who.github) await prepareRepos(sandbox, box.sandboxId, who.github);
		return sandbox;
	},
	// Every one of the agent's that is running: those E2B lists as running, and the one this instance last used,
	// which E2B may not list yet. One that is gone, or paused already, is left as it is. Each is tried whatever
	// became of the others, and the one this instance used even when E2B cannot be listed.
	pause: async (who) => {
		const failed: string[] = [];
		const active = known.get(keyOf(who));
		let stopped = false;
		const listed = await find(who, ["running"]).catch((error) => {
			failed.push(`not listed: ${messageOf(error)}`);
			return [];
		});
		const ids = new Set([known.get(keyOf(who)), ...listed].filter((id): id is string => Boolean(id)));
		for (const id of ids) {
			const paused = await Box.pause(id, { apiKey: who.key }).catch((error) => {
				if (!(error instanceof NotFoundError)) failed.push(`${id}: ${messageOf(error)}`);
			});
			if (id === active) stopped = paused === true;
		}
		if (failed.length) throw new Error(`not paused: ${failed.join("; ")}`);
		return stopped;
	},
	// Every sandbox made for the agent in this account, and the one this instance made, which E2B may not list yet.
	kill: async (who, unless) => {
		const key = keyOf(who);
		const ids = new Set([known.get(key), ...(await find(who))].filter((id): id is string => Boolean(id)));
		// A key that E2B answers for one of them with is another key to the same account. Each is asked for by its
		// ID, which finds one E2B does not list yet. When E2B can't say, nothing is thrown away: a sandbox left behind
		// can be killed later, and one killed wrongly can't be had back.
		for (const id of unless ? ids : []) {
			const reached = await Box.getInfo(id, { apiKey: unless }).then(
				() => true,
				(error) => {
					if (error instanceof NotFoundError) return false;
					throw new Error(`not thrown away: ${id}: ${messageOf(error)}`);
				},
			);
			if (reached) return;
		}
		const failed: string[] = [];
		for (const id of ids) {
			// One that is already gone is thrown away: E2B goes on listing a killed sandbox for a few seconds.
			await Box.kill(id, { apiKey: who.key }).catch((error) => error instanceof NotFoundError || failed.push(`${id}: ${messageOf(error)}`));
		}
		known.delete(key);
		if (failed.length) throw new Error(`not thrown away: ${failed.join("; ")}`);
	},
};
