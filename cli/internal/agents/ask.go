package agents

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
)

// AskTimeout bounds one Ask.
const AskTimeout = 5 * time.Minute

// askCopyTimeout bounds the copy of a session, so that when it hangs there is time left to read the
// transcript instead.
const askCopyTimeout = 3 * time.Minute

// askModel reads a transcript for Claude Code; reading one does not need a large model.
const askModel = "haiku"

// askBudget is how much of a transcript, from its end, a reader is given (about 100k tokens).
const askBudget = 400_000

// askMark is in the name of the directory each answering run keeps its files in. That path is on the
// run's command line, which is one way Discover tells such a run from a session (isAskRun).
const askMark = "context-drop-ask"

var (
	// errNoCopy says a session cannot answer as a copy of itself, so its transcript is read instead.
	errNoCopy = errors.New("this session cannot be copied")
	// errNoCLI says an agent's command-line program is not on this machine.
	errNoCLI = errors.New("its command-line program is not installed")
)

// asking is one question being answered.
type asking struct {
	// tmp holds the run's files and is deleted afterwards. Its name has askMark in it.
	tmp string
	// dir is where the session works, or "" when that directory is gone.
	dir string
}

// write puts a file the run needs in tmp and returns its path.
func (a asking) write(name, content string) string {
	path := filepath.Join(a.tmp, name)
	_ = os.WriteFile(path, []byte(content), 0o600) // a run that cannot read it fails and says so
	return path
}

// askFunc answers a prompt about s with one kind of agent's command-line program.
type askFunc func(ctx context.Context, env *Env, s Session, a asking, prompt string) (string, error)

// asker is how one kind of agent answers questions.
type asker struct {
	// copy answers as a copy of the session, which knows everything the session does. The copy cannot
	// change anything, and neither it nor the question is left in the session.
	copy askFunc
	// read answers from a prompt that holds the end of a transcript as text, the transcript of any kind
	// of agent. It reads files and changes nothing.
	read askFunc
	// budget is how much transcript read is given, when less than askBudget.
	budget int
	// blind marks a copy that cannot read files.
	blind bool
}

// askers is how each kind of agent answers. Muse Code and Antigravity CLI cannot copy a session, so
// they only read; OpenCode answers from a session's own context and has no other way to run read-only.
var askers = map[string]asker{
	Claude:      {copy: claudeAskCopy, read: claudeAskRead},
	Codex:       {copy: codexAskCopy, read: codexAskRead},
	Pi:          {copy: piAskCopy, read: piAskRead},
	OpenCode:    {copy: openCodeAskCopy, blind: true},
	Muse:        {read: museAskRead},
	Antigravity: {read: antigravityAskRead, budget: 100_000}, // its prompt is a command-line argument
}

// askReaders read a transcript for a kind of agent that cannot: each takes its prompt on standard
// input, runs with read-only tools, and saves nothing.
var askReaders = []string{Claude, Codex, Pi}

