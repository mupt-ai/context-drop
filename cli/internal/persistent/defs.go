package persistent

import "slices"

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

func text(desc string) map[string]any   { return map[string]any{"type": "string", "description": desc} }
func number(desc string) map[string]any { return map[string]any{"type": "number", "description": desc} }

var (
	agentID = text("The agent's ID, like laptop/cc-1234abcd")
	slackTo = text("A channel ID (C…, G…, or a DM's D…), a user ID (U…) to DM them, #channel, or @person")
	thread  = text("The ts of the thread; needs a channel ID")
	issue   = text("The issue, like ENG-123")
	path    = text("An absolute path, like /home/user/notes.md")
)

// toolDefs are the tools a persistent agent may have, by name.
var toolDefs = map[string]toolSpec{
	"message_slack": {Name: "message_slack", Description: "Post a message on the org's Slack, as the org's app. This is the only way anyone on Slack hears from you: " +
		"what you write outside a tool call is shown to no one. To answer a Slack message, use the channel and " +
		"thread it came with. Replies in a thread you posted in, and DMs to the app, come back to you. You may " +
		"post only where you were let: the channels you were given, conversations people messaged you in, and " +
		"DMs with the people you may message.",
		Schema: object([]string{"to", "text"}, map[string]any{"to": slackTo, "text": text("The message, in Slack's mrkdwn"), "thread": thread})},
	"read_slack": {Name: "read_slack", Description: "Read messages from the org's Slack, oldest first: a channel, a DM, or one thread. Messages nobody " +
		"addressed to the app are never sent to you; read them here when they matter.",
		Schema: object([]string{"channel"}, map[string]any{"channel": text("A channel ID, #channel, or @person for the app's DM with them"), "thread": thread,
			"limit": number("How many messages, newest kept (default 30)")})},
	"list_agents": {Name: "list_agents", Description: "List the coding agents on the machines you were given: each one's ID, harness, status (working, idle, " +
		"blocked, offline), when it was last active, its folder, and its name.",
		Schema: object(nil, map[string]any{"machine": text("Only agents on this machine"), "cwd": text("Only agents working in this folder or below it")})},
	"read_agent": {Name: "read_agent", Description: "Read an agent's latest messages as written: its prompts and replies in full, and the tool calls between " +
		"them. Reading never interrupts the agent.",
		Schema: object([]string{"id"}, map[string]any{"id": agentID, "last": number("How many of its latest messages (default 10)"),
			"after": text("Only what is newer than this cursor, from an earlier read")})},
	"message_agent": {Name: "message_agent", Description: "Send a message to an agent. It arrives as the agent's next prompt (queued if it is working), naming you " +
		"as the sender, and what the agent sends back arrives as a message to you later. The agent sees nothing " +
		"of your conversations, so say what you need, why, and what done looks like.",
		Schema: object([]string{"id", "text"}, map[string]any{"id": agentID, "text": text("The message")})},
	"ask_agent": {Name: "ask_agent", Description: "Ask a question about one agent and get the answer from its transcript: what it is working on, what it " +
		"decided, whether it is stuck. The agent is not interrupted and never sees the question. Use " +
		"message_agent for anything it must act on.",
		Schema: object([]string{"id", "question"}, map[string]any{"id": agentID, "question": text("The question")})},
	"agent_messages": {Name: "agent_messages", Description: "What the org's agents said to each other: their latest messages and questions, or the ones that match a search.",
		Schema: object(nil, map[string]any{"query": text("Only messages that say this, or that this agent sent or got"), "limit": number("At most this many (default 20, up to 50)")})},
	"message_linear": {Name: "message_linear", Description: "Comment on a Linear issue, if the org connected Linear. Later comments on it come back to you.",
		Schema: object([]string{"issue", "text"}, map[string]any{"issue": issue, "text": text("The comment")})},
	"read_linear": {Name: "read_linear", Description: "Read a Linear issue and its latest comments, oldest first, if the org connected Linear.",
		Schema: object([]string{"issue"}, map[string]any{"issue": issue, "limit": number("How many comments (default 20)")})},
	"list_mods": {Name: "list_mods", Description: "List the commands the org added to Context Drop (its mods), with what each takes.", Schema: object(nil, map[string]any{})},
	"call_mod": {Name: "call_mod", Description: "Run one of the org's mods and return what it printed.",
		Schema: object([]string{"name"}, map[string]any{"name": text("The mod's name"), "input": map[string]any{"type": "object", "description": "The mod's input"}})},
	"bash": {Name: "bash", Description: "Run a command with bash on your own computer: a Linux sandbox that is yours alone, with your files in " +
		"/home/user kept from one message to the next. It has the internet, git, Python, and Node; install what " +
		"else you need. It is not any person's computer, and the org's agents are not on it. Returns the output " +
		"and the exit code.",
		Schema: object([]string{"command"}, map[string]any{"command": text("The command"), "cwd": text("Where to run it (default /home/user)"),
			"timeout_seconds": number("How long it may run (default 120, at most 600)")})},
	"read_file": {Name: "read_file", Description: "Read a file on your own computer.", Schema: object([]string{"path"}, map[string]any{"path": path})},
	"write_file": {Name: "write_file", Description: "Write a file on your own computer, making its folders; it replaces what was there.",
		Schema: object([]string{"path", "content"}, map[string]any{"path": path, "content": text("The file's content")})},
}

// safeToRepeat are the tools that change nothing, so a call cut off by a restart is made again.
var safeToRepeat = []string{"read_slack", "list_agents", "read_agent", "ask_agent", "agent_messages", "read_linear", "list_mods", "read_file"}

func isSafe(tool string) bool { return slices.Contains(safeToRepeat, tool) }

// toolsFor are the tools the model is told of, for a persistent agent with these.
func toolsFor(names []string) []toolSpec {
	out := make([]toolSpec, 0, len(names))
	for _, n := range names {
		if d, ok := toolDefs[n]; ok {
			d.Safe = isSafe(n)
			out = append(out, d)
		}
	}
	return out
}
