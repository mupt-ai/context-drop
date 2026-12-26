"use strict";

const still = matchMedia("(prefers-reduced-motion: reduce)").matches;
const sleep = (ms) => new Promise((done) => setTimeout(done, ms));
const NS = "http://www.w3.org/2000/svg";

function el(tag, attrs, ...children) {
  const node = document.createElement(tag);
  for (const [key, value] of Object.entries(attrs || {})) {
    if (key === "class") node.className = value;
    else node.setAttribute(key, value);
  }
  for (const child of children) node.append(child);
  return node;
}

function icon(name) {
  const svg = document.createElementNS(NS, "svg");
  svg.setAttribute("class", "icon");
  svg.setAttribute("aria-hidden", "true");
  const use = document.createElementNS(NS, "use");
  use.setAttribute("href", "#i-" + name);
  svg.append(use);
  return svg;
}

// Calls start when node scrolls into view and stop when it leaves.
function whileVisible(node, start, stop) {
  new IntersectionObserver((entries) => {
    for (const entry of entries) (entry.isIntersecting ? start : stop)();
  }, { threshold: 0.3 }).observe(node);
}

// ——— The GitHub links show the repository's stars, read once per tab from GitHub's public API. ———
// A star count as GitHub shows it: 999, then 1.2k, 12k.
function formatStars(count) {
  if (count < 1000) return String(count);
  const thousands = count / 1000;
  return (thousands < 10 ? Number(thousands.toFixed(1)) : Math.round(thousands)) + "k";
}

async function repoStars(repo) {
  const key = "contextdrop.stars." + repo;
  try {
    const saved = Number(sessionStorage.getItem(key) ?? NaN);
    if (Number.isFinite(saved)) return saved;
  } catch {
    // No storage: the count is read again on the next page.
  }
  const response = await fetch("https://api.github.com/repos/" + repo, { headers: { accept: "application/vnd.github+json" } });
  const count = response.ok ? (await response.json()).stargazers_count : undefined;
  if (typeof count !== "number") return undefined;
  try {
    sessionStorage.setItem(key, String(count));
  } catch {
    // The count is a nicety.
  }
  return count;
}

const starLinks = [...document.querySelectorAll("[data-stars]")];
if (starLinks.length) {
  repoStars(starLinks[0].dataset.stars).then((count) => {
    if (count === undefined) return;
    const label = "GitHub, " + count.toLocaleString("en-US") + " stars";
    for (const link of starLinks) {
      const n = link.querySelector(".stars-n");
      n.textContent = formatStars(count);
      n.hidden = false;
      link.title = label;
      link.setAttribute("aria-label", label);
    }
    // Rate-limited or offline: the links show the mark alone.
  }).catch(() => {});
}

// ——— A command copies itself when clicked, and says so for two seconds. ———
for (const button of document.querySelectorAll(".command")) {
  const text = button.querySelector(".text");
  const mark = button.querySelector("use");
  let timer;
  button.addEventListener("click", async () => {
    try {
      await navigator.clipboard.writeText(text.textContent);
    } catch {
      // No clipboard over plain HTTP: select the command so the person can copy it.
      return getSelection().selectAllChildren(text);
    }
    clearTimeout(timer);
    button.classList.add("copied");
    mark.setAttribute("href", "#i-check");
    document.getElementById("copy-status").textContent = "Copied to clipboard";
    timer = setTimeout(() => {
      button.classList.remove("copied");
      mark.setAttribute("href", "#i-copy");
      document.getElementById("copy-status").textContent = "";
    }, 2000);
  });
}

