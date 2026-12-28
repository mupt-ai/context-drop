// What a machine asks an owner to approve, in words.

import { el } from "../shared/dom.js";
import { capital } from "./format.js";
import { state } from "./session.js";

// The words for each change, and how it joins the org's name.
// CHANGES are what a machine asks an owner to approve: the words for each, and how it joins the org's name.
const CHANGES = {
  "mod.deploy": ["deploy the mod ", " to "], "machine.remove": ["remove ", " from "],
  "agents.rename": ["rename a hire", " for "],
  "agents.create": ["make a hire", " for "], "agents.edit": ["change a hire", " for "],
  "agents.remove": ["remove a hire", " from "], "agents.start": ["start an agent on ", " in "],
  "extension.add": ["add extension ", " to "], "extension.remove": ["remove extension ", " from "],
  "extension.edit": ["change extension ", " in "],
};

const extensionTitle = (name) => state?.integrations?.find((i) => i.name === name)?.title || capital(name);

// change says what a machine asked to do, as the parts of a sentence; with an org, where.
export function change(action, subject, where) {
  const [, extension, verb] = /^(.*)\.(connect|disconnect|access)$/.exec(action) || [];
  if (verb === "access") return ["change " + extensionTitle(extension) + " so that " + subject, where && " in " + where].filter(Boolean);
  const [words, to] = CHANGES[action]
    || (extension ? [verb + " " + extensionTitle(extension), verb === "connect" ? " to " : " from "] : [action + " ", " in "]);
  return [words, subject && (action === "mod.deploy" ? el("code", {}, subject) : subject), where && to + where].filter(Boolean);
}
