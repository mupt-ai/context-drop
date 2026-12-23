package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"sort"
	"strings"

	"contextdrop.dev/context-drop/internal/agents"
	"contextdrop.dev/context-drop/internal/mods"
	"contextdrop.dev/context-drop/internal/pool"
	"github.com/spf13/cobra"
)

// The MCP tools that are a cdrop command (start, stop, upload) run that command, in this process, so a
// tool does what the command does and gains what the command gains.

// runTool runs the command behind a tool with its arguments as the command's flags, and returns what
// the command printed.
func (s *mcpServer) runTool(ctx context.Context, name string, args json.RawMessage) (string, error) {
	switch name {
	case "start":
		var in struct {
			Harness, Cwd, Prompt, Machine, Command, Session, Name string
			Trust                                                 bool
		}
		if err := json.Unmarshal(args, &in); err != nil {
			return "", fmt.Errorf("start: %w", err)
		}
		kind := strings.ToLower(strings.TrimSpace(in.Harness))
		if _, ok := harnessNames[kind]; !ok {
			return "", fmt.Errorf("harness %q: use %s", in.Harness, series(harnessKinds, "or"))
		}
		if !agents.Named(in.Name) {
			// The command asks for it only in a multiplexer; an agent says what its start is for wherever it opens.
			return "", fmt.Errorf("start needs a name: %s, like \"Fix Login Redirect\"", nameHelp)
		}
		argv := []string{kind}
		if in.Trust {
			argv = append(argv, "--trust")
		}
		for _, f := range []struct{ flag, value string }{{"cwd", in.Cwd}, {"prompt", in.Prompt}, {"machine", in.Machine}, {"command", in.Command}, {"session", in.Session}, {"name", in.Name}} {
			if f.value != "" {
				argv = append(argv, "--"+f.flag+"="+f.value)
			}
		}
		return runCommand(ctx, newStartCommand(), argv...)
	case "stop":
		var in struct {
			ID    string
			Force bool
		}
		_ = json.Unmarshal(args, &in)
		if in.ID == "" {
			return "", fmt.Errorf("stop needs the id of the agent to stop")
		}
		// An agent here is stopped by its own ID, whichever way it was named; one on another machine goes
		// through the org, as `cdrop stop` sends it.
		target := in.ID
		if session, here := onThisMachine(s.client.Membership, in.ID); here {
			target = session
		}
		if strings.EqualFold(in.ID, "me") {
			// An agent started for another ends itself this way once its work is done.
			target = callerAgent(ctx)
			if target == "" {
				return "", fmt.Errorf("stop me: cannot tell which session this is; stop it by its ID")
			}
		}
		argv := []string{}
		if in.Force {
			argv = append(argv, "--force")
		}
		return runCommand(ctx, newStopCommand(), append(argv, "--", target)...)
	case "upload":
		var in struct{ Path, TTL, Visibility string }
		if err := json.Unmarshal(args, &in); err != nil {
			return "", err
		}
		if in.Path == "" {
			return "", fmt.Errorf("upload needs the path of the file")
		}
		// Never the clipboard: the link is the agent's to pass on, not its user's to paste.
		argv := []string{"--json", "--no-clipboard"}
		if in.Visibility != "" {
			argv = append(argv, "--visibility="+in.Visibility)
		}
		if in.TTL != "" {
			argv = append(argv, "--ttl="+in.TTL)
		}
		return runCommand(ctx, newUploadCommand(), append(argv, "--", in.Path)...)
	}
	return "", fmt.Errorf("no command behind tool %q", name)
}

// runCommand runs one cdrop command and returns everything it printed, progress and result together.
// It reads nothing: standard input is the MCP connection.
func runCommand(ctx context.Context, cmd *cobra.Command, args ...string) (string, error) {
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&out)
	cmd.SetIn(strings.NewReader(""))
	cmd.SetArgs(args)
	cmd.SilenceUsage, cmd.SilenceErrors = true, true
	err := cmd.ExecuteContext(ctx)
	said := strings.TrimSpace(out.String())
	if err != nil && said != "" {
		return "", fmt.Errorf("%s\n%w", said, err)
	}
	return said, err
}

// machineRows is the org's machines as the machines tool gives them.
func machineRows(self string, list []pool.MachineInfo) []map[string]any {
	rows := make([]map[string]any, len(list))
	for i, mc := range list {
		rows[i] = map[string]any{"name": mc.Name, "online": mc.Online, "agents": mc.Agents, "accepts_starts_from_here": mc.Startable}
		if mc.Name == self {
			rows[i]["this_machine"] = true
		}
		if mc.Accept != "" {
			rows[i]["accepts_messages_from"] = mc.Accept
		}
	}
	return rows
}

