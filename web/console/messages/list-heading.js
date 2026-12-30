import { $, el, icon } from "../../shared/dom.js";

// Keep the disclosure mounted across refreshes so it retains focus and its open state.
export function listHeading(prefix, href) {
  const chat = $(prefix + "-rows").closest(".chat");
  const title = el("a", {}, "Chats");
  const toggle = el("button", {
    type: "button", "aria-controls": prefix + "-rows",
    onclick: () => expand(chat.classList.contains("list-closed")),
  }, icon("chevron"));
  $(prefix + "-all-band").append(el("h2", {}, title), toggle);

  function expand(open) {
    chat.classList.toggle("list-closed", !open);
    toggle.title = open ? "Collapse chats" : "Expand chats";
    toggle.setAttribute("aria-label", toggle.title);
    toggle.setAttribute("aria-expanded", String(open));
  }
  expand(true);

  function updateHeading(multiple, current) {
    if (multiple) title.setAttribute("href", href);
    else title.removeAttribute("href");
    if (multiple && current) title.setAttribute("aria-current", "true");
    else title.removeAttribute("aria-current");
  }
  return { updateHeading, expand };
}
