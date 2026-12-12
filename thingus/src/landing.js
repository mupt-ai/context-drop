const $ = (id) => document.getElementById(id);
const img = $("world"),
  courier = $("courier"),
  hour = $("hour"),
  scene = $("scene"),
  motion = $("motion");
const reduced = matchMedia("(prefers-reduced-motion:reduce)");
const time = () =>
  hour.value === "local"
    ? new Date().getHours() + new Date().getMinutes() / 60
    : Number(hour.value);
const clamp = (x) => Math.max(0, Math.min(1, x));
const smooth = (x) => clamp(x) ** 2 * (3 - 2 * clamp(x));
let visible = false,
  paused = reduced.matches,
  anim = 0,
  last = 0,
  dark = 0;

// A separate palette for sky, stone and warm windows preserves the village
// silhouette after dark. Repaint the static layer only when the light changes.
function lighting() {
  const h = time(),
    sun = smooth((6.8 - Math.abs(12 - h)) / 2.7);
  const warm = Math.max(0, 1 - Math.abs(5.9 - Math.abs(h - 12)) / 2.2);
  dark = 1 - sun;
  document
    .querySelector(".lightbar")
    .classList.toggle("night", h < 6 || h >= 19);
  $("clock").textContent =
    hour.value === "local"
      ? new Date().toLocaleTimeString([], {
          hour: "numeric",
          minute: "2-digit",
        })
      : { 7: "07:00", 12: "12:00", 18.5: "18:30", 0: "00:00" }[h];
  const c = $("light").getContext("2d", { willReadFrequently: true });
  const w = (c.canvas.width = img.naturalWidth),
    H = (c.canvas.height = img.naturalHeight);
  c.drawImage(img, 0, 0);
  const pixels = c.getImageData(0, 0, w, H),
    data = pixels.data;
  for (let y = 0, k = 0; y < H; y++) {
    const v = y / H;
    for (let x = 0; x < w; x++, k += 4) {
      const u = x / w,
        r = data[k],
        g = data[k + 1],
        b = data[k + 2];
      const window =
        u > 0.39 && v > 0.11 && v < 0.88 && r > 185 && g > 95 && b < 145
          ? smooth((r - b - 70) / 90) * smooth((v + 0.86 * u - 0.68) / 0.1)
          : 0;
      const light = sun + window * dark;
      const sky = clamp((0.48 - v) * 3) * clamp((b - g + 25) / 55);
      const red =
        r * (0.18 + light * 0.87) + warm * sky * 53 + window * dark * 38;
      const green = g * (0.26 + light * 0.82) + sun * sky * 24 + warm * sky * 8;
      const blue =
        b * (0.52 + light * 0.54) +
        dark * 12 +
        sun * sky * 20 -
        warm * sky * 13;
      data[k] = red;
      data[k + 1] = green;
      data[k + 2] = blue;
    }
  }
  c.putImageData(pixels, 0, 0);
}
let state = 712347;
const rand = () => (state = (state * 16807) % 2147483647) / 2147483647;
const dust = Array.from({ length: 135 }, () => [rand(), rand(), rand()]);
const sparks = [
  [722, 616],
  [962, 469],
  [1106, 461],
  [1059, 585],
  [1372, 416],
  [1720, 111],
  [1798, 199],
  [1144, 626],
  [1010, 345],
  [842, 419],
];
const c = $("water").getContext("2d");
c.canvas.width = 1942;
c.canvas.height = 809;
function frame(t) {
  c.clearRect(0, 0, 1942, 809);
  // Each stream accelerates down its own ledge and vanishes behind the bridge.
  for (const [a, b, d] of dust) {
    const p = (b + t * (0.66 + 0.22 * d)) % 1,
      y = 122 + (p * 0.38 + p * p * 0.62) * 581;
    const x =
      1513 + (a - 0.5) * (y < 250 ? 27 : y < 470 ? 46 : 61) - 0.024 * (y - 120);
    if (y < 447 || y > 490) {
      c.fillStyle = d > 0.27 ? "#cbfff9" : "#008c9c";
      c.globalAlpha = (0.16 + 0.55 * a) * (0.55 + 0.45 * (1 - dark));
      c.fillRect(Math.round(x), Math.round(y), 2 + d * 3, 4 + p * 24);
    }
    const q = (a + t * (1.2 + 0.6 * d)) % 1;
    c.globalAlpha = (1 - q) * (0.85 - dark * 0.45);
    c.fillStyle = "#c1fffd";
    c.fillRect(
      1495 + (b - 0.5) * (68 + 155 * q),
      701 - q * (1 - q) * d * 210,
      3,
      3,
    );
    c.globalAlpha = 0.16 + 0.18 * Math.cos(b * 18 + t * 3);
    c.fillRect(
      1292 + a * 370 + Math.sin(t * 2 + d * 45) * 8,
      728 + b * 72,
      6 + d * 30,
      2,
    );
    if (b < 0.3) {
      c.globalAlpha = (0.2 + 0.6 * dark) * clamp(Math.sin(a * 63 + t * 1.7));
      c.fillStyle = "#ffe89c";
      c.fillRect(
        779 + 1070 * d + 12 * Math.sin(a * 45 + t),
        186 + a * 546 + 14 * Math.cos(d * 98 + t),
        4,
        4,
      );
    }
  }
  for (const [x, y] of sparks) {
    c.fillStyle = "#ffbd55";
    for (let k = 0; k < 5; k++) {
      c.globalAlpha =
        (0.045 + 0.075 * dark) * (0.86 + 0.14 * Math.sin(x + t * 2.5));
      const size = 6 + k * 7;
      c.fillRect(x - size / 2, y - size / 2, size, size);
    }
  }
  c.globalAlpha = 1;

  // Walk the bridge in both directions, pausing at the two lanterns.
  if (courier.naturalWidth) {
    const beat = (t + 3.5) % 16;
    const u = clamp(((beat % 8) - 0.5) / 6);
    const x = 1366 + 292 * (beat < 8 ? u : 1 - u);
    const y = 457 + 17 * Math.sin(Math.PI * u);
    const pose = u === 0 || u === 1 ? 0 : Math.floor(t * 9) % 4;
    c.save();
    c.translate(Math.round(x), Math.round(y));
    c.scale(beat < 8 ? 1 : -1, 1);
    c.imageSmoothingEnabled = false;
    c.drawImage(courier, 30 * pose, 0, 30, 32, -30, -58, 60, 64);
    c.restore();
  }
}
let elapsed = 0;
function animate(now) {
  if (now - last > 32) {
    elapsed += (now - last) * 0.001;
    frame(elapsed);
    last = now;
  }
  anim = requestAnimationFrame(animate);
}
function update() {
  cancelAnimationFrame(anim);
  motion.setAttribute(
    "aria-label",
    paused ? "Play village motion" : "Pause village motion",
  );
  motion.classList.toggle("paused", paused);
  if (
    !paused &&
    visible &&
    !document.hidden &&
    !document.querySelector("dialog[open]")
  ) {
    last = performance.now();
    anim = requestAnimationFrame(animate);
  } else if (paused || document.hidden) {
    for (const note of notes) note.getAnimations().forEach((a) => a.cancel());
  }
}
img
  .decode()
  .then(() => {
    lighting();
    frame(0);
    if (!courier.complete) courier.onload = () => frame(elapsed);
    new IntersectionObserver(([entry]) => {
      visible = entry.isIntersecting;
      update();
    }).observe(scene);
    document.querySelector(".lightbar").hidden = false;
    motion.onclick = () => {
      paused = !paused;
      update();
    };
    hour.onchange = lighting;
    reduced.onchange = () => {
      paused = reduced.matches;
      update();
    };
    document.addEventListener("visibilitychange", () => {
      if (!document.hidden) lighting();
      update();
    });
    setInterval(() => {
      if (!document.hidden && visible && hour.value === "local") lighting();
    }, 60000);
  })
  .catch(() => {
    document.querySelector(".lightbar").hidden = true;
  });

