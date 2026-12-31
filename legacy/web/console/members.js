// Everyone and everything in the org that a person can name: people, groups, hires, and agents, in one list.

import { icon } from "../shared/dom.js";
import { hireOf } from "./agents/roster.js";
import { kindMark } from "./components/agent-mark.js";
import { personAvatar } from "./components/avatar.js";
import { state } from "./session.js";

const personMember = (person) => ({ id: person.id, name: person.name, picture: () => personAvatar(person, "sm") });
const groupMember = (group) => ({ id: group.id, name: group.name, group: true, picture: () => icon("users") });
function agentMember(agent) {
  const [machine, session] = agent.id.split("/"), hire = hireOf(agent.id);
  return { id: agent.id, name: hire || (agent.name || session) + " on " + machine, hire: !!hire, offline: agent.status === "offline", picture: () => kindMark(agent.kind) };
}

// members lists them all; an agent's subagents are its own business.
export function members() {
  const agents = state.agents.filter((agent) => agent.role === "main").map(agentMember);
  return [...state.people.map(personMember), ...state.groups.map(groupMember),
    ...agents.filter(({ hire }) => hire), ...agents.filter(({ hire }) => !hire)];
}
