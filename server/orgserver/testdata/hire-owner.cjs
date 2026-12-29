// TestMemberHirePermissionsBrowser supplies a real console and a member's fixture session.
const assert = require("node:assert/strict");
const { chromium } = require(process.env.CHAT_PLAYWRIGHT);

(async () => {
  const browser = await chromium.launch();
  const [, , url, consoleURL] = process.argv;
  const page = await browser.newPage({ viewport: { width: 1280, height: 900 } });
  const shot = name => process.env.OWNER_SHOTS && page.screenshot({ path: process.env.OWNER_SHOTS + "/" + name + ".png" });
  try {
    page.setDefaultTimeout(8000);
    page.on("pageerror", err => { throw err; });
    const link = url + "/?hire_access=fixture-desk&org=lab";
    await page.goto(link);
    assert.equal(new URL(await page.locator("#login-github").evaluate(n => n.href)).searchParams.get("next"), "/?hire_access=fixture-desk&org=lab");
    const [name, value] = process.env.OWNER_COOKIE.split("=");
    assert.equal(new URL(page.url()).origin, consoleURL);
    await page.context().addCookies([{ name, value, url: consoleURL }]);
    await page.goto(link);
    await page.getByText("Go On Without", { exact: true }).click();
    await page.locator("#dialog-close").click();
    const panel = page.locator("#machine-hires");
    const picker = panel.getByRole("combobox", { name: "Choose a Hire" });
    await picker.click();
    await page.getByRole("option", { name: "scout" }).click();
    const action = name => panel.getByRole("button", { name: new RegExp(name + " access on fixture-desk", "i") });
    await action("Request").waitFor();
    assert.equal(await panel.locator(".hire-machine-row").count(), 1);
    assert.equal(await page.getByRole("link", { name: "Hire Permissions on fixture-laptop" }).count(), 0);
    await shot("picker");
    await action("Request").click();
    const dialog = page.getByRole("dialog");
    const read = dialog.getByRole("checkbox", { name: /read and message/i });
    assert.ok(!(await read.isChecked()));
    await read.check();
    await dialog.getByRole("button", { name: /^request access$/i }).click();
    const review = dialog.getByRole("link", { name: /review request/i });
    await review.waitFor();
    await panel.getByText(/no access/i).waitFor();
    await review.click();
    await page.getByRole("button", { name: /approve access/i }).click();
    await page.getByText("Access approved.", { exact: true }).waitFor();
    await page.setViewportSize({ width: 390, height: 844 });
    await page.goto(link + "&hire=scout");
    await page.getByText("Go On Without", { exact: true }).click();
    await action("Change").waitFor();
    await shot("granted");
    assert.ok(await panel.evaluate(n => n.scrollWidth <= n.clientWidth));
    await action("Change").click();
    assert.ok(await read.isChecked());
    await dialog.getByRole("button", { name: "Cancel" }).click();
    await action("Revoke").click();
    await dialog.getByRole("button", { name: /^revoke access$/i }).click();
    await panel.getByText("Revoked").waitFor();
    await page.goto(url + "/?org=lab&hire_access=fixture-laptop&hire=scout");
    await page.getByText("Go On Without", { exact: true }).click();
    await panel.getByText(/sign in as the owner/i).waitFor();
    assert.equal(await panel.locator(".hire-machine-row").count(), 0);
  } finally {
    await browser.close();
  }
})();
