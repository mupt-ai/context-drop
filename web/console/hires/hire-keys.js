// A hire's API tab: the keys apps message it with, and the two calls an app makes with one.

import { el, icon } from "../../shared/dom.js";
import { api } from "../api.js";
import { button, errorBox, outLink, showError, submitButton } from "../components/controls.js";
import { copyRow } from "../components/copy-row.js";
import { confirmDo } from "../components/dialog.js";
import { bone, loadingWords } from "../components/loading.js";
import { day } from "../format.js";
import { card, cardOnce, keyBox, saveChange } from "./cards.js";
import { inOrg, withQuery } from "../session.js";
import { hiresChanged, loadHires } from "./store.js";

// hire → its keys and the API's address, read when its tab is open; and the key made last from here,
// shown until the tab is left.
const known = new Map();

export function keysTab(hire) {
  if (!known.has(hire.name)) known.set(hire.name, { at: 0 });
  const got = known.get(hire.name);
  // Read when the tab opens, after a change, and again every few seconds while reading fails.
  if (!got.reading && (!got.at || (got.error && Date.now() - got.at > 5000))) read(hire, got);
  return [cardOnce(hire, "api-keys", [got.list, got.error, got.made?.id], () => keysCard(hire, got)),
    got.endpoint && cardOnce(hire, "api-calls", got.endpoint, () => callsCard(got.endpoint))];
}

// leaveKeys puts away the keys made here once they were shown, but for those of the hire whose tab is still open. One
// still being made waits for its tab.
export function leaveKeys(open) {
  for (const [name, got] of known) if (name !== open && got.made?.shown) got.made = null;
}

export const loadingKeys = () => el("div", { class: "hire-row hire-key-name" }, loadingWords("keys"), bone(240, 32), bone(88, 28));

// keysPath is where a hire's keys are, or one of them.
const keysPath = (hire, id = "") => withQuery(inOrg("keys" + id), "hire", hire.name);

async function read(hire, got) {
  got.reading = true;
  try {
    const { keys, url } = await api("GET", keysPath(hire));
    Object.assign(got, { list: keys, endpoint: url + "/v1/messages", error: "" });
  } catch (e) {
    got.error = e.message;
  }
  Object.assign(got, { reading: false, at: Date.now() });
  hiresChanged.send();
}

function keysCard(hire, got) {
  const docs = outLink("link", "https://docs.cdrop.dev/agent-api", "Docs");
  const tip = "A key lets one app message " + hire.name + " as you do on Slack: " + hire.name + " works on it with the tools you gave it, and answers that app. " +
    "Whoever holds a key can have " + hire.name + " do anything you gave it: give one only to an app of your own.";
  const error = errorBox("hire-note");
  if (!got.list) {
    if (got.error) showError(error, "Can't read its keys: " + got.error);
    return card("Keys", { tip, side: docs }, got.error ? error : loadingKeys());
  }
  if (got.made) got.made.shown = true;
  return card("Keys", { tip, side: el("span", { class: "hire-acts" }, el("span", { class: "hire-count" }, got.list.length + " of 20"), docs) },
    got.made && el("div", { class: "hire-made" }, copyRow(got.made.key, got.made.label + " · Shown Once")),
    got.list.map((key) => keyRow(hire, got, key)), got.list.length < 20 && makeKey(hire, got, error), error);
}

const keyRow = (hire, got, key) => el("div", { class: "hire-row hire-key" },
  el("span", { class: "hire-key-name" }, icon("key"), el("span", { class: "hire-key-label" }, key.label),
    el("span", { class: "hire-faint" }, day(key.created))),
  button("outline sm danger", "Revoke", () => confirmDo({
    title: "Revoke " + key.label + "?",
    text: "Apps using it stop reaching " + hire.name + ", and what " + hire.name + " told them is deleted.",
    yes: "Revoke",
    does: () => api("DELETE", keysPath(hire, "/" + encodeURIComponent(key.id))),
    after: () => {
      got.at = 0;
      if (got.made?.id === key.id) got.made = null;
      loadHires();
    },
  })));

function makeKey(hire, got, error) {
  const box = keyBox("Label", "billing-app");
  box.maxLength = 40;
  const make = submitButton("primary sm", "Make Key");
  return el("form", { class: "hire-row hire-key", onsubmit: (e) => {
    e.preventDefault();
    const label = box.value.trim();
    if (!label) return box.focus();
    saveChange(make, error, async () => {
      // The secret is in this answer alone: it is kept, and the key listed, whatever the next list says.
      const { key, ...made } = await api("POST", keysPath(hire), { label });
      got.made = { ...made, key };
      if (!got.list.some((k) => k.id === made.id)) got.list = [...got.list, made];
      got.at = 0;
    });
  } }, el("span", { class: "hire-key-name" }, icon("key"), box), el("span", { class: "hire-acts" }, make));
}

// callsCard is what an app sends, and how it reads the answer, at the API's address.
function callsCard(endpoint) {
  const auth = "-H \"Authorization: Bearer $CDROP_KEY\"";
  return card("Calls", {},
    copyRow("curl -X POST " + endpoint + " " + auth + " -H \"Idempotency-Key: ticket-993-1\" -d '{\"thread\": \"customer-4821\", \"text\": \"Is the invoice export fixed?\"}'", "Send"),
    copyRow("curl \"" + endpoint + "?to=me\" " + auth, "Read the Answer"));
}
