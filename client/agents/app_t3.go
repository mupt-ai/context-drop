package agents

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"contextdrop.dev/context-drop/mods/agents/agentapi"
)

// T3 Code runs each thread's agent only while it works and for a couple of
// minutes after, then ends the process and resumes the same session when the
// thread gets its next message. Its `t3` command starts and messages threads
// on the running app, so Context Drop uses it to start an agent there and to
// reach one whose process has ended.

// t3Providers are T3 Code's names for the agents Context Drop starts in it.
var t3Providers = map[string]string{agentapi.Claude: "claudeAgent", agentapi.Codex: "codex"}

// deliveryT3 is the Delivery of a thread reached through T3 Code.
const deliveryT3 = "t3 code thread"

func (e *Env) t3Home() string {
	return firstNonEmpty(e.Getenv("T3CODE_HOME"), e.path(".t3"))
}

// t3Bin finds the `t3` command: CONTEXT_DROP_T3_BIN, the one the desktop app
// installs in its own folder, then PATH.
func (e *Env) t3Bin() (string, error) {
	if v := e.Getenv("CONTEXT_DROP_T3_BIN"); v != "" {
		return v, nil
	}
	own := filepath.Join(e.t3Home(), "bin", "t3")
	if info, err := os.Stat(own); err == nil && !info.IsDir() {
		return own, nil
	}
	if path, err := exec.LookPath("t3"); err == nil {
		return path, nil
	}
	return "", fmt.Errorf("T3 Code's t3 command was not found; open T3 Code once, which installs %s", own)
}

// t3DefaultModel is the model T3 Code lists first for a provider, from the
// model list the app keeps in its folder, or "" when there is none.
func (e *Env) t3DefaultModel(provider string) string {
	data, err := os.ReadFile(filepath.Join(e.t3Home(), "userdata", "model-manifest.json"))
	if err != nil {
		return ""
	}
	var file struct {
		Manifest struct {
			CurrentModels map[string][]string `json:"currentModels"`
			Providers     map[string]struct {
				Defaults struct {
					Chat string `json:"chat"`
				} `json:"defaults"`
			} `json:"providers"`
		} `json:"manifest"`
	}
	if json.Unmarshal(data, &file) != nil {
		return ""
	}
	if m := file.Manifest.Providers[provider].Defaults.Chat; m != "" {
		return m
	}
	if models := file.Manifest.CurrentModels[provider]; len(models) > 0 {
		return models[0]
	}
	return ""
}

// takeFlag removes --name VALUE or --name=VALUE from args and returns the value.
func takeFlag(args []string, name string) (string, []string) {
	var rest []string
	value := ""
	for i := 0; i < len(args); i++ {
		switch {
		case args[i] == name && i+1 < len(args):
			value = args[i+1]
			i++
		case strings.HasPrefix(args[i], name+"="):
			value = strings.TrimPrefix(args[i], name+"=")
		default:
			rest = append(rest, args[i])
		}
	}
	return value, rest
}

var (
	t3NoProject   = regexp.MustCompile(`No T3 Code project matches`)
	t3OtherModel  = regexp.MustCompile(`Did you mean (\S+?)\?`)
	t3NoSuchThing = regexp.MustCompile(`was not found`)
)

