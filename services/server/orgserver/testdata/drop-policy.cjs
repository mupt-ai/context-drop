// Run with Node and Playwright (Chromium and WebKit). No server or account needed.
const assert = require("node:assert/strict");
const path = require("node:path");
const { chromium, webkit } = require("playwright");

const user = { id: "ada", name: "Ada", email: "ada@example.invalid", added_at: "2025-01-01", role: "owner" };
const models = ["Pro", "Mini", "Lite"].map(name => ({ id: name, name, in: "$1", out: "$2" }));
const data = {
  me: { user, orgs: [{ id: "demo" }], logins: [] },
  state: { org: "demo", keeps_agents: true, billing: true, role: "owner", people: [user], agents: [],
    machines: [{ name: "desk", online: true, agents: 0, joined_at: user.added_at }] },
  agents: { providers: [{ id: "nova", name: "Nova", models }], tools: [], sandbox_tools: [], max_prompt: 500,
    agents: [{ name: "luka", agent: "agent-luka", can_edit: true, model: "Pro", provider: "nova", tools: [],
      machines: [], denied: [], sources: [{ kind: "team", title: "Team", apps: [] }] }] },
  "agent-credentials": { mine: [], org: [], can_org: true },
  links: { links: [{ id: "app", verified: 1 }], channels: [] }, conversations: { conversations: [] }, activity: { events: [] }, mods: { enabled: true, mods: [] },
};
async function check(browser,width) {
  const page = await browser.newPage({ viewport: { width, height: 900 }, reducedMotion: 'reduce' });
  page.setDefaultTimeout(5000);
  const state = { ...data.state, drop_policy: 'public' };
  await page.route('**/*', route => {
    const file = new URL(route.request().url()).pathname.slice(1) || 'console/index.html';
    if (!file.startsWith('api/')) return route.fulfill({ path: path.join(__dirname, '../../../../web', file) });
    const key = file.slice(4);
    if (key === 'org/drop-policy') state.drop_policy = route.request().postDataJSON().policy;
    return route.fulfill({ json: key === 'state' ? state : data[key] || {} });
  });
  await page.goto('https://console.invalid/?org=demo#org-settings');
  const card = page.locator('#drop-settings');
  await card.waitFor();
  const save = card.locator('#drop-save');
  for (const policy of ['public','private','decide']) {
    const choice = card.locator(`input[value=${policy}]`);
    if (policy !== 'public') {
      await choice.check();
      assert.ok(await save.isEnabled());
      await save.click();
      await card.locator(`#drop-form[data-saved="${policy}"]`).waitFor();
    }
    assert.ok(await save.isDisabled());
    assert.equal(await card.getByText('Saved', { exact: true }).count(), 0);
    assert.equal(await choice.isChecked(),true);
    assert.equal(state.drop_policy,policy);
    await card.evaluate(el => el.scrollIntoView({block:'center'}));
    assert.ok(await page.evaluate(() => document.documentElement.scrollWidth <= innerWidth));
    if (process.env.DROP_SHOTS) await page.screenshot({path:path.join(process.env.DROP_SHOTS,`${width}-${policy}.png`)});
  }
  state.role='member';
  await page.reload();
  await page.locator('#v-agents').waitFor();
  assert.equal(await card.isVisible(),false);
  await page.close();
}
(async () => {
 for (const engine of [chromium,webkit]) {
  const browser=await engine.launch();
  try {for(const width of [1440,390,320]) await check(browser,width);} finally {await browser.close();}
 }
})();
