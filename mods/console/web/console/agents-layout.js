// Allow edits already made to finish when switching console pages. A remount
// in the same session reads only after those writes settle.
const pending = new WeakMap();

export async function loadAgentsLayout(ctx, key) {
  const { session, signal } = ctx;
  const local = () => {
    try { return JSON.parse(localStorage.getItem(key)); } catch { return null; }
  };
  const localOnly = () => ({ layout: local(), save(layout) {
    try { localStorage.setItem(key, JSON.stringify(layout)); } catch { /* In-memory layout still works. */ }
  } });
  const id = session.credential?.id;
  if (!id) return localOnly();
  const path = "/auth/agents-layout";
  const options = { mode: "same-origin", credentials: "same-origin", cache: "no-store", redirect: "error" };
  const headers = { "X-Console-Session": id };
  let initial;
  let unavailable = "Couldn’t load the saved Agents layout. Reload Agents before syncing changes.";
  await pending.get(session)?.catch(() => {});
  try {
    const response = await fetch(path, { ...options, headers, signal: AbortSignal.any([signal, AbortSignal.timeout(8000)]) });
    if (response.status === 404) return localOnly();
    if (response.ok) initial = await response.json();
    if (response.status === 409 || response.status === 401) unavailable = "Your sign-in changed. Reload the console before arranging Agents.";
  } catch { /* An unreadable preference must not be overwritten. */ }
  if (typeof initial?.revision !== "string") return {
    layout: null, save() { ctx.error(new Error(unavailable)); },
  };
  let writes = Promise.resolve(initial.revision);
  return {
    layout: initial.layout ?? local(),
    save(layout) {
      // Take a snapshot before the user can make another edit.
      const snapshot = structuredClone(layout);
      writes = writes.then(async revision => {
        const response = await fetch(path, {
          ...options, headers: { ...headers, "Content-Type": "application/json" }, method: "POST",
          body: JSON.stringify({ revision, layout: snapshot }), signal: AbortSignal.timeout(8000),
        }).catch(() => null);
        if (response?.status === 412) throw new Error("Your Agents layout changed in another browser. Reopen Agents to load it before editing again.");
        if (response?.status === 409 || response?.status === 401) throw new Error("Your sign-in changed. Reload the console before arranging Agents.");
        if (response?.status === 400) throw new Error("This Agents layout couldn’t be synced. It is too large or contains invalid entries.");
        if (response?.ok) {
          const data = await response.json().catch(() => null);
          if (typeof data?.revision === "string") return data.revision;
        }
        throw new Error("Couldn’t confirm the Agents layout was saved. Reopen Agents before editing again.");
      });
      const current = writes;
      pending.set(session, current);
      void current.catch(ctx.error).finally(() => {
        if (pending.get(session) === current) pending.delete(session);
      });
    },
  };
}
