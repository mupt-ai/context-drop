// A hire's Prompt and Computer tabs.

import { el } from "../../shared/dom.js";
import { api } from "../api.js";
import { showError } from "../components/controls.js";
import { dropdown } from "../components/select.js";
import { card, cardOnce, none, row, saveChange, saving } from "./cards.js";
import { orgSandbox } from "./catalog.js";
import { credentialsLink, credentialsWait, credsState } from "./credentials-wait.js";
import { creds, hirePath, loadCredentials, roster, sameHire } from "./store.js";

export const promptTab = (hire) => [cardOnce(hire, "prompt", [hire.prompt, hire.can_edit, roster.max_prompt], () => {
  const was = hire.prompt || "";
  const tip = "Added to its system prompt. It follows a change from its next message.";
  if (!hire.can_edit) return card("Prompt", { tip }, was ? el("pre", { class: "hire-prompt" }, was) : none("None of its own."));
  const box = el("textarea", { class: "hire-prompt-input", rows: "16", maxlength: roster.max_prompt, spellcheck: "true", "aria-label": "Prompt for " + hire.name, oninput: typed,
    placeholder: "What it does and how: what it owns, who it answers to, what to leave alone." });
  const count = el("span", { class: "hire-count" });
  const foot = saving(() => { box.value = was; typed(); });
  function typed() {
    foot.show(box.value.trim() !== was);
    count.textContent = [...box.value].length.toLocaleString() + " / " + roster.max_prompt.toLocaleString();
  }
  box.value = was;
  typed();
  return card("Prompt", { tip, side: count, form: () => saveChange(foot.save, foot.error, () => api("PUT", hirePath(hire), { prompt: box.value })) }, box, foot.nodes);
})];

export function computerTab(hire) {
  const saved = hire.can_edit && hire.org_keys && orgSandbox();
  return [cardOnce(hire, "computer", [hire.agent, hire.sandbox, hire.own_e2b, hire.e2b_from, hire.can_edit, hire.org_keys, saved, credsState()], () => {
    const label = saved?.label || "Organization’s Saved E2B Key";
    const account = !hire.sandbox ? "None Yet" : hire.e2b_from === "org" ? label
      : hire.e2b_from ? hire.e2b_from + "'s Saved E2B Key" : hire.own_e2b ? "Its Own E2B Key" : "The Server’s E2B Account";
    const about = { tip: "Where it runs commands and keeps files. Moving to another E2B account replaces the computer and deletes its files." };
    const kind = row("Sandbox", hire.sandbox ? "E2B" : "None Yet");
    const fixed = (...rest) => card("Computer", about, kind, row("E2B Account", account), rest);
    if (!hire.can_edit || !hire.org_keys) return fixed();
    if (!creds) return fixed(credentialsWait());
    if (!saved) return fixed(creds.can_org && none("No organization sandbox credential is saved. Add one in ", credentialsLink(), "."));
    if (hire.sandbox && hire.e2b_from === "org") return fixed();

    const which = el("select", { "aria-label": "E2B Account", onchange: picked }, el("option", { value: "current" }, account), el("option", { value: "saved" }, label));
    const foot = saving(() => { which.value = "current"; picked(); }, "Save · Use Saved E2B Key");
    const impact = none("Moving to another E2B account replaces this computer and deletes its files.");
    function picked() {
      const moves = which.value === "saved";
      impact.hidden = !hire.sandbox || !moves;
      foot.show(moves);
    }
    picked();
    return card("Computer", { ...about, form: async () => {
      if (foot.save.disabled) return;
      if (orgSandbox()?.at !== saved.at) return showError(foot.error, "The saved sandbox credential changed. Reselect it before saving");
      // A key removed while this form was open is no longer an available choice.
      if (!await saveChange(foot.save, foot.error, () => api("PUT", sameHire(hire), { e2b_saved: true }))) await loadCredentials(true);
    } }, kind, row("E2B Account", dropdown(which)), impact, foot.nodes);
  })];
}
