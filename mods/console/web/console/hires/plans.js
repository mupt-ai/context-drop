import { el, icon } from "../../shared/dom.js";

const div = (cls, ...children) => el("div", { class: cls }, children);
const note = text => el("p", { class: "hire-none" }, text);
const option = (value, text) => el("option", { value }, text);
const select = (label, choices) => el("select", { class: "input", "aria-label": label }, choices);
const row = (label, value) => div("hire-row", el("span", { class: "hire-label" }, label), div("hire-value wide", value));
const submit = text => el("button", { class: "btn primary sm", type: "submit" }, text);
const available = ctx => ctx.session.credential.identity_id.startsWith("person:") && ctx.has("hires.plans");
const reference = (account, model) => `plan:${account.id}:${model}`;
const fits = value => new TextEncoder().encode(value).length <= 128;

// Only public account metadata crosses this boundary. Never accept provider tokens or keys.
async function discover(ctx) {
  if (!available(ctx)) return { providers: [], accounts: [] };
  try { return await ctx.invoke("hires.plans", {}); }
  catch { throw new Error("Could not load personal subscriptions. Try again."); }
}

export async function modelFields(ctx, current = "", { button }) {
  let catalog, failed = false;
  try { catalog = await discover(ctx); }
  catch { catalog = { providers: [], accounts: [] }; failed = true; }
  const personal = available(ctx);
  const saved = /^plan:([0-9a-f-]{36}):(.+)$/.exec(current);
  const source = select("Provider", [option("worker", "Worker Model"),
    (personal || saved) && option("plan", "Subscription")]);
  const plan = select("Plan", [option("", "Choose Your Plan"), ...catalog.accounts.map(account =>
    option(account.id, `${catalog.providers.find(p => p.id === account.provider)?.name || account.provider} · ${account.label}`))]);
  const model = select("Model", []);
  const worker = el("input", { class: "input", "aria-label": "Model", placeholder: "Exact model label on the worker",
    maxlength: 128, autocomplete: "off" });
  const planRow = row("Plan", plan), modelRow = row("Model", model), workerRow = row("Model", worker);
  const help = note("Choose your personal plan explicitly. Its subscription pays for this hire’s model use.");
  const manage = div("hire-foot", button("Manage Subscriptions", () => ctx.go("credentials")));
  function models() {
    const account = catalog.accounts.find(a => a.id === plan.value);
    model.replaceChildren(option("", "Choose a Model"), ...(account?.models || []).filter(m => fits(reference(account, m)))
      .map(m => option(m, m)));
    // Preserve an existing reference when the account/model is no longer discoverable.
    // Editing an unrelated setting must never silently select a different payer.
    if (saved && plan.value === saved[1]) {
      if (![...model.options].some(o => o.value === saved[2])) model.append(option(saved[2], saved[2] + " (Unavailable)"));
      model.value = saved[2];
    }
  }
  function fit() {
    const onPlan = source.value === "plan";
    planRow.hidden = modelRow.hidden = help.hidden = !onPlan;
    workerRow.hidden = onPlan;
    worker.disabled = onPlan;
    plan.disabled = model.disabled = !onPlan;
    worker.required = !onPlan;
    plan.required = model.required = onPlan;
  }
  if (saved) {
    if (![...plan.options].some(o => o.value === saved[1])) plan.append(option(saved[1], "Current Plan (Unavailable)"));
    source.value = "plan";
    plan.value = saved[1];
  } else worker.value = current;
  models();
  fit();
  source.addEventListener("change", fit, { signal: ctx.signal });
  plan.addEventListener("change", models, { signal: ctx.signal });
  return {
    nodes: [row("Provider", source), planRow, modelRow, workerRow, help,
      failed && note("Could not load personal subscriptions. Reopen this form to try again."), personal && manage],
    value() {
      const value = source.value === "plan" ? `plan:${plan.value}:${model.value}` : worker.value.trim();
      if (!value || !fits(value)) throw new Error("Choose a model no longer than 128 bytes, including its plan reference.");
      if (source.value === "plan" && (!plan.value || !model.value)) throw new Error("Choose your plan and model.");
      if (source.value !== "plan" && value.startsWith("plan:")) throw new Error("Choose a subscription using the Plan selector.");
      return value;
    },
  };
}

