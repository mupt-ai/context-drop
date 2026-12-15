"use strict";

// The Billing page: an owner subscribes the org to the Team plan, sees this month's use, sets the
// spending limit, and opens Stripe's portal for the card, invoices and cancelling. Each call to the
// billing service carries a fresh statement, from this server, that the viewer owns the org.
(() => {
  let status = null; // the org's billing, as the billing service last said
  let loaded = ""; // the org it is for
  let waits = 0; // how many more times to look for a checkout's subscription
  let shown = false; // whether the page is on screen
  let seq = 0; // the latest read or change: an older answer is dropped
  let leaving = false; // on the way to one of Stripe's pages: its buttons stay pressed, whatever redraws

  // call posts to the billing service as the org's owner.
  async function call(route, body) {
    const a = await api("POST", inOrg("billing/assertion"));
    const res = await fetch(a.url + "/v1/owner/" + route, {
      method: "POST",
      headers: { "Content-Type": "application/json" },
      body: JSON.stringify(Object.assign({ assertion: a.assertion }, body || {})),
    });
    const data = await res.json().catch(() => ({}));
    if (!res.ok) throw new Error((data.error && data.error.message) || "Billing could not do that just now; try again.");
    return data;
  }

  // Hours to a tenth, rounded down, or up for time past the included hours, so the two never disagree.
  const tenths = (h) => (h % 1 ? h.toFixed(1) : String(h));
  const hoursDown = (s) => tenths(Math.floor(s / 360) / 10);
  const hoursUp = (s) => tenths(Math.ceil(s / 360) / 10);
  // Billing months are calendar months in UTC, so their dates are shown in UTC: a period that ends at
  // midnight on the 1st is not shown as the evening before.
  const utcDay = (t) => new Date(t).toLocaleDateString([], { month: "short", day: "numeric", timeZone: "UTC" });
  const dollars = (c) => "$" + (c / 100).toFixed(2);
  const wholeDollars = (c) => "$" + (c % 100 ? (c / 100).toFixed(2) : String(c / 100));

  async function load() {
    const want = org;
    const mine = ++seq;
    try {
      const st = await call("status");
      if (want !== org || mine !== seq) return;
      status = st;
      loaded = want;
      draw();
      // Back from Stripe's checkout, the subscription arrives with Stripe's word, in a moment.
      if ((!st.subscribed && st.checkout_plan) || (st.inference_microusd != null && waits > 7)) again();
    } catch (e) {
      if (want !== org || mine !== seq) return;
      drawError(e.message);
      again();
    }
  }

  // again looks once more, a few seconds on, while the page is up and looks are left.
  function again() {
    if (waits > 0 && shown) {
      waits--;
      setTimeout(load, 3000);
    }
  }

  // drawError shows what failed above whatever the page has, with a way to look again.
  function drawError(message) {
    const body = $("billing-body");
    const retry = el("button", { type: "button", class: "btn outline sm" }, "Try Again");
    retry.addEventListener("click", () => { waits = 0; load(); });
    const note = el("div", { class: "notice error billing-error", role: "alert" }, el("span", {}, message), retry);
    const old = body.querySelector(".billing-error");
    if (old) old.replaceWith(note);
    else body.prepend(note);
  }

  function draw() {
    const st = status;
    const body = $("billing-body");
    body.replaceChildren(st.subscribed ? subscribed(st) : offer(st));
    if (st.subscribed) body.append(month(st), limit(st));
    if (st.inference_microusd != null) body.prepend(inference(st));
  }

  // Only an explicit trip from the composer to Billing saves a draft. It stays
  // in this tab and is never sent to Stripe, put in a URL or sent automatically.
  const draftKey = () => JSON.stringify(["prepaid", org, me.user.id]);
  function draft() {
    try {
      const d = JSON.parse(sessionStorage.getItem(draftKey()));
      if (d && d.until > Date.now()) return d;
      sessionStorage.removeItem(draftKey());
    } catch {}
  }
  billingHooks.saveDraft = (a, text) => {
    try {
      sessionStorage.setItem(draftKey(), JSON.stringify({ agent: a.agent, name: a.name, text, until: Date.now() + 1800000 }));
    } catch {}
  };
  billingHooks.takeDraft = (a) => {
    const d = draft();
    if (d?.agent !== a.agent) return "";
    sessionStorage.removeItem(draftKey());
    return d.text;
  };
  billingHooks.credits = async () => {
    const st = await call("status");
    if (!st.inference_ready || !st.inference_computer || !Number.isSafeInteger(st.inference_microusd)) throw new Error("Prepaid service unavailable. Check Billing.");
    return st.inference_microusd;
  };

  function inference(st) {
    const back = draft();
    const usd = (n) => (n / 1e6).toLocaleString("en-US", { style: "currency", currency: "USD", maximumFractionDigits: 6 });
    const buy = el("button", { type: "button", class: "btn primary", "data-stripe": "" }, "Add $10 via Stripe");
    buy.disabled = leaving;
    buy.addEventListener("click", go("inference"));
    return el("section", { class: "settings-card", "aria-label": "Prepaid credits" },
      el("div", { class: "plan-top", style: "flex-wrap:wrap" }, el("h2", {}, "Prepaid credits"),
        el("p", { class: "plan-price" }, el("span", { class: "plan-amount" }, usd(st.inference_microusd)), el("span", { class: "plan-per" }, "available"))),
      el("p", {}, "One balance for prepaid agents. No Team plan, provider keys or automatic top-ups."),
      el("p", { class: "plan-per" }, "GPT-6 Luna · Per million tokens: $0.10 input, $0.01 cached, $0.125 cache write, $0.50 output. Above 272,000 input tokens: $0.20, $0.02, $0.25 and $0.75 respectively. Each call holds $0.265572 and returns the unused amount on settlement."),
      el("p", { class: "plan-per" }, "Computer · $0.20 per running hour, by the second. No charge while paused. Each message holds up to $0.133334 for computer time."),
      back ? el("a", { class: "btn outline", href: "#persistent/" + encodeURIComponent(back.name) }, "Return to " + back.name) : null,
      st.prepaid ? el("dl", { class: "bill" },
        el("div", {}, el("dt", {}, "Org inference to date"), el("dd", {}, usd(st.prepaid.inference))),
        el("div", {}, el("dt", {}, "Org computer time to date"), el("dd", {}, usd(st.prepaid.computer))),
        el("div", {}, el("dt", {}, "Org funds on hold"), el("dd", {}, usd(st.prepaid.held)))) : null,
      !st.inference_computer ? el("p", {}, "Managed computers are unavailable. Top-ups are paused.") :
        !st.inference_ready ? el("p", {}, "Inference is unavailable. Top-ups are paused.") :
          el("div", { style: "display:flex;flex-wrap:wrap;gap:10px" }, buy, !back && st.inference_microusd >= 398906 ?
            el("button", { type: "button", class: "btn outline", onclick: () => persistentHooks.newPrepaid() }, "Create prepaid agent") : null));
  }

  // go sends the owner to one of Stripe's pages.
  function go(route) {
    return async () => {
      if (leaving) return;
      leaving = true;
      pressed();
      try {
        location.assign((await call(route, route === "checkout" ? { plan: "team" } : {})).url);
      } catch (e) {
        leaving = false;
        pressed();
        drawError(e.message);
      }
    };
  }

  // pressed shows the buttons that go to Stripe as pressed while the page is on its way there.
  function pressed() {
    for (const b of $("billing-body").querySelectorAll("[data-stripe]")) b.disabled = leaving;
  }

  function offer(st) {
    const btn = el("button", { type: "button", class: "btn primary", "data-stripe": "" }, st.checkout_plan ? "Continue to Checkout" : "Subscribe");
    btn.disabled = leaving;
    btn.addEventListener("click", go("checkout"));
    return el("section", { class: "settings-card plan-card", "aria-label": "Team plan" },
      el("div", { class: "plan-top" },
        el("h2", {}, "Team"),
        el("p", { class: "plan-price" }, el("span", { class: "plan-amount" }, "$20"), el("span", { class: "plan-per" }, "/ month"))),
      el("ul", { class: "plan-points" },
        el("li", {}, icon("check"), "100 hours of agent computers each month"),
        el("li", {}, icon("check"), "$0.20 an hour past that, billed by the second"),
        el("li", {}, icon("check"), "A monthly spending limit you set")),
      btn);
  }

  function subscribed(st) {
    const btn = el("button", { type: "button", class: "btn outline sm", "data-stripe": "" }, "Manage in Stripe", icon("out"));
    btn.disabled = leaving;
    btn.addEventListener("click", go("portal"));
    let chip = el("span", { class: "bill-chip ok" }, "Active");
    if (st.state === "past_due") chip = el("span", { class: "bill-chip warn" }, "Payment Failed");
    else if (st.state !== "active") chip = el("span", { class: "bill-chip warn" }, sentence(st.state.replace(/_/g, " ")));
    else if (st.cancel_at_period_end) chip = el("span", { class: "bill-chip warn" }, "Ends " + utcDay(st.until));
    return el("section", { class: "settings-card plan-card", "aria-label": "Team plan" },
      el("div", { class: "plan-top" },
        el("div", { class: "plan-name" }, el("h2", {}, "Team"), chip),
        btn));
  }

  function month(st) {
    const free = st.free_seconds || 1;
    const used = st.used_seconds;
    const shownUsed = used > st.free_seconds ? hoursUp(used) : hoursDown(used);
    const pct = Math.min(100, (used / free) * 100);
    const past = Math.max(0, used - st.free_seconds);
    // Set through the style object: the console's policy refuses style attributes.
    const fill = el("span", {});
    fill.style.width = pct.toFixed(1) + "%";
    return el("section", { class: "settings-card", "aria-labelledby": "billing-month" },
      el("div", { class: "plan-top" },
        el("h2", { id: "billing-month" }, "This Month"),
        st.until ? el("span", { class: "faint" }, (st.cancel_at_period_end ? "Ends " : "Renews ") + utcDay(st.until)) : null),
      el("div", { class: "usage" },
        el("div", { class: "usage-line" },
          el("span", {}, el("strong", {}, shownUsed), " of " + hoursDown(st.free_seconds) + " included hours"),
          past ? el("span", { class: "faint" }, hoursUp(past) + " hours more") : null),
        el("div", { class: "usage-bar", role: "progressbar", "aria-valuemin": "0", "aria-valuemax": "100", "aria-valuenow": String(Math.round(pct)) }, fill)),
      el("dl", { class: "bill" },
        el("div", {}, el("dt", {}, "Team"), el("dd", {}, dollars(st.fee_cents))),
        el("div", {}, el("dt", {}, "Hours past included"), el("dd", {}, dollars(st.cost_cents))),
        el("div", { class: "bill-total" }, el("dt", {}, "So far"), el("dd", {}, dollars(st.fee_cents + st.cost_cents)))));
  }

  function limit(st) {
    const input = el("input", { class: "input", id: "billing-limit", type: "number", min: "0", max: String(st.max_limit_cents / 100), step: "1", inputmode: "numeric", required: "", value: String(st.limit_cents / 100) });
    const err = el("div", { class: "notice error", role: "alert", hidden: "" });
    const save = el("button", { type: "submit", class: "btn primary sm" }, "Save Changes");
    const form = el("form", { class: "limit-form" },
      el("label", { class: "sr-only", for: "billing-limit" }, "Monthly spending limit in dollars"),
      el("div", { class: "money" }, el("span", { "aria-hidden": "true" }, "$"), input),
      save);
    form.addEventListener("submit", async (ev) => {
      ev.preventDefault();
      err.hidden = true;
      const dollarsGiven = input.value.trim() === "" ? NaN : Number(input.value);
      if (!Number.isFinite(dollarsGiven) || dollarsGiven < 0) {
        err.textContent = "Enter a limit in dollars.";
        err.hidden = false;
        return;
      }
      save.disabled = true;
      const mine = ++seq;
      try {
        const st = await call("limit", { limit_cents: Math.round(dollarsGiven * 100) });
        if (mine !== seq) return;
        status = st;
        draw();
      } catch (e) {
        err.textContent = e.message;
        err.hidden = false;
      } finally {
        save.disabled = false;
      }
    });
    return el("section", { class: "settings-card", "aria-labelledby": "billing-limit-title" },
      el("div", { class: "heading" },
        el("h2", { id: "billing-limit-title" }, "Monthly Spending Limit"),
        el("span", { class: "help" },
          el("button", { type: "button", "aria-label": "About the spending limit", "aria-describedby": "tip-billing-limit" }, icon("help")),
          el("span", { class: "tip", role: "tooltip", id: "tip-billing-limit" },
            "The most the org's bill can come to in a month, the " + wholeDollars(st.fee_cents) + " plan included. Agents' computers stop starting once it is reached. Up to " + wholeDollars(st.max_limit_cents) + "."))),
      form, err);
  }

  // page runs whenever the console redraws: only coming onto the page reads the billing again.
  billingHooks.page = (on) => {
    if (!on || shown) {
      shown = on;
      return;
    }
    shown = true;
    waits = 10;
    if (loaded !== org) $("billing-body").replaceChildren();
    load();
  };
  // Back from Stripe with the browser's Back button, the page comes back as it was left, its button
  // pressed: read the billing again, which draws it afresh, and look for a checkout paid meanwhile for as
  // long as on coming onto the page.
  addEventListener("pageshow", (ev) => {
    if (!ev.persisted) return;
    leaving = false;
    if (!shown) return;
    waits = 10;
    load();
  });

  billingHooks.reset = () => { status = null; loaded = ""; shown = false; seq++; };
})();
