// The models hires can think with, and the credentials that pay for them.

import { state } from "../session.js";
import { status } from "../components/agent-mark.js";
import { creds, roster } from "./store.js";

// A saved credential's slot is its ID. The first of each kind takes the kind's name, and is the default;
// any other is one of several, and named wherever it is used.
export const slotOf = (item) => item.id || item.kind;
export const explicitSlot = (item) => (item && slotOf(item) !== item.kind ? slotOf(item) : "");
export const isSandbox = (item) => item.kind === "e2b";

// ———— The org's API keys ————

export const orgKeys = () => creds?.org || [];
export const orgSandbox = () => creds?.can_org && orgKeys().find(isSandbox);
// defaultKey is the org's key a new hire starts on: the one saved last.
export const defaultKey = () => creds?.can_org && orgKeys().filter((item) => !explicitSlot(item) && !isSandbox(item))
  .toSorted((x, y) => (x.at < y.at ? 1 : -1))[0];
export const keyName = (kind) => (kind === "custom" ? "Endpoint" : provider(kind).name);

// ———— Providers ————

export const provider = (id) => roster.providers.find((p) => p.id === id && !p.sub) || subscriptions().find((p) => p.id === id) || { id, name: id, models: [] };
// keyProviders are the providers a person brings a key from. A router is one only where a key is saved,
// or where it is the one a hire is on.
export const allKeyProviders = () => roster.providers.filter((p) => !p.sub);
export const keyProviders = (on) => allKeyProviders().filter((p) => (!p.router || p.id === on || (creds?.can_org && orgKeys().some((item) => item.kind === p.id))));

// ———— Subscriptions, which are a person's own ————

// signInKinds are the kinds of subscription a person signs in to on this server, which then keeps the sign-in.
export const signInKinds = () => creds?.subscriptions || [];
export const myPlans = () => (creds?.mine || []).filter((item) => item.subscription);
export const savedPlan = (id) => myPlans().find((item) => slotOf(item) === id);
const subscriptions = () => (creds?.subscriptions
  ? creds.subscriptions.map(({ id, name }) => ({ id, name, sub: true, models: savedPlan(id)?.models || [] }))
  : roster.providers.filter((p) => p.sub));

// plans are the subscriptions to choose from: each account the viewer has, and each kind they have none of.
export const plans = () => subscriptions().flatMap((p) => {
  const accounts = myPlans().filter((item) => item.kind === p.id);
  if (!accounts.length) return [p];
  return accounts.map((item) => ({
    ...p, id: slotOf(item), kind: item.kind,
    name: item.label ? p.name + " · " + item.label : p.name,
    models: item.models || (explicitSlot(item) ? [] : p.models),
  }));
});

export const plan = (id) => plans().find((p) => p.id === id) || provider(id);
export const signedIn = (p) => p.models.length > 0 && !savedPlan(p.id)?.reconnect;

export const usualModel = (p) => {
  const usual = savedPlan(p.id)?.model;
  return p.models.some((m) => m.id === usual) ? usual : p.models[0]?.id || "";
};

// ———— A hire, in words ————

// modelError is a real model failure, separate from parked-input notices carried in hire.failed for older clients.
export const modelError = (hire) => hire.model_error || (hire.parked ? "" : hire.failed || "");

// standing is how a hire is doing.
export const standing = (hire) => {
  if (modelError(hire)) return status("blocked", "Model Failed");
  if (hire.parked) return status("blocked", hire.parked.active_scope ? "Conversation Paused" : "Unresolved Input");
  return hire.running ? status("online", "Running") : status("offline", "Not Running");
};
// Use the extension's organization icon when it has one.
export const sourceConnection = (source) => state?.integrations?.find((item) => item.name === source.kind);
export const sourceIcon = (source) => sourceConnection(source)?.icon || "plug";

// answersAs is whom people see a hire as in one of the places it hears them.
export const answersAs = (source) => source.apps[0]?.name || source.title;

export const providerName = (hire) => (hire.provider && hire.provider !== "custom" ? hire.subscription || provider(hire.provider).name : "");
export const modelName = (hire) => (hire.sender_plan ? "Sender’s Choice" : [providerName(hire), hire.model].filter(Boolean).join(" · ") || "None");
// modelLabel is a model by the name people know it by, where the catalog has it.
export const modelLabel = (hire) => [provider(hire.provider), ...plans().filter((p) => p.kind === hire.provider || p.id === hire.provider)]
  .flatMap((p) => p.models).find((m) => m.id === hire.model)?.name || hire.model;
