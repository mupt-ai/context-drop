// Signing in to a subscription at its provider: a code to enter there, and waiting until it is approved.

import { el } from "../../shared/dom.js";
import { api } from "../api.js";
import { actions, button, errorBox, outLink, showError, working } from "../components/controls.js";
import { copyRow } from "../components/copy-row.js";
import { savedPlan } from "./catalog.js";
import { credsPath, freshCredentials, loadRoster } from "./store.js";

const signInPath = (kind, rest = "") => credsPath("/subscriptions/" + encodeURIComponent(kind) + rest);
export const startSignIn = (kind, body) => api("POST", signInPath(kind), body);

// signInSteps are the nodes a sign-in under way shows: its code, the way to its provider, and what it is
// waiting for or what went wrong. It asks whether it was approved for as long as they are on screen.
//   buttonLook    how the button to the provider looks, "primary" or "outline"
//   cancelButton  the way out, if there is one
//   onRestart     starts over, once this one has ended
//   onConnected   runs once it is approved
export function signInSteps(kind, start, { buttonLook, cancelButton, onRestart, onConnected }) {
  const waiting = el("span", { class: "status hire-sub-state" }, el("span", { class: "dot" }), "Waiting for You to Approve");
  const error = errorBox();
  const again = button("outline", "Start Again", onRestart, { hidden: "" });
  const isShown = () => waiting.isConnected && !waiting.closest("dialog:not([open])");

  // approved resolves to whether it was, once that is known or nobody is waiting any more.
  async function approved() {
    for (let wait = start.interval; ;) {
      await new Promise((ready) => setTimeout(ready, Math.max(wait, 1) * 1000));
      if (!isShown()) return false;
      try {
        const answer = await api("POST", signInPath(kind, "/finish"), { attempt: start.attempt });
        if (answer.status === "connected") return isShown();
        error.hidden = true;
        wait = answer.retry_after || wait;
      } catch (e) {
        showError(error, e.message);
        if (e.status === 502 && Date.now() < Date.parse(start.expires)) continue;
        waiting.hidden = true;
        again.hidden = false;
        return false;
      }
    }
  }
  approved().then((yes) => { if (yes) onConnected(); });
  return [copyRow(start.code, "Your Code"), error, actions(waiting, again, cancelButton, outLink("btn " + buttonLook, start.url, "Open " + start.name))];
}

// planSignIn is the sign-in to a plan inside a form that chooses a model: a button that starts it, and then
// its steps. show(plan) opens it for one, or with null puts it away. onSignIn runs twice once the plan is
// signed in to: onSignIn(id, false) before the page reads what it serves, and onSignIn(id, true) after.
export function planSignIn(onSignIn) {
  const node = el("div", { class: "hire-signin hire-plan-signin", hidden: "" });
  let openFor = ""; // the plan it is open for
  function idle(p) {
    const error = errorBox();
    const go = button("outline", savedPlan(p.id)?.reconnect ? "Sign In to " + p.name + " Again" : "Connect " + p.name, () => working(go, () => begin(p, error)));
    node.replaceChildren(go, error);
  }
  async function begin(p, error) {
    const kind = p.kind || p.id;
    let start;
    try {
      start = await startSignIn(kind, p.kind ? { slot: p.id } : {});
    } catch (e) {
      return showError(error, e.message);
    }
    if (openFor !== p.id) return;
    node.replaceChildren(...signInSteps(kind, start, { buttonLook: "outline", onRestart: () => idle(p), onConnected: async () => {
      onSignIn(p.id, false);
      loadRoster(true);
      await freshCredentials();
      openFor = ""; // a plan that still serves nothing is asked for again, from its button
      onSignIn(p.id, true);
    } }));
  }
  return { node, show(p) {
    node.hidden = !p;
    if ((p?.id || "") === openFor) return;
    openFor = p?.id || "";
    if (p) idle(p);
    else node.replaceChildren();
  } };
}
