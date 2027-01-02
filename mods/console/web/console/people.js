import { $, el, icon } from "../shared/dom.js";

const personID = person => "person:" + person.id;
const field = (label, input) => el("label", { class: "field left" }, el("span", {}, label), input);
const input = attrs => el("input", { class: "input", ...attrs });
const note = text => el("p", { class: "dialog-text" }, text);
const chip = text => el("span", { class: "chip" }, text);
const link = (text, onclick, extra = "") => el("button", { type: "button", class: `link-btn ${extra}`, onclick }, text);
const action = (symbol, tip, name, onclick, extra = "") => el("button", {
  type: "button", class: "icon-btn " + extra, "data-tip": tip, title: tip,
  "aria-label": `${tip} ${name}`, onclick,
}, icon(symbol));

function avatar(person) {
  const initials = person.name.trim().split(/\s+/).slice(0, 2).map(word => [...word][0]).join("").toUpperCase();
  return el("span", { class: "avatar", "aria-hidden": "true" }, initials);
}

async function list(ctx, method, size) {
  const rows = [];
  if (!ctx.has(method)) return rows;
  const args = method === "people.list" ? { limit: size } : {};
  while (!ctx.signal.aborted) {
    const page = await ctx.invoke(method, args) ?? [];
    rows.push(...page);
    if (page.length < size) break;
    args.after = page.at(-1).id;
  }
  return rows;
}

