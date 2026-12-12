const $ = (id) => document.getElementById(id);
const img = $("world"),
  hour = $("hour"),
  scene = $("scene"),
  motion = $("motion");
const mobile = matchMedia("(max-width:720px)"),
  reduced = matchMedia("(prefers-reduced-motion:reduce)");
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
  const small = mobile.matches;
  for (let y = 0, k = 0; y < H; y++) {
    const v = y / H;
    const top = small ? smooth(v / 0.18) : 1;
    for (let x = 0; x < w; x++, k += 4) {
      const u = x / w,
        r = data[k],
        g = data[k + 1],
        b = data[k + 2];
      const window =
        u > 0.36 && v > 0.11 && v < 0.88 && r > 185 && g > 95 && b < 145
          ? smooth((r - b - 70) / 90)
          : 0;
      const light = sun + window * dark;
      const shade = small ? top : 0.09 + 0.91 * smooth((u - 0.13) / 0.52);
      const sky = clamp((0.48 - v) * 3) * clamp((b - g + 25) / 55);
      const red =
        r * (0.18 + light * 0.87) + warm * sky * 53 + window * dark * 38;
      const green = g * (0.26 + light * 0.82) + sun * sky * 24 + warm * sky * 8;
      const blue =
        b * (0.52 + light * 0.54) +
        dark * 12 +
        sun * sky * 20 -
        warm * sky * 13;
      data[k] = 16 + (red - 16) * shade;
      data[k + 1] = 25 + (green - 25) * shade;
      data[k + 2] = 34 + (blue - 34) * shade;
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
}
function animate(now) {
  if (now - last > 32) {
    frame(now * 0.001);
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
  motion.textContent = paused ? "▶" : "Ⅱ";
  if (!paused && visible && !document.hidden)
    anim = requestAnimationFrame(animate);
}
img
  .decode()
  .then(() => {
    lighting();
    frame(0);
    new IntersectionObserver(([entry]) => {
      visible = entry.isIntersecting;
      update();
    }).observe(scene);
    motion.onclick = () => {
      paused = !paused;
      update();
    };
    hour.onchange = lighting;
    reduced.onchange = () => {
      paused = reduced.matches;
      update();
    };
    mobile.addEventListener("change", lighting);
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
