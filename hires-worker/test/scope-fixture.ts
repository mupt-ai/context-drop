// A synthetic org server: turn IDs are authorized to exactly one opaque scope.
// No network is used except its loopback listener; the model is the test scriptedModel.
import { listen } from "./fakes.ts";
import type { IncomingMessage } from "node:http";

type Entry = { seq: number; id: string; data: string };
type Body = Record<string, any>;
async function json(req: IncomingMessage): Promise<Body> {
 const chunks: Buffer[] = [];
 for await (const chunk of req) chunks.push(chunk);
 return JSON.parse(Buffer.concat(chunks).toString() || "{}");
}
export async function scopedOrg() {
 const authorized = new Map<string, string>();
 const logs = new Map<string, Entry[]>();
 const requests: { path: string; turn: string; scope: string }[] = [];
 const calls: Body[] = [];
 let releaseTool!: () => void;
 let toolStarted!: () => void;
 const toolOpen = new Promise<void>((resolve) => { toolStarted = resolve; });
 const toolRelease = new Promise<void>((resolve) => { releaseTool = resolve; });
 const { server, url } = await listen(async (req, res) => {
  const send = (status: number, value: object) => { res.writeHead(status, { "content-type": "application/json" }); res.end(JSON.stringify(value)); };
  if (req.headers.authorization !== "Bearer cdh_test") return send(401, {});
  const body = await json(req);
  const path = req.url ?? "";
  if (path.endsWith("/agents/tool")) { calls.push(body); toolStarted(); await toolRelease; return send(200, { text: "synthetic tool result" }); }
  if (!path.endsWith("/agents/log/open") && !path.endsWith("/agents/log/commit")) return send(404, {});
  requests.push({ path, turn: body.turn, scope: body.scope });
  if (!body.turn || !body.scope || authorized.get(body.turn) !== body.scope) return send(403, { error: "scope denied" });
  const log = logs.get(body.scope) ?? [];
  logs.set(body.scope, log);
  if (path.endsWith("/open")) {
   const at = body.seq === 0 ? -1 : log.findIndex((e) => e.seq === body.seq && e.id === body.id);
   if (body.seq !== 0 && at < 0) return send(200, { reset: true, entries: [] });
   return send(200, { entries: log.slice(at + 1) });
  }
  if (body.seq !== (log.at(-1)?.seq ?? 0) + 1) return send(409, { error: "written" });
  log.push({ seq: body.seq, id: body.id, data: body.data });
  return send(200, {});
 });
 return { server, url, authorized, logs, requests, calls, toolOpen, releaseTool };
}
