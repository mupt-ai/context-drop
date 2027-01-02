// Let submitted edits finish when switching pages. An Agents remount waits
// for the previous page's writes and can report a failure that arrived late.
const saves = new WeakMap();

export async function loadAgentsLayout(ctx, key, notify) {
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
  const signedOut = "Your sign-in changed. Reload the console before arranging Agents.";
  let unavailable = "Couldn’t load the saved Agents layout. Reopen Agents before syncing changes.";
  let initial;
  const previous = saves.get(session);
  await previous?.writes;
  signal.throwIfAborted();
  try {
    const response = await fetch(path, { ...options, headers, signal: AbortSignal.any([signal, AbortSignal.timeout(8000)]) });
    if (response.status === 404) return localOnly();
    if (response.ok) initial = await response.json();
    if (response.status === 409 || response.status === 401) unavailable = signedOut;
  } catch { /* An unreadable preference must not be overwritten. */ }
  signal.throwIfAborted();
  if (previous?.failedAfterLeaving) {
    notify("An Agents layout change from your previous visit may not have been saved.");
    previous.failedAfterLeaving = false;
  }
  if (typeof initial?.revision !== "string") return { layout: null, save() { notify(unavailable); } };

  const state = { writes: Promise.resolve(initial.revision), failedAfterLeaving: false };
  function show(message) {
    if (signal.aborted) state.failedAfterLeaving = !!message;
    else notify(message);
  }
  return {
    layout: initial.layout ?? local(),
    save(layout) {
      const snapshot = structuredClone(layout);
      state.writes = state.writes.then(async revision => {
        // A conflict or an ambiguous response requires a fresh read.
        if (revision === null) return null;
        const response = await fetch(path, {
          ...options, headers: { ...headers, "Content-Type": "application/json" }, method: "POST",
          body: JSON.stringify({ revision, layout: snapshot }), signal: AbortSignal.timeout(8000),
        }).catch(() => null);
        if (response?.status === 400) {
          show("This Agents layout couldn’t be synced. It is too large or contains invalid entries.");
          return revision; // Definitely not saved: a corrected edit can retry.
        }
        if (response?.ok) {
          const data = await response.json().catch(() => null);
          if (typeof data?.revision === "string") {
            show("");
            return data.revision;
          }
        }
        if (response?.status === 412) show("Your Agents layout changed in another browser. Reopen Agents to load it before editing again.");
        else if (response?.status === 409 || response?.status === 401) show(signedOut);
        else show("Couldn’t confirm the Agents layout was saved. Reopen Agents before editing again.");
        return null;
      });
      saves.set(session, state);
    },
  };
}