// ——— The headline band: two treads of thin chevrons, the top running right and the bottom left,
// each fading toward the calm middle where the title sits. A brighter stretch sweeps through now and then.
(function band() {
  const canvas = document.querySelector(".band-canvas");
  if (!canvas) return;
  const ctx = canvas.getContext("2d");
  const GAP = 16, SPEED = 0.02, LEAN = 0.3, SHEEN = 180, EVERY = 7000, SWEEP = 4200;
  let w = 0, h = 0, fade;
  function size() {
    const ratio = devicePixelRatio || 1;
    w = canvas.clientWidth;
    h = canvas.clientHeight;
    canvas.width = w * ratio;
    canvas.height = h * ratio;
    ctx.setTransform(ratio, 0, 0, ratio, 0, 0);
    fade = ctx.createLinearGradient(0, 0, 0, h);
    fade.addColorStop(0, "#000");
    fade.addColorStop(0.08, "#000");
    fade.addColorStop(0.3, "transparent");
    fade.addColorStop(0.7, "transparent");
    fade.addColorStop(0.92, "#000");
    fade.addColorStop(1, "#000");
  }
  function paint(t) {
    ctx.clearRect(0, 0, w, h);
    ctx.lineWidth = 1;
    const sweep = ((t % EVERY) / SWEEP) * (w + 5 * SHEEN) - 2.5 * SHEEN;
    for (const [top, bottom, way] of [[0, h * 0.3, 1], [h * 0.7, h, -1]]) {
      const depth = (bottom - top) * LEAN;
      const middle = (top + bottom) / 2;
      const shift = ((t * SPEED) % GAP) * way;
      for (let x = -GAP - depth + shift; x < w + depth + GAP; x += GAP) {
        const tip = Math.round(x) + 0.5;
        const glow = Math.exp(-(((tip - sweep) / SHEEN) ** 2));
        ctx.strokeStyle = `rgb(237 237 237 / ${0.05 + 0.09 * glow})`;
        ctx.beginPath();
        ctx.moveTo(tip - depth * way, top);
        ctx.lineTo(tip, middle);
        ctx.lineTo(tip - depth * way, bottom);
        ctx.stroke();
      }
    }
    ctx.globalCompositeOperation = "destination-in";
    ctx.fillStyle = fade;
    ctx.fillRect(0, 0, w, h);
    ctx.globalCompositeOperation = "source-over";
  }
  size();
  addEventListener("resize", () => { size(); paint(performance.now()); });
  if (still) return paint(0);
  let frame = 0;
  const loop = (t) => { paint(t); frame = requestAnimationFrame(loop); };
  whileVisible(canvas.parentElement,
    () => { cancelAnimationFrame(frame); frame = requestAnimationFrame(loop); },
    () => cancelAnimationFrame(frame));
})();

// ——— The org: machines with their agents. A message is a pulse along a wire from one agent to
// another, shown with the command that sent it. Clicking an agent sends one from it. ———
(function org() {
  const root = document.querySelector("[data-net]");
  if (!root) return;
  const machines = [
    { name: "laptop", icon: "monitor", agents: [["claude", "cc-6a79295a"], ["codex", "cx-1f04c2d9"]] },
    { name: "devbox", icon: "server", agents: [["codex", "cx-739b53b2"], ["claude", "cc-0b9d88cf"], ["pi", "pi-52ae10b7"]] },
    { name: "ci", icon: "cloud", agents: [["agy", "ag-079ea5e4"], ["opencode", "oc-3c81e0aa"]] },
  ];
  const lines = [
    "Your migration broke the API tests",
    "Rerun the e2e suite on main",
    "Lint is green, ready for review",
    "Can you take the auth refactor?",
    "checkout.spec.ts is flaky again",
    "Which endpoint did you rename?",
    "Rebased on main, please pull",
  ];
  const rows = [];
  const box = root.querySelector(".net-machines");
  for (const m of machines) {
    const panel = el("div", { class: "machine" }, el("div", { class: "machine-head" }, icon(m.icon), m.name));
    for (const [kind, id] of m.agents) {
      const row = el("button", { type: "button", class: "agent", "aria-label": `Send a message from ${m.name}/${id}` },
        el("img", { src: `/logos/${kind}.svg`, alt: "", width: "14", height: "14" }),
        el("span", { class: "id" }, id),
        el("span", { class: "dot", "aria-hidden": "true" }));
      row.dataset.org = `${m.name}/${id}`;
      panel.append(row);
      rows.push(row);
    }
    box.append(panel);
  }

  const wires = root.querySelector(".net-wires");
  const log = root.querySelector("[data-net-log]");
  log.textContent = "cdrop list";
  let inFlight = 0;

  function anchor(row, side) {
    const r = row.getBoundingClientRect(), o = root.getBoundingClientRect();
    return { x: (side === "right" ? r.right : r.left) - o.left, y: r.top + r.height / 2 - o.top };
  }

  function send(from, to, text) {
    inFlight++;
    log.textContent = `cdrop send ${to.dataset.org} '${text}'`;
    from.classList.add("sending");
    const fr = from.getBoundingClientRect(), tr = to.getBoundingClientRect();
    let d;
    if (Math.abs(fr.left - tr.left) < 4) {
      // Two agents on one machine: the wire loops out of the box's right side and back in.
      const a = anchor(from, "right"), b = anchor(to, "right"), out = 22;
      d = `M${a.x} ${a.y} C${a.x + out} ${a.y} ${b.x + out} ${b.y} ${b.x} ${b.y}`;
    } else {
      const rightward = tr.left > fr.left;
      const a = anchor(from, rightward ? "right" : "left"), b = anchor(to, rightward ? "left" : "right");
      const bend = (b.x - a.x) / 2;
      d = `M${a.x} ${a.y} C${a.x + bend} ${a.y} ${b.x - bend} ${b.y} ${b.x} ${b.y}`;
    }
    const path = document.createElementNS(NS, "path");
    path.setAttribute("d", d);
    path.setAttribute("class", "live");
    const dot = document.createElementNS(NS, "circle");
    dot.setAttribute("r", "3");
    wires.append(path, dot);
    const length = path.getTotalLength();
    const took = still ? 0 : 950;
    const began = performance.now();
    function step(now) {
      const k = took ? Math.min(1, (now - began) / took) : 1;
      const eased = k < 0.5 ? 2 * k * k : 1 - (-2 * k + 2) ** 2 / 2;
      const p = path.getPointAtLength(eased * length);
      dot.setAttribute("cx", p.x);
      dot.setAttribute("cy", p.y);
      if (k < 1) return requestAnimationFrame(step);
      dot.remove();
      from.classList.remove("sending");
      to.classList.add("receiving", "working");
      setTimeout(() => path.remove(), still ? 2400 : 450);
      setTimeout(() => to.classList.remove("receiving"), 700);
      setTimeout(() => { to.classList.remove("working"); inFlight--; }, 2400);
    }
    requestAnimationFrame(step);
  }

  const pick = (list, not) => {
    const choices = list.filter((x) => x !== not);
    return choices[Math.floor(Math.random() * choices.length)];
  };
  let lastLine;
  function sendFrom(from) {
    lastLine = pick(lines, lastLine);
    send(from, pick(rows, from), lastLine);
  }

  let timer, pausedUntil = 0;
  for (const row of rows) {
    row.addEventListener("click", () => { pausedUntil = Date.now() + 5000; sendFrom(row); });
  }
  const tick = () => {
    if (Date.now() > pausedUntil && inFlight < 2) sendFrom(pick(rows));
    timer = setTimeout(tick, 2400);
  };
  if (still) return;
  whileVisible(root, () => { clearTimeout(timer); timer = setTimeout(tick, 500); }, () => clearTimeout(timer));
})();

