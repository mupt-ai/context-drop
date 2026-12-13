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
for (const link of document.querySelectorAll(
  ".portals a[aria-haspopup], .guide .howto, #watch",
)) {
  link.addEventListener("click", (event) => {
    if (event.metaKey || event.ctrlKey || event.altKey || event.shiftKey)
      return;
    event.preventDefault();
    if (!link.closest("dialog")) opener = link;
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
// The transcript remains complete for screen readers, reduced motion and no JS.
const replay = $("replay");
const composer = document.querySelector(".compose div");
const placeholder = composer.textContent;
const posts = [...document.querySelectorAll(".post")];
const motion = matchMedia("(prefers-reduced-motion: reduce)");
const followup = posts[2].querySelector("p").textContent;
let clock;
function finish() {
  clearTimeout(clock);
  clock = undefined;
  for (const post of posts) post.style.removeProperty("opacity");
  composer.textContent = placeholder;
  composer.classList.remove("writing");
  replay.textContent = "Replay";
}
function play() {
  if (motion.matches || clock !== undefined) return;
  replay.textContent = "Show all";
  for (const post of posts.slice(2)) post.style.opacity = "0";
  let n = 0;
  function type() {
    composer.classList.add("writing");
    composer.textContent = followup.slice(0, ++n);
    clock = n < followup.length ? setTimeout(type, 44) : setTimeout(send, 420);
  }
  function send() {
    composer.textContent = "Drop is typing…";
    composer.classList.remove("writing");
    posts[2].style.opacity = "1";
    clock = setTimeout(finish, 850);
  }
  clock = setTimeout(type, 1200);
}
const observer = new IntersectionObserver(
  ([entry]) => {
    if (!entry.isIntersecting) return;
    observer.disconnect();
    replay.hidden = motion.matches;
    play();
  },
  { threshold: 0.35 },
);
observer.observe(document.querySelector(".thread"));
replay.addEventListener("click", () =>
  clock === undefined ? play() : finish(),
);
motion.addEventListener("change", () => {
  finish();
  replay.hidden = motion.matches;
});
