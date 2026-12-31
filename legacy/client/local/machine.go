// Package local is this machine's side of the pool: Machine answers for every agent session on this
// computer, Shared lets the org see and reach only what the machine's owner shared, and Daemon keeps
// the machine connected to its org and answers the calls the server relays.
package local

import (
	"cmp"
	"context"
	"fmt"
	"strings"
	"time"

	"contextdrop.dev/context-drop/legacy/agentapi"
	"contextdrop.dev/context-drop/legacy/client/agents"
)

// Machine is the Local for the sessions on this computer.
type Machine struct {
	Name string
	// NewEnv and Providers default to the agents package's.
	NewEnv    func() (*agents.Env, error)
	Providers func() []agents.Provider
	// Home is the Context Drop home of a machine whose shared agents stay shared as their sessions
	// change (Follow). Empty leaves shared.json alone.
	Home string
	// LaunchIn and LaunchCommand are the multiplexer and command line Start uses (launch_in and
	// launch_command in config.toml); empty picks one with agents.DefaultMux and runs the bare agent.
	// LaunchCommands are the command lines for single agent kinds ([launch_commands] in config.toml), each used
	// instead of LaunchCommand for its kind.
	LaunchIn       string
	LaunchCommand  string
	LaunchCommands map[string]string
	// StartTimeout bounds how long Start waits for a new agent to appear; zero is a minute.
	StartTimeout time.Duration
	// Scans, when set, shares scans among everything that asks for one (the daemon's). Nil scans for
	// each.
	Scans *Scans
}

// sources are NewEnv and Providers, or the agents package's where they are not set.
func (m Machine) sources() (newEnv func() (*agents.Env, error), providers func() []agents.Provider) {
	newEnv, providers = m.NewEnv, m.Providers
	if newEnv == nil {
		newEnv = agents.NewEnv
	}
	if providers == nil {
		providers = agents.Providers
	}
	return newEnv, providers
}

func (m Machine) discover(ctx context.Context) (*agents.Env, []agents.Provider, agents.Index, error) {
	newEnv, providers := m.sources()
	env, err := newEnv()
	if err != nil {
		return nil, nil, agents.Index{}, err
	}
	ps := providers()
	return env, ps, agents.Discover(ctx, env, ps), nil
}

// Agents lists this machine's live sessions as org agents.
func (m Machine) Agents(ctx context.Context) ([]agentapi.Agent, error) {
	s, err := m.scan(ctx, true)
	if err != nil {
		return nil, err
	}
	// A copy: the scan is shared, and callers filter what they get in place.
	return append([]agentapi.Agent(nil), s.list...), nil
}

// scan looks at the machine: through m.Scans when it is set, else by itself. full also does what
// Agents does with what it found (Follow, Locate), which a shared scan always does.
func (m Machine) scan(ctx context.Context, full bool) (*scan, error) {
	if m.Scans != nil {
		return m.Scans.get(ctx, func(ctx context.Context) *scan { return m.look(ctx, true) })
	}
	s := m.look(ctx, full)
	return s, s.err
}

func (m Machine) look(ctx context.Context, full bool) *scan {
	// When this scan began: what it found is as old as that, however long it took.
	began := time.Now()
	env, providers, idx, err := m.discover(ctx)
	s := &scan{began: began, env: env, providers: providers, idx: idx, err: err}
	if err != nil || !full {
		return s
	}
	if m.Home != "" {
		// Before the caller reads what is shared: a session a shared agent just took up is in it.
		_ = Follow(ctx, env, providers, idx, m.Home, time.Now())
		// For a command that started a server-held agent here (`cdrop codex`), so it claims that
		// agent's sessions from this scan instead of scanning the machine again itself.
		_ = publishScan(m.Home, idx, began)
	}
	agents.Locate(ctx, env, idx.Sessions)
	s.list = make([]agentapi.Agent, 0, len(idx.Sessions))
	for _, sess := range idx.Sessions {
		s.list = append(s.list, FromSession(m.Name, sess))
	}
	nameProcesses(ctx, env, idx.Sessions, s.list)
	return s
}

