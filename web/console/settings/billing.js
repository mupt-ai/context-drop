// The Billing page: an owner subscribes the org to the Team plan, sees this month's use, sets the
// spending limit, and opens Stripe's portal for the card, invoices and cancelling. Each call to the
// billing service carries a fresh statement, from this server, that the viewer owns the org.

import { $, el, icon } from "../../shared/dom.js";
import { api } from "../api.js";
import { button, errorBox, help, showError, submitButton, working } from "../components/controls.js";
import { bone, pending } from "../components/loading.js";
import { capital } from "../format.js";
import { inOrg } from "../session.js";

let status = null; // the org's billing, as the billing service last said
let looks = 0; // how many more times to look for a checkout's subscription
let shown = false; // whether the page is on screen
let seq = 0; // the latest read or change: an older answer is dropped
let leaving = false; // on the way to one of Stripe's pages: its buttons stay pressed, whatever redraws

// Only coming onto the page reads the billing again, not each time the console draws it.
export function drawBilling() {
  if (shown) return;
  shown = true;
  if (!status) loadingBilling();
  loadAfresh();
}

export const leaveBilling = () => { shown = false; };
export const loadingBilling = () => pending($("billing-body"), "billing", el("section", { class: "settings-card plan-card" },
  bone(112, 16), bone("68%"), bone("46%"), bone(104, 36)));

function loadAfresh() {
  looks = 10;
  load();
}

// Back from Stripe with the browser's Back button, the page comes back as it was left, its button
// pressed: read the billing again, which draws it afresh.
addEventListener("pageshow", (e) => {
  if (!e.persisted) return;
  leaving = false;
  if (shown) loadAfresh();
});

async function call(route, body) {
  const { url, assertion } = await api("POST", inOrg("billing/assertion"));
  const res = await fetch(url + "/v1/owner/" + route, {
    method: "POST",
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify({ assertion, ...body }),
  });
  const data = await res.json().catch(() => ({}));
  if (!res.ok) throw new Error(data.error?.message || "Billing could not do that just now; try again.");
  return data;
}

async function load() {
  const mine = ++seq;
  try {
    const answer = await call("status");
    if (mine !== seq) return;
    status = answer;
    draw();
    // Back from Stripe's checkout, the subscription arrives with Stripe's word, in a moment.
    if (!status.subscribed && status.checkout_plan) again();
  } catch (e) {
    if (mine !== seq) return;
    drawError(e.message);
    again();
  }
}

// again looks once more, a few seconds on, while the page is up and looks are left.
function again() {
  if (!looks || !shown) return;
  looks--;
  setTimeout(load, 3000);
}

// drawError shows what failed above whatever the page has, with a way to look again.
function drawError(message) {
  const body = $("billing-body");
  if (!status) body.replaceChildren();
  body.querySelector(".billing-error")?.remove();
  body.prepend(el("div", { class: "notice error billing-error", role: "alert" }, el("span", {}, message), button("outline sm", "Try Again", () => { looks = 0; load(); })));
}

const draw = () => $("billing-body").replaceChildren(...(status.subscribed ? [plan(), month(), limit()] : [offer()]));

// stripeButton sends the owner to one of Stripe's pages, and looks pressed while the page is on its way there.
function stripeButton(kind, label, route, body) {
  const go = button(kind, label, async () => {
    press(true);
    try {
      location.assign((await call(route, body)).url);
    } catch (e) {
      press(false);
      drawError(e.message);
    }
  }, { "data-stripe": "" });
  go.disabled = leaving;
  return go;
}

function press(on) {
  leaving = on;
  for (const b of $("billing-body").querySelectorAll("[data-stripe]")) b.disabled = on;
}

const offer = () => el("section", { class: "settings-card plan-card", "aria-label": "Team Plan" },
  el("div", { class: "plan-top" },
    el("h2", {}, "Team"),
    el("p", { class: "plan-price" }, el("span", { class: "plan-amount" }, "$20"), el("span", { class: "plan-per" }, "/ month"))),
  el("ul", { class: "plan-points" },
    ["100 hours of agent computers each month", "$0.20 an hour past that, billed by the second", "A monthly spending limit you set"]
      .map((point) => el("li", {}, icon("check"), point))),
  stripeButton("primary", status.checkout_plan ? "Continue to Checkout" : "Subscribe", "checkout", { plan: "team" }));

