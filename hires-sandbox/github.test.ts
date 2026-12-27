import assert from "node:assert/strict";
import test from "node:test";
import { prepareRepos } from "./src/github.ts";
import type { Sandbox, RunOptions } from "../hires-worker/src/sandbox/types.ts";

test("a checkout uses the token only for its isolated download and only once per turn and box", async () => {
	const calls: { cmd: string; opts: RunOptions }[] = [];
	const box = {
		run: async (cmd: string, opts: RunOptions) => {
			calls.push({ cmd, opts });
			return 0;
		},
	} as Sandbox;
	const grant = [{ repos: ["octo/docs"], token: "fixture-credential" }];
	await prepareRepos(box, "first", grant);
	await prepareRepos(box, "first", grant);
	assert.equal(calls.length, 4);
	assert.equal(calls[1].opts.env?.CDROP_INSTALLATION_TOKEN, grant[0].token);
	assert.equal(calls[0].opts.env?.CDROP_INSTALLATION_TOKEN, undefined);
	assert.equal(calls[2].opts.env?.CDROP_INSTALLATION_TOKEN, undefined);
	assert.ok(calls.every((c) => !c.cmd.includes(grant[0].token) && c.opts.timeoutMs <= 30_000));
	assert.match(calls[1].cmd, /https:\/\/github.com\/octo\/docs.git/);
	await prepareRepos(box, "second", grant);
	assert.equal(calls.length, 8);
});
test("a failed GitHub fetch leaves the computer usable", async () => {
	const box = {
		run: async () => {
			throw Error("download failed");
		},
	} as unknown as Sandbox;
	await prepareRepos(box, "box", [{ repos: ["octo/docs"], token: "fixture" }]);
});
