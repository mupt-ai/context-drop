import assert from "node:assert/strict";
import { execFileSync } from "node:child_process";
import test from "node:test";
import { prepareRepos } from "../src/sandbox/repos.ts";
import type { Sandbox, RunOptions } from "../src/sandbox/types.ts";

test("a checkout uses the token only for its isolated download and only once per turn and box", async () => {
	const calls: { cmd: string; opts: RunOptions }[] = [];
	const box = {
		run: async (cmd: string, opts: RunOptions) => {
			calls.push({ cmd, opts });
			return 0;
		},
	} as Sandbox;
	const repos = [{ name: "octo/docs", url: "https://git.example/octo/docs.git", username: "bot", token: "fixture-credential" }];
	await prepareRepos(box, "first", repos);
	await prepareRepos(box, "first", repos);
	assert.equal(calls.length, 4);
	assert.equal(calls[1].opts.env?.CDROP_GIT_TOKEN, repos[0].token);
	assert.equal(calls[0].opts.env?.CDROP_GIT_TOKEN, undefined);
	assert.equal(calls[2].opts.env?.CDROP_GIT_TOKEN, undefined);
	assert.ok(calls.every((c) => !c.cmd.includes(repos[0].token) && c.opts.timeoutMs <= 30_000));
	assert.match(calls[1].cmd, /https:\/\/git.example\/octo\/docs.git/);
	// Git asks the script for the sign-in this download was given.
	const script = /<<'CDROP_ASKPASS'\n([\s\S]*?)\nCDROP_ASKPASS/.exec(calls[0].cmd)![1];
	const answer = (prompt: string) => execFileSync("sh", ["-c", script, "askpass", prompt], { env: calls[1].opts.env }).toString();
	assert.equal(answer("Username for x"), "bot\n");
	assert.equal(answer("Password for x"), "fixture-credential\n");
	await prepareRepos(box, "second", repos);
	assert.equal(calls.length, 8);
});
test("a failed fetch leaves the computer usable", async () => {
	const box = {
		run: async () => {
			throw Error("download failed");
		},
	} as unknown as Sandbox;
	await prepareRepos(box, "box", [{ name: "octo/docs", url: "https://git.example/octo/docs.git", username: "bot", token: "fixture" }]);
});
