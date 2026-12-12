import test from "node:test";
import assert from "node:assert/strict";
import { spawn, spawnSync } from "node:child_process";
import { once } from "node:events";
import { tmpdir } from "node:os";
import { fileURLToPath } from "node:url";
import { join } from "node:path";
import { copyFile, cp, mkdir, mkdtemp, readFile, rm } from "node:fs/promises";

// A test build must never replace a running preview or a deployment build.
async function checkout(t) {
  const tmp = await mkdtemp(join(tmpdir(), "thingus-site-"));
  t.after(() => rm(tmp, { recursive: true, force: true }));
  const cwd = join(tmp, "thingus");
  const discord = join(tmp, "cli/extensions/discord");
  const root = fileURLToPath(new URL("../", import.meta.url));
  await mkdir(discord, { recursive: true });
  for (const file of [
    "tools",
    "public",
    "src",
    "landing.html",
    "console.html",
  ]) {
    await cp(join(root, file), join(cwd, file), { recursive: true });
  }
  for (const file of ["manage.css", "manage.js"]) {
    await copyFile(
      join(root, "../cli/extensions/discord", file),
      join(discord, file),
    );
  }
  return cwd;
}
test("split hosts send setup to the authenticated origin and keep samples local", async (t) => {
  const cwd = await checkout(t);
  const build = (options = {}) =>
    spawnSync(process.execPath, ["tools/build.mjs"], {
      cwd,
      encoding: "utf8",
      env: {
        PATH: process.env.PATH,
        THINGUS_CONSOLE_ORIGIN: "https://console.example",
        THINGUS_SITE_ORIGIN: "https://site.example",
        THINGUS_DESKTOP_URL: "https://site.example/downloads",
        ...options,
      },
    });
  const run = build();
  assert.equal(run.status, 0, run.stderr);
  const index = await readFile(join(cwd, "dist/index.html"), "utf8");
  for (const path of ["/thingus/", "/thingus/#setup"])
    assert.ok(index.includes('href="https://console.example' + path + '"'));
  assert.ok(index.includes('href="/thingus/?demo=1"'));
  const app = await readFile(join(cwd, "dist/thingus/index.html"), "utf8");
  assert.ok(app.includes('href="https://site.example/"'));
  assert.ok(
    app.includes(
      'name="thingus-desktop" content="https://site.example/downloads"',
    ),
  );
  for (const config of [
    { THINGUS_SITE_ORIGIN: "https://site.example/deeper" },
    { THINGUS_CONSOLE_ORIGIN: "http://example.org" },
    { THINGUS_DESKTOP_URL: "https://example.org/build?x=1" },
  ])
    assert.notEqual(build(config).status, 0);
});

test(
  "loopback preview serves the sample and allows seeking without a live API",
  { timeout: 15000 },
  async (t) => {
    const cwd = await checkout(t);
    const server = spawn(process.execPath, ["tools/preview.mjs"], {
      cwd,
      env: { PATH: process.env.PATH, PORT: "0" },
      stdio: ["ignore", "pipe", "inherit"],
    });
    t.after(() => server.kill());
    const [data] = await once(server.stdout, "data");
    const url = data.toString().trim();
    assert.match(url, /^http:\/\/127\.0\.0\.1:\d+$/);
    const sample = await fetch(url + "/thingus?demo=1");
    assert.equal(sample.url, url + "/thingus/?demo=1");
    assert.ok((await sample.text()).includes("console.js"));
    assert.equal((await fetch(url + "/api/me")).status, 503);
    for (const name of ["tour", "setup"]) {
      const video = url + "/thingus/" + name + ".mp4";
      const probe = await fetch(video, { method: "HEAD" });
      const size = Number(probe.headers.get("content-length"));
      assert.ok(size > 0);
      const part = await fetch(video, { headers: { Range: "bytes=128-255" } });
      assert.equal(part.status, 206);
      assert.equal(part.headers.get("content-range"), "bytes 128-255/" + size);
      assert.equal((await part.arrayBuffer()).byteLength, 128);
      assert.equal(
        (await fetch(video, { headers: { Range: "bytes=" + size + "-" } }))
          .status,
        416,
      );
      assert.equal(
        (await fetch(url + "/thingus/" + name + ".vtt")).headers.get(
          "content-type",
        ),
        "text/vtt",
      );
    }
  },
);

test("server assignments keep names from this setup until removal or reload", async (t) => {
  const cwd = await checkout(t);
  const file = join(cwd, "manager.mjs");
  await copyFile(join(cwd, "../cli/extensions/discord/manage.js"), file);
  const { personLabels } = await import(file);
  const people = personLabels();
  const pending = { id: "10", requests: [{ name: "Maya", id: "33" }] };
  const approved = { id: "10", users: ["33", "44"] };
  assert.equal(people(pending)("33"), "Maya · 33");
  assert.equal(people(approved)("33"), "Maya · 33");
  assert.equal(people(approved)("44"), "44");
  assert.equal(people({ ...approved, id: "20" })("33"), "33");
  assert.equal(personLabels()(approved)("33"), "33");
  people({ id: "10", users: [] });
  assert.equal(people(approved)("33"), "33");
});

test("incomplete Discord channel or thread lists preserve the names still available", async (t) => {
  const cwd = await checkout(t);
  const file = join(cwd, "manager.mjs");
  await copyFile(join(cwd, "../cli/extensions/discord/manage.js"), file);
  const { loadPlaces } = await import(file);
  for (const missing of [[], [0], [11], [0, 11]]) {
    const { names, partial } = await loadPlaces(async (url) => {
      const type = url.endsWith("?threads=1") ? 11 : 0;
      if (missing.includes(type)) throw Error("Offline");
      return [{ id: String(type), name: "Edits", type }];
    }, "12");
    assert.equal(partial, missing.length > 0);
    assert.equal(names.size, 2 - missing.length);
    for (const type of [0, 11])
      assert.equal(names.has(String(type)), !missing.includes(type));
  }
});
