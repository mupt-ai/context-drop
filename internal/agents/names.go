package agents

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// Context Drop names each agent for what it is doing, so a list of them reads like a team: "Slack read
// receipts", "OpenCode steering", rather than "context-drop-8d". A small model reads the start and the
// end of the agent's transcript and gives it a name of a few words: the org server's model when it has
// one, else whichever agent's program is installed here. A name the agent's user chose is kept; only an
// agent with no name, or one its program made up, gets one.

const (
	// NameEvery is how often the Namer looks for agents that have done something since it last named them.
	NameEvery = 30 * time.Second
	// NameAgain is the least time between namings of one agent. An agent is named as soon as it is
	// asked something, then again at most this often while it works, so a busy machine makes a few
	// calls an hour per agent, not one every pass.
	NameAgain = 10 * time.Minute
	// nameMax is the longest name, in characters.
	nameMax = 50
	// nameHead and nameTail are how much of a transcript the namer reads: its start (about 2k tokens),
	// which says what the agent was asked, and its end (about 10k tokens), which says what it is doing.
	nameHead = 8_000
	nameTail = 40_000
	// nameBlock is the most of one message the namer reads, so a long reply leaves room for the rest.
	nameBlock = 4_000
	// nameTimeout bounds naming one agent, across every program tried.
	nameTimeout = 2 * time.Minute
	// nameRetry is how long an agent that could not be named waits before the next try.
	nameRetry = 10 * time.Minute
	// nameAtOnce is how many agents are named at the same time.
	nameAtOnce = 3
	// nameKeep is how long the name of an agent that is gone is remembered.
	nameKeep = 30 * 24 * time.Hour
)

// nameReaders are the programs that name an agent, cheapest first; the first one installed does.
var nameReaders = []string{Claude, Codex, Pi}

// autoName is the name Context Drop gave an agent.
type autoName struct {
	Name string `json:"name,omitempty"`
	// Seen is when the agent last did something before it was named. It is named again once it has
	// done more.
	Seen time.Time `json:"seen"`
	At   time.Time `json:"at"`
	// Failed is when naming it last failed, so it is not tried on every pass.
	Failed time.Time `json:"failed,omitempty"`
}

func (e *Env) namesPath() string { return filepath.Join(e.ContextDropHome(), "names.json") }

func loadNames(env *Env) map[string]autoName {
	names := map[string]autoName{}
	if env.Getenv == nil {
		return names
	}
	if data, err := os.ReadFile(env.namesPath()); err == nil {
		_ = json.Unmarshal(data, &names)
	}
	return names
}

