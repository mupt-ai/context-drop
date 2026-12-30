package agentapi

// CLICommands are the CLI's own commands, by name: the words that, after `cdrop`, are never a program
// to start an agent through. The CLI's tests hold this to the commands it has.
var CLICommands = []string{
	"setup", "list", "ls", "read", "keys", "ask", "send", "start", "stop", "inbox", "reply", "link", "group", "style", "upload", "share", "unshare", "invite", "web",
	"machines", "join", "init", "daemon", "leave", "plugin", "extension", "ext", "extensions", "deploy", "mods", "call", "update",
	"hire", "uninstall", "version", "whoami", "approvals", "mcp", "briefing", "help", "completion",
}
