"use strict";

// API Keys: a person makes keys that let their own programs use the API as them in the org on screen, and
// revokes them. A key's secret is in the answer that makes it and nowhere after, so it stays on the page
// until the person leaves it.
(() => {
  let keys = null; // the person's keys, as the server last said
  let url = ""; // where the API is
  let made = null; // the key just made, with its secret
  let of = ""; // the org they are for
  let on = false; // whether the page is on screen
  let seq = 0; // the latest read: an older answer is dropped
  let visit = 0; // counts the times the page was left: a key made on an earlier one is not shown
  let level = "read"; // what the next key can do
  let approve = false; // and whether it answers prompts
  let tab = 0; // the example on screen

  const box = $("api-key-name");
  const make = $("api-key-make");
  // What a key can do. The first three each include the ones before them; approving stands alone.
  const LEVELS = ["read", "message", "start"];
  const POWERS = [["read", "See", "eye"], ["message", "Message", "message"], ["start", "Start", "play"], ["approve", "Approve", "check"]];
  const has = (k, power) => (power === "approve" ? k.approve : LEVELS.indexOf(k.can) >= LEVELS.indexOf(power));

  // Each example is a call, as curl writes it.
  const EXAMPLES = [
    ["Agents", () => ["/v1/agents"]],
    ["Watch", () => ["/v1/agents/AGENT_ID/events", "-N", "-H \"Accept: text/event-stream\""]],
    ["Message", () => ["/v1/agents/AGENT_ID/messages", "-d '{\"text\": \"Also check mobile\"}'"]],
    ["Start", () => ["/v1/agents", "-d '{\"machine\": \"MACHINE\", \"harness\": \"claude\", \"path\": \"/path/to/code\", \"prompt\": \"Fix the failing tests\"}'"]],
    ["Approvals", () => ["/v1/approvals"]],
  ];
  function example() {
    const [path, ...more] = EXAMPLES[tab][1]();
    const flags = more.filter((m) => m === "-N");
    return [["curl", ...flags, url + path].join(" "),
      "-H \"Authorization: Bearer " + (made ? made.key : "$CDROP_KEY") + "\"",
      ...more.filter((m) => m !== "-N")].join(" \\\n  ");
  }

  function problem(message) {
    $("api-key-error").textContent = message ? sentence(message) + "." : "";
    show("api-key-error", !!message);
  }

  async function load() {
    const want = org, mine = ++seq;
    try {
      const out = await api("GET", inOrg("keys"));
      if (want !== org || mine !== seq) return;
      [keys, url, of] = [out.keys, out.url, want];
      problem("");
    } catch (e) {
      if (want === org && mine === seq) problem(e.message);
    }
    draw();
  }

  const power = ([, label, shape]) => [icon(shape), el("span", {}, label)];

  function card(k) {
    return el("li", { class: "api-card" },
      el("div", { class: "api-card-head" }, el("strong", { class: "clip" }, k.label),
        el("button", { type: "button", class: "text-btn api-revoke", "aria-label": "Revoke " + k.label, onclick: () => confirmDo("Revoke " + k.label + "?",
          "Anything using it stops working at once. This can't be undone.", "Revoke", "destructive",
          () => api("DELETE", inOrg("keys/" + encodeURIComponent(k.id))), () => { if (made && made.id === k.id) made = null; load(); }) }, "Revoke")),
      el("ul", { class: "api-powers" }, POWERS.map((p) => el("li", { class: has(k, p[0]) ? "on" : "", "aria-label": (has(k, p[0]) ? "Can " : "Cannot ") + p[1] }, power(p)))),
      el("div", { class: "api-when" }, "Made " + day(k.created) + " · " + (k.used ? "Used " + since(k.used).replace("Just now", "just now") : "Never used")));
  }

  // The toggles, tabs and copy button are made once and only re-marked, so the one in use keeps the focus.
  const toggle = POWERS.map((p) => el("button", { type: "button", class: "api-power", onclick: () => {
    const at = LEVELS.indexOf(p[0]);
    if (at < 0) approve = !approve;
    // The highest one on turns itself off; any other turns on everything up to it.
    else level = level === p[0] && at > 0 ? LEVELS[at - 1] : p[0];
    toggles();
  } }, power(p)));
  $("api-key-can").replaceChildren(...toggle);
  function toggles() {
    POWERS.forEach(([name], i) => toggle[i].setAttribute("aria-pressed", String(name === "approve" ? approve : LEVELS.indexOf(level) >= LEVELS.indexOf(name))));
  }

  const tabs = EXAMPLES.map(([label], i) => el("button", { type: "button", role: "tab", onclick: () => { tab = i; code(); } }, label));
  const body = el("code", {});
  const mark = icon("copy");
  const copy = el("button", { type: "button", class: "btn outline sm api-copy", onclick: () => copyText(body.textContent, body, copied) }, mark, "Copy");
  function copied(done) {
    copy.classList.toggle("copied", done);
    mark.firstChild.setAttribute("href", done ? "#i-check" : "#i-copy");
  }
  $("api-tabs").replaceChildren(...tabs);
  $("api-code").replaceChildren(el("pre", {}, body), copy);
  function code() {
    const text = url ? example() : ""; // there is no call to show until the server says where the API is
    copy.disabled = !url;
    // Writing the same text again would drop a selection in it.
    if (body.textContent !== text) {
      body.textContent = text;
      copied(false);
    }
    tabs.forEach((t, i) => t.setAttribute("aria-selected", String(i === tab)));
  }

  function draw() {
    const list = of === org && keys ? keys : [];
    $("api-key-list").replaceChildren(...list.map(card));
    show("api-key-list", list.length > 0);
    $("api-key-made").replaceChildren(...(made ? [copyRow(made.key, made.label + ", Shown Once")] : []));
    show("api-key-made", !!made);
    toggles();
    code();
  }

  $("api-key-form").addEventListener("submit", (e) => {
    e.preventDefault();
    const label = box.value.trim();
    if (!label) return box.focus();
    const now = visit;
    working(make, async () => {
      try {
        const k = await api("POST", inOrg("keys"), { label, can: level, approve });
        if (now !== visit) return on && load(); // back again: the list may be from before it
        made = k;
        box.value = "";
        [level, approve] = ["read", false];
      } catch (err) {
        return now === visit && problem(err.message);
      }
      await load();
    });
  });

  function reset() {
    visit++;
    keys = made = null;
    of = box.value = "";
    [level, approve, tab] = ["read", false, 0];
    problem("");
    draw();
  }

  apiKeyHooks.page = (shown) => {
    const came = shown && (!on || of !== org);
    if (on && !shown || of && of !== org) reset();
    on = shown;
    if (came) load();
  };
  apiKeyHooks.reset = () => { on = false; reset(); };
})();