// nameProcesses fills in the process that holds each main session of list, which is sessions as org agents.
// Only an agent in a terminal of its own is one for as long as its process runs: a server (a Codex app-server,
// OpenCode's service) and an app go from one conversation to another that is not the same work.
func nameProcesses(ctx context.Context, env *agents.Env, sessions []agents.Session, list []agentapi.Agent) {
	procs, err := env.Procs(ctx)
	if err != nil {
		return
	}
	held := map[int]int{}
	for _, s := range sessions {
		if !s.Subagent {
			held[s.PID]++
		}
	}
	for i, s := range sessions {
		if p, ok := procs[s.PID]; ok && s.TTY != "" && s.App == "" && s.Agent != agentapi.OpenCode && !s.Subagent && held[s.PID] == 1 && !p.Start.IsZero() && !agents.SharedServer(p.Command) {
			list[i].Process = fmt.Sprintf("%d-%d", p.PID, p.Start.Unix())
		}
	}
}

// find looks up a session by its local ID. Not found in a shared scan, which may have begun before the
// session started, it looks again in a scan that began after the call.
func (m Machine) find(ctx context.Context, id string) (*scan, agents.Session, error) {
	s, err := m.scan(ctx, false)
	if err != nil {
		return nil, agents.Session{}, err
	}
	sess, err := resolve(s.idx, id)
	if err != nil && m.Scans != nil {
		if s, err = m.scan(fresh(ctx), false); err != nil {
			return nil, agents.Session{}, err
		}
		sess, err = resolve(s.idx, id)
	}
	return s, sess, err
}

// Read returns a local session's transcript.
func (m Machine) Read(ctx context.Context, in agentapi.LocalRead) (agentapi.ReadResult, error) {
	sc, s, err := m.find(ctx, in.ID)
	if err != nil {
		return agentapi.ReadResult{}, err
	}
	env, providers := sc.env, sc.providers
	located := []agents.Session{s}
	agents.Locate(ctx, env, located)
	p, err := agents.ProviderFor(providers, s.Agent)
	if err != nil {
		return agentapi.ReadResult{}, err
	}
	msgs, err := p.Transcript(ctx, env, s)
	if err != nil {
		return agentapi.ReadResult{}, err
	}
	return agentapi.Narrow(FromSession(m.Name, located[0]), FromMessages(msgs), in.ReadOptions), nil
}

// Send delivers a message to a local session.
func (m Machine) Send(ctx context.Context, in agentapi.LocalSend) (agentapi.SendResult, error) {
	sc, s, err := m.find(ctx, in.ID)
	if err != nil {
		return agentapi.SendResult{}, err
	}
	env, providers, idx := sc.env, sc.providers, sc.idx
	// Only the owner's signed-in website DM requires native input. Keep the
	// reply address on the envelope, including when direct input is unavailable.
	o := in.Origin
	ownerDM := o != nil && o.Direct && o.Sender == "website" && o.Human && o.SameOwner && o.Machine == "" && o.Owner != ""
	at := time.Now() // before it is sent: a harness may record it before Send returns
	got, sent, err := agents.Send(ctx, env, providers, idx, s, in.Text, agents.SendOptions{From: in.From, ReplyTo: in.ReplyTo,
		AsPerson: in.AsPerson || ownerDM, RequireDirect: ownerDM, Human: o != nil && o.Human})
	if err != nil {
		return agentapi.SendResult{}, err
	}
	out := agentapi.SendResult{ID: m.Name + "/" + s.ID, Delivered: true, Via: got.Delivery, At: at.UnixMilli()}
	if in.ReportDelivery {
		out.DeliveryMethod = sent.Method
		if in.Origin != nil && in.Origin.SameOwner {
			out.FallbackReason = sent.FallbackReason
		}
	}
	return out, nil
}

// Seen says when a local session took in messages delivered to it, by finding them in its transcript.
func (m Machine) Seen(ctx context.Context, in agentapi.LocalSeen) (agentapi.SeenResult, error) {
	sc, s, err := m.find(ctx, in.ID)
	if err != nil {
		return agentapi.SeenResult{}, err
	}
	env, providers, idx := sc.env, sc.providers, sc.idx
	s = agents.Receiver(idx, s)
	p, err := agents.ProviderFor(providers, s.Agent)
	if err != nil {
		return agentapi.SeenResult{}, err
	}
	var since time.Time // the first delivery asked about
	for _, q := range in.Messages {
		if at := time.UnixMilli(q.At); q.At > 0 && (since.IsZero() || at.Before(since)) {
			since = at
		}
	}
	msgs, err := agents.TranscriptSince(ctx, env, p, s, since)
	if err != nil {
		return agentapi.SeenResult{}, err
	}
	out := agentapi.SeenResult{At: make([]int64, len(in.Messages))}
	for i, q := range in.Messages {
		if t := agents.TakenIn(msgs, q.Text, time.UnixMilli(q.At)); !t.IsZero() {
			out.At[i] = t.UnixMilli()
		}
	}
	return out, nil
}

