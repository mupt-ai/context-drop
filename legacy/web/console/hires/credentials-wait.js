// What a card shows until the saved credentials are here.

import { el } from "../../shared/dom.js";
import { button } from "../components/controls.js";
import { creds, credsError, credsLoading, hiresChanged, loadCredentials } from "./store.js";

// credsState changes when credentialsWait would say something else.
export const credsState = () => [!!creds, credsError?.message, !creds && credsLoading()];

// credentialsWait takes the place of a control that needs the saved credentials, while they are loading or
// when they could not be read.
export function credentialsWait(reload = () => { loadCredentials(true); hiresChanged.send(); }) {
  if (!credsError || credsLoading()) return el("span", { role: "status", class: "muted" }, "Loading credentials…");
  return el("div", {}, el("p", { class: "notice error", role: "alert" }, "Couldn’t load credentials: " + credsError.message), button("outline sm", "Reload Credentials", reload));
}

export const credentialsLink = (onclick) => el("a", { class: "link", href: "#credentials", ...(onclick ? { onclick } : {}) }, "Credentials");