export async function mount(ctx) {
  const { root, signal } = ctx;
  const me = ctx.session.credential.identity_id;
  const owner = ctx.session.credential.owner === true;
  const invite = root.querySelector("#invite-people"), invites = root.querySelector("#person-invites");
  invite.hidden = !owner || !ctx.has("auth.invite");
  const [people, groups, agents] = await Promise.all([
    list(ctx, "people.list", 100), list(ctx, "groups.list", 16), list(ctx, "agents.list", 100),
  ]);
  if (signal.aborted) return;

  const rows = root.querySelector("#people-rows"), groupRows = root.querySelector("#groups-rows");
  const create = root.querySelector("#new-group");
  const heading = root.querySelector("h1");
  heading.tabIndex = -1;
  if (ctx.has("people.create")) {
    invite.after(el("button", { type: "button", class: invite.hidden ? "btn primary sm" : "btn outline sm",
      onclick: () => profile() }, icon("plus"), "Add a Person"));
  }
  const status = el("p", { class: "notice quiet", role: "status", hidden: "" });
  root.querySelector(".page-head").after(status);
  if (!invite.hidden) invite.addEventListener("click", invitePerson, { signal });
  create.hidden = !ctx.has("groups.create");
  create.addEventListener("click", () => groupDialog(), { signal });

  const dialog = $("dialog"), body = $("dialog-body"), close = $("dialog-close");
  let busy = false, pressedOnBackdrop = false;
  dialog.addEventListener("cancel", event => { if (busy) event.preventDefault(); }, { signal });
  dialog.addEventListener("pointerdown", event => { pressedOnBackdrop = event.target === dialog; }, { signal });
  dialog.addEventListener("click", event => {
    if (!busy && pressedOnBackdrop && event.target === dialog) dialog.close();
    pressedOnBackdrop = false;
  }, { signal });
  signal.addEventListener("abort", () => {
    dialog.close();
    close.disabled = false;
    body.replaceChildren();
    rows.replaceChildren();
    groupRows.replaceChildren();
    invites.replaceChildren();
    invites.hidden = true;
  }, { once: true });

  function open(title, content, submit, save, destructive = false) {
    const opener = document.activeElement;
    const row = opener.closest("tr")?.dataset.row;
    const tip = opener.dataset.tip;
    $("dialog-title").textContent = title;
    const error = el("div", { class: "notice error", role: "alert", hidden: "" });
    const cancel = el("button", { type: "button", class: "btn outline", onclick: () => dialog.close() }, submit ? "Cancel" : "Done");
    const form = el("form", { class: "form people-form" }, content, error,
      el("div", { class: "actions" }, cancel, submit && el("button", {
        type: "submit", class: destructive ? "btn destructive" : "btn primary",
      }, submit)));
    form.onsubmit = async event => {
      event.preventDefault();
      if (busy || !save || signal.aborted) return;
      error.hidden = true;
      form.inert = close.disabled = busy = true;
      try {
        await save();
        if (!signal.aborted) {
          dialog.close();
          if (!opener.isConnected) {
            const restored = row && root.querySelector(`tr[data-row="${CSS.escape(row)}"]`);
            const next = restored && tip && restored.querySelector(`button[data-tip="${CSS.escape(tip)}"]`);
            (next || heading).focus();
          }
        }
      } catch (err) {
        if (signal.aborted) return;
        error.textContent = err.message;
        error.hidden = false;
      } finally {
        if (!signal.aborted) {
          form.inert = close.disabled = busy = false;
          if (dialog.open) event.submitter?.focus();
        }
      }
    };
    pressedOnBackdrop = false;
    body.replaceChildren(form);
    dialog.showModal();
  }

  function copy(id, name) {
    return action("copy", "Copy ID", "for " + name, async event => {
      const button = event.currentTarget;
      try {
        await navigator.clipboard.writeText(id);
        button.replaceChildren(icon("check"));
        button.title = button.dataset.tip = "Copied";
      } catch {
        if (!signal.aborted) open("Copy ID for " + name, input({ value: id, readonly: "", onfocus: e => e.target.select() }));
      }
    });
  }

  function message(to, name) {
    return ctx.has("messages.send") && action("message", "Message", name, () => {
      const text = el("textarea", { class: "input", rows: 5, required: "", autofocus: "", maxlength: 8192 });
      open("Message " + name, field("Message", text), "Send", () => ctx.invoke("messages.send", { to, body: text.value }));
    });
  }

  function invitePerson() {
    const email = input({ type: "email", required: "", maxlength: 254, autofocus: "", autocomplete: "off" });
    const signIn = window.location.origin + "/console/";
    open("Invite a Person", [
      note("They can join the org by signing in with this email address. Inviting again renews a pending invitation."),
      field("Email", email),
      note("No email is sent. Share this sign-in link with them after inviting them."),
      field("Sign-in link", input({ value: signIn, readonly: "", onfocus: e => e.target.select() })),
    ], "Invite", async () => {
      const result = await ctx.invoke("auth.invite", { email: email.value.trim() });
      refreshInvites("Invitation saved. Share the sign-in link: " + (result?.sign_in_url || signIn));
    });
  }

  function cancelInvite(email) {
    open("Cancel invitation?", el("p", { class: "dialog-text cancel-invite" },
      `This cancels the pending invitation for ${email}. It does not remove an existing member.`),
      "Cancel Invitation", async () => {
        const canceled = await ctx.invoke("auth.cancelInvite", { email });
        refreshInvites(canceled === false ? "That invitation is no longer pending." : "Invitation canceled.");
      }, true);
  }

  function invitationTable(entries) {
    return el("div", { class: "panel" }, el("table", {},
      el("thead", {}, el("tr", {}, el("th", {}, "Email"), el("th", {}, "Expires"),
        el("th", {}, el("span", { class: "sr-only" }, "Actions")))),
      el("tbody", {}, entries.map(({ email, expires_at }) => el("tr", {},
        el("td", {}, email), el("td", { class: "muted" }, el("time", { datetime: expires_at }, new Date(expires_at).toLocaleString())),
        el("td", { class: "num acts" }, ctx.has("auth.cancelInvite") &&
          action("x", "Cancel invitation for", email, () => cancelInvite(email), "danger")))))));
  }

  async function refreshInvites(message = "") {
    if (!owner || signal.aborted) return;
    status.textContent = message;
    status.hidden = !message;
    if (!ctx.has("auth.invitations")) return;
    const content = el("div", {}, note("Loading invitations…"));
    invites.replaceChildren(el("div", { class: "heading" }, el("h2", {}, "Pending Invitations"),
      link("Refresh", () => refreshInvites())), content);
    invites.hidden = false;
    // Each request owns its container: a slow response cannot overwrite a later refresh.
    try {
      const entries = await ctx.invoke("auth.invitations", {});
      if (!signal.aborted) content.replaceChildren(entries.length ? invitationTable(entries) : note("No pending invitations."));
    } catch {
      if (!signal.aborted) content.replaceChildren(el("p", { role: "alert", class: "notice error" }, "Could not load invitations. Try refreshing."));
    }
  }

  function profile(person) {
    const name = input({ required: "", maxlength: 256, value: person?.name ?? "" });
    const email = input({ type: "email", maxlength: 254, value: person?.email ?? "" });
    open(person ? "Edit Person" : "Add a Person", [
      !person && note("Creates a directory profile. This does not send an invitation or grant sign-in access."),
      field("Name", name), field("Email", email),
    ], person ? "Save" : "Add Person", async () => {
      const values = { name: name.value.trim(), email: email.value.trim() };
      if (person) {
        if (values.name === person.name) delete values.name;
        if (values.email === (person.email ?? "")) delete values.email;
        if (!Object.keys(values).length) return;
        people[people.indexOf(person)] = await ctx.invoke("people.update", { id: person.id, ...values });
      }
      else people.push(await ctx.invoke("people.create", values));
      draw();
    });
  }

  function removePerson(person) {
    open(`Delete ${person.name}’s Profile?`, [
      note("If this profile is linked to an account, deleting it blocks both existing sessions and future sign-ins."),
      note("This does not remove the account or its group memberships."),
    ], "Delete Profile", async () => {
      await ctx.invoke("people.delete", { id: person.id });
      people.splice(people.indexOf(person), 1);
      draw();
    }, true);
  }

  const directory = new Map();
  const memberName = id => directory.get(id)?.name || id;
  const ownedAgents = new Map();
  for (const agent of agents) {
    if (!ownedAgents.has(agent.person_id)) ownedAgents.set(agent.person_id, []);
    ownedAgents.get(agent.person_id).push(agent);
  }

  function personRow(person) {
    const id = personID(person), self = id === me;
    const roster = ownedAgents.get(id) || [];
    // The session vouches for our role only; a directory profile may not even have a login.
    const role = self ? (owner ? "Owner" : "Member") : null;
    return el("tr", { "data-row": id },
      el("td", {}, el("div", { class: "person-cell" }, avatar(person), el("div", { class: "person-text" },
        el("div", { class: "person-line" }, el("span", { class: "clip", title: person.name }, person.name), self && chip("You")),
        person.email && el("div", { class: "person-email clip", title: person.email }, person.email)))),
      el("td", { class: "person-id" }, el("div", { class: "clip", title: id }, el("code", {}, id))),
      el("td", { class: "person-agents" }, roster.length ? el("a", {
        href: "#agents?" + new URLSearchParams({ owner: id }), class: "link-btn",
        "aria-label": `Show ${roster.length} ${roster.length === 1 ? "agent" : "agents"} for ${person.name}`,
      }, `${roster.length} Agent${roster.length === 1 ? "" : "s"}`)
        : el("span", { class: "faint" }, ctx.has("agents.list") ? "0 Agents" : "—")),
      el("td", { class: "muted" }, role || [el("span", { "aria-hidden": "true" }, "—"),
        el("span", { class: "sr-only" }, "Role unavailable")]),
      el("td", { class: "num acts" }, !self && message(id, person.name), copy(id, person.name),
        ctx.has("people.update") && action("pencil", "Edit", person.name, () => profile(person)),
        !self && ctx.has("people.delete") && action("trash", "Delete Profile", "for " + person.name, () => removePerson(person), "danger")));
  }

  function groupRow(group) {
    const owner = group.owner === me;
    const edit = owner && (ctx.has("groups.add") || ctx.has("groups.remove"));
    const remove = () => open(`Delete ${group.name}?`, note("Its members stay in the org."), "Delete", async () => {
      await ctx.invoke("groups.delete", { id: group.id });
      groups.splice(groups.indexOf(group), 1);
      draw();
    }, true);
    return el("tr", { "data-row": "group:" + group.id },
      el("td", {}, link(el("code", {}, group.name), () => groupDialog(group, true), "group-name")),
      el("td", { class: "muted" }, group.members.map(id => memberName(id) + (id === group.owner ? " (owner)" : "")).join(", ")),
      el("td", { class: "num acts" }, group.members.length <= 16 && message("group:" + group.id, group.name),
        edit && action("pencil", "Edit", group.name, () => groupDialog(group)),
        owner && ctx.has("groups.delete") && action("trash", "Delete", group.name, remove, "danger")));
  }

  function groupDialog(group, readOnly = false) {
    const owner = group?.owner ?? me;
    const chosen = new Set(group?.members ?? [me]);
    const original = new Set(chosen);
    const canAdd = !readOnly && (!group || ctx.has("groups.add"));
    const full = () => chosen.size >= 256;
    const name = input({ required: "", placeholder: "frontend", maxlength: 128 });
    const members = el("ul", { class: "group-members" });
    const pick = el("select", { "aria-label": "Add a Member" });
    const search = input({ type: "search", placeholder: "Search by name or paste a member ID", "aria-label": "Search members" });
    function matchingMembers(identity) {
      const query = identity.toLowerCase();
      const matches = [...directory].filter(([id, entry]) => !chosen.has(id) && `${entry.name} ${entry.detail || ""} ${id}`.toLowerCase().includes(query));
      // Machines and keys need not appear in the person or agent directory.
      if (!directory.has(identity) && !chosen.has(identity) && /^(person|machine|agent|key):[A-Za-z0-9_][A-Za-z0-9_.-]{0,127}$/.test(identity)) {
        matches.push([identity, { name: "Add by ID" }]);
      }
      return matches;
    }
    function options() {
      const matches = matchingMembers(search.value.trim());
      pick.replaceChildren(el("option", { value: "" }, matches.length ? "Add a Member" : "No matching members"),
        ...matches.map(([id, entry]) => el("option", { value: id }, `${entry.name} · ${entry.detail || id}`)));
      pick.disabled = !matches.length || full();
    }
    function render() {
      members.replaceChildren(...[...chosen].map(id => {
        const entry = directory.get(id);
        const remove = () => { chosen.delete(id); render(); };
        return el("li", {}, entry?.person ? avatar(entry.person) : icon(id.startsWith("agent:") ? "bot" : "user"),
          el("span", { class: "clip", title: id }, memberName(id)), id === owner && chip("Owner"),
          !readOnly && id !== owner && (!original.has(id) || ctx.has("groups.remove")) && action("x", "Take Out", memberName(id), remove, "sm"));
      }));
      options();
    }
    function stage(id) {
      if (!canAdd || !id || full() || chosen.has(id)) return;
      chosen.add(id);
      search.value = "";
      render();
    }
    pick.onchange = () => stage(pick.value);
    search.oninput = options;
    search.onkeydown = event => {
      if (event.key !== "Enter") return;
      event.preventDefault(); // Only Create/Save commits the draft.
      if (event.isComposing || event.keyCode === 229) return;
      const identity = search.value.trim();
      if (!identity || chosen.has(identity)) return;
      const matches = matchingMembers(identity);
      if (matches.length === 1) stage(matches[0][0]);
    };
    render();
    open(readOnly ? group.name : group ? "Edit " + group.name : "New Group", [
      !group && field("Name", name), readOnly && field("Group ID", input({ readonly: "", value: "group:" + group.id })),
      el("div", { class: "field left" }, el("span", {}, "Members"), members, canAdd && search,
        canAdd && el("div", { class: "select" }, pick, icon("down"))),
    ], readOnly ? null : group ? "Save" : "Create", readOnly ? null : async () => {
      if (!group) {
        groups.push(await ctx.invoke("groups.create", { name: name.value.trim(), members: [...chosen] }));
        draw();
        return;
      }
      // Apply only this edit's delta. Each call commits independently, so retain
      // the confirmed roster even if a later change fails and needs a retry.
      const changes = [
        ...[...original].filter(id => !chosen.has(id)).map(id => ["groups.remove", id]),
        ...[...chosen].filter(id => !original.has(id)).map(id => ["groups.add", id]),
      ];
      try {
        for (const [method, member] of changes) {
          if (signal.aborted) return;
          const updated = await ctx.invoke(method, { id: group.id, member });
          Object.assign(group, updated);
          if (method === "groups.remove") original.delete(member);
          else original.add(member);
        }
      } finally {
        draw();
      }
    });
  }

  function draw() {
    if (signal.aborted) return;
    directory.clear();
    for (const person of people) directory.set(personID(person), { name: person.name, detail: person.email, person });
    for (const agent of agents) directory.set(agent.id, { name: agent.name || agent.kind, detail: agent.machine_id });
    rows.replaceChildren(...people.map(personRow));
    if (!people.length) rows.append(el("tr", {}, el("td", { colspan: 5, class: "muted" },
      ctx.has("people.list") ? "No people in the directory." : "The directory is unavailable.")));
    root.querySelector("#groups").hidden = !groups.length;
    groupRows.replaceChildren(...groups.map(groupRow));
    ctx.count(ctx.page, people.length);
  }
  draw();
  refreshInvites();
}
