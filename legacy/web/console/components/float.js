// Lists that open from a control, drawn by the page instead of the system.

// foldText is text the way typing finds it: lower case, without its accents, so "soren" finds Søren.
const PLAIN_LETTERS = { "ø": "o", "æ": "ae", "œ": "oe", "ß": "ss", "ł": "l", "đ": "d", "ð": "d", "þ": "th", "ı": "i" };
export function foldText(s) {
  return (s || "").normalize("NFD").replace(/\p{M}/gu, "").toLowerCase().replace(/[øæœßłđðþı]/g, (c) => PLAIN_LETTERS[c]);
}

// floating shows float, a list, against anchor, the control it opens from: under it, or on top when
// there is too little room underneath, and always inside what the browser shows (above an on-screen
// keyboard too). It is as wide as the anchor, or with grow at least that wide and as wide as its rows
// need. It goes in the top layer, so no dialog or scrolling box clips it. shut is the owner's way of
// closing it, called when something else dismisses it: a press elsewhere, its dialog closing, the
// anchor leaving the page. The owner calls show and hide.
export function floating(float, anchor, shut, grow) {
  let shown = false;
  let dialog = null;

  function place() {
    const r = anchor.getBoundingClientRect();
    if (!anchor.isConnected || !r.width) return shut();
    const top = visualViewport.offsetTop, bottom = top + visualViewport.height;
    const wide = document.documentElement.clientWidth;
    const gap = 4, edge = 8;
    const below = bottom - r.bottom - gap - edge, above = r.top - top - gap - edge;
    // Under the anchor unless the list (up to a few rows of it) fits better on top.
    const up = below < Math.min(200, float.scrollHeight + 2) && above > below;
    Object.assign(float.style, {
      left: edge + "px", // room to measure how wide its rows want it
      width: grow ? "" : r.width + "px",
      minWidth: grow ? Math.min(r.width, wide - 2 * edge) + "px" : "",
      maxWidth: wide - 2 * edge + "px",
      top: up ? "auto" : r.bottom + gap + "px",
      bottom: up ? document.documentElement.clientHeight - r.top + gap + "px" : "auto",
      maxHeight: Math.max(76, Math.min(296, up ? above : below)) + "px",
    });
    float.style.left = Math.max(edge, Math.min(r.left, wide - edge - float.offsetWidth)) + "px";
  }
  const follow = (e) => { if (e.target !== float) place(); };
  const outside = (e) => { if (!anchor.contains(e.target) && !float.contains(e.target)) shut(); };
  const cancelled = (e) => { e.preventDefault(); shut(); };
  const listen = (on) => {
    const set = on ? "addEventListener" : "removeEventListener";
    window[set]("resize", place);
    visualViewport[set]("resize", place);
    visualViewport[set]("scroll", place);
    document[set]("scroll", follow, true);
    document[set]("pointerdown", outside, true);
    // Inside a dialog, Esc closes the list and leaves the dialog for the next one.
    dialog?.[set]("cancel", cancelled);
    dialog?.[set]("close", shut);
  };

  return {
    show() {
      if (shown) return;
      shown = true;
      dialog = anchor.closest("dialog");
      float.classList.add("open");
      float.showPopover();
      listen(true);
      place();
    },
    hide() {
      if (!shown) return;
      shown = false;
      float.classList.remove("open");
      if (float.matches(":popover-open")) float.hidePopover();
      listen(false);
    },
  };
}

// revealRow scrolls a list just far enough to show one of its rows.
export function revealRow(float, row) {
  const top = row.offsetTop - 4, bottom = row.offsetTop + row.offsetHeight + 4;
  if (top < float.scrollTop) float.scrollTop = top;
  else if (bottom > float.scrollTop + float.clientHeight) float.scrollTop = bottom - float.clientHeight;
}
