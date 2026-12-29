import assert from "node:assert/strict";
import test from "node:test";
import { prepare } from "../src/sandbox/setup.ts";
import type { RunOptions, Sandbox } from "../src/sandbox/types.ts";

test("setup runs once a turn, and a failed script leaves the computer usable", async () => {
	const calls: { script: string; env?: Record<string, string> }[] = [];
	const box = {
		run: async (script: string, options: RunOptions) => {
			calls.push({ script, env: options.env });
			if (script === "fails") throw Error("no network");
			return 0;
		},
	} as Sandbox;
	const setup = [{ script: "fails" }, { script: "install", env: { TOKEN: "t" } }];
	await prepare(box, setup);
	await prepare(box, setup);
	assert.deepEqual(calls, [{ script: "fails", env: undefined }, { script: "install", env: { TOKEN: "t" } }]);
});