// launchT3 starts a thread in T3 Code with opts.Prompt as its first message
// and waits for the thread's agent to appear. Arguments after -- go to
// `t3 thread start`; --provider and --model among them replace the defaults.
// A folder T3 Code does not know is added as a project first. T3 Code names
// models as the person's agent does, so when it refuses the default model and
// suggests another, that one is used.
func launchT3(ctx context.Context, newEnv func() (*Env, error), providers []Provider, opts LaunchOptions) (LaunchResult, error) {
	if strings.TrimSpace(opts.Prompt) == "" {
		return LaunchResult{}, fmt.Errorf("T3 Code starts a thread with its first message; pass --prompt")
	}
	env, err := newEnv()
	if err != nil {
		return LaunchResult{}, err
	}
	bin, err := env.t3Bin()
	if err != nil {
		return LaunchResult{}, err
	}
	provider, err := ProviderFor(providers, opts.Kind)
	if err != nil {
		return LaunchResult{}, err
	}
	instance, rest := takeFlag(opts.Args, "--provider")
	model, rest := takeFlag(rest, "--model")
	instance = firstNonEmpty(instance, t3Providers[opts.Kind])
	chosen := model != ""
	if model == "" {
		model = env.t3DefaultModel(instance)
	}
	if model == "" {
		return LaunchResult{}, fmt.Errorf("T3 Code lists no default %s model; name one after --, e.g. -- --model NAME", opts.Kind)
	}
	before := liveIDs(ctx, env, provider)
	launchedAt := time.Now()

	var out []byte
	var argv []string
	added, suggested := false, false
	for {
		argv = []string{bin, "thread", "start", "--json", "--provider", instance, "--model", model}
		if !hasFlag(rest, "--title") {
			// Without it T3 Code titles the thread with the prompt's first line. --generate-title shows this
			// one until its own is ready.
			argv = append(argv, "--title", agentapi.Title(opts.Kind, opts.Dir, opts.Name))
		}
		argv = append(argv, rest...)
		argv = append(argv, opts.Dir, "-")
		out, err = env.Run(ctx, []byte(opts.Prompt), argv[0], argv[1:]...)
		if err == nil {
			break
		}
		if !added && t3NoProject.MatchString(err.Error()) {
			if _, addErr := env.Run(ctx, nil, bin, "project", "add", opts.Dir); addErr != nil {
				return LaunchResult{}, fmt.Errorf("add %s to T3 Code: %w", opts.Dir, addErr)
			}
			added = true
			continue
		}
		if m := t3OtherModel.FindStringSubmatch(err.Error()); m != nil && !chosen && !suggested {
			model, suggested = m[1], true
			continue
		}
		return LaunchResult{}, fmt.Errorf("start a T3 Code thread: %w", err)
	}
	var started struct {
		ThreadID string `json:"threadId"`
	}
	if err := json.Unmarshal(out, &started); err != nil || started.ThreadID == "" {
		return LaunchResult{}, fmt.Errorf("T3 Code started a thread but did not say which: %s", oneLine(string(out), 200))
	}
	res := LaunchResult{Mux: agentapi.AppT3Code, Pane: started.ThreadID, Command: ShellJoin(argv), Status: agentapi.LaunchStarted}
	// With --worktree the agent runs in a checkout T3 Code makes, not in the project folder.
	worktree := slices.ContainsFunc(rest, func(a string) bool { return a == "--worktree" || strings.HasPrefix(a, "--worktree=") })
	res, err = awaitInApp(ctx, newEnv, provider, opts, res, agentapi.AppT3Code, before, launchedAt, worktree)
	if err == nil && res.Registered {
		res.Session.HostThread = started.ThreadID
		// Remember the thread, so the session can be reached once T3 Code ends its process.
		_ = env.rememberThread(res.Session)
	}
	return res, err
}

// sendT3 delivers text to a thread through T3 Code, which resumes its agent.
func sendT3(ctx context.Context, env *Env, s Session, text string) error {
	bin, err := env.t3Bin()
	if err != nil {
		return err
	}
	if _, err := env.Run(ctx, []byte(text), bin, "thread", "send", s.HostThread, "-"); err != nil {
		if t3NoSuchThing.MatchString(err.Error()) {
			_ = env.forgetThread(s.ID)
			return fmt.Errorf("T3 Code no longer has the thread of %s; it is forgotten: %w", s.ID, err)
		}
		return err
	}
	return env.rememberThread(s)
}

