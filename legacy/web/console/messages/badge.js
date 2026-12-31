import { $ } from "../../shared/dom.js";

// Each page polls independently. Keep both counts in the browser tab.
export function updateBadge(badge, n) {
  badge.textContent = n || "";
  badge.classList.toggle("unread", n > 0);
  if (n) badge.setAttribute("aria-label", n + " unread");
  else badge.removeAttribute("aria-label");
  const total = Number($("n-messages").textContent) + Number($("n-inbox").textContent);
  document.title = (total ? "(" + total + ") " : "") + document.title.replace(/^\(\d+\) /, "");
}
