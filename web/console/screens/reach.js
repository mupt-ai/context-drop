// Where agents reach a person: asked before the console opens in an org they cannot be reached in yet, and proven
// by the link in a test message.

import { $, show } from "../../shared/dom.js";
import { api } from "../api.js";
import { sentence } from "../format.js";
import { reachable, readLinks, returned } from "../reach/links.js";
import { reachForm } from "../reach/reach-form.js";
import { replaceAddress } from "../router.js";
import { me, orgURL, withQuery } from "../session.js";
import { message, solo, unreachable } from "./solo.js";

// reachFirst waits until the person can be reached in the org, or finds that nothing works here. It cannot be
// skipped: whatever leads into an org goes through it.
export async function reachFirst() {
  await readLinks();
  if (reachable()) return;
  await new Promise((done) => {
    $("reach-body").replaceChildren(reachForm(done, returned(), (stuck) => show("reach-without", stuck)));
    $("reach-without").firstElementChild.onclick = done;
    solo("reach", "Where Should Agents Reach You?");
  });
  $("reach-body").replaceChildren();
  if (location.hash === "#links") replaceAddress(""); // back from a sign-in this asked for, not from the settings
}

// reachedScreen is where a test message leads. Only the page asks for it to count, so a preview of the link does not.
export async function reachedScreen(token) {
  try {
    const { org } = await api("POST", "reached/" + encodeURIComponent(token));
    message("Agents Can Reach You Here", "", "Open " + org, orgURL(org));
  } catch (e) {
    if (e.status !== 410) return unreachable(e);
    message("Test Not Counted", sentence(e.message), "Open the Console", "/");
  }
}

// openPushed goes to the message a notification was for. It says only which message, as one browser is notified
// for every org its person is in, so the org is the one that has it.
export async function openPushed(id) {
  for (const { id: org } of me.orgs) {
    let found;
    try {
      found = await api("GET", withQuery("messages/" + encodeURIComponent(id), "org", org));
    } catch (e) {
      if (e.status !== 404) return unreachable(e);
    }
    if (found) return location.replace(orgURL(org) + "#messages/" + found.conv + "/" + id);
  }
  message("Message Not Found", "It is gone, or was sent to someone else.", "Open the Console", "/");
}