export function subscriptions(ctx, { button, bind, form }) {
  if (!available(ctx)) return null;
  const content = div("hire-card hire-subscriptions");
  const node = el("section", { class: "hire-credentials" },
    el("header", { class: "hire-card-head" }, div("heading", el("h2", {}, "My Subscriptions"))),
    note("These are your personal subscriptions. Connect a plan, then choose it explicitly when creating a hire."), content);
  let generation = 0, timer;
  function stop() {
    generation++;
    window.clearTimeout(timer);
  }
  ctx.signal.addEventListener("abort", () => { stop(); content.replaceChildren(); }, { once: true });
  const live = version => !ctx.signal.aborted && version === generation;
  const action = (mark, label, run) => bind(el("button", { type: "button", class: "icon-btn", "data-action": "",
    "aria-label": label, title: label }, icon(mark)), run);
  const failure = text => el("p", { class: "hire-none", role: "alert" }, text);
  async function mutate(method, input) {
    try { await ctx.invoke(`hires.${method}`, input); }
    catch { throw new Error("Could not update this subscription. Refresh and try again."); }
    if (!ctx.signal.aborted) await refresh();
  }
  function labelForm(title, value, save) {
    stop();
    const label = el("input", { class: "input", "aria-label": "Account Label", maxlength: 128,
      required: "", autocomplete: "off" });
    label.value = value;
    content.replaceChildren(form(() => {
      const value = label.value.trim();
      if (!value) throw new Error("Enter an account label.");
      if (!fits(value) || /\p{Cc}/u.test(value)) throw new Error("Account labels must be at most 128 bytes and contain no control characters.");
      return save(value);
    }, div("hire-card-head", el("h3", {}, title)), row("Label", label),
    div("hire-foot", button("Cancel", refresh), submit("Continue"))));
    label.focus();
  }
  async function begin(provider, label) {
    stop();
    const version = generation;
    let start, url;
    try {
      start = await ctx.invoke("hires.planStart", { provider: provider.id, label });
      url = new URL(start.url);
      if (url.protocol !== "https:" || url.username || url.password) throw new Error();
    } catch {
      if (live(version)) content.replaceChildren(failure("Could not start sign-in. Try again."), button("Back", refresh));
      return;
    }
    if (!live(version)) return;
    const waiting = el("span", { class: "status hire-sub-state", role: "status" },
      el("span", { class: "dot" }), "Waiting for You to Approve");
    const code = bind(el("button", { type: "button", class: "command", "data-action": "", "aria-label": "Copy Your Code" },
      el("code", { class: "text", "aria-label": "Your Code" }, start.code), icon("copy")), async () => {
      try { await window.navigator.clipboard.writeText(start.code); }
      catch { throw new Error("Could not copy the code. Select and copy it manually."); }
      if (live(version)) {
        code.classList.add("copied");
        code.setAttribute("aria-label", "Code Copied");
      }
    });
    content.replaceChildren(div("hire-credential-line hire-signin", div("hire-plan-signin",
      el("h3", {}, "Connect " + provider.name),
      el("p", {}, "Enter this code at the provider. No password or token is needed here."),
      code,
      el("a", { class: "btn outline", href: url.href, target: "_blank", rel: "noopener noreferrer",
        referrerpolicy: "no-referrer" }, "Open " + provider.name),
      div("actions", waiting, button("Cancel", refresh)))));
    function schedule(interval) {
      // The API specifies seconds, including any increased pending interval.
      const seconds = Number.isFinite(interval) && interval > 0 ? interval : 5;
      timer = window.setTimeout(poll, Math.max(1, seconds) * 1000);
    }
    async function poll() {
      if (!live(version)) return;
      try {
        const result = await ctx.invoke("hires.planFinish", { attempt: start.attempt });
        if (!live(version)) return;
        if (result.status === "connected") return await refresh();
        if (result.status !== "pending") throw new Error();
        schedule(result.interval);
      } catch {
        if (!live(version)) return;
        stop();
        content.replaceChildren(failure("Sign-in could not be completed. Start again to get a new code."),
          button("Start Again", () => begin(provider, label)), button("Cancel", refresh));
      }
    }
    schedule(start.interval);
  }
  async function refresh() {
    stop();
    const version = generation;
    content.replaceChildren(note("Loading subscriptions…"));
    let catalog;
    try { catalog = await discover(ctx); }
    catch {
      if (live(version)) content.replaceChildren(failure("Could not load personal subscriptions."), button("Retry", refresh));
      return;
    }
    if (!live(version)) return;
    const providers = new Map(catalog.providers.map(p => [p.id, p]));
    for (const account of catalog.accounts) if (!providers.has(account.provider)) providers.set(account.provider, { id: account.provider, name: account.provider });
    content.replaceChildren(...[...providers.values()].map(provider => {
      const accounts = catalog.accounts.filter(a => a.provider === provider.id);
      const canAdd = ctx.has("hires.planStart") && ctx.has("hires.planFinish") && catalog.providers.some(p => p.id === provider.id);
      const names = new Set(accounts.map(a => a.label.toLowerCase()));
      let next = accounts.length + 1;
      while (names.has("account " + next)) next++;
      return div("hire-subscription-provider", div("hire-subscription-head",
        icon(({ openai_codex: "openai", opencode_go: "opencode" })[provider.id] || "key"),
        div("hire-credential-identity", el("h3", {}, provider.name), el("p", {}, accounts.length ? "Connected" : "Not Connected")),
        canAdd && action("plus", "Add " + provider.name + " Account", () => labelForm("Connect " + provider.name,
          accounts.length ? "Account " + next : "Personal", label => begin(provider, label)))),
      accounts.length > 0 && el("ul", {}, accounts.map(account => el("li", { class: "hire-subscription-account", "aria-label": account.label },
        div("hire-subscription-name", el("h4", { title: account.label }, account.label),
          ctx.has("hires.planRename") && action("pencil", "Rename " + account.label, () => labelForm("Rename Account", account.label,
            label => mutate("planRename", { id: account.id, label }))),
          ctx.has("hires.planRemove") && action("trash", "Disconnect " + provider.name + " · " + account.label, async () => {
            if (confirm(`Disconnect ${account.label}? Hires using this subscription will need another model or plan.`)) await mutate("planRemove", { id: account.id });
          })),
        el("p", { class: "hire-account-meta" }, account.models.length ? account.models.join(" · ") : "No models available.")))));
    }));
    if (!providers.size) content.append(note("Private sign-in is unavailable on this deployment."));
  }
  return { node, refresh };
}
