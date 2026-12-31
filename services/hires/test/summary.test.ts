import assert from "node:assert/strict";
import { test } from "node:test";
import { sumUpInParts } from "../src/summary.ts";

test("a stalled part is cancelled at the shared deadline and the raw tail survives", async t => {
	t.mock.timers.enable({ apis: ["Date", "setTimeout"] });
	const pending = Promise.withResolvers<AbortSignal>();
	const outer = new AbortController();
	let calls = 0;
	const result = sumUpInParts({ said: "firstlater", rest: "" }, 1000, outer.signal, async (_, __, signal) => {
		if (++calls === 1) {
			t.mock.timers.tick(60_000);
			return "saved";
		}
		pending.resolve(signal);
		return new Promise<string>(() => {});
	});
	const signal = await pending.promise;
	t.mock.timers.tick(119_999);
	assert.equal(signal.aborted, false);
	t.mock.timers.tick(1);
	assert.equal(signal.aborted, true);
	assert.equal(outer.signal.aborted, false);
	assert.match(await result, /^saved[\s\S]*later$/);
	assert.equal(calls, 2);
});

test("a cancelled turn does not become a partial summary", async () => {
	const outer = new AbortController();
	const result = sumUpInParts({ said: "history", rest: "" }, 1000, outer.signal, async () => {
		outer.abort(new Error("turn cancelled"));
		return undefined;
	});
	await assert.rejects(result, /turn cancelled/);
});

test("the elapsed deadline ends all recovery even when wall time falls behind", async t => {
	t.mock.timers.enable({ apis: ["setTimeout"] });
	let calls = 0;
	const result = sumUpInParts({ said: "unchanged", rest: "" }, 1000, new AbortController().signal, async () => {
		calls++;
		return new Promise<string>(() => {});
	});
	t.mock.timers.tick(180_000);
	assert.equal(await result, "unchanged");
	assert.equal(calls, 1);
});
