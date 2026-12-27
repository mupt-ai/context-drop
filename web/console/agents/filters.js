// The search box and drop-downs over the Agents page.

import { $, el, icon, sync } from "../../shared/dom.js";
import { kindName, STATUSES, statusOf } from "../components/agent-mark.js";
import { personAvatar } from "../components/avatar.js";
import { dropdown } from "../components/select.js";
import { shortPath } from "../format.js";
import { agentMachine, agentPerson, agentsChanged, listedAgents, personNamed } from "./roster.js";

// Each filter's drop-down, by its ID: what it is called, what it reads of an agent, and how it names that.
const FILTERS = {
  "agents-machine": { title: "Machine", any: "All Machines", valueOf: agentMachine, nameOf: (name) => name },
  "agents-person": { title: "Person", any: "All People", valueOf: agentPerson, nameOf: (id) => personNamed(id).name },
  "agents-harness": { title: "Harness", any: "All Harnesses", valueOf: (agent) => agent.kind, nameOf: kindName },
  "agents-status": { title: "Status", any: "All Statuses", valueOf: statusOf, nameOf: (status) => STATUSES[status] },
};

const query = () => $("agents-search").value.trim().toLowerCase();
const chosen = () => Object.entries(FILTERS).map(([id, { valueOf }]) => ({ value: $(id).value, valueOf })).filter(({ value }) => value);

export const filtering = () => !!query() || chosen().length > 0;

// agentMatches returns the test an agent passes to show.
export function agentMatches() {
  const words = query().split(/\s+/), filters = chosen();
  return (agent) => {
    if (!filters.every(({ value, valueOf }) => valueOf(agent) === value)) return false;
    const person = agentPerson(agent);
    const text = [agent.id, agentMachine(agent), person && personNamed(person).name, agent.kind, kindName(agent.kind), STATUSES[statusOf(agent)],
      agent.cwd, shortPath(agent.cwd), agent.name, agent.agent_type].join(" ").toLowerCase();
    return words.every((word) => text.includes(word));
  };
}

// updateFilters offers what the agents have, keeping each choice even when nothing has it any more.
export function updateFilters(agents) {
  for (const [id, { valueOf, nameOf }] of Object.entries(FILTERS)) {
    const select = $(id), kept = select.value;
    const values = [...new Set([...agents.map(valueOf), kept].filter(Boolean))].sort((a, b) => nameOf(a).localeCompare(nameOf(b)));
    const options = new Map([...select.options].map((option) => [option.value, option]));
    sync(select, [options.get(""), ...values.map((value) => options.get(value) || el("option", { value }, nameOf(value)))]);
    if (select.value !== kept) select.value = kept;
    // With nobody to choose, the people filter stays out of the way.
    select.closest(".agent-filter").hidden = id === "agents-person" && !values.length;
  }
}

export function clearFilters() {
  for (const id of ["agents-search", ...Object.keys(FILTERS)]) $(id).value = "";
}

// showPersonsAgents opens the Agents page on one person's.
export function showPersonsAgents(person) {
  updateFilters(listedAgents()); // the page may not have been drawn yet
  clearFilters();
  $("agents-person").value = person.id;
  location.hash = "#agents";
}

// Each person in the people filter's list shows their photo; "All People" a blank of the same size.
const personLead = (option) => option.value ? personAvatar(personNamed(option.value), "sm") : el("span", { class: "avatar sm blank", "aria-hidden": "true" }, icon("users"));

for (const [id, { title, any }] of Object.entries(FILTERS)) {
  const people = id === "agents-person";
  const select = el("select", { id, "aria-label": title, onchange: () => agentsChanged.send() }, el("option", { value: "" }, any));
  $("agents-filters").append(el("div", { class: "agent-filter", hidden: people ? "" : undefined },
    dropdown(select, "", { search: true, lead: people ? personLead : null })));
}

$("agents-search").addEventListener("input", () => agentsChanged.send());

$("agents-clear").addEventListener("click", () => {
  clearFilters();
  agentsChanged.send();
  if (!$("agents-filters").hidden) $("agents-search").focus();
  else $("v-agents").querySelector(".add-machine").focus();
});
