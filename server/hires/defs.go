package hires

import (
	"cmp"
	"context"
	"encoding/json"
	"slices"
	"strings"

	"contextdrop.dev/context-drop/core/hireapi"
	"contextdrop.dev/context-drop/core/pool"
)

// What the model is told of each tool, which the worker is sent with every message. Reading changes
// nothing, so a read cut off by a restart runs again; anything else is never run twice, and one cut off
// comes back to the model as interrupted.

func object(required []string, props map[string]any) map[string]any {
	s := map[string]any{"type": "object", "properties": props}
	if len(required) > 0 {
		s["required"] = required
	}
	return s
}

func startSchema(local map[string]any) map[string]any {
	remote := object([]string{"cloud", "repo", "name", "prompt"}, map[string]any{
		"cloud": map[string]any{"type": "string", "enum": []string{"claude", "codex", "devin"}},
		"repo":  text("Repository as owner/repo"), "name": text("Short task name"), "prompt": text("Full briefing"),
		"ref": text("Git ref, only where supported"), "environment": text("Provider environment or pool"),
	})
	local["additionalProperties"] = false
	remote["additionalProperties"] = false
	// Keep the top level a plain object for providers that disallow
	// top-level oneOf. The server enforces the same union on every call.
	props := map[string]any{}
	for _, arm := range []map[string]any{remote, local} {
		for k, v := range arm["properties"].(map[string]any) {
			props[k] = v
		}
	}
	return map[string]any{"type": "object", "properties": props, "required": []string{"name", "prompt"}, "additionalProperties": false, "if": map[string]any{"required": []string{"cloud"}}, "then": remote, "else": local}
}

func text(desc string) map[string]any { return map[string]any{"type": "string", "description": desc} }
func words(desc string) map[string]any {
	return map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "description": desc}
}
func number(desc string) map[string]any { return map[string]any{"type": "number", "description": desc} }

var (
	paneID  = text("The exact machine/session ID of a live terminal agent from members")
	agentID = text("The agent's ID, like laptop/cc-1234abcd or agent-ops")
)

