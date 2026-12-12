function el(tag, props, ...children) {
  const node = document.createElement(tag);
  for (const [key, value] of Object.entries(props)) {
    if (key.startsWith("on")) node.addEventListener(key.slice(2), value);
    else if (value !== false && value != null) node.setAttribute(key, value);
  }
  node.append(...children.flat().filter((v) => v != null && v !== false));
  return node;
}
const div = (name, ...children) => el("div", { class: name }, ...children);
const link = (href, text, style = "inline") =>
  el("a", { href, class: style }, text);
const external = (href, text) =>
  el(
    "a",
    { href, class: "button", target: "_blank", rel: "noopener noreferrer" },
    text + " ↗",
  );
const button = (label, onclick, style = "button") =>
  el("button", { type: "button", class: style, onclick }, label);
const label = (title, input, detail) =>
  el("label", { class: "field" }, title, input, detail && p(detail));
const p = (...text) => el("p", {}, ...text);
const h = (title, detail) =>
  div("heading", el("h1", {}, title), detail && p(detail));
const section = (title, ...children) =>
  el("section", {}, el("h2", {}, title), ...children);
const pick = (items) =>
  el(
    "select",
    {},
    items.map(([value, title]) => el("option", { value }, title)),
  );
const row = (...items) => div("row", ...items);
const notice = (text = "") =>
  el("div", { role: "status", class: "message" }, text);
const addr = (a) => "agents/" + encodeURIComponent(a.name);
const identify = (a) =>
  div(
    "identity",
    div("avatar a" + (a.name.charCodeAt(0) % 4)),
    div(
      "text",
      el("strong", {}, a.name),
      p(a.personal ? "Personal agent" : "Team agent"),
    ),
  );
function task(text, run, primary = true) {
  const status = notice();
  const go = button(
    text,
    async () => {
      go.disabled = true;
      status.textContent = "Working…";
      try {
        status.replaceChildren((await run()) || "Saved.");
      } catch (e) {
        status.textContent = e.message;
      } finally {
        go.disabled = false;
      }
    },
    primary ? "button go" : "button",
  );
  return div("task", go, status);
}
export {
  el,
  div,
  link,
  external,
  button,
  label,
  p,
  h,
  section,
  pick,
  row,
  notice,
  addr,
  identify,
  task,
};
