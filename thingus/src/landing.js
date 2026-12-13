const $ = (id) => document.getElementById(id);
// Close the old dialog before opening another so that only one traps focus.
const panels = [$("story"), $("setup"), $("faq"), $("walkthrough")];
let previous, opener;
function displayPanel() {
  const next = panels.find((panel) => location.hash === "#" + panel.id);
  for (const panel of panels) {
    if (panel !== next && panel.open) panel.close();
  }
  if (next && !next.open) {
    next.showModal();
    if (previous === $("walkthrough") && next === $("setup")) {
      next.querySelector(".howto").focus();
    }
  }
  if (!next && opener) {
    opener.focus({ preventScroll: true });
    opener = null;
  }
  previous = next;
}
for (const panel of panels) {
  panel.addEventListener("close", () => {
    panel.querySelector("video")?.pause();
    if (location.hash === "#" + panel.id) {
      if (history.state?.panel === location.hash) history.back();
      else history.replaceState(null, "", location.href.split("#")[0]);
    }
  });
}
window.addEventListener("hashchange", displayPanel);
displayPanel();
// Open before native fragment navigation moves focus off the invoking link.
for (const link of document.querySelectorAll(".portals a, .guide .howto")) {
  link.addEventListener("click", (event) => {
    if (event.metaKey || event.ctrlKey || event.altKey || event.shiftKey)
      return;
    event.preventDefault();
    if (link.closest(".portals")) opener = link;
    history.pushState({ panel: link.hash }, "", link.hash);
    displayPanel();
    const video = document.querySelector("dialog[open] video");
    if (video) {
      video.focus({ preventScroll: true });
      // Native controls stay available if the browser blocks playback.
      video.play().catch(() => {});
    }
  });
}
