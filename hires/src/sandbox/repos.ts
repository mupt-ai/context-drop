import { randomUUID } from "node:crypto";
import type { RunOptions, Sandbox } from "./types.ts";

/** A repository to have on the computer, and the short-lived sign-in that may download it. */
export type Repo = { name: string; url: string; username: string; token: string };

// Each turn has its own list. Reopening the same sandbox in that turn
// shouldn't repeatedly fetch (even when the network was unavailable).
const prepared = new WeakMap<Repo[], string>();
// A name becomes a folder under repos/, so it may not climb out of it.
const validName = /^[a-z0-9][a-z0-9-]*\/(?!\.{1,2}$)[a-z0-9_.-]+$/;

const quote = (value: string) => "'" + value.replaceAll("'", "'\\''") + "'";

const askpass = [
	"#!/bin/sh",
	'case "$1" in',
	"  Username*) printf '%s\\n' \"$CDROP_GIT_USERNAME\" ;;",
	"  Password*) printf '%s\\n' \"$CDROP_GIT_TOKEN\" ;;",
	"  *) exit 1 ;;",
	"esac",
].join("\n");

export async function prepareRepos(box: Sandbox, id: string, repos: Repo[]): Promise<void> {
	if (prepared.get(repos) === id) return;
	prepared.set(repos, id);
	const deadline = Date.now() + 30_000;
	for (const { name, url, username, token } of repos) {
		if (Date.now() >= deadline) return;
		if (!validName.test(name) || !url.startsWith("https://")) continue;
		const temp = "/tmp/cdrop-git-" + randomUUID();
		const origin = quote(url);
		const target = "/home/user/repos/" + name;
		const env = {
			HOME: temp,
			PATH: "/usr/bin:/bin",
			LC_ALL: "C",
			GIT_CONFIG_GLOBAL: "/dev/null",
			GIT_CONFIG_NOSYSTEM: "1",
			GIT_TERMINAL_PROMPT: "0",
		};
		const run = (command: string, options: Partial<RunOptions> = {}) => {
			const timeoutMs = Math.min(15_000, Math.max(1, deadline - Date.now()));
			return box.run(command, { cwd: "/tmp", env, timeoutMs, signal: AbortSignal.timeout(timeoutMs), ...options });
		};

		try {
			// Existing checkouts belong to the agent. Only read them without the token.
			// Seeding a fresh bare clone lets a later fetch negotiate from local objects.
			const setup = [
				"set -eu",
				"umask 077",
				"mkdir " + temp,
				"cd " + temp,
				"cat > askpass <<'CDROP_ASKPASS'",
				askpass,
				"CDROP_ASKPASS",
				"chmod 700 askpass",
				"if test -d " + target + "/.git; then",
				"  /usr/bin/git clone --template= --bare --local -- " + target + " seed",
				"fi",
			].join("\n");
			if ((await run(setup)) !== 0) continue;

			// Both branches execute Git in the worker-created directory. Only the
			// network command gets the short-lived token. No output is forwarded.
			const download = [
				"if test -d seed; then",
				"  exec /usr/bin/git -C seed -c credential.helper= -c http.followRedirects=false fetch --quiet --prune --no-recurse-submodules -- " +
					origin +
					" '+refs/heads/*:refs/heads/*'",
				"else",
				"  exec /usr/bin/git -c credential.helper= -c http.followRedirects=false clone --template= --bare --quiet -- " +
					origin +
					" seed",
				"fi",
			].join("\n");
			if (
				(await run(download, {
					cwd: temp,
					env: { ...env, GIT_ALLOW_PROTOCOL: "https", GIT_ASKPASS: temp + "/askpass", CDROP_GIT_USERNAME: username, CDROP_GIT_TOKEN: token },
				})) !== 0
			)
				continue;

			// Preserve the user's working branch and uncommitted files. Only a brand
			// new checkout is moved into place, after its credential-free origin is set.
			const update = [
				"set -eu",
				"if test -d " + target + "/.git; then",
				"  /usr/bin/git -C " +
					target +
					" fetch --quiet --no-tags --no-recurse-submodules -- " +
					temp +
					"/seed '+refs/heads/*:refs/remotes/origin/*'",
				"elif ! test -e " + target + "; then",
				"  mkdir -p /home/user/repos/" + name.split("/")[0],
				"  /usr/bin/git clone --template= --quiet --no-hardlinks -- " + temp + "/seed " + temp + "/checkout",
				"  /usr/bin/git -C " + temp + "/checkout remote set-url origin " + origin,
				"  mv -T " + temp + "/checkout " + target,
				"fi",
			].join("\n");
			await run(update);
		} catch {
			// Other computer operations still work when a checkout cannot be refreshed.
		} finally {
			await box.run("rm -rf -- " + temp, { cwd: "/tmp", timeoutMs: 1500, signal: AbortSignal.timeout(1500) }).catch(() => {});
		}
	}
}
