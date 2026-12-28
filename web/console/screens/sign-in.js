// Signing in and out.

import { $, show } from "../../shared/dom.js";
import { api } from "../api.js";
import { copyRow } from "../components/copy-row.js";
import { sentence } from "../format.js";
import { replaceAddress } from "../router.js";
import { me, onTailnet } from "../session.js";
import { solo } from "./solo.js";

// Why a sign-in at GitHub or Google came back without one (#signin=WHY), or the page has none any more.
const WHY = {
  unverified: "That account has no verified email. Verify its email, then sign in again.",
  cancelled: "Sign-in was cancelled.",
  failed: "Sign-in didn't finish. Try again.",
  out: "You're signed out.",
};

// finishSignIn reads what a sign-in left in the address, and takes it out: #login=TOKEN from `cdrop web`,
// which it trades for a session, or #signin=WHY there is none. It returns what went wrong, if anything;
// that is no reason to drop a session that is still live.
export async function finishSignIn() {
  const [, kind, value] = /^#(login|signin)=(.+)$/.exec(location.hash) || [];
  if (!kind) return "";
  if (kind === "signin") {
    replaceAddress("");
    return WHY[value] || WHY.failed;
  }
  history.replaceState(null, "", "/");
  try {
    await api("POST", "session", { token: value });
    return "";
  } catch (e) {
    return e.status === 401 ? "This sign-in link was used or has expired. Run cdrop web again." : sentence(e.message);
  }
}

// signInScreen shows the ways to sign in, with why when a sign-in just failed.
export function signInScreen(why) {
  $("signin-why").textContent = why;
  show("signin-why", !!why);
  if (onTailnet()) {
    // The tailnet signs people in: a request it can't name a person for has nothing to click.
    const title = "Open From Your Tailnet";
    $("signin-title").textContent = title;
    $("signin-sub").textContent = "Open this page on a device signed in to your tailnet.";
    show("signin-sub", true);
    return solo("signin", title);
  }
  if (me.logins.length) offerLogins();
  else {
    show("signin-sub", true);
    show("signin-machine", true);
    $("signin-machine").replaceChildren(copyRow("cdrop web"));
  }
  solo("signin", "Sign In");
}

function offerLogins() {
  show("signin-logins", true);
  // Signing in comes back to the page the person was on: an invite, or a machine to approve.
  const next = encodeURIComponent(location.pathname + location.search);
  for (const name of ["github", "google"]) {
    show("login-" + name, me.logins.includes(name));
    $("login-" + name).href = "/auth/" + name + "/start?next=" + next;
  }
}

async function signOut() {
  await api("DELETE", "session").catch(() => {});
  history.replaceState(null, "", "/#signin=out");
  location.reload();
}

$("account-signout").addEventListener("click", signOut);
$("solo-signout").addEventListener("click", signOut);
