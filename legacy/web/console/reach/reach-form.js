// The form that adds a way to be reached: pick one, send it a test message, and open that.

import { el } from "../../shared/dom.js";
import { api } from "../api.js";
import { errorBox, fillOnce, help, showError, submitButton, working } from "../components/controls.js";
import { copyRow } from "../components/copy-row.js";
import { sentence } from "../format.js";
import { inOrg } from "../session.js";
import { add, channels, links, readLinks, whyNot } from "./links.js";

// callFor is how the person's app reads their messages, with a key made for that.
async function callFor(app) {
  const { url } = await api("GET", inOrg("keys"));
  const { key } = await api("POST", inOrg("keys"), { label: app.title, can: "read" });
  return `curl "${url}/v1/messages?to=me" -H "Authorization: Bearer ${key}"`;
}

// What the person does with the test message they were sent.
const OPEN = {
  browser: () => el("p", {}, "Click the notification to finish.", help("Notifications", "Nothing there? Let this browser show notifications in your computer's settings, then send another.")),
  app: (appCall) => [el("p", {}, "Open the link in the message this returns to finish."), copyRow(appCall)],
};

const SEND = "Send Me a Test";

// reachForm draws the form, and calls done once the person has opened a test message. back is how a sign-in they
// return from went (returned). stuck, if given, is told whether nothing works here.
export function reachForm(done, back, stuck = () => {}) {
  const proven = () => links.filter((link) => link.verified).map((link) => link.id + link.verified);
  const before = new Set(proven());
  const options = el("div", { class: "policy-options", role: "radiogroup", "aria-label": "Where", onchange: () => {
    next.replaceChildren();
    error.hidden = true;
    send.textContent = SEND;
  } });
  const next = el("div", { class: "reach-next", role: "status" });
  const error = errorBox();
  const send = submitButton("primary block", SEND);
  let appCall = ""; // the server shows a key once, so it is kept while the form is open
  let failed = false; // this browser's push service did not take the test
  const usable = () => channels.filter((channel) => !whyNot(channel));

  function draw() {
    fillOnce(options, JSON.stringify(channels.map(whyNot)), () => {
      const was = options.querySelector(":checked")?.value || back?.name;
      const first = usable().find((channel) => channel.name === was) || usable()[0];
      return channels.map((channel) => el("label", {},
        el("input", { type: "radio", name: "channel", value: channel.name, checked: channel === first ? "" : undefined, disabled: whyNot(channel) ? "" : undefined }),
        el("span", {}, channel.title, whyNot(channel) && el("small", {}, sentence(whyNot(channel))))));
    });
    send.disabled = !usable().length;
    // An app of theirs is something to write, so it is no way on for someone nothing else works for.
    stuck(usable().every((channel) => channel.name === "app" || (channel.name === "browser" && failed)));
  }

  function sent(channel) {
    const how = OPEN[channel.name] || (() => el("p", {}, "Open the message in " + channel.title + " to finish."));
    next.replaceChildren(...[how(appCall)].flat());
    send.textContent = "Send Another Test";
  }

  const form = el("form", { class: "form", onsubmit: (e) => {
    e.preventDefault();
    error.hidden = true;
    const channel = channels.find(({ name }) => name === form.elements.channel.value);
    working(send, async () => {
      try {
        await add(channel);
        if (channel.name === "app") appCall ||= await callFor(channel);
        if (!channel.sign_in) sent(channel);
      } catch (err) {
        failed ||= channel.name === "browser" && Notification.permission === "granted";
        showError(error, err.message);
      }
      draw();
    });
  } }, options, next, error, send);

  draw();
  const from = channels.find(({ name }) => name === back?.name);
  if (back?.problem) showError(error, back.problem);
  else if (from) sent(from);

  // The test may be opened in another tab, or on a phone.
  setTimeout(async function look() {
    const gone = () => !form.isConnected || form.closest("dialog:not([open])");
    if (gone()) return;
    await readLinks().catch(() => {}); // the next look tries again
    if (gone()) return;
    if (proven().some((id) => !before.has(id))) return done();
    if (!send.disabled) draw();
    setTimeout(look, 2000);
  }, 2000);
  return form;
}
