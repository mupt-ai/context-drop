// Making an org, and joining one from an invite.

import { $, show } from "../../shared/dom.js";
import { api } from "../api.js";
import { slug, working } from "../components/controls.js";
import { me, orgURL } from "../session.js";
import { message, problem, solo, unreachable } from "./solo.js";

export function createScreen() {
  show("create-cancel", me.orgs.length > 0);
  solo("create", "Create an Org");
  $("create-name").focus();
}

slug($("create-name"));

$("create-form").addEventListener("submit", (e) => {
  e.preventDefault();
  working($("create-submit"), async () => {
    const name = $("create-name").value;
    try {
      await api("POST", "orgs", { name });
      location.assign(orgURL(name));
    } catch (err) {
      problem("create", err);
    }
  });
});

const GONE = { used: "Invite Already Used", expired: "Invite Expired", revoked: "Invite Revoked" };

// joinScreen answers an invite link: someone already in the org goes straight to it, unless the link
// came from a machine nobody has added (claim), which they say is theirs or not first.
export async function joinScreen(code) {
  const path = "join/" + encodeURIComponent(code);
  let invite;
  try {
    invite = await api("GET", path);
  } catch (e) {
    if (e.status !== 404 && e.status !== 410) return unreachable(e);
    return message(GONE[e.code] || "Invite Not Found", "Each link adds one person. Ask someone in the org for a new one.", "Open the Console", me.orgs.length ? "/" : "");
  }
  const { org: orgID, member, claim } = invite;
  if (member && !claim) return location.replace(orgURL(orgID));
  const answer = (from, body) => working(from, async () => {
    try {
      await api("POST", path, body);
      location.replace(orgURL(orgID));
    } catch (e) {
      problem("join", e);
    }
  });
  const yes = $("join-yes"), no = $("join-no");
  show("join-no", !!claim);
  if (claim) {
    // A machine that is nobody's lets none of its owner's machines start agents on it or reach it as theirs.
    $("join-title").textContent = "Is " + claim + " Yours?";
    $("join-text").textContent = "Nobody has added " + claim + " to " + orgID + " as theirs. Make it yours, and your other machines can start agents on it and reach it as one of yours.";
    yes.textContent = "It's Mine";
    no.textContent = "Not Mine";
  } else {
    $("join-title").textContent = yes.textContent = "Join " + orgID;
    $("join-text").textContent = "You'll see every agent in " + orgID + ", and can add machines to it.";
  }
  yes.addEventListener("click", () => answer(yes, claim ? { claim: true } : undefined));
  no.addEventListener("click", () => answer(no, { claim: false }));
  solo("join", claim ? "Is " + claim + " yours?" : "Join " + orgID);
}