// The examples are local. Switching channels never sends anything to Discord.
const channels = document.querySelector(".channels");
const choices = channels.querySelectorAll("button");
const stops = document.querySelectorAll(".stop");
const notes = document.querySelectorAll(".note");
const firstRoute = {};
for (const id of [
  "source",
  "message",
  "agent",
  "assignment",
  "desk",
  "work",
  "sender",
  "answer",
]) {
  firstRoute[id] = $(id).textContent;
}
const examples = {
  edits: {
    route: firstRoute,
    details: [
      "Maya mentions @Drop in #edits. The workspace owner has approved both Maya and this channel for the server and for Editor.",
      "Editor is the team’s agent for #edits. It can send work to shared sessions on Edit PC. Reading transcripts and starting sessions each need separate permission.",
      "A session shared by the editor checks the actual export on Edit PC. Drop reports the filename, duration and resolution in #edits. Anyone who can see the channel can read the reply.",
    ],
  },
  builds: {
    route: {
      source: "#builds",
      message: "“@Drop did the build pass?”",
      agent: "Builder",
      assignment: "Drop checks access and asks Builder.",
      desk: "Studio Mac",
      work: "A shared session checks the log.",
      sender: "Drop in #builds",
      answer: "All tests passed. The build is ready.",
    },
    details: [
      "The same Discord bot can reach different agents. Here the workspace owner has approved the sender and #builds for Builder.",
      "Builder handles mentions in #builds. It can ask a shared session on the studio computer to check the latest test results.",
      "The session on Studio Mac checks the build log. Drop replies in #builds so the team can see the results together.",
    ],
  },
  general: {
    route: {
      source: "#general",
      message: firstRoute.message,
      agent: "Blocked",
      assignment: "The channel hasn’t been approved.",
      desk: "No work",
      work: "No computer gets the message.",
      sender: "No reply",
      answer: "This channel hasn’t been approved.",
    },
    details: [
      "Maya can ask about the cut in #edits. Moving the same question to #general changes who can see the answer.",
      "The workspace owner hasn’t approved #general. Installing the bot or requesting access doesn’t give a channel permission.",
      "The request stops before it reaches an agent. To enable this example, the owner would need to approve Maya and #general for the server and assign them to an agent.",
    ],
  },
};
let current = examples.edits;
function deliver() {
  notes.forEach((note, i) => {
    note.getAnimations().forEach((a) => a.cancel());
    if (paused || (i && current === examples.general)) return;
    note.animate(
      [
        { transform: "translateX(-17px)", opacity: 0 },
        { opacity: 1, offset: 0.12 },
        { opacity: 1, offset: 0.88 },
        { transform: "translateX(17px)", opacity: 0 },
      ],
      { duration: 670, delay: i * 670, easing: "steps(24)" },
    );
  });
}
choices.forEach((button) => {
  button.addEventListener("click", () => {
    choices.forEach((b) => b.setAttribute("aria-pressed", b === button));
    current = examples[button.dataset.channel];
    $("journey").classList.toggle("blocked", current === examples.general);
    $("journey").dataset.question = current.route.message;
    for (const [id, value] of Object.entries(current.route))
      $(id).textContent = value;
    deliver();
  });
});
$("journey").dataset.question = firstRoute.message;
channels.hidden = false;
new IntersectionObserver(
  ([entry], observer) => {
    if (entry.isIntersecting) {
      deliver();
      observer.disconnect();
    }
  },
  { threshold: 0.4 },
).observe($("journey"));

const detail = $("detail");
function explain(i) {
  const place = stops[i].querySelector(".place");
  $("detail-image").src = stops[i].querySelector("img").src;
  $("detail-title").textContent = place.textContent;
  $("detail-body").textContent = current.details[i];
  const last = i === 2 || (i === 1 && current === examples.general);
  $("next").textContent = last ? "Back to the map" : "Next stop →";
  $("next").onclick = () => {
    if (last) detail.close();
    else explain(i + 1);
  };
  if (!detail.open) detail.showModal();
  else $("detail-title").focus();
  update();
}
stops.forEach((button, i) =>
  button.addEventListener("click", () => explain(i)),
);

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
  update();
}
for (const panel of [...panels, detail]) {
  panel.addEventListener("close", () => {
    panel.querySelector("video")?.pause();
    if (location.hash === "#" + panel.id) {
      if (history.state?.panel === location.hash) history.back();
      else history.replaceState(null, "", location.href.split("#")[0]);
    }
    update();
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
