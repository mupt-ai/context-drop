package local

import (
	"cmp"
	"context"
	"strings"

	"contextdrop.dev/context-drop/core/pool"
)

// Shared limits what the org can see and do on this machine. Only the agents
// a person added (Added), with their subagents, and the agents working in one
// of Folders (or below it) are reported and answered for, unless All
// is set; Accept chooses whose messages they get. An agent that is not shared
// looks the same to the org as one that does not exist.
type Shared struct {
	Local pool.Local
	All   bool
	// Folders returns the folders shared by hand (`cdrop share DIR`), as absolute paths. Like
	// Added it is asked every time, so sharing one takes effect at once.
	Folders func() []string
	// Added returns the session IDs added by hand, like cc-49901f7f. It is asked every time, so adding
	// one takes effect at once.
	Added func() []string
	// Machine is this machine's name in the org.
	Machine string
	// Accept is AcceptOrg (the default when empty), AcceptMine, or AcceptNone.
	Accept string
	// AllowStart is who may start new agents here (StartOrg, StartMine, machine names, people's IDs),
	// whatever Accept says about messages. Empty, the default, is nobody.
	AllowStart []string
	// StartIn returns the folders a hire, by its machine's name (agent-NAME), may start agents
	// in, as this machine's owner named them: absolute paths, "/" for anywhere. With none named it starts
	// them in the folders shared by hand, and with none of those, nowhere. It is asked every time.
	StartIn func(who string) []string
	// StartArgs reports whether a hire, by its full ID (or, for the agent its name made, its
	// machine's name), may give the agents it starts here arguments of its own, as this machine's owner said
	// (`cdrop hire start-here NAME --args`). Nil, or false, is no. It is asked every time.
	StartArgs func(who string) bool
}

// Why an agent is shared, as SharedBy reports it.
const (
	SharedAll    = "all"
	SharedFolder = "folder"
	SharedAdded  = "added"
)

// SharedBy says why the org can reach an agent: every agent is shared, its folder is, or it (or the
// session it is a subagent of) was added. It is "" for an agent the org cannot reach.
func (s Shared) SharedBy(a pool.Agent) string {
	added, dirs := s.now()
	return s.sharedBy(a, added, dirs)
}

// now reads what is shared by hand at this moment: the added sessions, and every shared folder.
func (s Shared) now() (added, dirs []string) {
	if s.Added != nil {
		added = s.Added()
	}
	if s.Folders != nil {
		dirs = s.Folders()
	}
	return added, dirs
}

// InFolder reports whether a working directory is dir or below it.
func InFolder(cwd, dir string) bool {
	if dir = strings.TrimRight(dir, "/"); dir == "" {
		return true // the root
	}
	return cwd == dir || strings.HasPrefix(cwd, dir+"/")
}

func (s Shared) sharedBy(a pool.Agent, added, dirs []string) string {
	if s.All {
		return SharedAll
	}
	for _, d := range dirs {
		if InFolder(a.Cwd, d) {
			return SharedFolder
		}
	}
	// A subagent follows the session it runs in.
	_, session, _ := strings.Cut(cmp.Or(a.Root, a.ID), "/")
	for _, id := range added {
		if id == session {
			return SharedAdded
		}
	}
	return ""
}

// Agents lists the shared agents.
func (s Shared) Agents(ctx context.Context) ([]pool.Agent, error) {
	list, err := s.Local.Agents(ctx)
	if err != nil {
		return nil, err
	}
	added, dirs := s.now()
	kept := list[:0]
	for _, a := range list {
		if s.sharedBy(a, added, dirs) != "" {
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
	shares := func(ctx context.Context) (bool, error) {
		list, err := s.Agents(ctx)
		if err != nil {
			return false, err
		}
		for _, a := range list {
			if _, id, ok := pool.SplitID(a.ID); ok && id == session {
				return true, nil
			}
		}
		return false, nil
	}
	ok, err := shares(ctx)
	if err == nil && !ok {
		// The scan may be a shared one that began before the session started: look once more in one
		// that began after this call.
		ok, err = shares(fresh(ctx))
	}
	if err != nil {
		return err
	}
	if !ok {
		return pool.Errorf("not_found", "no live agent %s on this machine", session)
	}
	return nil
}

// Read reads a shared agent.
func (s Shared) Read(ctx context.Context, in pool.LocalRead) (pool.ReadResult, error) {
	if err := s.admit(ctx, in.ID); err != nil {
		return pool.ReadResult{}, err
	}
	return s.Local.Read(ctx, in)
}

// Ask has a copy of a shared agent answer a question, if the machine accepts messages from
// whoever asks: the answerer runs here and can read files, so a question is as much a prompt as a message.
func (s Shared) Ask(ctx context.Context, in pool.LocalAsk) (pool.AskResult, error) {
	if err := admits(s.Accept, s.Machine, in.Origin); err != nil {
		return pool.AskResult{}, err
	}
	if err := s.admit(ctx, in.ID); err != nil {
		return pool.AskResult{}, err
	}
	return s.Local.Ask(ctx, in)
}

// Seen says whether a shared agent took in messages delivered to it, as a read of it would show.
func (s Shared) Seen(ctx context.Context, in pool.LocalSeen) (pool.SeenResult, error) {
	if err := s.admit(ctx, in.ID); err != nil {
		return pool.SeenResult{}, err
	}
	return s.Local.Seen(ctx, in)
}

// Send delivers to a shared agent, if the machine accepts messages from the sender.
func (s Shared) Send(ctx context.Context, in pool.LocalSend) (pool.SendResult, error) {
	if err := admits(s.Accept, s.Machine, in.Origin); err != nil {
		return pool.SendResult{}, err
	}
	if err := s.admit(ctx, in.ID); err != nil {
		return pool.SendResult{}, err
	}
	// Only its owner's words go to an agent as if typed there: anyone else's say they were sent.
	in.AsPerson = in.AsPerson && in.Origin != nil && in.Origin.SameOwner
	return s.Local.Send(ctx, in)
}

// admits refuses a message the choice does not accept. machine is the receiving machine's name.
func admits(accept, machine string, o *pool.Origin) error {
	switch accept {
	case "", pool.AcceptOrg:
		return nil
	case pool.AcceptMine:
		if o != nil && o.Machine != "" && (o.Machine == machine || o.SameOwner) {
			return nil
		}
		if o != nil && o.Person != "" {
			if o.SameOwner {
				return nil
			}
			return pool.Errorf("forbidden", "%s only accepts messages from the person who added it", machine)
		}
		return pool.Errorf("forbidden", "%s only accepts messages from its owner's machines", machine)
	}
	return pool.Errorf("forbidden", "%s does not accept messages; the org can only read its agents", machine)
}