// hostedThread remembers the T3 Code thread a session belongs to, with what
// is needed to list the session and read its transcript while no process
// runs it.
type hostedThread struct {
	Session    string    `json:"session"`
	Agent      string    `json:"agent"`
	NativeID   string    `json:"native_id"`
	App        string    `json:"app"`
	Thread     string    `json:"thread"`
	Cwd        string    `json:"cwd,omitempty"`
	Name       string    `json:"name,omitempty"`
	Title      string    `json:"title,omitempty"`
	Transcript string    `json:"transcript,omitempty"`
	StartedAt  time.Time `json:"started_at,omitempty"`
	// At is when the thread was last started or messaged from here.
	At time.Time `json:"at"`
}

// Remembered threads are dropped once unused for hostedKeep, oldest first past maxHosted.
const (
	hostedKeep = 14 * 24 * time.Hour
	maxHosted  = 200
)

func (e *Env) hostedPath() string { return filepath.Join(e.ContextDropHome(), "hosted.json") }

// rememberThread records, or refreshes, the thread s belongs to.
func (e *Env) rememberThread(s Session) error {
	var records []hostedThread
	return updateJSON(e.hostedPath(), &records, func() (bool, error) {
		now := time.Now()
		kept := records[:0]
		for _, r := range records {
			if r.Session != s.ID && now.Sub(r.At) < hostedKeep {
				kept = append(kept, r)
			}
		}
		records = append(kept, hostedThread{Session: s.ID, Agent: s.Agent, NativeID: s.NativeID, App: firstNonEmpty(s.App, agentapi.AppT3Code),
			Thread: s.HostThread, Cwd: s.Cwd, Name: s.Name, Title: s.Title, Transcript: s.Transcript, StartedAt: s.StartedAt, At: now})
		if len(records) > maxHosted {
			records = records[len(records)-maxHosted:]
		}
		return true, nil
	})
}

// forgetThread drops the record of a session's thread.
func (e *Env) forgetThread(session string) error {
	var records []hostedThread
	return updateJSON(e.hostedPath(), &records, func() (bool, error) {
		for i, r := range records {
			if r.Session == session {
				records = append(records[:i], records[i+1:]...)
				return true, nil
			}
		}
		return false, nil
	})
}

// addHosted fills in the thread of each live session Context Drop started in
// T3 Code, and lists the ones whose process has ended as idle sessions: T3
// Code still has them, and a message wakes them.
func addHosted(env *Env, providers []Provider, sessions []Session) []Session {
	if env.Getenv == nil {
		return sessions
	}
	data, err := os.ReadFile(env.hostedPath())
	if err != nil {
		return sessions
	}
	var records []hostedThread
	if json.Unmarshal(data, &records) != nil {
		return sessions
	}
	kinds := map[string]bool{}
	for _, p := range providers {
		kinds[p.Kind()] = true
	}
	live := map[string]int{}
	for i, s := range sessions {
		live[s.ID] = i
	}
	for _, r := range records {
		if !kinds[r.Agent] || time.Since(r.At) >= hostedKeep {
			continue
		}
		if i, ok := live[r.Session]; ok {
			sessions[i].HostThread = r.Thread
			continue
		}
		s := Session{ID: r.Session, Agent: r.Agent, NativeID: r.NativeID, Name: r.Name, Title: r.Title, Cwd: r.Cwd, Status: agentapi.StatusIdle,
			StartedAt: r.StartedAt, UpdatedAt: r.At, Transcript: r.Transcript, Delivery: deliveryT3, App: r.App, HostThread: r.Thread}
		if info, err := os.Stat(r.Transcript); err == nil {
			s.UpdatedAt = info.ModTime()
		}
		sessions = append(sessions, s)
	}
	return sessions
}

// asleep reports whether s is a remembered thread with no process running it.
func asleep(s Session) bool { return s.HostThread != "" && s.PID <= 0 }

// hasFlag reports whether args hold one of flags, alone or as flag=value, before any "--" ends them.
func hasFlag(args []string, flags ...string) bool {
	if end := slices.Index(args, "--"); end >= 0 {
		args = args[:end]
	}
	return slices.ContainsFunc(args, func(a string) bool {
		return slices.ContainsFunc(flags, func(f string) bool { return a == f || strings.HasPrefix(a, f+"=") })
	})
}