// Ask answers a question about a session without interrupting it: the session never sees the question.
//
// The agent's own command-line program answers. Where it can, it answers as a copy of the session (a
// fork that is not saved), so the answer comes from everything the session knows. A session that
// cannot be copied (a subagent, a Muse Code or Antigravity session, one whose copy fails) has the end of
// its transcript read as text instead, by its own program or, failing that, by Claude Code, Codex, or
// Pi, whichever is installed. Every run has read-only tools and no MCP servers, so it cannot change the
// workspace or message the session it answers for.
//
// It suits questions about what the agent knows or has done; anything the agent must agree to or act
// on is a message (Send).
func Ask(ctx context.Context, env *Env, providers []Provider, s Session, question string, opts SendOptions) (string, error) {
	if strings.TrimSpace(question) == "" {
		return "", errors.New("question is empty")
	}
	p, err := ProviderFor(providers, s.Agent)
	if err != nil {
		return "", err
	}
	msgs, err := p.Transcript(ctx, env, s)
	if err != nil {
		return "", err
	}
	if len(msgs) == 0 {
		return "", fmt.Errorf("%s has no transcript yet", s.ID)
	}
	ctx, cancel := context.WithTimeout(ctx, AskTimeout)
	defer cancel()
	tmp, err := os.MkdirTemp("", askMark+"-")
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(tmp)
	a := asking{tmp: tmp}
	if info, err := os.Stat(s.Cwd); err == nil && info.IsDir() {
		a.dir = s.Cwd
	}
	now := time.Now()
	var failed []string
	// answered reports whether a run gave an answer, and keeps why not for one that was made and failed.
	answered := func(how string, err error) bool {
		if err != nil && !errors.Is(err, errNoCopy) && !errors.Is(err, errNoCLI) {
			failed = append(failed, how+": "+err.Error())
		}
		return err == nil
	}
	own := askers[s.Agent]
	if own.copy != nil {
		copyCtx, done := context.WithTimeout(ctx, askCopyTimeout)
		answer, err := own.copy(copyCtx, env, s, a, askCopyPrompt(s, now, question, opts, !own.blind))
		done()
		if answered("a copy of it", err) {
			return answer, nil
		}
	}
	branch := gitBranch(ctx, a.dir)
	// Its own program reads first, then the others that can.
	var programs []string
	for _, kind := range append([]string{s.Agent}, askReaders...) {
		r := askers[kind]
		if r.read == nil && kind != s.Agent || slices.Contains(programs, kind) {
			continue
		}
		programs = append(programs, kind)
		if r.read == nil || ctx.Err() != nil {
			continue
		}
		budget := askBudget
		if r.budget > 0 {
			budget = r.budget
		}
		answer, err := r.read(ctx, env, s, a, askPrompt(s, branch, now, msgs, question, opts, budget))
		if answered(kind+" reading its transcript", err) {
			return answer, nil
		}
	}
	switch {
	case ctx.Err() == context.DeadlineExceeded:
		return "", fmt.Errorf("no answer about %s within %s", s.ID, AskTimeout)
	case len(failed) == 0:
		return "", fmt.Errorf("asking %s: none of %s is installed on its machine", s.ID, strings.Join(programs, ", "))
	}
	return "", fmt.Errorf("asking %s: %s", s.ID, strings.Join(failed, "; "))
}

// askRun is one run of an agent's command-line program for an answer.
type askRun struct {
	kind  string
	args  []string
	stdin string
	env   []string
	// out is the file the program writes its answer to, when it does not print it.
	out string
}

// run runs r in the session's directory and returns what it answered.
func (a asking) run(ctx context.Context, env *Env, s Session, r askRun) (string, error) {
	bin, ok := env.agentBin(ctx, r.kind, s)
	if !ok {
		return "", errNoCLI
	}
	cmd := exec.CommandContext(ctx, bin, r.args...)
	cmd.Dir = a.dir
	cmd.Env = append(os.Environ(), r.env...)
	cmd.Stdin = strings.NewReader(r.stdin)
	cmd.WaitDelay = 2 * time.Second // a helper the program started must not hold the run open
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		if ctx.Err() != nil {
			return "", fmt.Errorf("no answer in time")
		}
		msg := strings.TrimSpace(stderr.String() + "\n" + stdout.String())
		if msg == "" {
			msg = err.Error()
		}
		return "", errors.New(lastOf(msg, 300))
	}
	answer := stdout.String()
	if r.out != "" {
		data, err := os.ReadFile(r.out)
		if err != nil {
			return "", errors.New("it wrote no answer")
		}
		answer = string(data)
	}
	if answer = strings.TrimSpace(answer); answer == "" {
		return "", errors.New("it gave no answer")
	}
	return answer, nil
}

// lastOf is the end of s on one line: a program that fails says why last, after whatever it printed
// on the way.
func lastOf(s string, max int) string {
	r := []rune(strings.Join(strings.Fields(s), " "))
	if len(r) > max {
		return "…" + string(r[len(r)-max+1:])
	}
	return string(r)
}

