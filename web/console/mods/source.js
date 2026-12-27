// A mod's source, and what each deploy changed.

import { copyText } from "../../shared/copy.js";
import { el, icon } from "../../shared/dom.js";
import { button } from "../components/controls.js";
import { dropdown } from "../components/select.js";
import { dayTime, plural } from "../format.js";
import { diffView } from "./diff.js";

// Show numbered text immediately. Only a source view loads Pierre, and a late worker
// can only color the rows it was started for, never a different deploy.
function sourceView(src) {
  const lines = src.replace(/\r?\n$/, "").split(/\r?\n/);
  const rows = lines.map((line) => el("div", { class: "source-line" }, el("span", {}, line)));
  const code = el("div", { class: "source-code", tabindex: "0", role: "region", "aria-label": "TypeScript source" }, rows);
  let worker;
  try {
    worker = new Worker("/console/mods/mod-highlight.js");
  } catch {
    return code;
  }
  worker.onmessage = ({ data }) => {
    if (!code.isConnected) return;
    rows.forEach((row, i) => {
      const tokens = data[i];
      if (!tokens || tokens.map((t) => t.content).join("") !== lines[i]) return;
      const fragment = document.createDocumentFragment();
      for (const token of tokens) {
        const span = el("span", {}, token.content);
        span.style.color = token.color;
        fragment.append(span);
      }
      row.firstChild.replaceChildren(fragment);
    });
  };
  worker.postMessage(lines.join("\n"));
  return code;
}

// Deploys have a source but no filesystem path. Browse each snapshot or compare
// it with its predecessor without building a diff for every deploy on page load.
export function modSource(mod) {
  const versions = mod.versions?.length ? mod.versions : [mod];
  const select = el("select", { "aria-label": "Deployment history", onchange: () => draw() }, versions.map((v, i) =>
    el("option", { value: i }, (i ? "" : "Current · ") + dayTime(v.deployed) + " · " + v.author)));
  const picker = dropdown(select);
  const changes = button("outline sm", "", () => draw(!comparing));
  const body = el("div", {});
  const tools = el("div", { class: "source-tools" });
  let comparing = false;
  function draw(compare = false) {
    const i = select.selectedIndex, older = versions[i + 1];
    const src = i ? versions[i].source : mod.source;
    comparing = compare && !!older;
    changes.hidden = !older;
    changes.textContent = comparing ? "Show source" : "Changes";
    changes.title = comparing ? "Show full source" : "Compare with previous deploy";
    if (comparing) {
      const diff = diffView(older.source, src);
      tools.replaceChildren(el("span", { class: "add" }, "+" + diff.added), el("span", { class: "del" }, "−" + diff.removed));
      body.replaceChildren(diff.node);
    } else if (src) {
      const code = sourceView(src);
      const copy = button("outline sm", [icon("copy"), "Copy"], () => copyText(src, code, (done) => {
        copy.replaceChildren(icon(done ? "check" : "copy"), done ? "Copied" : "Copy");
      }));
      tools.replaceChildren(el("span", { class: "muted" }, plural(code.childElementCount, "line")), copy);
      body.replaceChildren(code);
    } else {
      tools.replaceChildren();
      body.replaceChildren(el("p", { class: "empty" }, "No source available for this deploy."));
    }
  }
  draw();
  return el("div", { class: "section panel mod-source" },
    el("div", { class: "source-bar" }, el("h2", {}, icon("file"), "TypeScript"),
      versions.length > 1 ? el("div", { class: "source-nav" }, picker, changes) : null, tools), body);
}
