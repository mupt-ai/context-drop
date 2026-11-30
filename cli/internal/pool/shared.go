package pool

import (
	"context"
	"strings"
)

// Shared limits what the org can see and do on this machine. Only agents
// working in one of Dirs (or below it) are reported and answered for, unless
// All is set; Accept chooses whose messages they get. An agent that is not
// shared looks the same to the org as one that does not exist.
type Shared struct {
	Local Local
	All   bool
	Dirs  []string // absolute paths
	// Machine is this machine's name in the org.
	Machine string
	// Accept is AcceptOrg (the default when empty), AcceptMine, or AcceptNone.
	Accept string
}

func (s Shared) shares(a Agent) bool {
	if s.All {
		return true
	}
	for _, d := range s.Dirs {
		d = strings.TrimRight(d, "/")
		if a.Cwd == d || strings.HasPrefix(a.Cwd, d+"/") {
			return true
		}
	}
	return false
}

// Agents lists the shared agents.
func (s Shared) Agents(ctx context.Context) ([]Agent, error) {
	list, err := s.Local.Agents(ctx)
	if err != nil {
		return nil, err
	}
	kept := list[:0]
	for _, a := range list {
		if s.shares(a) {
			kept = append(kept, a)
		}
	}
	return kept, nil
}

// admit fails unless the session is a shared agent.
func (s Shared) admit(ctx context.Context, session string) error {
	if s.All {
		return nil
	}
	list, err := s.Agents(ctx)
	if err != nil {
		return err
	}
	for _, a := range list {
		if _, id, ok := SplitID(a.ID); ok && id == session {
			return nil
		}
	}
	return Errorf("not_found", "no live agent %s on this machine", session)
}

// Read reads a shared agent.
func (s Shared) Read(ctx context.Context, in LocalRead) (ReadResult, error) {
	if err := s.admit(ctx, in.ID); err != nil {
		return ReadResult{}, err
	}
	return s.Local.Read(ctx, in)
}

// Ask answers a question about a shared agent from its transcript, if the machine accepts messages from
// whoever asks: the answerer runs here and can read files, so a question is as much a prompt as a message.
func (s Shared) Ask(ctx context.Context, in LocalAsk) (AskResult, error) {
	if err := admits(s.Accept, s.Machine, in.Origin); err != nil {
		return AskResult{}, err
	}
	if err := s.admit(ctx, in.ID); err != nil {
		return AskResult{}, err
	}
	return s.Local.Ask(ctx, in)
}

// Send delivers to a shared agent, if the machine accepts messages from the sender.
func (s Shared) Send(ctx context.Context, in LocalSend) (SendResult, error) {
	if err := admits(s.Accept, s.Machine, in.Origin); err != nil {
		return SendResult{}, err
	}
	if err := s.admit(ctx, in.ID); err != nil {
		return SendResult{}, err
	}
	return s.Local.Send(ctx, in)
}