// agentBin returns the command-line program of a kind of agent, and whether there is one: the one on
// PATH (or that CONTEXT_DROP_<KIND>_BIN names), or, for the kind of agent s is on a machine with none,
// the program running s. An app that hosts an agent (Conductor, T3 Code with its own binary) brings a
// copy that is on nobody's PATH.
func (e *Env) agentBin(ctx context.Context, kind string, s Session) (string, bool) {
	bin := e.Bin(kind)
	if _, err := exec.LookPath(bin); err == nil {
		return bin, true
	}
	if s.Agent != kind {
		return bin, false
	}
	own := e.executable(ctx, s.PID)
	base := filepath.Base(own)
	switch {
	case own == "":
	case kind == Claude && strings.Contains(strings.ToLower(own), "claude"),
		(kind == Codex || kind == Muse) && strings.HasPrefix(base, kind),
		kind == Antigravity && base == Antigravity:
		return own, true
	}
	return bin, false
}

// claudeAskArgs are the arguments of a Claude Code run that answers and exits: read-only tools, and
// nothing of the project's runs, neither hooks (they could change the workspace) nor MCP servers (one
// could message the very session that must not be interrupted). Nothing is saved.
func claudeAskArgs(a asking, more ...string) []string {
	return append([]string{"-p",
		"--no-session-persistence",
		"--tools", "Read,Grep,Glob",
		"--settings", `{"disableAllHooks":true}`,
		"--strict-mcp-config", "--mcp-config", a.write("mcp.json", `{"mcpServers":{}}`),
		"--output-format", "text"}, more...)
}

// claudeAskCopy forks the session. A subagent has no session of its own to fork.
func claudeAskCopy(ctx context.Context, env *Env, s Session, a asking, prompt string) (string, error) {
	if s.Subagent || s.NativeID == "" {
		return "", errNoCopy
	}
	return a.run(ctx, env, s, askRun{kind: Claude, stdin: prompt, args: claudeAskArgs(a, "--resume", s.NativeID, "--fork-session")})
}

func claudeAskRead(ctx context.Context, env *Env, s Session, a asking, prompt string) (string, error) {
	return a.run(ctx, env, s, askRun{kind: Claude, stdin: prompt, args: claudeAskArgs(a, "--model", askModel)})
}

// codexAskRun is a Codex run that answers and exits. It is sandboxed read-only and asks for no
// approval, is not saved (--ephemeral), and has no MCP servers or apps: the sandbox does not hold those
// back, and one could message the session or act somewhere else. The prompt is on standard input.
func codexAskRun(ctx context.Context, env *Env, s Session, a asking, prompt string, how ...string) (string, error) {
	bin, ok := env.agentBin(ctx, Codex, s)
	if !ok {
		return "", errNoCLI
	}
	out := filepath.Join(a.tmp, "answer")
	args := append([]string{"exec"}, how...)
	args = append(args, "--ephemeral", "--skip-git-repo-check",
		"-c", `sandbox_mode="read-only"`, "-c", `approval_policy="never"`, "-c", "notify=[]", "-c", "features.apps=false")
	for _, name := range codexMCPServers(ctx, bin) {
		args = append(args, "-c", "mcp_servers."+name+".enabled=false")
	}
	return a.run(ctx, env, s, askRun{kind: Codex, stdin: prompt, out: out, args: append(args, "-o", out, "-")})
}

var tomlBareKey = regexp.MustCompile(`^[A-Za-z0-9_-]+$`)

// codexMCPServers names the MCP servers Codex would start, each as a key of its configuration. Codex
// has no switch for all of them at once, so a run that must have none turns each off.
func codexMCPServers(ctx context.Context, bin string) []string {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	raw, err := exec.CommandContext(ctx, bin, "mcp", "list", "--json").Output()
	if err != nil {
		return nil
	}
	var servers []struct {
		Name    string `json:"name"`
		Enabled bool   `json:"enabled"`
	}
	if json.Unmarshal(raw, &servers) != nil {
		return nil
	}
	var names []string
	for _, srv := range servers {
		switch {
		case !srv.Enabled || srv.Name == "":
		case tomlBareKey.MatchString(srv.Name):
			names = append(names, srv.Name)
		default:
			names = append(names, strconv.Quote(srv.Name))
		}
	}
	return names
}