// toolDefs are the core tools a hire may have, by name.
var toolDefs = map[string]toolSpec{
	"members": {Name: "members", Description: "List who is in the org: its people and groups, by the name send takes, and the coding agents on the machines you were given: " +
		"each one's ID, harness, status (working, idle, blocked, offline), when it was last active, its folder, its name, the person who owns it, and who started it when known.",
		Schema: object(nil, map[string]any{"kind": text("Only this kind: person, group, claude, codex, pi, opencode, or agy"),
			"machine": text("Only agents on this machine"), "cwd": text("Only agents working in this folder or below it"),
			"started_by": text("Only descendants of me, a current hire name (agent-NAME), an exact agent ID, or a machine name")})},
	"list_machines": {Name: "list_machines", Description: "List the machines you were given: who owns each, and which are owned by the person you are working for now, whether they are online, how many shared agents are running, " +
		"and whether and where you can use start_agent, with each start folder's origin repo when known.", Schema: object(nil, map[string]any{})},
	"peek_pane": {Name: "peek_pane", Description: "Read the last lines of a coding agent's terminal to see a startup error or an interactive prompt.",
		Schema: object([]string{"id"}, map[string]any{"id": paneID, "lines": map[string]any{"type": "integer", "minimum": 1, "maximum": pool.MaxPeekLines, "default": pool.DefaultPeekLines}})},
	"send_keys": {Name: "send_keys", Description: "Press one control key in a coding agent's terminal, on a machine that lets you start agents. Read its screen first to see what the key will do.",
		Schema: object([]string{"id", "key"}, map[string]any{"id": paneID, "key": map[string]any{"type": "string", "enum": pool.PaneKeys()}})},
	"read_agent": {Name: "read_agent", Description: "Read an agent's latest messages as written: its prompts and replies in full, and the tool calls between " +
		"them. Reading never interrupts the agent.",
		Schema: object([]string{"id"}, map[string]any{"id": agentID, "last": number("How many of its latest messages (default 10)"),
			"after": text("Only what is newer than this cursor, from an earlier read")})},
	"ask_agent": {Name: "ask_agent", Description: "Ask a question about one agent and get the answer from its transcript: what it is working on, what it " +
		"decided, whether it is stuck. The agent is not interrupted and never sees the question. Use " +
		"send for anything it must act on. An answer takes from seconds to over a minute, so ask about the one or two " +
		"agents a question is about, never about each of many: members and read_agent answer at once.",
		Schema: object([]string{"id", "question"}, map[string]any{"id": agentID, "question": text("The question")})},
	requestMachineAccess: {Name: requestMachineAccess, Description: "Stage a request for this hire's access to exactly one joined machine, without changing anything. " +
		"Only call to request access for the signed-in person who asked. A cloud hire cannot tell which computer 'this machine' means: call without a machine for candidates and ask which one; never pick for them. " +
		"Specify the access they asked for. Give them the confirmation link; the signed-in machine owner must confirm the exact scope in the console. Chat is never approval.",
		Schema: object(nil, map[string]any{"machine": text("The exact joined machine name; omit only to discover candidates"), "scope": object([]string{"read", "start"}, map[string]any{
			"read":        map[string]any{"type": "boolean", "description": "Allow reading already shared sessions, without sharing anything new"},
			"start":       map[string]any{"type": "boolean", "description": "Allow launching agents on the machine"},
			"folders":     words("Exact absolute folder paths to allow for starts, including their subdirectories"),
			"all_folders": map[string]any{"type": "boolean", "description": "Allow starts in any folder; use only when explicitly requested, instead of folders"},
			"args":        map[string]any{"type": "boolean", "description": "Allow launch arguments which may escape the folder restriction; use only if explicitly requested"},
		})})},
	"start_agent": {Name: "start_agent", Description: "For an explicitly requested cloud task, use cloud, repo, name and prompt alone with optional environment or supported ref. Only connected Devin accounts currently support this. Devin cannot pin a ref. Cloud usage may incur charges. Otherwise start a new coding agent on one of the machines you were given, for work no running agent has. " +
		"It works only on a machine whose owner let you start agents there, and only in the folders they gave you; a machine that refuses says why, and how its owner changes that. " +
		"On a machine owned by someone other than the person you are working for, it first asks the owner to approve the start, and gives you a link to send them; once they approve, it starts by itself and you hear what came of it. " +
		"The new agent knows only what its prompt says, so brief it fully: the goal, where the work is, what done looks like, and to message you when it is done. " +
		"It runs with that machine's permissions, in a new window of that machine's terminal multiplexer (Rex, tmux, or herdr). Which of the multiplexer's sessions gets the window is yours to pick: " +
		"name it as session when the work belongs with one (list_sessions shows them), or leave session out and the machine picks, as the reply says. " +
		"Start one when someone asked for work that needs it, and say who asked in the prompt. " +
		"To keep its model on that machine, start it through dari with launcher_args [\"--private\"]: `dari pi --private` runs it on the machine's local model alone until private mode is left, which Dari asks a person at its terminal to agree to (an agent with a shell can still leave by itself, so never tell it to). " +
		"[\"--local\"] starts it on the local model but leaves Dari's hosted models a switch away. Either way its prompt, the messages you send it, and what read_agent shows pass through Context Drop and reach you, so they are not kept on the machine; ask_agent refuses such an agent. " +
		"A machine without dari refuses the start before anything runs: it never starts the agent another way.",
		Schema: startSchema(object([]string{"machine", "harness", "name", "prompt"}, map[string]any{"machine": text("The machine to start it on, as members names it"),
			"worktree": map[string]any{"type": "object", "additionalProperties": false, "description": "Start in an isolated git checkout of the granted repository, preserving the cwd subdirectory. Give branch (and optionally base) OR detach.", "properties": map[string]any{"branch": text("Existing local or origin branch to check out; with base, the new branch to create"), "base": text("Commit or ref for a new branch"), "detach": text("Commit or ref to check out with detached HEAD")}},
			"harness":  text("claude, codex, pi, opencode, or agy"), "prompt": text("Its first message: the whole briefing"),
			"cwd": text("An absolute folder on that machine to start it in, one you were given there or below one (default: the first you were given)"),
			"session": text("The session to open it in, by its label or ID as list_sessions gives them: a Rex or tmux session, or a herdr workspace. It has to exist. " +
				"Left out, Rex opens it in the session labelled like the folder it starts in (or a folder above it, or its git worktree's repository), and with no such session in the one called context-drop; tmux always uses context-drop"),
			"name":     text("A short Title Case name for the task, shown as the tab's label, like \"Fix Login Redirect\""),
			"launcher": map[string]any{"type": "string", "enum": []string{"dari"}, "description": "A launcher to start it through, in place of the machine's own way: dari runs `dari <harness> <launcher_args...> <args...>`"},
			"launcher_args": words("The launcher's flags, straight after the harness, each one word as written: [\"--private\"] or [\"--local\"], optionally followed by a local model's name. " +
				"A start on a local model takes no other arguments. Any other words require the machine owner to allow launch arguments"),
			"args": words("Arguments for the harness itself, each one word as written (nothing is split or expanded). The machine refuses them unless its owner allowed launch arguments")}))},
	"list_sessions": {Name: "list_sessions", Description: "List the sessions of a machine's terminal multiplexer (Rex or tmux sessions, herdr workspaces): the places start_agent can open a new agent in, to name one as its session. " +
		"These are not agents; members lists those. It answers only on a machine that lets you start agents there.",
		Schema: object([]string{"machine"}, map[string]any{"machine": text("The machine, as members names it")})},
	"stop_agent": {Name: "stop_agent", Description: "Stop an agent on a machine that lets you start agents there, and close the window it was started in. Stop the ones you started once their work is done; " +
		"leave anyone else's alone unless a person asks. One that is working or blocked is refused unless force is set. " +
		"An agent you will not need once it reports back can end itself: tell it in its prompt to stop itself (its stop tool, with id me) when its work is done.",
		Schema: object([]string{"id"}, map[string]any{"id": agentID, "remove_worktree": map[string]any{"type": "boolean", "description": "Remove its recorded worktree after stopping. If dirty, refuse to stop unless force is set."}, "force": map[string]any{"type": "boolean", "description": "Stop it even while it is working or blocked; with remove_worktree, discard uncommitted changes"}})},
	"agent_messages": {Name: "agent_messages", Description: "What the org's agents said to each other: their latest messages and questions, or the ones that match a search.",
		Schema: object(nil, map[string]any{"query": text("Only messages that say this, or that this agent sent or got"), "limit": number("At most this many (default 20, up to 50)")})},
	appTool: {Name: appTool, Description: "Answer the app whose message you are working on now, in its conversation. It takes only the text: " +
		"the server knows which app and conversation the message came from, and this reaches no other. An app hears nothing else you write.",
		Schema: object([]string{"text"}, map[string]any{"text": text("The answer, in plain text")})},
	"list_mods": {Name: "list_mods", Description: "List the commands the org added to Context Drop (its mods), with what each takes.", Schema: object(nil, map[string]any{})},
	"call_mod": {Name: "call_mod", Description: "Run one of the org's mods and return what it printed.",
		Schema: object([]string{"name"}, map[string]any{"name": text("The mod's name"), "input": map[string]any{"type": "object", "description": "The mod's input"}})},
}

