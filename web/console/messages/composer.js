// Each thread owns its draft and pending send, including when the reader switches threads.
import { el, icon } from "../../shared/dom.js";
import { errorBox, showError } from "../components/controls.js";

const MAX_FILES = 4;
const MAX_FILE_BYTES = 10 * 1024 * 1024;

const encode = (file) => new Promise((resolve, reject) => {
  const reader = new FileReader();
  reader.onload = () => {
    const url = String(reader.result || "");
    const comma = url.indexOf(",");
    if (comma < 0) return reject(new Error("Could not read " + file.name));
    resolve({ name: file.name, data: url.slice(comma + 1) });
  };
  reader.onerror = () => reject(reader.error || new Error("Could not read " + file.name));
  reader.readAsDataURL(file);
});

export function composer(label, send, { reply, recipient, enqueue } = {}) {
  let files = [], busy = false;
  const error = errorBox(), tray = el("div", { class: "draft-files" });
  const status = el("span", { role: "status", class: "send-status" });
  const input = el("input", { type: "file", multiple: "", hidden: "", onchange: () => { add(input.files); input.value = ""; } });
  const plus = el("button", { type: "button", class: "icon-btn", "aria-label": "Attach files", title: "Attach files", onclick: () => input.click() }, icon("plus"));
  const box = el("textarea", { class: "input growing", rows: 1, placeholder: label, "aria-label": "Message" });
  const go = el("button", { type: "submit", class: "btn primary", "aria-label": "Send", title: "Send (Enter)" }, icon("send-up"));
  if (reply) [box.id, go.id, error.id] = ["chat-reply-text", "chat-reply-send", "chat-reply-error"];
  function fit() {
    box.style.height = "auto";
    box.style.height = Math.min(box.scrollHeight, 180) + "px";
    box.readOnly = plus.disabled = busy;
    if (recipient) recipient.disabled = busy;
    go.disabled = busy || (!box.value.trim() && !files.length);
    tray.replaceChildren(...files.map((file, i) => el("button", { type: "button", class: "msg-chip", disabled: busy ? "" : undefined,
      "aria-label": "Remove " + file.name, onclick: () => { files.splice(i, 1); fit(); } }, icon("file"), el("span", { class: "clip" }, file.name), icon("x"))));
  }
  function add(selected) {
    if (busy) return;
    const next = [...files, ...selected];
    if (next.length > MAX_FILES || next.some((f) => !f.size) || next.reduce((n, f) => n + f.size, 0) > MAX_FILE_BYTES)
      return showError(error, "Choose up to four nonempty files, 10 MB total.");
    error.hidden = true;
    files = next;
    fit();
    box.focus();
  }
  async function submit(e) {
    e.preventDefault();
    if (go.disabled) return;
    error.hidden = true;
    // Snapshot files before clearing. Reading them must not lock the next draft.
    const filesToSend = files;
    if (enqueue && enqueue(box.value, files, recipient?.value, () => Promise.all(filesToSend.map(encode)))) {
      box.value = "";
      files = [];
      fit();
      box.focus();
      return;
    }
    busy = true;
    status.textContent = "Sending…";
    fit();
    try {
      const to = recipient?.value;
      if (recipient && !to) throw new Error("Choose who it is for");
      const body = { text: box.value, files: await Promise.all(files.map(encode)) };
      if (recipient && !form.isConnected) return;
      await send(body, to);
      box.value = "";
      files = [];
      status.textContent = "Sent";
    } catch (err) {
      status.textContent = "";
      showError(error, err.message);
    } finally {
      busy = false;
      fit();
    }
  }
  const form = el("form", { class: "chat-composer", onsubmit: submit }, error, tray, input, plus, box, status, go);
  box.addEventListener("input", () => { status.textContent = ""; fit(); });
  box.addEventListener("keydown", (e) => {
    if (e.key === "Enter" && !e.shiftKey && !e.isComposing) submit(e);
  });
  form.addEventListener("paste", (e) => {
    if (e.clipboardData.files.length) { e.preventDefault(); add(e.clipboardData.files); }
  });
  form.addEventListener("dragover", (e) => { if (e.dataTransfer.types.includes("Files")) e.preventDefault(); });
  form.addEventListener("drop", (e) => {
    if (e.dataTransfer.files.length) { e.preventDefault(); add(e.dataTransfer.files); }
  });
  go.disabled = true;
  return form;
}
