"use strict";

// API Keys, in Personal Settings: a person makes keys that let their own programs use the API as them in
// the org on screen, and revokes them. A key's secret is in the answer that makes it and nowhere after, so
// it stays on the page until the person leaves it.
(() => {
  let keys = null; // the person's keys, as the server last said
  let url = ""; // where the API is
  let made = null; // the key just made, with its secret
  let of = ""; // the org they are for
  let on = false; // whether the page is on screen
  let seq = 0; // the latest read: an older answer is dropped
  let visit = 0; // counts the times the page was left: a key made on an earlier one is not shown

  const box = $("api-key-name");
  const make = $("api-key-make");
  const can = $("api-key-can");
  const approve = $("api-key-approve");
  const CANS = { read: "Sees agents", message: "Messages agents", start: "Starts agents" };
  pageSelect(can);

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

  function row(k) {
    return el("li", {}, el("div", { class: "api-key-text" }, el("strong", { class: "clip" }, k.label),
      el("span", {}, (CANS[k.can] || k.can) + (k.approve ? " and approves" : "") + ". Made " + day(k.created) + ", " + (k.used ? "last used " + day(k.used) : "never used"))),
    el("button", { type: "button", class: "btn outline sm danger", "aria-label": "Revoke " + k.label, onclick: () => confirmDo("Revoke " + k.label + "?",
      "Anything using it stops working at once. This can't be undone.", "Revoke", "destructive",
      () => api("DELETE", inOrg("keys/" + encodeURIComponent(k.id))), () => { if (made && made.id === k.id) made = null; load(); }) }, "Revoke"));
  }

  function draw() {
    const list = of === org && keys ? keys : [];
    $("api-key-list").replaceChildren(...list.map(row));
    show("api-key-list", list.length > 0);
    $("api-key-made").replaceChildren(...(made ? [
      copyRow(made.key, made.label + ", Shown Once"),
      copyRow("curl " + url + "/v1/agents -H \"Authorization: Bearer " + made.key + "\"", "Try It"),
    ] : []));
    show("api-key-made", !!made);
  }

  $("api-key-form").addEventListener("submit", (e) => {
    e.preventDefault();
    const label = box.value.trim();
    if (!label) return box.focus();
    const now = visit;
    working(make, async () => {
      try {
        const k = await api("POST", inOrg("keys"), { label, can: can.value, approve: approve.checked });
        if (now !== visit) return on && load(); // back again: the list may be from before it
        made = k;
        box.value = "";
        can.value = "read";
        approve.checked = false;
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
    approve.checked = false;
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
