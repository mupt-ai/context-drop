package persistent

import (
	"slices"

	"contextdrop.dev/context-drop/internal/agents"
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

func text(desc string) map[string]any { return map[string]any{"type": "string", "description": desc} }
func words(desc string) map[string]any {
	return map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "description": desc}
}
func number(desc string) map[string]any { return map[string]any{"type": "number", "description": desc} }

var (
	paneID  = text("The exact machine/session ID of a live terminal agent from list_agents")
	agentID = text("The agent's ID, like laptop/cc-1234abcd or agent-ops")
	slackTo = text("A channel ID (C…, G…, or a DM's D…), a user ID (U…) to DM them, #channel, or @person")
	thread  = text("The ts of the thread; needs a channel ID")
	issue   = text("The issue, like ENG-123")
)

// toolDefs are the tools a persistent agent may have, by name.
var toolDefs = map[string]toolSpec{
	"github_list": {Name: "github_list", Description: "List PRs, issues, commits or branches in an attached repository.",
		Schema: object([]string{"repo", "kind"}, map[string]any{
			"repo":   text("owner/repo"),
			"kind":   map[string]any{"type": "string", "enum": []string{"prs", "issues", "commits", "branches"}},
			"state":  text("PR or issue state"),
			"head":   text("PR head"),
			"base":   text("PR base"),
			"label":  text("Issue or PR label"),
			"ref":    text("Commit ref"),
			"prefix": text("Branch prefix"),
			"limit":  number("1 to 100"),
		})},
	"github_read_pr": {Name: "github_read_pr", Description: "Read a pull request and its checks or reviews. Continue a view at the same head with cursor.",
		Schema: object([]string{"repo", "pr"}, map[string]any{
			"repo":   text("owner/repo"),
			"pr":     number("PR number"),
			"view":   text("summary, metadata, commits, diff, comments, review_comments, reviews, threads or checks"),
			"cursor": text("Cursor from the previous page of this view"),
		})},
	"github_read_issue": {Name: "github_read_issue", Description: "Read an issue and its comments.",
		Schema: object([]string{"repo", "issue"}, map[string]any{
			"repo":  text("owner/repo"),
			"issue": number("Issue number"),
		})},
	"github_read_file": {Name: "github_read_file", Description: "Read a file or list a directory.",
		Schema: object([]string{"repo", "path"}, map[string]any{
			"repo": text("owner/repo"),
			"path": text("Repository-relative path, empty for root"),
			"ref":  text("Branch, tag or commit"),
		})},
	"github_list_runs": {Name: "github_list_runs", Description: "List Actions runs and optionally their jobs.",
		Schema: object([]string{"repo"}, map[string]any{
			"repo":         text("owner/repo"),
			"ref":          text("Branch or commit SHA"),
			"run_id":       number("One run ID"),
			"include_jobs": map[string]any{"type": "boolean"},
		})},
	"github_read_job_log": {Name: "github_read_job_log", Description: "Read the end of an Actions job log.",
		Schema: object([]string{"repo", "job_id"}, map[string]any{
			"repo":   text("owner/repo"),
			"job_id": number("Actions job ID"),
			"tail":   number("Last 1 to 2000 lines (default 100)"),
		})},
	"github_issue": {Name: "github_issue", Description: "Create, update or close an issue.",
		Schema: object([]string{"repo", "action"}, map[string]any{
			"repo":   text("owner/repo"),
			"action": map[string]any{"type": "string", "enum": []string{"create", "update", "close"}},
			"issue":  number("Issue number to update or close"),
			"title":  text("Issue title"),
			"body":   text("Issue body"),
		})},
	"github_comment": {Name: "github_comment", Description: "Comment on an issue or PR.",
		Schema: object([]string{"repo", "number", "body"}, map[string]any{
			"repo":   text("owner/repo"),
			"number": number("Issue or PR number"),
			"body":   text("Comment text"),
		})},
	"github_close_pr": {Name: "github_close_pr", Description: "Close an open PR.",
		Schema: object([]string{"repo", "pr"}, map[string]any{
			"repo": text("owner/repo"),
			"pr":   number("PR number"),
		})},
	"github_delete_branch": {Name: "github_delete_branch", Description: "Delete a branch with no open PR. The default branch, main and master are protected.",
		Schema: object([]string{"repo", "branch"}, map[string]any{
			"repo":   text("owner/repo"),
			"branch": text("Branch name"),
		})},
	"github_rebase_pr": {Name: "github_rebase_pr", Description: "Request a rebase of the PR head onto its base.",
		Schema: object([]string{"repo", "pr"}, map[string]any{
			"repo":     text("owner/repo"),
			"pr":       number("PR number"),
			"head_sha": text("Expected full PR head SHA"),
		})},
	"github_rerun_failed_ci": {Name: "github_rerun_failed_ci", Description: "Rerun failed jobs of one Actions run.",
		Schema: object([]string{"repo", "run_id"}, map[string]any{
			"repo":   text("owner/repo"),
			"run_id": number("Workflow run ID"),
		})},
	"github_squash_merge_pr": {Name: "github_squash_merge_pr", Description: "Squash-merge a ready PR after verifying its head, review threads and checks.",
		Schema: object([]string{"repo", "pr", "head_sha"}, map[string]any{
			"repo":     text("owner/repo"),
			"pr":       number("PR number"),
			"head_sha": text("Expected full PR head SHA"),
			"subject":  text("Squash commit title"),
			"body":     text("Squash commit message"),
		})},
	"message_slack": {Name: "message_slack", Description: "Post a message on the org's Slack, as the org's app. This is the only way anyone on Slack hears from you: " +
		"what you write outside a tool call is shown to no one. To answer a Slack message, use the channel and " +
		"thread it came with. Replies in a thread you posted in, and DMs to the app, come back to you. You may " +
		"post only where you were let: the channels you were given or your own bot was invited to, conversations " +
		"people messaged you in, and DMs with the people you may message.",
		Schema: object([]string{"to", "text"}, map[string]any{"to": slackTo, "text": text("The message, in Slack's mrkdwn"), "thread": thread})},
	"read_slack": {Name: "read_slack", Description: "Read messages from the org's Slack, oldest first: a channel, a DM, or one thread. A channel " +
		"message nobody addressed to you reaches you only where your own bot was invited (with none, where the org lets agents " +
		"overhear: Slack's auto mode) and when it looked like your business; read the rest here when it matters. You read " +
		"the channels you were given or your bot was invited to.",
		Schema: object([]string{"channel"}, map[string]any{"channel": text("A channel ID, #channel, or @person for the app's DM with them"), "thread": thread,
			"limit": number("How many messages, newest kept (default 30)")})},
	"list_agents": {Name: "list_agents", Description: "List the coding agents on the machines you were given: each one's ID, harness, status (working, idle, " +
		"blocked, offline), when it was last active, its folder, its name, and who started it when known.",
		Schema: object(nil, map[string]any{"machine": text("Only agents on this machine"), "cwd": text("Only agents working in this folder or below it"),
			"started_by": text("Only descendants of me, a current persistent agent name (agent-NAME), an exact agent ID, or a machine name")})},
	"list_machines": {Name: "list_machines", Description: "List the machines you were given: who owns each, and which are owned by the person you are working for now, whether they are online, how many shared agents are running, " +
		"and whether and where you can use start_agent, with each start folder's origin repo when known.", Schema: object(nil, map[string]any{})},
	"peek_pane": {Name: "peek_pane", Description: "Read the last lines of a coding agent's terminal to see a startup error or an interactive prompt.",
		Schema: object([]string{"id"}, map[string]any{"id": paneID, "lines": map[string]any{"type": "integer", "minimum": 1, "maximum": agents.MaxPeekLines, "default": agents.DefaultPeekLines}})},
	"send_keys": {Name: "send_keys", Description: "Press one control key in a coding agent's terminal, on a machine that lets you start agents. Read its screen first to see what the key will do.",
		Schema: object([]string{"id", "key"}, map[string]any{"id": paneID, "key": map[string]any{"type": "string", "enum": agents.PaneKeys()}})},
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
		"message_agent for anything it must act on. An answer takes from seconds to over a minute, so ask about the one or two " +
		"agents a question is about, never about each of many: list_agents and read_agent answer at once.",
		Schema: object([]string{"id", "question"}, map[string]any{"id": agentID, "question": text("The question")})},
	"start_agent": {Name: "start_agent", Description: "Start a new coding agent on one of the machines you were given, for work no running agent has. " +
		"It works only on a machine whose owner let you start agents there, and only in the folders they gave you; a machine that refuses says why, and how its owner changes that. " +
		"On a machine owned by someone other than the person you are working for, it first asks the owner to approve the start, and gives you a link to send them: call it again with the same arguments once they have decided. " +
		"The new agent knows only what its prompt says, so brief it fully: the goal, where the work is, what done looks like, and to message you when it is done. " +
		"It runs with that machine's permissions, in a new window of that machine's terminal multiplexer (Rex, tmux, or herdr). Which of the multiplexer's sessions gets the window is yours to pick: " +
		"name it as session when the work belongs with one (list_sessions shows them), or leave session out and the machine picks, as the reply says. " +
		"Start one when someone asked for work that needs it, and say who asked in the prompt. " +
		"To keep its model on that machine, start it through dari with launcher_args [\"--private\"]: `dari pi --private` runs it on the machine's local model alone until private mode is left, which Dari asks a person at its terminal to agree to (an agent with a shell can still leave by itself, so never tell it to). " +
		"[\"--local\"] starts it on the local model but leaves Dari's hosted models a switch away. Either way its prompt, the messages you send it, and what read_agent shows pass through Context Drop and reach you, so they are not kept on the machine; ask_agent refuses such an agent. " +
		"A machine without dari, or whose Context Drop is too old, refuses the start before anything runs: it never starts the agent another way.",
		Schema: object([]string{"machine", "harness", "name", "prompt"}, map[string]any{"machine": text("The machine to start it on, as list_agents names it"),
			"worktree": map[string]any{"type": "object", "additionalProperties": false, "description": "Start in an isolated git checkout of the granted repository, preserving the cwd subdirectory. Give branch (and optionally base) OR detach.", "properties": map[string]any{"branch": text("Existing local or origin branch to check out; with base, the new branch to create"), "base": text("Commit or ref for a new branch"), "detach": text("Commit or ref to check out with detached HEAD")}},
			"harness":  text("claude, codex, pi, opencode, muse, or agy"), "prompt": text("Its first message: the whole briefing"),
			"cwd": text("An absolute folder on that machine to start it in, one you were given there or below one (default: the first you were given)"),
			"session": text("The session to open it in, by its label or ID as list_sessions gives them: a Rex or tmux session, or a herdr workspace. It has to exist. " +
				"Left out, Rex opens it in the session labelled like the folder it starts in (or a folder above it, or its git worktree's repository), and with no such session in the one called context-drop; tmux always uses context-drop"),
			"name":     text("A short Title Case name for the task, shown as the tab's label, like \"Fix Login Redirect\""),
			"launcher": map[string]any{"type": "string", "enum": []string{"dari"}, "description": "A launcher to start it through, in place of the machine's own way: dari runs `dari <harness> <launcher_args...> <args...>`"},
			"launcher_args": words("The launcher's flags, straight after the harness, each one word as written: [\"--private\"] or [\"--local\"], optionally followed by a local model's name. " +
				"A start on a local model takes no other arguments. Any other words need the machine's owner to have run `cdrop agent start-here <you> --args` there"),
			"args": words("Arguments for the harness itself, each one word as written (nothing is split or expanded). The machine refuses them unless its owner ran `cdrop agent start-here <you> --args` there")})},
	"list_sessions": {Name: "list_sessions", Description: "List the sessions of a machine's terminal multiplexer (Rex or tmux sessions, herdr workspaces): the places start_agent can open a new agent in, to name one as its session. " +
		"These are not agents; list_agents lists those. It answers only on a machine that lets you start agents there.",
		Schema: object([]string{"machine"}, map[string]any{"machine": text("The machine, as list_agents names it")})},
	"stop_agent": {Name: "stop_agent", Description: "Stop an agent on a machine that lets you start agents there, and close the window it was started in. Stop the ones you started once their work is done; " +
		"leave anyone else's alone unless a person asks. One that is working or blocked is refused unless force is set. " +
		"An agent you will not need once it reports back can end itself: tell it in its prompt to stop itself (its stop tool, with id me) when its work is done.",
		Schema: object([]string{"id"}, map[string]any{"id": agentID, "remove_worktree": map[string]any{"type": "boolean", "description": "Remove its recorded worktree after stopping. If dirty, refuse to stop unless force is set."}, "force": map[string]any{"type": "boolean", "description": "Stop it even while it is working or blocked; with remove_worktree, discard uncommitted changes"}})},
	"agent_messages": {Name: "agent_messages", Description: "What the org's agents said to each other: their latest messages and questions, or the ones that match a search.",
		Schema: object(nil, map[string]any{"query": text("Only messages that say this, or that this agent sent or got"), "limit": number("At most this many (default 20, up to 50)")})},
	"message_linear": {Name: "message_linear", Description: "Comment on a Linear issue, if the org connected Linear. Later comments on it come back to you.",
		Schema: object([]string{"issue", "text"}, map[string]any{"issue": issue, "text": text("The comment")})},
	"read_linear": {Name: "read_linear", Description: "Read a Linear issue and its latest comments, oldest first, if the org connected Linear.",
		Schema: object([]string{"issue"}, map[string]any{"issue": issue, "limit": number("How many comments (default 20)")})},
	appTool: {Name: appTool, Description: "Answer the app whose message you are working on now, in its conversation. It takes only the text: " +
		"the server knows which app and conversation the message came from, and this reaches no other. An app hears nothing else you write. " +
		"It fails when the message you are working on is not from an app.",
		Schema: object([]string{"text"}, map[string]any{"text": text("The answer, in plain text")})},
	"list_mods": {Name: "list_mods", Description: "List the commands the org added to Context Drop (its mods), with what each takes.", Schema: object(nil, map[string]any{})},
	"call_mod": {Name: "call_mod", Description: "Run one of the org's mods and return what it printed.",
		Schema: object([]string{"name"}, map[string]any{"name": text("The mod's name"), "input": map[string]any{"type": "object", "description": "The mod's input"}})},
}

// safeToRepeat are the tools that change nothing, so a call cut off by a restart is made again.
var safeToRepeat = []string{"github_list", "github_read_pr", "github_read_issue", "github_read_file", "github_list_runs", "github_read_job_log", "read_slack", "list_agents", "list_machines", "read_agent", "peek_pane", "ask_agent", "list_sessions", "agent_messages", "read_linear", "list_mods"}

func isSafe(tool string) bool { return slices.Contains(safeToRepeat, tool) }

// toolsFor are the tools the model is told of, for a persistent agent with these.
func toolsFor(names []string) []toolSpec {
	out := make([]toolSpec, 0, len(names))
	for _, n := range names {
		if d, ok := toolDefs[n]; ok {
			d.Safe = isSafe(n)
			out = append(out, d)
		} else if slices.Contains(sandboxTools, n) {
			// The worker describes its own tools to the model.
			out = append(out, toolSpec{Name: n})
		}
	}
	return out
}
