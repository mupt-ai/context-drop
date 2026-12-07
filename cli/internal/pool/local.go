package pool

import (
	"context"
	"errors"
	"time"

	"contextdrop.dev/context-drop/internal/agents"
)

// Local is this machine's side of the pool: what the daemon reports and the
// calls it answers.
type Local interface {
	Agents(ctx context.Context) ([]Agent, error)
	Read(ctx context.Context, in LocalRead) (ReadResult, error)
	Send(ctx context.Context, in LocalSend) (SendResult, error)
	Ask(ctx context.Context, in LocalAsk) (AskResult, error)
	Seen(ctx context.Context, in LocalSeen) (SeenResult, error)
}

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
	// Panes, when set, keeps rex's panes between calls to Agents, for a caller that lists agents
	// every few seconds (agents.PaneCache). Read, Send and the rest read every pane afresh, since
	// they may type into one.
	Panes *agents.PaneCache
}

// discover finds this machine's sessions. panes is the cache to place rex agents with; nil reads
// every pane.
func (m Machine) discover(ctx context.Context, panes *agents.PaneCache) (*agents.Env, []agents.Provider, agents.Index, error) {
	newEnv, providers := m.NewEnv, m.Providers
	if newEnv == nil {
		newEnv = agents.NewEnv
	}
	if providers == nil {
		providers = agents.Providers
	}
	env, err := newEnv()
	if err != nil {
		return nil, nil, agents.Index{}, err
	}
	env.Panes = panes
	ps := providers()
	return env, ps, agents.Discover(ctx, env, ps), nil
}

// Agents lists this machine's live sessions as org agents.
func (m Machine) Agents(ctx context.Context) ([]Agent, error) {
	// When this scan began: what it found is as old as that, however long it took.
	began := time.Now()
	env, providers, idx, err := m.discover(ctx, m.Panes)
	if err != nil {
		return nil, err
	}
	if m.Home != "" {
		// Before the caller reads what is shared: a session a shared agent just took up is in it.
		_ = Follow(ctx, env, providers, idx, m.Home, time.Now())
		// For a command that started a server-held agent here (`cdrop codex`), so it claims that
		// agent's sessions from this scan instead of scanning the machine again itself.
		_ = publishScan(m.Home, idx, began)
	}
	agents.Locate(ctx, env, idx.Sessions)
	out := make([]Agent, 0, len(idx.Sessions))
	for _, s := range idx.Sessions {
		out = append(out, FromSession(m.Name, s))
	}
	return out, nil
}

// Read returns a local session's transcript.
func (m Machine) Read(ctx context.Context, in LocalRead) (ReadResult, error) {
	env, providers, idx, err := m.discover(ctx, nil)
	if err != nil {
		return ReadResult{}, err
	}
	s, err := resolve(idx, in.ID)
	if err != nil {
		return ReadResult{}, err
	}
	located := []agents.Session{s}
	agents.Locate(ctx, env, located)
	p, err := agents.ProviderFor(providers, s.Agent)
	if err != nil {
		return ReadResult{}, err
	}
	msgs, err := p.Transcript(ctx, env, s)
	if err != nil {
		return ReadResult{}, err
	}
	return Narrow(FromSession(m.Name, located[0]), FromMessages(msgs), in.ReadOptions), nil
}

// Send delivers a message to a local session.
func (m Machine) Send(ctx context.Context, in LocalSend) (SendResult, error) {
	env, providers, idx, err := m.discover(ctx, nil)
	if err != nil {
		return SendResult{}, err
	}
	s, err := resolve(idx, in.ID)
	if err != nil {
		return SendResult{}, err
	}
	at := time.Now() // before it is sent: a harness may record it before Send returns
	got, err := agents.Send(ctx, env, providers, idx, s, in.Text, agents.SendOptions{From: in.From, ReplyTo: in.ReplyTo})
	if err != nil {
		return SendResult{}, err
	}
	return SendResult{ID: m.Name + "/" + s.ID, Delivered: true, Via: got.Delivery, At: at.UnixMilli()}, nil
}

// Seen says when a local session took in messages delivered to it, by finding them in its transcript.
func (m Machine) Seen(ctx context.Context, in LocalSeen) (SeenResult, error) {
	env, providers, idx, err := m.discover(ctx, nil)
	if err != nil {
		return SeenResult{}, err
	}
	s, err := resolve(idx, in.ID)
	if err != nil {
		return SeenResult{}, err
	}
	s = agents.Receiver(idx, s)
	p, err := agents.ProviderFor(providers, s.Agent)
	if err != nil {
		return SeenResult{}, err
	}
	msgs, err := p.Transcript(ctx, env, s)
	if err != nil {
		return SeenResult{}, err
	}
	out := SeenResult{At: make([]int64, len(in.Messages))}
	for i, q := range in.Messages {
		if t := agents.TakenIn(msgs, q.Text, time.UnixMilli(q.At)); !t.IsZero() {
			out.At[i] = t.UnixMilli()
		}
	}
	return out, nil
}

// Ask answers a question about a local session without interrupting it: a copy of it answers.
func (m Machine) Ask(ctx context.Context, in LocalAsk) (AskResult, error) {
	env, providers, idx, err := m.discover(ctx, nil)
	if err != nil {
		return AskResult{}, err
	}
	s, err := resolve(idx, in.ID)
	if err != nil {
		return AskResult{}, err
	}
	answer, err := agents.Ask(ctx, env, providers, s, in.Question, agents.SendOptions{From: in.From, ReplyTo: in.ReplyTo})
	if err != nil {
		return AskResult{}, Errorf("ask_failed", "%v", err)
	}
	return AskResult{ID: m.Name + "/" + s.ID, Answer: answer}, nil
}

// resolve finds a session by its exact local ID; org IDs are never prefixes.
func resolve(idx agents.Index, id string) (agents.Session, error) {
	for _, s := range idx.Sessions {
		if s.ID == id {
			return s, nil
		}
	}
	return agents.Session{}, Errorf("not_found", "no live agent %s on this machine", id)
}

// AsError turns any error into a wire Error.
func AsError(err error) *Error {
	var e *Error
	if errors.As(err, &e) {
		return e
	}
	return &Error{Code: "failed", Message: err.Error()}
}
