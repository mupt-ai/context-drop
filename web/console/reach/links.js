// The ways the person looking is reached in the org on screen, and adding one: this browser, an account such as
// Slack, or an app of their own. A way counts once they open the test message sent there (links.go).

import { api } from "../api.js";
import { replaceAddress } from "../router.js";
import { inOrg, me } from "../session.js";

export let links = [];
export let channels = [];
export const reachable = () => !me.user || links.some((link) => link.verified);

export async function readLinks() {
  if (!me.user) return;
  const answer = await api("GET", inOrg("links"));
  links = answer.links;
  // An account is offered only where the org is connected to its provider.
  channels = answer.channels.filter((channel) => !channel.sign_in || !channel.off);
}

const linkPath = (link, rest = "") => inOrg("links/" + encodeURIComponent(link.id) + rest);
export const testLink = (link) => api("POST", linkPath(link, "/test"));
export const preferLink = (link) => api("PUT", linkPath(link, "/prefer"));
export const removeLink = (link) => api("DELETE", linkPath(link));

// whyNot says why a channel cannot be added here, or "" when it can.
export function whyNot(channel) {
  if (channel.off || channel.name !== "browser") return channel.off || "";
  // An iPhone lets a website notify only once it is on the Home Screen, and opened from there (app.webmanifest).
  // An iPad says it is a Mac, but one with a touchscreen.
  if (!window.PushManager && navigator.maxTouchPoints && /iPhone|iPad|Macintosh/.test(navigator.userAgent)) return "Add this site to your Home Screen from the Share menu, then open it there";
  if (!navigator.serviceWorker || !window.PushManager || !window.Notification) return "This browser can't show notifications from a website";
  return Notification.permission === "denied" ? "Notifications are blocked. Allow them for this site in your browser's settings" : "";
}

// add adds a channel, which sends its test message. An account's provider sends the person back here after.
export async function add(channel) {
  if (channel.sign_in) return location.assign((await api("POST", inOrg("connections/" + encodeURIComponent(channel.name) + "/items/account/connect"))).url);
  const subscription = channel.name === "browser" ? await subscribe(channel.key) : undefined;
  const link = { channel: channel.name, label: subscription ? browserName() : channel.title, subscription };
  // A push service can take a few seconds to know the subscription it just gave out.
  for (let retries = subscription ? 5 : 0; ; retries--) {
    try {
      return await api("POST", inOrg("links"), link);
    } catch (e) {
      if (!retries || e.code !== "failed") throw e;
      await new Promise((resolve) => setTimeout(resolve, 2000));
    }
  }
}

// subscribe asks the person to allow notifications, and this browser's push service for somewhere to send them.
async function subscribe(key) {
  const allowed = await Notification.requestPermission();
  if (allowed !== "granted") throw new Error("Allow notifications to be reached in this browser");
  await navigator.serviceWorker.register("/console/push-worker.js", { scope: "/" });
  const { pushManager } = await navigator.serviceWorker.ready;
  const options = { userVisibleOnly: true, applicationServerKey: key };
  const made = pushManager.subscribe(options).catch(async (e) => {
    // It is subscribed with a key the server no longer has. Anything else leaves the subscription other orgs use too.
    if (e.name !== "InvalidStateError") throw e;
    await (await pushManager.getSubscription())?.unsubscribe();
    return pushManager.subscribe(options);
  });
  // A browser that cannot reach its push service may never say so.
  const late = new Promise((_, fail) => setTimeout(fail, 30000, new Error("This browser's push service didn't answer")));
  return Promise.race([made, late]);
}

function browserName() {
  const named = (names) => names.find((name) => navigator.userAgent.includes(name));
  const browser = named(["Edg", "Firefox", "Chrome", "Safari"]) || "Browser", on = named(["iPhone", "iPad", "Android", "Mac", "Windows", "Linux"]);
  return (browser === "Edg" ? "Edge" : browser) + (on ? " on " + on : "");
}

// What a sign-in at an account's provider came to, when not to a test message.
const REFUSED = {
  cancelled: "The sign-in was cancelled.",
  expired: "The sign-in took too long. Try again.",
  workspace: "That account is in another workspace than your org's.",
};

// returned is how the sign-in the person is back from went, {name, problem}, once: the server sends them to
// #links/NAME=OUTCOME.
export function returned() {
  const [, name, outcome] = /^#links\/([^=/]+)=(\w+)$/.exec(location.hash) || [];
  if (!name) return null;
  replaceAddress("#links");
  return { name, problem: outcome === "connected" ? "" : (Object.hasOwn(REFUSED, outcome) && REFUSED[outcome]) || "The sign-in didn't finish. Try again." };
}