// codexAskCopy forks the thread. A subagent is a thread of its own, so it forks too.
func codexAskCopy(ctx context.Context, env *Env, s Session, a asking, prompt string) (string, error) {
	if s.NativeID == "" {
		return "", errNoCopy
	}
	return codexAskRun(ctx, env, s, a, prompt, "fork", s.NativeID)
}

func codexAskRead(ctx context.Context, env *Env, s Session, a asking, prompt string) (string, error) {
	return codexAskRun(ctx, env, s, a, prompt)
}

// piAskArgs are the arguments of a Pi run that answers and exits: read-only tools and no MCP servers,
// with its session kept in the run's own directory, which is deleted. Extensions stay on, since one may
// provide the model the session uses. The prompt is on standard input.
func piAskArgs(a asking, more ...string) []string {
	return append([]string{"-p", "--session-dir", a.tmp, "--no-mcp", "--tools", "read,grep,find,ls"}, more...)
}

// piAskCopy forks the session's file. Pi keeps the fork's model as the session's.
func piAskCopy(ctx context.Context, env *Env, s Session, a asking, prompt string) (string, error) {
	if s.Transcript == "" {
		return "", errNoCopy
	}
	return a.run(ctx, env, s, askRun{kind: Pi, stdin: prompt, args: piAskArgs(a, "--fork", s.Transcript)})
}

func piAskRead(ctx context.Context, env *Env, s Session, a asking, prompt string) (string, error) {
	return a.run(ctx, env, s, askRun{kind: Pi, stdin: prompt, args: piAskArgs(a)})
}

// openCodeAskCopy has OpenCode answer from the session's context, which it does without adding to the
// session's history or giving the answer any tools. A subagent is a session of its own, so it answers too.
func openCodeAskCopy(ctx context.Context, env *Env, s Session, _ asking, prompt string) (string, error) {
	if s.NativeID == "" {
		return "", errNoCopy
	}
	if _, ok := env.agentBin(ctx, OpenCode, s); !ok {
		return "", errNoCLI
	}
	var resp struct {
		Data struct {
			Text string `json:"text"`
		} `json:"data"`
	}
	path := "/api/session/" + url.PathEscape(s.NativeID) + "/generate"
	if err := (openCodeProvider{}).api(ctx, env, &resp, "POST", path, map[string]any{"prompt": prompt}); err != nil {
		return "", errors.New(lastOf(err.Error(), 300))
	}
	answer := strings.TrimSpace(resp.Data.Text)
	if answer == "" {
		return "", errors.New("it gave no answer")
	}
	return answer, nil
}

// museAskRead has Muse Code answer a prompt from a file, with writing, the shell, and the web off, and
// no session log. Muse Code cannot copy a session.
func museAskRead(ctx context.Context, env *Env, s Session, a asking, prompt string) (string, error) {
	args := []string{"exec", "--prompt-file", a.write("prompt.txt", prompt)}
	if a.dir != "" {
		args = append(args, "--workspace", a.dir)
	}
	args = append(args, "--disable-write", "--disable-shell", "--disable-web-tools", "--disable-request-user-input",
		"--disable-reminders", "--no-session-log")
	// MUSE_NO_AUTO_UPDATE keeps the run from updating Muse Code.
	return a.run(ctx, env, s, askRun{kind: Muse, args: args, env: []string{"MUSE_NO_AUTO_UPDATE=1"}})
}

// antigravityAskRead has Antigravity CLI answer a prompt in plan mode, which edits nothing, in its
// sandbox. It takes a prompt only as an argument, and cannot copy a conversation.
func antigravityAskRead(ctx context.Context, env *Env, s Session, a asking, prompt string) (string, error) {
	return a.run(ctx, env, s, askRun{kind: Antigravity,
		args: []string{"--mode", "plan", "--sandbox", "--log-file", filepath.Join(a.tmp, "agy.log"), "-p", prompt}})
}

// askedBy names who asks.
func askedBy(opts SendOptions) string {
	switch {
	case strings.TrimSpace(opts.ReplyTo) != "":
		return "Agent " + opts.ReplyTo
	case strings.TrimSpace(opts.From) != "":
		return strings.TrimSpace(opts.From)
	}
	return "Someone"
}

