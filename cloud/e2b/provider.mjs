import { ApiClient, ConnectionConfig, Sandbox, SandboxNotFoundError } from "e2b";
import { text } from "node:stream/consumers";
import { pathToFileURL } from "node:url";

// Inspect using GET only. Sandbox.connect would wake an auto-paused machine
// and reset its timeout on every console poll.
async function running(id, opts) {
  const config = new ConnectionConfig(opts);
  const { data } = await new ApiClient(config).api.GET("/sandboxes/{sandboxID}", {
    params: { path: { sandboxID: id } },
  });
  if (!data || data.state !== "running") return null;
  return new Sandbox({
    ...config, sandboxId: id, sandboxDomain: data.domain,
    envdVersion: data.envdVersion, envdAccessToken: data.envdAccessToken,
    trafficAccessToken: data.trafficAccessToken,
  });
}

export async function perform({ action, key, template, machine, id, input }, Box = Sandbox, attach = running) {
  const opts = { apiKey: key };
  const metadata = { "cdrop-cloud-pi": machine };
  const timeoutMs = 60 * 60_000;
  // Recover an interrupted create, including one whose response never reached
  // the database. Never silently replace a recorded workspace.
  const ids = new Set(id ? [id] : []);
  if (!id || action === "delete") {
    const pages = Box.list({ ...opts, query: { metadata, state: ["running", "paused"] } });
    while (pages.hasNext) {
      for (const box of await pages.nextItems()) {
        if (box.metadata["cdrop-cloud-pi"] === machine) ids.add(box.sandboxId);
      }
    }
  }
  if (action === "delete" || action === "pause") {
    for (const target of ids) {
      try {
        if (action === "delete") {
          await Box.kill(target, opts);
          continue;
        }
        if (!await Box.pause(target, { ...opts, mode: "filesystem" }) &&
            (await Box.getInfo(target, opts)).state !== "paused") throw Error("pause pending");
      } catch (err) {
        if (!(err instanceof SandboxNotFoundError)) throw err;
      }
    }
    return {};
  }
  if (action === "wake") {
    if (ids.size > 1) throw Error("ambiguous workspace");
    if (!ids.size) {
      const box = await Box.create(template, {
        ...opts, metadata, timeoutMs, secure: true, network: { allowPublicTraffic: false },
        lifecycle: { onTimeout: { action: "pause", mode: "filesystem" }, autoResume: false },
      });
      return { id: box.sandboxId, resumed: true };
    }
    const [target] = ids;
    const info = await Box.getInfo(target, opts);
    if (info.metadata["cdrop-cloud-pi"] !== machine) throw Error("wrong workspace");
    await Box.connect(target, { ...opts, timeoutMs });
    return { id: target, resumed: info.state === "paused" };
  }
  const box = await attach(id, opts);
  if (!box) return { asleep: true };
  if (action === "inspect") {
    const result = await box.commands.run("/usr/local/bin/cdrop-inspect", { user: "pi", timeoutMs: 14000 });
    return { output: result.stdout };
  }
  if (action !== "bootstrap") throw Error("unknown operation");
  const proc = await box.commands.run("/usr/local/bin/cdrop-guest", {
    user: "root", stdin: true, background: true, timeoutMs: 150000,
  });
  await proc.sendStdin(input);
  await proc.closeStdin();
  await proc.wait();
  return {};
}

if (import.meta.url === pathToFileURL(process.argv[1]).href) {
  try {
    process.stdout.write(JSON.stringify(await perform(JSON.parse(await text(process.stdin)))));
  } catch {
    // No SDK errors or guest output on the server logs.
    process.exitCode = 1;
  }
}