function plan() {
  const ends = status.cancel_at_period_end;
  const words = status.state === "past_due" ? "Payment Failed"
    : status.state !== "active" ? capital(status.state.replaceAll("_", " "))
      : ends ? "Ends " + utcDay(status.until) : "Active";
  return el("section", { class: "settings-card plan-card", "aria-label": "Team Plan" },
    el("div", { class: "plan-top" },
      el("div", { class: "plan-name" }, el("h2", {}, "Team"), el("span", { class: "bill-chip " + (words === "Active" ? "ok" : "warn") }, words)),
      stripeButton("outline sm", ["Manage in Stripe", icon("out")], "portal")));
}

// Hours to a tenth, rounded down, or up for time past the included hours, so the two never disagree.
const tenths = (hours) => (hours % 1 ? hours.toFixed(1) : String(hours));
const hoursDown = (seconds) => tenths(Math.floor(seconds / 360) / 10);
const hoursUp = (seconds) => tenths(Math.ceil(seconds / 360) / 10);
// Billing months are calendar months in UTC, so their dates are shown in UTC: a period that ends at
// midnight on the 1st is not shown as the evening before.
const utcDay = (t) => new Date(t).toLocaleDateString([], { month: "short", day: "numeric", timeZone: "UTC" });
const dollars = (cents) => "$" + (cents / 100).toFixed(2);
const wholeDollars = (cents) => (cents % 100 ? dollars(cents) : "$" + cents / 100);

function month() {
  const { free_seconds: free, used_seconds: used, fee_cents: fee, cost_cents: cost } = status;
  const past = Math.max(0, used - free);
  const percent = Math.min(100, (used / (free || 1)) * 100);
  // Set through the style object: the console's policy refuses style attributes.
  const fill = el("span");
  fill.style.width = percent.toFixed(1) + "%";
  const line = (label, cents, cls = "") => el("div", { class: cls }, el("dt", {}, label), el("dd", {}, dollars(cents)));
  return el("section", { class: "settings-card", "aria-labelledby": "billing-month" },
    el("div", { class: "plan-top" },
      el("h2", { id: "billing-month" }, "This Month"),
      status.until && el("span", { class: "faint" }, (status.cancel_at_period_end ? "Ends " : "Renews ") + utcDay(status.until))),
    el("div", { class: "usage" },
      el("div", { class: "usage-line" },
        el("span", {}, el("strong", {}, past ? hoursUp(used) : hoursDown(used)), " of " + hoursDown(free) + " included hours"),
        past > 0 && el("span", { class: "faint" }, hoursUp(past) + " hours more")),
      el("div", { class: "usage-bar", role: "progressbar", "aria-valuemin": "0", "aria-valuemax": "100", "aria-valuenow": Math.round(percent) }, fill)),
    el("dl", { class: "bill" }, line("Team", fee), line("Hours Past Included", cost), line("So Far", fee + cost, "bill-total")));
}

function limit() {
  const input = el("input", { class: "input", id: "billing-limit", type: "number", min: "0", max: status.max_limit_cents / 100, step: "1", inputmode: "numeric", required: "", value: status.limit_cents / 100 });
  const error = errorBox();
  const save = submitButton("primary sm", "Save Changes");
  const submit = async () => {
    error.hidden = true;
    const mine = ++seq;
    try {
      const answer = await call("limit", { limit_cents: Math.round(input.valueAsNumber * 100) });
      if (mine !== seq) return;
      status = answer;
      draw();
    } catch (e) {
      showError(error, e.message);
    }
  };
  return el("section", { class: "settings-card", "aria-labelledby": "billing-limit-title" },
    el("div", { class: "heading" },
      el("h2", { id: "billing-limit-title" }, "Monthly Spending Limit"),
      help("the spending limit", "The most the org's bill can come to in a month, the " + wholeDollars(status.fee_cents) + " plan included. Agents' computers stop starting once it is reached. Up to " + wholeDollars(status.max_limit_cents) + ".")),
    el("form", { class: "limit-form", onsubmit: (e) => { e.preventDefault(); working(save, submit); } },
      el("label", { class: "sr-only", for: "billing-limit" }, "Monthly Spending Limit in Dollars"),
      el("div", { class: "money" }, el("span", { "aria-hidden": "true" }, "$"), input),
      save),
    error);
}
