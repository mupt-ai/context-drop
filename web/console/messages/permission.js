// Keep the decision outside the scrolling transcript. Polling the same prompt
// must preserve the reader's scroll position and any in-flight decision.
import { el } from "../../shared/dom.js";

export function showPermission(box, { agentID, asking, prompt }, answer) {
  const key = agentID + "." + asking;
  if (box.firstElementChild?.dataset.approval === key) return;
  const status = el("span", { role: "status" }, "Messages paused");
  const deny = el("button", { type: "button", class: "btn", onclick: () => decide("deny") }, "Deny");
  const allow = el("button", { type: "button", class: "btn primary", onclick: () => decide("allow") }, "Allow once");
  const panel = el("section", { class: "notice warning chat-approval", "data-approval": key },
    el("strong", {}, "Permission requested"),
    el("pre", { class: "chat-permission", tabindex: "0", "aria-label": "Permission details" }, prompt),
    el("div", { class: "chat-decision" }, status, deny, allow));
  box.replaceChildren(panel);
  async function decide(choice) {
    if (!panel.isConnected || allow.disabled) return;
    allow.disabled = deny.disabled = true;
    status.textContent = "Sending…";
    try {
      await answer({ id: agentID, asking, choice });
      status.textContent = choice === "allow" ? "Allowed once" : "Denied";
    } catch (e) {
      status.textContent = e.status === 409 ? "Prompt changed" : "Check terminal";
      // Rebuild on the next draw even if polling confirms the same ID.
      delete panel.dataset.approval;
    }
  }
}
