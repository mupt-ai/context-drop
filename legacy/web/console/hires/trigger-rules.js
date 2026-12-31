// Configure and enable a trigger in one save, so it never briefly receives every event.
import { el, icon } from "../../shared/dom.js";
import { api } from "../api.js";
import { actions, button, errorBox, fail, field, showError, submitButton, textInput } from "../components/controls.js";
import { cancelButton, closeDialog, dialogText, openDialog } from "../components/dialog.js";
import { loadHires, sameHire } from "./store.js";

function pick(label, options, value, change) {
  const select = el("select", { "aria-label": label, onchange: () => change(select.value) },
    options.map(([v, words]) => el("option", { value: v }, words)));
  select.value = value;
  return el("div", { class: "select" }, select, icon("down"));
}

export function configureTrigger(hire, key, spec, title) {
  const ext = key.split("/")[0], endpoint = sameHire(hire);
  const revision = hire.trigger_revision, originalLogin = hire.trigger_accounts?.[ext] || "";
  const rules = structuredClone(hire.trigger_rules?.[key] || []);
  let saving = false;
  const enabled = el("input", { type: "checkbox", class: "hire-box" });
  enabled.checked = !!hire.triggers?.[key];
  const login = textInput({ value: originalLogin, placeholder: "Dedicated login", maxlength: 100 });
  const identity = el("div", { class: "trigger-identity" }, field("This Hire’s Account", login),
    dialogText("Use a dedicated login only. This applies to all " + title + " rules for this hire."));
  const list = el("div", { class: "trigger-list" });
  const error = errorBox(), save = submitButton("primary", "Save");
  const add = button("outline sm", "Add Rule", () => {
    rules.push({});
    draw();
  });

  function valueControl(rule, f) {
    const value = rule[f.name];
    const input = (placeholder) => textInput({ value, required: "", maxlength: 256, placeholder,
      "aria-label": f.label, oninput: (e) => rule[f.name] = e.target.value });
    if (f.kind === "work") {
      return pick(f.label, [["self", "Worked on by This Hire"], ["other", "Worked on by Another Hire"]], value, v => rule[f.name] = v);
    }
    if (f.kind === "account") {
      const special = value === "@self" || value === "@other";
      return [pick(f.label, [["user", "Specific User"], ["@self", "This Hire"], ["@other", "Another Hire"]],
        special ? value : "user", v => { rule[f.name] = v === "user" ? "" : v; draw(); }),
        !special && input("Login without @")];
    }
    return input(({ repository: "owner/repo", branch: "main", number: "123", label: "Bug" })[f.name] || f.label);
  }

  function draw() {
    save.disabled = saving || rules.some(rule => !Object.keys(rule).length);
    add.disabled = rules.length >= 16;
    identity.hidden = !login.value && !rules.some(rule => Object.values(rule).includes("@self"));
    list.replaceChildren(...rules.map((rule, i) => {
      const remaining = spec.fields.filter(f => !Object.hasOwn(rule, f.name));
      const remove = button("outline sm", "Remove Rule", () => { rules.splice(i, 1); draw(); });
      return el("section", { class: "trigger-rule" },
        el("div", { class: "trigger-line" }, el("strong", {}, (i ? "Or Rule " : "Rule ") + (i + 1)), remove),
        spec.fields.filter(f => Object.hasOwn(rule, f.name)).map(f =>
          el("div", { class: "trigger-condition" },
            el("div", { class: "trigger-line" }, f.label,
              button("outline sm", "Remove", () => { delete rule[f.name]; draw(); }, { "aria-label": "Remove " + f.label })),
            valueControl(rule, f))),
        remaining.length > 0 && pick("Add Condition", [["", "Add Condition…"], ...remaining.map(f => [f.name, f.label])], "", name => {
          if (!name) return;
          rule[name] = remaining.find(f => f.name === name).kind === "work" ? "self" : "";
          draw();
        }));
    }));
    if (!rules.length) list.append(dialogText("All matching events in accessible repositories will reach this hire when enabled."));
  }

  async function submit(e) {
    e.preventDefault();
    if (save.disabled) return;
    const body = { trigger_revision: revision, trigger_changes: { [key]: enabled.checked }, trigger_rules: { [key]: rules } };
    if (login.value.trim() !== originalLogin) body.trigger_accounts = { [ext]: login.value.trim() };
    saving = true;
    save.disabled = true;
    try {
      await api("PUT", endpoint, body);
      if (save.isConnected) closeDialog();
      await loadHires();
    } catch (err) {
      saving = false;
      draw();
      if (error.isConnected && error.closest("dialog[open]")) showError(error, err.message);
      else fail("Couldn’t save " + spec.label + ". " + err.message);
      if (err.status === 409) await loadHires();
    }
  }

  draw();
  openDialog(spec.label, "The hire must have access to the repository and the required read tool.",
    el("form", { class: "form", onsubmit: submit },
      el("label", { class: "hire-check" }, enabled, "Enabled"),
      dialogText("Match every condition in any one rule. Recorded work includes watches, comments and changes made through " + title + " tools."),
      list, add, identity, error, actions(cancelButton(), save)));
}
