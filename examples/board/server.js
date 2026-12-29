import { execFile } from "node:child_process";
import { promisify } from "node:util";

const headers = {
  "Cache-Control": "no-store",
  "Content-Security-Policy": "default-src 'self'; frame-ancestors 'none'; base-uri 'none'; form-action 'none'; object-src 'none'",
  "Referrer-Policy": "no-referrer",
  "X-Content-Type-Options": "nosniff",
};
const reply = (body, status = 200) => Response.json(body, { status, headers });

export function summarize(pr) {
  const states = pr.statusCheckRollup.map(c => c.conclusion || c.state || "PENDING");
  const passed = states.filter(s => s === "SUCCESS").length;
  const failed = states.some(s => ["FAILURE", "ERROR", "TIMED_OUT", "CANCELLED", "ACTION_REQUIRED"].includes(s));
  const checks = !states.length ? "No checks" : failed ? "Checks failed" :
    passed === states.length ? "Checks passed" : passed + "/" + states.length + " passed";
  return { number: pr.number, state: pr.state, checks, review: pr.state === "OPEN" && !pr.isDraft && pr.reviewDecision !== "APPROVED" };
}

// Only the operator's local config selects the repository and associates sessions with branches.
let cache;
async function pulls(repo) {
  if (!repo) return [];
  if (cache?.repo === repo && cache.until > Date.now()) return cache.data;
  const data = promisify(execFile)("gh", ["pr", "list", "--repo", repo, "--state", "all", "--limit", "50",
    "--json", "number,headRefName,isCrossRepository,state,isDraft,reviewDecision,statusCheckRollup"],
    { timeout: 7000, maxBuffer: 4_000_000 }).then(({ stdout }) => JSON.parse(stdout)).catch(() => []);
  cache = { repo, until: Date.now() + 60000, data };
  return data;
}

export async function board(req, config, call = fetch, lookup = pulls) {
  const authorization = req.headers.get("Authorization");
  if (!/^Bearer cdk_[^\s]+$/.test(authorization)) return reply({}, 401);
  const api = async (path, body) => {
    const response = await call("https://cdrop.dev/v1/" + path, {
      headers: { authorization, "Content-Type": "application/json" },
      method: body ? "POST" : "GET", body: JSON.stringify(body),
      redirect: "error", signal: AbortSignal.timeout(15000),
    });
    if (!response.ok) throw reply({}, [401, 403].includes(response.status) ? response.status : 502);
    return response.json();
  };
  const { machine, owner, folder, repo, branches = {} } = config;
  try {
    const { members } = await api("members?kind=agent&owner=me");
    const cards = members.filter(m => m.kind === "agent" && owner && m.owner?.id === owner &&
      m.agent?.machine === machine && m.agent.folder === folder && m.name.startsWith(machine + "/"))
      .map(m => ({
        id: m.id, name: m.name, title: m.title || m.name, status: m.status,
        started: m.agent.started_at, active: m.agent.active_at,
        writable: Boolean(m.agent.started_at && m.can.includes("message") && ["working", "idle", "blocked"].includes(m.status)),
      }));
    if (req.method === "POST") {
      const input = await req.json();
      const card = cards.find(c => c.name === input.name && c.id === input.id && c.started === input.started);
      if (!card?.writable || typeof input.text !== "string" || !input.text.trim()) return reply({}, 409);
      // A lasting agent ID can follow a process to another session. Address only this exact session.
      const { results } = await api("messages", { to: card.name, text: input.text });
      const result = results?.[0];
      if (results?.length !== 1 || result.error || !result.delivered || ![card.name, card.id].includes(result.id)) return reply({}, 502);
      return reply({ delivered: true });
    }
    if (Object.keys(branches).length) {
      // A missing session still has a task. Verify the viewer before exposing local metadata.
      if (!cards.length && (await api("members/me")).id !== owner) return reply({}, 403);
      for (const [session, branch] of Object.entries(branches)) {
        const name = machine + "/" + session;
        if (!cards.some(c => c.name === name)) {
          cards.push({ name, title: config.titles?.[session] || branch, status: "unavailable", writable: false });
        }
      }
      const prs = await lookup(repo);
      for (const card of cards) {
        const session = card.name.slice(machine.length + 1);
        const branch = branches[session];
        card.pinned = Object.hasOwn(branches, session);
        const pr = prs.find(p => !p.isCrossRepository && p.headRefName === branch);
        if (pr) card.pr = { ...summarize(pr), url: "https://github.com/" + repo + "/pull/" + pr.number };
      }
    }
    return reply({ cards });
  } catch (error) {
    return error instanceof Response ? error : reply({}, 502);
  }
}

if (import.meta.main) {
  const origin = new URL(process.env.TUNNEL_URL);
  if (origin.protocol !== "https:") throw Error("Use an HTTPS tunnel");
  Bun.serve({
    port: Number(process.env.PORT), maxRequestBodySize: 65536, idleTimeout: 40,
    async fetch(req) {
      const path = new URL(req.url).pathname;
      if (req.headers.get("host") !== origin.host) return reply({}, 403);
      if (req.method === "GET" && ["/", "/board.js", "/board.css"].includes(path)) {
        return new Response(Bun.file(import.meta.dir + (path === "/" ? "/index.html" : path)), { headers });
      }
      if (path !== "/board" || !["GET", "POST"].includes(req.method)) return reply({}, 404);
      if (req.method === "POST" && req.headers.get("origin") !== origin.origin) return reply({}, 403);
      return board(req, await Bun.file(".data/board.json").json());
    },
    error: () => reply({}, 500),
  });
}
