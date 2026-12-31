// Copying to the clipboard. The page has a #copy-status line that screen readers hear.

import { $ } from "./dom.js";

const timers = new WeakMap(); // each control → when its mark comes off

// copyText copies text, then marks the control copied for two seconds: done(true), later done(false).
// Over plain HTTP there is no clipboard, so fallback runs if given, and node is selected to copy by hand.
export async function copyText(text, node, done, fallback) {
  try {
    await navigator.clipboard.writeText(text);
  } catch {
    if (fallback) fallback();
    return getSelection().selectAllChildren(node);
  }
  clearTimeout(timers.get(node));
  done(true);
  $("copy-status").textContent = "Copied to clipboard";
  timers.set(node, setTimeout(() => {
    done(false);
    $("copy-status").textContent = "";
  }, 2000));
}