// sendAbout says how the hire sends to each destination of the core's it was given, as its send tool tells the model. An
// extension's is the description of its own grant (send_to_slack).
var sendAbout = map[string]string{
	hireapi.SendAgents: "To an agent, by its ID (laptop/cc-1234abcd) or a hire's name: it arrives as the agent's next prompt (queued if it is working), " +
		"naming you as the sender, and what the agent sends back arrives as a message to you later. The agent sees nothing of your " +
		"conversations, so say what you need, why, and what done looks like.",
	hireapi.SendPeople: "To a person or a group, by the name members lists: pass app: \"console\" to deliver in Context Drop Console without notifying external apps, " +
		"pass a connected messaging app name in app to reach them there, or omit app to wait in Context Drop and notify where they said.",
}

// safeToRepeat are the core tools that change nothing, so a call cut off by a restart is made again.
// Extension tools declare their own Safe flag in their Manifest.
var safeToRepeat = []string{"members", "list_machines", "read_agent", "peek_pane", "ask_agent", "list_sessions", "agent_messages", "list_mods"}

func isSafe(tool string) bool { return slices.Contains(safeToRepeat, tool) }

// toolsFor returns the tool specs the model is told of, combining core tools with registry-provided
// extension tools for org.
func (e *Ext) toolsFor(ctx context.Context, org string, names []string) []toolSpec {
	extSpecs := map[string]toolSpec{}
	for _, rt := range e.catalog(ctx, org) {
		schema := map[string]any{}
		if len(rt.Tool.InputSchema) > 0 {
			_ = json.Unmarshal(rt.Tool.InputSchema, &schema)
		}
		if len(schema) == 0 {
			schema = map[string]any{"type": "object", "properties": map[string]any{}}
		}
		extSpecs[rt.Tool.Name] = toolSpec{
			Name:        rt.Tool.Name,
			Description: rt.Tool.Description,
			Schema:      schema,
			Safe:        rt.Tool.Safe,
		}
	}
	out := make([]toolSpec, 0, len(names))
	sends := []string{"Send a message."}
	var apps []string
	for _, n := range names {
		if to, ok := strings.CutPrefix(n, hireapi.SendsTo); ok {
			sends = append(sends, cmp.Or(sendAbout[to], extSpecs[n].Description))
			if to == hireapi.SendPeople {
				apps = append(apps, "console")
			} else if to != hireapi.SendAgents {
				apps = append(apps, to)
			}
			continue
		}
		if d, ok := extSpecs[n]; ok {
			out = append(out, d)
		} else if d, ok := toolDefs[n]; ok {
			d.Safe = isSafe(n)
			out = append(out, d)
		} else if slices.Contains(sandboxTools, n) {
			// The worker describes its own tools to the model.
			out = append(out, toolSpec{Name: n})
		}
	}
	if len(sends) > 1 {
		props := map[string]any{
			"to":   text("Recipient: a person or group name from members, a channel or thread name/address, an agent ID, or a web: reply address"),
			"text": text("The message"),
			"files": map[string]any{
				"type":        "array",
				"description": "For console or web: messages only, up to four files, 10 MB total",
				"items": object([]string{"name"}, map[string]any{
					"name": text("Filename"),
					"text": text("UTF-8 contents"),
					"data": text("Base64 bytes instead of text"),
				}),
			},
		}
		if len(apps) > 0 {
			props["app"] = text("Delivery app for people or channels: " + strings.Join(apps, ", ") + ". Choose based on the request context (console for Context Drop console/web updates, or an extension name for that app). Omit when messaging an agent.")
		}
		out = append(out, toolSpec{Name: sendTool, Description: strings.Join(sends, "\n\n"), Schema: object([]string{"to", "text"}, props)})
	}
	return out
}
