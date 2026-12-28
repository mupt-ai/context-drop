// What the server wants done on a computer before it is used: tools installed, files downloaded.
import { messageOf } from "../util.ts";
import type { Sandbox, Setup } from "./types.ts";

const SETUP_MS = 30_000;
// Each turn brings its own list, which runs once however often the computer is opened.
const ran = new WeakSet<Setup[]>();

/** Runs a turn's setup. A script that fails leaves the computer usable without what it would have added. */
export async function prepare(box: Sandbox, setup: Setup[]): Promise<void> {
	if (ran.has(setup)) return;
	ran.add(setup);
	const deadline = Date.now() + SETUP_MS;
	for (const { script, env } of setup) {
		const timeoutMs = deadline - Date.now();
		if (timeoutMs <= 0) return;
		// Nothing a script prints is passed on: it may hold a secret from its env.
		const failed = await box.run(script, { env, timeoutMs, signal: AbortSignal.timeout(timeoutMs) }).then(
			(code) => code && `exit ${code}`,
			(error) => messageOf(error).split("\n")[0] || "it ran out of time",
		);
		if (failed) process.stderr.write(`${JSON.stringify({ severity: "WARNING", message: `a computer was not set up: ${failed}` })}\n`);
	}
}
