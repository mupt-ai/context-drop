import test from "node:test";
import assert from "node:assert/strict";
import { Sandbox } from "e2b";
import { e2b } from "../src/sandbox/e2b.ts";

test("a sandbox preserves files on resume and is removed on kill", { skip: !process.env.E2B_API_KEY }, async (t) => {
	const who = { org: "acme-live", agent: `live-${process.pid}/scope/default`, key: process.env.E2B_API_KEY };
	t.after(() => e2b.kill(who));
	const first = await e2b.open(who, 0);
	await first.write("notes/plan.txt", "kept\n");
	await e2b.pause(who);
	const resumed = await e2b.open(who, 0);
	let output = "";
	assert.equal(await resumed.run("tr a-z A-Z < notes/plan.txt; exit 3", {timeoutMs: 10000, onOutput: text => output += text}), 3);
	assert.match(output, /KEPT/);
	await e2b.kill(who);
	// E2B lists a killed sandbox for a few seconds more.
	let left: unknown[] | undefined;
	for (let i = 0; i < 40 && left?.length !== 0; i++) {
		if (left) await new Promise((r) => setTimeout(r, 250));
		left = await Sandbox.list({ apiKey: who.key, query: { metadata: { "context-drop-org": "acme-live", "context-drop-agent": who.agent } } }).nextItems();
	}
	assert.deepEqual(left, [], "its sandbox outlived it");
});
