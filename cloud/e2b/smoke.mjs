// Explicit live check. No model, repository, messaging app or real membership.
import { randomUUID } from "node:crypto";
import { Sandbox } from "e2b";
import { perform } from "./provider.mjs";

const key = process.env.E2B_API_KEY;
const template = process.argv[2];
if (!key || !template) throw Error("Set E2B_API_KEY and pass the Pi template");
const machine = "cloud-" + randomUUID().replaceAll("-", "").slice(0, 20);
const session_id = randomUUID();
const req = { machine, key, template };
const input = JSON.stringify({
  machine, session_id, org: "smoke", server: "https://localhost", token: "synthetic",
  credentials: { opencode: { opencode: { type: "api", key: "synthetic" } } },
});
try {
  req.id = (await perform({ ...req, action: "wake" })).id;
  await perform({ ...req, action: "bootstrap", input });
  const box = await Sandbox.connect(req.id, { apiKey: key });
  await box.commands.run("test -f /run/cdrop/ready && touch /workspace/marker", { user: "root" });
  const view = await perform({ ...req, action: "inspect" });
  JSON.parse(view.output);
  await perform({ ...req, action: "pause" });
  const wake = await perform({ ...req, action: "wake" });
  if (!wake.resumed || wake.id !== req.id) throw Error("unexpected wake");
  const resumed = await Sandbox.connect(req.id, { apiKey: key });
  await resumed.commands.run("test -f /workspace/marker && test ! -e /run/cdrop/home", { user: "root" });
  await perform({ ...req, action: "bootstrap", input });
} finally {
  await perform({ ...req, action: "delete" });
}