func saveNames(env *Env, names map[string]autoName) error {
	data, err := json.MarshalIndent(names, "", "  ")
	if err != nil {
		return err
	}
	path := env.namesPath()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// unnamed reports whether a session has no name of its own: none at all, or one its program derived
// from its directory, or one Context Drop gave it. A subagent is named by the task it was given.
func (s Session) unnamed() bool { return !s.Subagent && (s.Name == "" || s.derivedName) }

// applyNames gives each unnamed session the name Context Drop gave it.
func applyNames(env *Env, sessions []Session) {
	names := loadNames(env)
	if len(names) == 0 {
		return
	}
	for i := range sessions {
		if s := &sessions[i]; s.unnamed() && names[s.ID].Name != "" {
			s.Name, s.derivedName = names[s.ID].Name, true
		}
	}
}

// Namer names this machine's agents, every NameEvery, with whichever agent's program is installed.
// The daemon runs it; every listing of the machine's agents shows the names it gives.
type Namer struct {
	NewEnv    func() (*Env, error)
	Providers func() []Provider
	// Remote asks the org server's model for a name, given the prompt; NameSystem is its instructions.
	// When it is nil or fails, as on a server with no model, the programs installed here name the agent.
	Remote func(ctx context.Context, prompt string) (string, error)
	Log    *slog.Logger
}

// Run names agents until ctx ends.
func (n Namer) Run(ctx context.Context) {
	for {
		if err := n.Pass(ctx); err != nil && ctx.Err() == nil {
			n.log().Warn("naming agents failed", "err", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(NameEvery):
		}
	}
}

func (n Namer) log() *slog.Logger {
	if n.Log != nil {
		return n.Log
	}
	return slog.Default()
}

// Pass names every unnamed agent that has done something since it was last named.
func (n Namer) Pass(ctx context.Context) error {
	env, err := n.NewEnv()
	if err != nil {
		return err
	}
	providers := n.Providers()
	idx := Discover(ctx, env, providers)
	names := loadNames(env)
	now := time.Now()
	var due []Session
	live := map[string]bool{}
	for _, s := range idx.Sessions {
		if !s.unnamed() {
			continue
		}
		live[s.ID] = true
		have := names[s.ID]
		switch {
		case have.Name != "" && !s.UpdatedAt.After(have.Seen): // nothing new since it was named
		case have.Name != "" && now.Sub(have.At) < NameAgain:
		case now.Sub(have.Failed) < nameRetry:
		default:
			due = append(due, s)
		}
	}
	type named struct {
		name string
		err  error
	}
	results := make([]named, len(due))
	slots := make(chan struct{}, nameAtOnce)
	var wg sync.WaitGroup
	for i, s := range due {
		wg.Add(1)
		go func() {
			defer wg.Done()
			slots <- struct{}{}
			defer func() { <-slots }()
			name, err := n.nameSession(ctx, env, providers, s, names[s.ID].Name)
			results[i] = named{name, err}
		}()
	}
	wg.Wait()
	if ctx.Err() != nil {
		return nil
	}
	changed := false
	for i, s := range due {
		have, r := names[s.ID], results[i]
		switch {
		case errors.Is(r.err, errNothingSaid):
			continue
		case r.err != nil:
			n.log().Warn("naming an agent failed", "agent", s.ID, "err", r.err)
			have.Failed = now
		default:
			have = autoName{Name: r.name, Seen: s.UpdatedAt, At: now}
		}
		names[s.ID], changed = have, true
	}
	for id, have := range names {
		if !live[id] && now.Sub(latest(have.At, have.Failed)) > nameKeep {
			delete(names, id)
			changed = true
		}
	}
	if !changed {
		return nil
	}
	return saveNames(env, names)
}

// errNothingSaid says an agent's user has not asked it anything yet, so there is nothing to name it for.
var errNothingSaid = errors.New("nothing to name it for yet")

// nameSession asks a small model for an agent's name. current is the name it was given last, kept
// unless the work has moved on, so a name does not change on every pass.
func (n Namer) nameSession(ctx context.Context, env *Env, providers []Provider, s Session, current string) (string, error) {
	p, err := ProviderFor(providers, s.Agent)
	if err != nil {
		return "", err
	}
	msgs, err := p.Transcript(ctx, env, s)
	if err != nil {
		return "", err
	}
	asked := false
	for _, m := range msgs {
		asked = asked || (m.Role == "user" && strings.TrimSpace(m.Text) != "")
	}
	if !asked {
		return "", errNothingSaid
	}
	ctx, cancel := context.WithTimeout(ctx, nameTimeout)
	defer cancel()
	prompt := namePrompt(s, gitBranch(ctx, s.Cwd), msgs, current)
	if n.Remote != nil {
		out, err := n.Remote(ctx, prompt)
		if name := cleanName(out); err == nil && name != "" {
			return name, nil
		}
		n.log().Debug("the org server did not name an agent; naming it here", "agent", s.ID, "err", err)
	}
	// The run's directory has askMark in its name, which keeps it out of the agents Discover lists.
	tmp, err := os.MkdirTemp("", askMark+"-name-")
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(tmp)
	a := asking{tmp: tmp, dir: tmp}
	var failed []string
	for _, kind := range nameReaders {
		out, err := nameRuns[kind](ctx, env, s, a, prompt)
		if errors.Is(err, errNoCLI) {
			continue
		}
		if err == nil {
			if name := cleanName(out); name != "" {
				return name, nil
			}
			err = errors.New("it gave no name")
		}
		failed = append(failed, kind+": "+err.Error())
	}
	if len(failed) == 0 {
		return "", fmt.Errorf("none of %s is installed", strings.Join(nameReaders, ", "))
	}
	return "", errors.New(strings.Join(failed, "; "))
}

// nameRuns run each program for a name. Each is given the prompt alone, with no tools, no MCP
// servers, and nothing saved, in a directory of its own.
var nameRuns = map[string]askFunc{
	Claude: func(ctx context.Context, env *Env, s Session, a asking, prompt string) (string, error) {
		return a.run(ctx, env, s, askRun{kind: Claude, stdin: prompt, args: []string{"-p",
			"--model", askModel,
			"--no-session-persistence",
			"--tools", "",
			"--disable-slash-commands",
			"--settings", `{"disableAllHooks":true}`,
			"--strict-mcp-config", "--mcp-config", a.write("mcp.json", `{"mcpServers":{}}`),
			"--system-prompt", NameSystem,
			"--output-format", "text"}})
	},
	Codex: func(ctx context.Context, env *Env, s Session, a asking, prompt string) (string, error) {
		return codexAskRun(ctx, env, s, a, NameSystem+"\n\n"+prompt)
	},
	Pi: func(ctx context.Context, env *Env, s Session, a asking, prompt string) (string, error) {
		return a.run(ctx, env, s, askRun{kind: Pi, stdin: prompt, args: []string{"-p", "--session-dir", a.tmp, "--no-mcp", "--no-tools",
			"--thinking", "off", "--system-prompt", NameSystem}})
	},
}

// NameSystem is the namer's instructions, for the org server's model as for the programs here.
const NameSystem = "You name coding agents, the way you would give a teammate a nickname for their job, so that " +
	"someone glancing at a list of agents knows at once which is which and what each one is up to. You reply with the name alone."

// namePrompt gives the namer the agent's directory, the name it has, and the start and end of its transcript.
func namePrompt(s Session, branch string, msgs []Message, current string) string {
	var t strings.Builder
	t.WriteString("Name this coding agent for what it is working on.\n\n" +
		"- A few plain words, at most " + fmt.Sprint(nameMax) + " characters: the thing it is doing, like \"Slack read receipts\", " +
		"\"OpenCode steering fix\", or \"Billing page redesign\".\n" +
		"- Say the subject, not the activity: no \"Working on\", \"Helping with\", or \"Agent for\".\n" +
		"- No quotes, IDs, hashes, emoji, or trailing punctuation. Leave out the machine, the agent's program, and the " +
		"repository, unless they are what tells the work apart.\n" +
		"- The start of the transcript says what it was asked, the end what it is doing now. Name what it is doing now.\n")
	if current != "" {
		t.WriteString("- It is called \"" + current + "\" now. Reply with that again unless the work has clearly moved on.\n")
	}
	t.WriteString("\nReply with the name alone.\n\n")
	if s.Cwd != "" {
		t.WriteString("It works in " + s.Cwd)
		if branch != "" {
			t.WriteString(", on git branch " + branch)
		}
		t.WriteString(".\n\n")
	}
	t.WriteString("<transcript>\n" + nameExcerpt(msgs) + "</transcript>\n")
	return t.String()
}

// nameExcerpt is the start and the end of a transcript, with what is left out between them marked.
func nameExcerpt(msgs []Message) string {
	blocks := make([]string, len(msgs))
	total := 0
	for i, m := range msgs {
		b := askBlock(m)
		if r := []rune(b); len(r) > nameBlock {
			b = string(r[:nameBlock]) + "…"
		}
		blocks[i] = b + "\n"
		total += len(blocks[i])
	}
	if total <= nameHead+nameTail {
		return strings.Join(blocks, "")
	}
	head, size := 0, 0
	for head < len(blocks) && size+len(blocks[head]) <= nameHead {
		size += len(blocks[head])
		head++
	}
	tail, size := len(blocks), 0
	for tail > head && size+len(blocks[tail-1]) <= nameTail {
		tail--
		size += len(blocks[tail])
	}
	return strings.Join(blocks[:head], "") + "[… part of the transcript is left out here …]\n\n" + strings.Join(blocks[tail:], "")
}

// cleanName is the name in a reply: its first line, without quotes, a label, or a trailing stop, cut to
// nameMax characters at a word.
func cleanName(reply string) string {
	line := ""
	for _, l := range strings.Split(reply, "\n") {
		if l = strings.TrimSpace(l); l != "" {
			line = l
			break
		}
	}
	for _, label := range []string{"Name:", "name:", "NAME:"} {
		line = strings.TrimPrefix(line, label)
	}
	line = strings.Join(strings.Fields(line), " ")
	line = strings.Trim(line, "\"'`*_“”‘’ ")
	line = strings.TrimRight(line, ".!,;: ")
	r := []rune(line)
	if len(r) <= nameMax {
		return line
	}
	cut := string(r[:nameMax])
	if i := strings.LastIndex(cut, " "); i > nameMax/2 {
		cut = cut[:i]
	}
	return strings.TrimRight(cut, ".!,;:-– ")
}
