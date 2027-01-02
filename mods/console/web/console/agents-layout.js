// An Agents remount waits for this session's writes and can report a late failure.
const saves = new WeakMap();
const dirty = new Set();
// Leave headroom for the revision/change envelope within the auth body limit.
const layoutBudget = (128 << 10) - 256;
const layoutBytes = layout => new TextEncoder().encode(JSON.stringify(layout)).length;
const compactNotice = "This Agents layout is large. Group membership, pins and folding are saved, but custom positions of unpinned machine cards only apply in this view.";

function warnBeforeUnload(event) {
  event.preventDefault();
  event.returnValue = true;
}

function markDirty(key, pending) {
  if (pending) dirty.add(key);
  else dirty.delete(key);
  if (dirty.size) window.addEventListener("beforeunload", warnBeforeUnload);
  else window.removeEventListener("beforeunload", warnBeforeUnload);
}

function readSaved(key, inTab = false) {
  try { return JSON.parse((inTab ? sessionStorage : localStorage).getItem(key)); } catch { return null; }
}

function change(layout) {
  let compacted = false;
  if (layoutBytes(layout) > layoutBudget) {
    // The roster appends implicit machine IDs to its draw order. Do not let
    // that unbounded array prevent saving a small number of preferences.
    const placed = new Set([...layout.pinned, ...layout.groups.map(group => group.id)]);
    const order = layout.order.filter(id => placed.has(id));
    compacted = order.length < layout.order.length;
    layout = { ...layout, order };
  }
  return { change: crypto.randomUUID(), layout: structuredClone(layout), compacted };
}

export async function loadAgentsLayout(ctx, key, notify) {
  const { session, signal } = ctx;
  const localOnly = () => ({ layout: readSaved(key), save(layout) {
    try { localStorage.setItem(key, JSON.stringify(layout)); } catch { /* In-memory layout still works. */ }
  } });
  const id = session.credential?.id;
  if (!id) return localOnly();
  const path = "/auth/agents-layout";
  const options = { mode: "same-origin", credentials: "same-origin", cache: "no-store", redirect: "error" };
  const headers = { "X-Console-Session": id };
  async function request(init, parent) {
    const controller = new AbortController();
    const abort = () => controller.abort();
    const timer = setTimeout(abort, 8000);
    parent?.addEventListener("abort", abort, { once: true });
    if (parent?.aborted) abort();
    try {
      const response = await fetch(path, { ...options, ...init, signal: controller.signal });
      const data = response.ok ? await response.json().catch(() => null) : null;
      return { status: response.status, data };
    } catch { return {}; }
    finally {
      clearTimeout(timer);
      parent?.removeEventListener("abort", abort);
    }
  }
  const signedOut = "Your sign-in changed. Reload the console before arranging Agents.";
  let unavailable = "Couldn’t load the saved Agents layout. Reopen Agents to enable arrangement controls.";
  let initial;
  const previous = saves.get(session);
  await previous?.writing;
  signal.throwIfAborted();
  const loaded = await request({ headers }, signal);
  signal.throwIfAborted();
  if (loaded.status === 404) return localOnly();
  initial = loaded.data;
  if (loaded.status === 409 || loaded.status === 401) unavailable = signedOut;
  if (previous?.deferred) {
    const { message, failed } = previous.deferred;
    notify(failed ? "An Agents layout change from your previous visit may not have been saved." : message);
    previous.deferred = null;
  }
  if (typeof initial?.revision !== "string") {
    notify(unavailable, true);
    return { layout: null };
  }

  // Pending edits survive reload in this tab, without sharing an outbox with
  // stale tabs. Replay the exact in-flight write before submitting newer edits.
  const journal = key + ":pending";
  const saved = readSaved(journal, true);
  const isChange = value => typeof value?.change === "string" && !!value.layout;
  const recover = typeof saved?.revision === "string" &&
    (isChange(saved.sent) || isChange(saved.next)) && (!saved.sent || isChange(saved.sent)) && (!saved.next || isChange(saved.next));
  const state = {
    revision: recover ? saved.revision : initial.revision,
    sent: recover ? saved.sent : null, next: recover ? saved.next : null,
    blocked: false, conflict: false, writing: null, deferred: null,
  };
  let recovering = recover;
  function remember() {
    const { revision, sent, next } = state;
    markDirty(journal, !!(sent || next) && !state.blocked);
    try {
      if (sent || next) sessionStorage.setItem(journal, JSON.stringify({ revision, sent, next }));
      else sessionStorage.removeItem(journal);
    } catch { /* Sync still works without browser storage, but not recovery on reload. */ }
  }
  function show(message, failed = false) {
    if (signal.aborted || recovering) state.deferred = message ? { message, failed } : null;
    else notify(message, state.blocked);
  }
  async function drain() {
    while (state.sent || state.next) {
      if (!state.sent) {
        state.sent = state.next;
        state.next = null;
        remember();
      }
      const { change, layout, compacted } = state.sent;
      const response = await request({
        headers: { ...headers, "Content-Type": "application/json" }, method: "POST",
        body: JSON.stringify({ revision: state.revision, change, layout }),
      });
      const result = response.data;
      if (typeof result?.revision === "string" || response?.status === 400) {
        state.sent = null;
        if (result?.revision) state.revision = result.revision;
        remember();
        if (result?.revision) show(compacted ? compactNotice : "");
        else show("This Agents layout couldn’t be synced. It is too large or contains invalid entries.", true);
        continue;
      }
      state.blocked = true;
      state.conflict = response.status === 412;
      if (state.conflict) state.sent = state.next = null;
      remember();
      if (response?.status === 412) show("Your Agents layout changed in another browser. Reopen Agents to load it before editing again.", true);
      else if (response?.status === 409 || response?.status === 401) show(signedOut, true);
      else show("Couldn’t confirm the Agents layout was saved. Reopen Agents before editing again.", true);
      return;
    }
  }
  function start() {
    if (!state.writing) state.writing = drain().finally(() => { state.writing = null; });
    saves.set(session, state);
  }
  if (recover) {
    remember();
    start();
    await state.writing;
    signal.throwIfAborted();
    // Do not show or accept edits against a pending snapshot while its
    // revision is still in dispute. Read the saved layout after replay.
    const refreshed = await request({ headers }, signal);
    signal.throwIfAborted();
    recovering = false;
    if (typeof refreshed.data?.revision !== "string") {
      notify(unavailable, true);
      return { layout: initial.layout };
    }
    initial = refreshed.data;
    state.revision = initial.revision;
    if (state.conflict) {
      state.blocked = false;
      notify("A pending Agents layout edit was not saved. The newer layout is shown.");
    } else notify(state.deferred?.message ?? "", state.blocked);
    state.deferred = null;
  }
  return { layout: initial.layout ?? readSaved(key), save(layout) {
    if (state.blocked) return;
    state.next = change(layout);
    remember();
    start();
  } };
}
