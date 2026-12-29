import { $, el, icon } from "../../shared/dom.js";

// Keep the disclosure mounted across refreshes so it retains focus and its open state.
export function listHeading(prefix, href) {
  const list = $(prefix + "-rows");
  const title = el("a", {}, "Chats");
  const toggle = el("button", {
    type: "button", "aria-label": "Chats", "aria-controls": list.id, "aria-expanded": "true",
    onclick: () => expand(list.hidden),
  }, icon("chevron"));
  $(prefix + "-all-band").append(el("h2", {}, title), toggle);

  function expand(open) {
    list.hidden = !open;
    toggle.setAttribute("aria-expanded", String(open));
  }
  $(prefix + "-search").addEventListener("focus", () => expand(true));

  return (multiple, current) => {
    if (multiple) title.setAttribute("href", href);
    else title.removeAttribute("href");
    if (multiple && current) title.setAttribute("aria-current", "true");
    else title.removeAttribute("aria-current");
  };
}