// callable is the mods an agent can call as tools: all but one named like a built-in or extension tool, which wins.
func callable(list []mods.Summary, extraTaken []string) []mods.Summary {
	taken := append(builtinNames(), extraTaken...)
	return slices.DeleteFunc(slices.Clone(list), func(m mods.Summary) bool { return slices.Contains(taken, m.Name) })
}

// modRows is the org's mods as the mods tool gives them.
func modRows(list []mods.Summary) []map[string]any {
	rows := make([]map[string]any, len(list))
	for i, m := range list {
		row := map[string]any{"name": m.Name, "author": m.Author, "can": append([]string{}, m.Can...), "description": m.Description}
		if len(m.Requires) > 0 {
			row["requires"] = m.Requires
		}
		rows[i] = row
	}
	return rows
}

// modAbout is a mod's description as a tool: that someone in the org wrote it, not Context Drop, who
// did, and what of the org it can use, then what its author says it does.
func modAbout(m mods.Summary) string {
	return "Org mod (" + modFacts(m) + "): " + m.Description
}

// modFacts says who deployed a mod and what it can use.
func modFacts(m mods.Summary) string {
	can := "can use nothing of the org's"
	if len(m.Can) > 0 {
		can = "can use " + strings.Join(m.Can, ", ")
	}
	if m.Author == "" {
		return can
	}
	return "by " + m.Author + "; " + can
}

// sawMods records the org's mods as they are now.
func (s *mcpServer) sawMods(list []mods.Summary) {
	s.modsMu.Lock()
	defer s.modsMu.Unlock()
	s.modsNow = callable(list, nil)
}

// listedMods records the mods a tools/list answer gave the harness (none, when they could not be
// read). The first answer is what the agent has without being told; a later one, which the harness
// asks for when told the list changed, is news its model has yet to hear. After the first, what the
// mods are now is the watcher's to say, one look after another: a listing runs beside it and may be the
// older answer.
func (s *mcpServer) listedMods(list []mods.Summary, err error) {
	s.modsMu.Lock()
	defer s.modsMu.Unlock()
	if s.modsTold == nil {
		s.modsTold = modsByName(callable(list, nil))
		if err == nil {
			s.modsNow = callable(list, nil)
		}
	}
}

func modsByName(list []mods.Summary) map[string]mods.Summary {
	by := make(map[string]mods.Summary, len(list))
	for _, m := range list {
		by[m.Name] = m
	}
	return by
}

// modsNote is what a tool's result tells the agent of mods deployed, changed, or removed since it was
// last told, or nothing when none were. A harness that is told the tool list changed fetches the new
// one, but none of them says so to its model, and a model that is never told does not know a tool is
// new. Every harness shows its model a tool's result, so the news goes there, once.
func (s *mcpServer) modsNote() string {
	s.modsMu.Lock()
	defer s.modsMu.Unlock()
	if s.modsTold == nil {
		return "" // its harness has listed no tools yet
	}
	now := modsByName(s.modsNow)
	var added, changed, removed []string
	for name, m := range now {
		was, had := s.modsTold[name]
		switch {
		case !had:
			added = append(added, fmt.Sprintf("`%s` (%s): %s", name, modFacts(m), m.Description))
		case was.Author != m.Author || was.Description != m.Description || !slices.Equal(was.Can, m.Can) || !bytes.Equal(was.Input, m.Input):
			changed = append(changed, fmt.Sprintf("`%s` (%s): %s", name, modFacts(m), m.Description))
		}
	}
	for name := range s.modsTold {
		if _, has := now[name]; !has {
			removed = append(removed, "`"+name+"`")
		}
	}
	if len(added)+len(changed)+len(removed) == 0 {
		return ""
	}
	s.modsTold = now
	var b strings.Builder
	b.WriteString("\n\n[context-drop] The org's mods changed while this session ran.")
	for _, part := range []struct {
		what  string
		names []string
		sep   string
	}{{"Added, and now tools here", added, "; "}, {"Changed", changed, "; "}, {"Removed, and no longer tools", removed, ", "}} {
		if len(part.names) == 0 {
			continue
		}
		sort.Strings(part.names)
		b.WriteString(" " + part.what + ": " + strings.Join(part.names, part.sep) + ".")
	}
	return b.String()
}
