const $ = selector => document.querySelector(selector);
const login = $("#login"), status = $("#status"), modal = $("dialog"), draft = $("textarea");
const filter = $("#filter");
const send = $("#compose footer button:last-child"), feedback = $("#compose [role=status]");
let key, cards = [], target, refreshed = 0, loading = false, sending = false;

function element(tag, text) {
  const node = document.createElement(tag);
  node.textContent = text;
  return node;
}

async function request(body) {
  const res = await fetch("/board", {
    method: body ? "POST" : "GET", body: JSON.stringify(body),
    headers: { Authorization: "Bearer " + key, "Content-Type": "application/json" },
    signal: AbortSignal.timeout(35000), redirect: "error",
  });
  if (!res.ok) throw res.status;
  return res.json();
}

function valid() {
  return navigator.onLine && refreshed && Date.now() - refreshed < 30000;
}

function current() {
  return valid() && cards.some(c => c.writable && c.name === target?.name && c.id === target.id && c.started === target.started);
}

function controls() {
  send.disabled = sending || !current() || !draft.value.trim();
  $("#compose footer button").disabled = sending;
  $("#warning").hidden = !modal.open || Boolean(current());
}

function render() {
  const lanes = ["Needs review", "Working", "Idle", "Unavailable"].map(title => {
    const section = element("section", "");
    section.append(element("h2", title));
    return section;
  });
  filter.hidden = !cards.some(c => c.pinned);
  const visible = filter.hidden || filter.value === "all" ? cards : cards.filter(c => c.pinned);
  lanes[0].className = "review";
  for (const card of visible.sort((a, b) => Number(b.pinned) - Number(a.pinned) || Date.parse(b.active) - Date.parse(a.active))) {
    const { status, name, title, pr } = card;
    const lane = status === "blocked" || pr?.review ? 0 :
      status === "working" ? 1 : status === "idle" ? 2 : 3;
    const article = element("article", "");
    article.append(element("h3", title), element("code", name));
    if (pr) {
      const link = element("a", "#" + pr.number + " · " + pr.state.toLowerCase() + " · " + pr.checks + " ↗");
      link.href = pr.url;
      link.target = "_blank";
      link.rel = "noopener";
      article.append(link);
    }
    const row = element("footer", "");
    const button = element("button", "Message");
    button.disabled = !valid() || !card.writable;
    button.onclick = () => {
      target = card;
      $("#compose code").textContent = name;
      feedback.textContent = "";
      draft.value = "";
      modal.showModal();
      controls();
      draft.focus();
    };
    row.append(element("span", status), button);
    article.append(row);
    lanes[lane].append(article);
  }
  for (const lane of lanes) lane.firstChild.append(element("b", lane.childElementCount - 1));
  $("main").replaceChildren(...lanes.filter(lane => lane.childElementCount > 1));
  controls();
}

async function refresh() {
  if (!key || loading || document.hidden || sending) return;
  loading = true;
  login.querySelector("button").disabled = true;
  try {
    const data = await request();
    cards = data.cards;
    refreshed = Date.now();
    login.hidden = true;
    $("#exit").hidden = false;
    status.textContent = cards.length ? "Updated " + new Date().toLocaleTimeString() + " · Refreshes every 15s" : "No matching agents for this key.";
  } catch (error) {
    refreshed = 0;
    if (!login.hidden || [401, 403].includes(error)) {
      cards = [];
      key = "";
      modal.close();
      draft.value = "";
      login.hidden = false;
      $("#exit").hidden = true;
      status.textContent = "Could not connect. Check your personal key and network.";
    } else status.textContent = "Refresh failed · Sending paused";
  } finally {
    loading = false;
    login.querySelector("button").disabled = false;
    render();
  }
}

filter.onchange = render;
login.onsubmit = event => {
  event.preventDefault();
  if (loading || !$("#key").value.trim()) return;
  key = $("#key").value.trim();
  $("#key").value = "";
  status.textContent = "Connecting…";
  refresh();
};
$("#exit").onclick = () => location.reload();
$("#compose footer button").onclick = () => modal.close();
modal.oncancel = event => { if (sending) event.preventDefault(); };
draft.oninput = controls;
$("#compose").onsubmit = async event => {
  event.preventDefault();
  if (sending || !current() || !draft.value.trim()) return;
  sending = draft.disabled = true;
  controls();
  feedback.textContent = "Sending…";
  try {
    const { id, name, started } = target;
    const result = await request({ id, name, started, text: draft.value });
    if (!result.delivered) throw Error();
    draft.value = "";
    feedback.textContent = "Delivered to " + name;
  } catch (error) {
    feedback.textContent = error === 409 ? "Session changed. Reopen its card." : "Delivery unconfirmed. Check Messages before retrying.";
  } finally {
    sending = draft.disabled = false;
    controls();
  }
};
setInterval(refresh, 15000);
function expire() {
  if (refreshed && !valid()) {
    refreshed = 0;
    status.textContent = "Out of date · Sending paused";
    render();
  }
}
setInterval(expire, 1000);
window.addEventListener("offline", expire);
window.addEventListener("online", refresh);
document.addEventListener("visibilitychange", () => { expire(); refresh(); });
