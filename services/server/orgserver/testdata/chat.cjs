const { chromium } = require(process.env.CHAT_PLAYWRIGHT);
const assert = require("node:assert/strict");

(async () => {
  const browser = await chromium.launch();
  const url = process.argv[2];
  const page = await browser.newPage();
  try {
    page.setDefaultTimeout(8000);
    const [name, value] = process.env.CHAT_COOKIE.split("=");
    await page.context().addCookies([{ name, value, url }]);
    page.on("pageerror", (err) => console.error(err));
    await page.goto(url + "/?org=lab#inbox");
    await page.getByText("Go On Without", { exact: true }).click();
    const box = page.locator("#chat-reply-text");
    await box.waitFor();
    await page.locator("#dialog-close").click();
    async function checkList(prefix) {
      const band = page.locator("#" + prefix + "-all-band");
      const search = page.locator("#" + prefix + "-search");
      const main = page.locator(prefix === "chat" ? "#v-inbox .chat-main" : "#v-messages .chat-main");
      await search.fill("ops");
      const before = await main.boundingBox();
      await band.getByRole("button", { name: "Collapse chats" }).click();
      const reopen = band.getByRole("button", { name: "Expand chats" });
      assert.equal(await reopen.getAttribute("aria-expanded"), "false");
      assert.ok(await search.isHidden());
      assert.ok((await main.boundingBox()).width > before.width + 200);
      await reopen.press("Enter");
      assert.equal(await search.inputValue(), "ops");
      assert.equal((await main.boundingBox()).width, before.width);
      await band.locator("button").click();
      await page.keyboard.press("/");
      assert.ok(await search.evaluate(el => el === document.activeElement));
      await search.fill("");
    }
    await box.fill("unsent draft");
    await checkList("chat");
    assert.equal(await box.inputValue(), "unsent draft");
    await page.locator("#chat-all-band button").click();
    await page.setViewportSize({ width: 390, height: 844 });
    await page.locator("#v-inbox .chat-back").click();
    await page.locator("#chat-search").waitFor();
    assert.ok(await page.locator("#chat-all-band button").isHidden());
    await page.locator("#chat-rows .chat-row").first().click();
    await box.waitFor();
    await page.setViewportSize({ width: 1440, height: 900 });
    await page.getByRole("button", { name: "Expand chats" }).click();
    await box.fill("");
    await page.evaluate(() => location.hash = "#messages");
    await checkList("agent-chat");
    await page.setViewportSize({ width: 1280, height: 720 });
    await page.evaluate(() => location.hash = "#inbox");
    await box.waitFor();
    await page.evaluate(() => {
      const request = window.fetch;
      window.times = [];
      new PerformanceObserver((list) => {
        for (const entry of list.getEntries()) {
          const sample = times[Number(entry.identifier)];
          if (sample && !sample.paint) sample.paint = entry.renderTime - sample.start;
        }
      }).observe({ type: "element" });
      window.release = [];
      window.fetch = async (path, opts) => {
        if (opts?.method !== "POST" || !path.startsWith("/api/messages?")) return request(path, opts);
        const m = JSON.parse(opts.body);
        const start = performance.now();
        const result = request(path, opts);
        if (m.text === "retry" && !window.failed) {
          window.failed = true;
          await result;
          throw Error("Lost response");
        }
        if (m.text.startsWith("rapid")) {
          times.at(-1).dispatch = start - times.at(-1).start;
          await new Promise((resolve) => release.push(resolve));
        }
        return result;
      };
    });
    const cdp = await page.context().newCDPSession(page);
    await cdp.send("Network.enable");
    await cdp.send("Network.emulateNetworkConditions", { offline: false, latency: 450, downloadThroughput: 200000, uploadThroughput: 100000 });
    console.log(await box.evaluate(async (box) => {
      for (let i = 0; i < 3; i++) {
        const text = "rapid " + i;
        box.value = text;
        box.dispatchEvent(new Event("input"));
        const sample = { start: performance.now() };
        times.push(sample);
        box.form.requestSubmit();
        const last = document.querySelectorAll("#chat-thread .bubble .md p");
        last[last.length - 1]?.setAttribute("elementtiming", String(i));
        await new Promise(requestAnimationFrame);
        const bubble = [...document.querySelectorAll("#chat-thread .bubble")].find((b) => b.innerText.trim() === text);
        if (!bubble?.getBoundingClientRect().height || document.activeElement !== box || box.value || box.readOnly || release.length !== i + 1) throw Error("Missed first frame " + JSON.stringify(times));
        sample.frame = performance.now() - sample.start;
        await new Promise(requestAnimationFrame);
        sample.nextFrame = performance.now() - sample.start;
      }
      return times;
    }));
    await page.locator("#chat-thread .checks.read").nth(3).waitFor();
    await page.evaluate(() => release.reverse().forEach((resolve) => resolve()));
    await box.fill("retry");
    await box.press("Enter");
    await page.getByRole("button", { name: "Retry", exact: true }).click();
    await page.locator("#chat-thread .checks.read").nth(4).waitFor();
    console.log("Element Timing", await page.evaluate(() => times));
    await cdp.send("Network.emulateNetworkConditions", { offline: false, latency: 0, downloadThroughput: -1, uploadThroughput: -1 });
    await page.reload();
    await page.getByText("Go On Without", { exact: true }).click();
    await page.locator("#chat-thread .checks.read").nth(4).waitFor();
    assert.deepEqual(await page.locator("#chat-thread .bubble .md").allInnerTexts(), ["first message", "rapid 0", "rapid 1", "rapid 2", "retry"]);
    console.log("refresh, order, retry, reads passed");
    await page.locator("#chat-new").click();
    await page.getByRole("combobox", { name: "To" }).fill("robbie");
    await page.getByRole("option", { name: /robbie/i }).click();
    const draft = page.locator("#dialog textarea");
    await draft.fill("hello robbie");
    await page.evaluate(() => {
      const request = window.fetch;
      window.fetch = async (path, opts) => {
        if (opts?.method === "POST" && path.startsWith("/api/messages?"))
          await new Promise((resolve) => window.resume = resolve);
        return request(path, opts);
      };
    });
    await draft.press("Enter");
    await page.locator("#dialog .bubble").getByText("hello robbie").waitFor();
    assert.equal(await draft.inputValue(), "");
    await page.evaluate(() => resume());
    await page.locator("#chat-thread .bubble").getByText("hello robbie").waitFor();
    console.log("new conversation passed");
    // Reject an overlapping pair before admission. Retrying the second
    // should re-use its key without depending on the rejected first send.
    await page.evaluate(() => {
      const request = window.fetch;
      window.attempts = [];
      window.fetch = async (path, opts) => {
        if (opts?.method !== "POST" || !path.startsWith("/api/messages?")) return request(path, opts);
        attempts.push(JSON.parse(opts.body));
        if (attempts.length <= 2) throw Error("Offline");
        window.fetch = request;
        const response = request(path, opts);
        resume();
        return response;
      };
      const box = document.querySelector("#chat-reply-text");
      for (const text of ["first offline", "second offline"]) {
        box.value = text;
        box.dispatchEvent(new Event("input"));
        box.form.requestSubmit();
      }
    });
    await page.getByRole("button", { name: "Retry", exact: true }).nth(1).click();
    await page.locator("#chat-thread .checks.read").nth(1).waitFor();
    const attempts = await page.evaluate(() => window.attempts);
    assert.equal(attempts[1].after, attempts[0].client_id);
    assert.equal(attempts[2].client_id, attempts[1].client_id);
    assert.equal(attempts[2].after, undefined);
    console.log("retry after rejected predecessor passed");
    // Exercise the intermediate server state deterministically. A persisted
    // address is visible to the history reader before queue admission.
    const ordered = await page.evaluate(async () => {
      const { enqueue, withOutbox } = await import("/console/messages/outbox.js");
      const { conversation, otherThanMe } = await import("/console/messages/chat.js");
      const thread = conversation(), to = otherThanMe(thread), posts = [];
      window.fetch = (_, opts) => {
        posts.push(JSON.parse(opts.body));
        return new Promise(() => {});
      };
      enqueue(to, "waiting for queue", []);
      const pending = withOutbox([], thread).at(-1);
      const stored = { ...pending, id: "stored", local: false, receipt: "sending" };
      const rows = withOutbox([stored], thread);
      enqueue(to, "next", []);
      return rows.filter((m) => m.client_id === stored.client_id).length === 1 &&
        posts[1].after === posts[0].client_id;
    });
    assert.ok(ordered, "reconciliation lost predecessor");
  } catch (error) {
    console.error((await page.locator("body").innerText()).slice(-850));
    throw error;
  } finally {
    await browser.close();
  }
})();