// askCopyPrompt asks a copy of the session the question. The copy knows what the session knows, so it
// is told only that it is a copy, who asks, and to change nothing.
func askCopyPrompt(s Session, now time.Time, question string, opts SendOptions, reads bool) string {
	var t strings.Builder
	t.WriteString("[context-drop] " + askedBy(opts) + " has a question for agent " + s.ID + ". You are a copy of that agent, made only " +
		"to answer it: the agent itself carries on and never sees this, and nothing you say or do here reaches it.\n\n")
	t.WriteString("The time now is " + now.Local().Format(askTime+" MST") + ".\n\n")
	t.WriteString("Answer briefly, from what you know and have done in this conversation.")
	if reads {
		t.WriteString(" You may read files to check.")
	}
	t.WriteString(" Change nothing and message no one: do not edit files, run anything that changes anything, or carry on with the " +
		"agent's work. If you cannot tell, say so instead of guessing.\n\nQuestion: " + question)
	return t.String()
}

// askPrompt gives the answerer the question, who asks it, what the agent is doing, and the end of the
// transcript, newest kept first: prompts, replies, and tool calls, each with its time.
func askPrompt(s Session, branch string, now time.Time, msgs []Message, question string, opts SendOptions, budget int) string {
	who := askedBy(opts)
	var blocks []string
	size := 0
	for i := len(msgs) - 1; i >= 0 && size < budget; i-- {
		b := askBlock(msgs[i])
		blocks = append(blocks, b)
		size += len(b)
	}
	var t strings.Builder
	t.WriteString("[context-drop] " + who + " has a question for agent " + s.ID + ".\n\n")
	t.WriteString("The time now is " + now.Local().Format(askTime+" MST") + ".")
	switch s.Status {
	case StatusWorking:
		t.WriteString(" The agent is working: the tool calls after its last reply are what it is doing now.")
	case StatusIdle:
		t.WriteString(" The agent is idle, waiting for its user.")
	case StatusBlocked:
		t.WriteString(" The agent is blocked, waiting for its user to answer a question or approve a tool call.")
	}
	if s.Cwd != "" {
		t.WriteString(" It works in " + s.Cwd)
		if branch != "" {
			t.WriteString(", on git branch " + branch)
		}
		t.WriteString(".")
	}
	t.WriteString("\n\nBelow is its transcript, oldest first: its user's prompts, its replies, and its tool calls (the tool, " +
		"what it ran on, and the start of its output), each with its local time")
	if size >= budget {
		t.WriteString("; earlier parts are cut")
	}
	t.WriteString(".\n\nAnswer as that agent would, briefly, from the transcript. Its tool calls show what it ran and what " +
		"came back, including since it last wrote. If the transcript does not say, you may read files in the agent's working directory. If you still " +
		"cannot tell, say so instead of guessing. Do not change anything.\n\n<transcript>\n")
	for i := len(blocks) - 1; i >= 0; i-- {
		t.WriteString(blocks[i] + "\n")
	}
	t.WriteString("</transcript>\n\nQuestion: " + question)
	return t.String()
}

const askTime = "2006-01-02 15:04"

// askBlock writes one message for the answerer: a tool call on one line, any other message under a header.
func askBlock(m Message) string {
	stamp := ""
	if !m.Time.IsZero() {
		stamp = " " + m.Time.Local().Format(askTime)
	}
	switch {
	case m.Role == "compacted":
		return "[compacted" + stamp + "] The conversation was compacted here; this summary replaced what came before:\n" + m.Text + "\n"
	case m.Tool == nil:
		return "[" + m.Role + stamp + "]\n" + m.Text + "\n"
	}
	line := "[tool" + stamp + "] " + m.Tool.Name
	if m.Tool.Input != "" {
		line += ": " + m.Tool.Input
	}
	if m.Tool.Failed {
		line += " -> failed"
	}
	if m.Tool.Result != "" {
		line += " -> " + m.Tool.Result
	}
	return line
}

// gitBranch is the branch checked out in dir, or "" when there is none or it takes too long to tell.
func gitBranch(ctx context.Context, dir string) string {
	if dir == "" {
		return ""
	}
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, "git", "-C", dir, "branch", "--show-current").Output()
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
}