// ——— Terminals and apps: each tab plays a start, a send, and the message arriving at the agent, then
// moves on to the next tab until a person picks one. ———
(function terminals() {
  const win = document.querySelector("[data-win]");
  if (!win) return;
  const tabs = [...document.querySelectorAll("[data-mux]")];
  const [shell, agent] = win.querySelectorAll("[data-pane]");
  const title = win.querySelector("[data-win-title]");
  const logo = win.querySelector("[data-win-logo]");
  const status = win.querySelector("[data-win-status]");
  // A multiplexer start names its tab. An app has no pane: `where` is the app, and the message goes by
  // the agent's own channel (`via`), as it does for Claude Code and Pi in any terminal.
  const named = " --name 'Fix API Tests'";
  const scenes = {
    tmux: { logo: "/logos/tmux.svg", kind: "claude", id: "cc-6a79295a", from: "laptop", flags: named, where: "tmux pane %7", via: "claude peer socket", status: [["[context-drop]", true], ["0:claude*"], ["1:shell"]] },
    herdr: { logo: "/logos/herdr.png", kind: "pi", id: "pi-52ae10b7", from: "devbox", flags: named, where: "herdr pane w9N:p2", via: "pi extension socket", status: [["app", true], ["pi"], ["shell"]] },
    rex: { logo: "/logos/rex.png", kind: "agy", id: "ag-f6c1d29a", from: "ci", flags: named, where: "rex pane block:1", status: [["rex api", true], ["block:1 agy"], ["block:2 shell"]] },
    // Conductor opens its composer, and the agent starts once a person sends the first message there.
    conductor: { title: "Conductor", logo: "/logos/conductor.png", kind: "claude", id: "cc-9d2e41b7", from: "laptop", flags: "", opening: "opening conductor; send the first message there to start it", where: "conductor", via: "claude peer socket", cwd: "~/conductor/workspaces/api/denver", status: [["Conductor", true], ["api"], ["denver"]] },
    t3: { title: "T3 Code", logo: "/logos/t3.png", kind: "codex", id: "cx-4be07f1c", from: "devbox", flags: " --prompt 'Fix the API tests'", where: "t3 code", via: "codex steer, else queue", status: [["T3 Code", true], ["api"], ["codex"]] },
  };
  // `run` counts the scenes begun, so a scene knows when another has replaced it. `auto` holds until a
  // person picks or focuses a tab; `waiting` is the tab to show once the window is in view: the first,
  // then the one an offscreen scene would have moved on to.
  let run = 0, auto = true, visible = false, waiting = "tmux";

  function line(pane, ...parts) {
    const node = el("div");
    for (const [tag, text] of parts) node.append(tag ? el(tag, {}, text) : text);
    pane.append(node);
    return node;
  }
  async function type(node, text, speed) {
    const out = document.createTextNode("");
    const caret = el("span", { class: "caret" });
    node.append(out, caret);
    for (const ch of text) {
      out.data += ch;
      if (!still) await sleep(speed);
    }
    caret.remove();
  }

  function show(name) {
    waiting = "";
    for (const tab of tabs) {
      const on = tab.dataset.mux === name;
      tab.setAttribute("aria-selected", String(on));
      tab.tabIndex = on ? 0 : -1;
      if (on) win.setAttribute("aria-labelledby", tab.id);
    }
    play(name);
  }

  async function play(name) {
    const mine = ++run;
    const s = scenes[name];
    // Each wait says whether this scene is still the one showing; a scene that was replaced writes nothing more.
    const pause = async (ms) => { await sleep(still ? 0 : ms); return mine === run; };
    const typed = async (node, text, speed) => { await type(node, text, speed); return mine === run; };
    win.dataset.mux = name;
    title.textContent = s.title || name;
    logo.src = s.logo;
    status.replaceChildren(...s.status.map(([text, on]) => el("span", on ? { class: "on" } : {}, text)));
    shell.replaceChildren();
    agent.replaceChildren();
    shell.classList.add("active");
    agent.classList.remove("active");

    if (!await typed(line(shell, ["i", "$ "]), `cdrop start ${s.kind} --in ${name}${s.flags}`, 26)) return;
    if (!await pause(300)) return;
    if (s.opening) {
      line(shell, ["", s.opening]);
      if (!await pause(900)) return;
    }
    line(shell, ["", `started ${s.id} in ${s.where}`]);
    line(agent, ["b", s.kind], ["i", "  " + (s.cwd || "~/code/api")]);
    line(agent, ["i", "─".repeat(24)]);
    const prompt = line(agent, ["i", "> "]);
    if (!await pause(700)) return;
    if (!await typed(line(shell, ["i", "$ "]), `cdrop send ${s.id} 'Your migration broke the API tests'`, 20)) return;
    if (!await pause(250)) return;
    line(shell, ["", `sent to ${s.id} via ${s.via || s.where}`]);
    shell.classList.remove("active");
    agent.classList.add("active");
    if (!await pause(300)) return;
    if (!await typed(prompt, `[context-drop] From ${s.from}. Your migration broke the API tests`, 12)) return;
    if (!await pause(600)) return;
    line(agent, ["em", "● "], ["", "Looking at the failing tests…"]);
    if (still || !await pause(3200) || !auto) return;
    const next = tabs[(tabs.findIndex((t) => t.dataset.mux === name) + 1) % tabs.length].dataset.mux;
    if (visible) show(next);
    else waiting = next;
  }

  const pick = (name) => { auto = false; show(name); };
  for (const tab of tabs) tab.addEventListener("click", () => pick(tab.dataset.mux));
  // Focus on a tab holds the scene too: moving on would take the focused tab out of the tab order. A
  // move that was waiting for the window to come back is dropped; the first scene still plays.
  tabs[0].parentElement.addEventListener("focusin", () => {
    auto = false;
    if (run) waiting = "";
  });
  tabs[0].parentElement.addEventListener("keydown", (event) => {
    const at = tabs.indexOf(document.activeElement);
    if (at < 0 || !["ArrowLeft", "ArrowRight"].includes(event.key)) return;
    const next = tabs[(at + (event.key === "ArrowRight" ? 1 : tabs.length - 1)) % tabs.length];
    next.focus();
    pick(next.dataset.mux);
  });
  whileVisible(win, () => { visible = true; if (waiting) show(waiting); }, () => { visible = false; });
})();

// ——— A thread or a run plays out, a step at a time, while it is in view. ———
for (const root of document.querySelectorAll("[data-steps]")) {
  const steps = [...root.querySelectorAll("[data-step]")];
  let timers = [];
  const stop = () => { timers.forEach(clearTimeout); timers = []; };
  const play = () => {
    stop();
    steps.forEach((s) => s.classList.remove("shown"));
    steps.forEach((s, i) => timers.push(setTimeout(() => s.classList.add("shown"), still ? 0 : 300 + i * 1100)));
    if (!still) timers.push(setTimeout(play, 4700 + steps.length * 1100));
  };
  whileVisible(root, play, stop);
}
