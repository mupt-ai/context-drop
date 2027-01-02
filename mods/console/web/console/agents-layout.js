// An Agents remount waits for this session's writes and can report a late failure.
const saves = new WeakMap();

function readLocal(key) {
  try { return JSON.parse(localStorage.getItem(key)); } catch { return null; }
}

function change(layout) {
  return { change: crypto.randomUUID(), layout: structuredClone(layout) };
}

export async function loadAgentsLayout(ctx, key, notify) {
  const { session, signal } = ctx;
  const localOnly = () => ({ layout: readLocal(key), save(layout) {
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
  await previous?.writing;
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

  // This browser's latest intent survives a reload/close. Replaying the exact
  // in-flight write first is safe even if its response was lost. A different
  // browser's newer revision still wins; never rebase an old local snapshot.
  const journal = key + ":pending";
  const saved = readLocal(journal);
  const isChange = value => typeof value?.change === "string" && !!value.layout;
  const recover = typeof saved?.owner === "string" && typeof saved.revision === "string" &&
    (isChange(saved.sent) || isChange(saved.next)) && (!saved.sent || isChange(saved.sent)) && (!saved.next || isChange(saved.next));
  const state = {
    owner: crypto.randomUUID(), revision: recover ? saved.revision : initial.revision,
    sent: recover ? saved.sent : null, next: recover ? saved.next : null,
    blocked: false, writing: null, failedAfterLeaving: false,
  };
  function remember(takeOwnership = false) {
    try {
      if (!takeOwnership && readLocal(journal)?.owner !== state.owner) return;
      const { owner, revision, sent, next } = state;
      if (sent || next) localStorage.setItem(journal, JSON.stringify({ owner, revision, sent, next }));
      else localStorage.removeItem(journal);
    } catch { /* Sync still works without browser storage, but not recovery on reload. */ }
  }
  function show(message) {
    if (signal.aborted) state.failedAfterLeaving = !!message;
    else notify(message);
  }
  async function drain() {
    while (state.sent || state.next) {
      if (!state.sent) {
        state.sent = state.next;
        state.next = null;
        remember();
      }
      const response = await fetch(path, {
        ...options, headers: { ...headers, "Content-Type": "application/json" }, method: "POST",
        body: JSON.stringify({ revision: state.revision, ...state.sent }), signal: AbortSignal.timeout(8000),
      }).catch(() => null);
      const result = response?.ok ? await response.json().catch(() => null) : null;
      if (typeof result?.revision === "string" || response?.status === 400) {
        state.sent = null;
        if (result?.revision) state.revision = result.revision;
        remember();
        show(result?.revision ? "" : "This Agents layout couldn’t be synced. It is too large or contains invalid entries.");
        continue;
      }
      state.blocked = true;
      if (response?.status === 412 || response?.status === 409 || response?.status === 401) {
        state.sent = state.next = null;
        remember();
      }
      if (response?.status === 412) show("Your Agents layout changed in another browser. Reopen Agents to load it before editing again.");
      else if (response?.status === 409 || response?.status === 401) show(signedOut);
      else show("Couldn’t confirm the Agents layout was saved. Reopen Agents before editing again.");
      return;
    }
  }
  function start() {
    if (!state.writing) state.writing = drain().finally(() => { state.writing = null; });
    saves.set(session, state);
  }
  const layout = state.next?.layout ?? state.sent?.layout ?? initial.layout ?? readLocal(key);
  if (recover) {
    remember(true);
    start();
  }
  return { layout, save(layout) {
    if (state.blocked) return;
    state.next = change(layout);
    remember(true);
    start();
  } };
}