// Ask answers a question about a local session without interrupting it: a copy of it answers.
func (m Machine) Ask(ctx context.Context, in agentapi.LocalAsk) (agentapi.AskResult, error) {
	sc, s, err := m.find(ctx, in.ID)
	if err != nil {
		return agentapi.AskResult{}, err
	}
	env, providers := sc.env, sc.providers
	if in.WaitMS > 0 {
		// Nobody is waiting past this: an answer made later would be thrown away.
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, time.Duration(in.WaitMS)*time.Millisecond)
		defer cancel()
	}
	answer, err := agents.Ask(ctx, env, providers, s, in.Question, agents.SendOptions{From: in.From, ReplyTo: in.ReplyTo})
	if err != nil && in.WaitMS > 0 && ctx.Err() == context.DeadlineExceeded {
		// Out of the asker's time, which is not the ask going wrong.
		return agentapi.AskResult{}, agentapi.Errorf("timeout", "%v", err)
	}
	if err != nil {
		return agentapi.AskResult{}, agentapi.Errorf("ask_failed", "%v", err)
	}
	return agentapi.AskResult{ID: m.Name + "/" + s.ID, Answer: answer}, nil
}

// resolve finds a session by its exact local ID; org IDs are never prefixes.
func resolve(idx agents.Index, id string) (agents.Session, error) {
	for _, s := range idx.Sessions {
		if s.ID == id {
			return s, nil
		}
	}
	return agents.Session{}, agentapi.Errorf("not_found", "no live agent %s on this machine", id)
}

// FromSession describes a local session as an org agent on machine.
func FromSession(machine string, s agents.Session) agentapi.Agent {
	a := agentapi.Agent{
		ID:         machine + "/" + s.ID,
		Machine:    machine,
		Kind:       s.Agent,
		Role:       agentapi.RoleMain,
		Status:     s.Status,
		Cwd:        s.Cwd,
		Name:       cmp.Or(s.Name, s.Title),
		StartedAt:  stamp(s.StartedAt),
		LastActive: stamp(s.UpdatedAt),
	}
	if s.Subagent {
		a.Role = agentapi.RoleSubagent
		a.Root = machine + "/" + s.ParentID
		a.Parent = a.Root
		a.AgentType = s.Title
		a.Name = s.Name
	}
	switch {
	case s.Location != nil && s.Location.Mux != "":
		l := s.Location
		a.Location = &agentapi.Location{Mux: l.Mux, Session: named(l.Session, ""), Window: named(l.Window, ""), Pane: named(l.Pane, l.Label)}
		a.LocationLabel = l.String()
	case s.App != "":
		a.Location = &agentapi.Location{App: strings.TrimSuffix(s.App, "-desktop")}
		a.LocationLabel = agents.AppLabel(s.App)
	case s.TTY != "":
		a.Location = &agentapi.Location{Terminal: true}
	}
	return a
}

// FromMessages turns a transcript into entries.
func FromMessages(msgs []agents.Message) []agentapi.Entry {
	entries := make([]agentapi.Entry, 0, len(msgs))
	for _, m := range msgs {
		e := agentapi.Entry{Text: m.Text, Time: stamp(m.Time)}
		switch m.Role {
		case "user", "assistant", "recap", "error":
			e.Type = m.Role
		case "tool":
			if m.Tool == nil {
				continue
			}
			e = agentapi.Entry{Type: "tool", Time: e.Time, Name: m.Tool.Name, Input: m.Tool.Input, Result: m.Tool.Result, Failed: m.Tool.Failed}
		case "compacted":
			e = agentapi.Entry{Type: "compacted", Trigger: m.Trigger, Summary: m.Text, Time: e.Time}
		case "system":
			continue
		default:
			e.Type = "assistant"
		}
		entries = append(entries, e)
	}
	return entries
}

func named(id, label string) *agentapi.Named {
	if id == "" {
		return nil
	}
	return &agentapi.Named{ID: id, Label: label}
}

func stamp(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	return t.UTC().Format(time.RFC3339Nano)
}
