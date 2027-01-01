// Package agents coordinates machine-owned processes in one organization.
package agents

import (
	"context"
	"errors"
	"strings"
	"time"

	"contextdrop.dev/context-drop/modkit"
	"contextdrop.dev/context-drop/mods/agents/api"
	harness "contextdrop.dev/context-drop/mods/harnesses/api"
	storage "contextdrop.dev/context-drop/mods/storage/api"
)

// Callbacks use raw IDs. MachineOwner must reject revoked machines.
// Issue must bind the credential to agent:<agentID> only. Revoke is idempotent.
type Config struct {
	Ask          *AskProvider
	MachineOwner func(ctx modkit.Context, machineID string) (personID string, err error)
	Issue        func(ctx context.Context, personID, agentID string, ttl time.Duration) (token, credentialID string, err error)
	Revoke       func(ctx context.Context, credentialID string) error
}

func Mod(c Config) modkit.Definition {
	d := modkit.Definition{
		Name: api.Name, Version: "1.0.0", Description: "Managed agents and machine control",
		Requires:    map[string]string{storage.Name: "1.1.0", "machines": "1.0.0"},
		Permissions: []string{storage.QueryMethod, "machines.get"},
		Start: func(context.Context) error {
			if c.MachineOwner == nil || c.Issue == nil || c.Revoke == nil {
				return errors.New("agents requires machine ownership, issue and revoke callbacks")
			}
			return nil
		},
		Methods: map[string]modkit.Method{
			"start":    modkit.Handle("Queue an agent on your machine", c.start),
			"poll":     modkit.Handle("Claim one queued launch for this machine", c.poll),
			"register": modkit.Handle("Register an agent on this machine", c.register),
			"report":   modkit.Handle("Send a process snapshot and check for stop", c.report),
			"stop":     modkit.Handle("Cancel a launch or request process termination", c.stop),
			"get":      modkit.Handle("Discover an agent by ID", get),
			"list":     modkit.Handle("Discover up to 100 agents in ID order", list),
			"read":     modkit.Handle("Read the latest output snapshot", read),
		}}
	if c.Ask != nil {
		d.Methods["ask"] = modkit.Command(modkit.Handle("Send question and latest 16 KiB of output to the configured model (--send-context). For a complete reported copy also use --context transcript --send-transcript. No live contact.", c.ask), "ask", "target", "question")
	}
	return d
}

var (
	denied      = &modkit.Error{Code: "denied", Message: "agent operation denied"}
	missing     = &modkit.Error{Code: "not_found", Message: "agent unavailable"}
	unavailable = &modkit.Error{Code: "unavailable", Message: "credential operation failed"}
	invalid     = &modkit.Error{Code: "invalid_input", Message: "invalid agent input"}
)

type row struct {
	Agent        api.Agent  `json:"agent"`
	Launch       api.Launch `json:"launch"`
	CredentialID string     `json:"credential_id"`
}

func one[T any](ctx modkit.Context, name string, args any) (T, error) {
	rows, err := storage.Query[T](ctx, name, args)
	if len(rows) == 0 {
		var zero T
		if err == nil {
			err = missing
		}
		return zero, err
	}
	return rows[0], err
}

func is(id, kind string) bool {
	prefix, raw, ok := strings.Cut(id, ":")
	return ok && prefix == kind && raw != "" && !strings.ContainsAny(raw, ":\x00 \t\r\n")
}
func member(ctx modkit.Context) bool {
	id := ctx.Caller().ID
	return is(id, "person") || is(id, "machine") || is(id, "agent") || is(id, "key")
}
func get(ctx modkit.Context, in api.ByID) (api.Agent, error) {
	if !member(ctx) {
		return api.Agent{}, denied
	}
	return one[api.Agent](ctx, "get", in)
}
func list(ctx modkit.Context, in api.ListInput) ([]api.Agent, error) {
	if !member(ctx) {
		return nil, denied
	}
	return storage.Query[api.Agent](ctx, "list", in)
}
func read(ctx modkit.Context, in api.ByID) (api.Snapshot, error) {
	if !member(ctx) {
		return api.Snapshot{}, denied
	}
	return one[api.Snapshot](ctx, "read", map[string]string{"id": in.ID, "caller": ctx.Caller().ID})
}

func (c Config) owner(ctx modkit.Context, machine string) (string, error) {
	if !is(machine, "machine") {
		return "", denied
	}
	person, err := c.MachineOwner(ctx, strings.TrimPrefix(machine, "machine:"))
	var failure *modkit.Error
	if errors.As(err, &failure) && failure.Code == "unavailable" {
		return "", unavailable
	}
	if err != nil || !is("person:"+person, "person") {
		return "", denied
	}
	return "person:" + person, nil
}
func insert(ctx modkit.Context, owner, machine, state string, l api.Launch) (row, error) {
	l.Name = strings.TrimSpace(l.Name)
	if l.Name == "" {
		l.Name = l.Kind
	}
	h, ok := harness.Lookup(l.Kind)
	if !ok || len(l.Name) > 256 || len(l.Args) > 512 {
		return row{}, invalid
	}
	l.Kind = h.Kind
	n := 0
	for _, s := range append([]string{l.Name, l.Dir, l.Prompt}, l.Args...) {
		n += len(s)
		if strings.ContainsRune(s, 0) || n > 64<<10 {
			return row{}, invalid
		}
	}
	return one[row](ctx, "insert", map[string]any{"machine_id": machine, "person_id": owner, "launch": l, "state": state})
}
func (c Config) start(ctx modkit.Context, in api.StartInput) (api.Agent, error) {
	if !is(ctx.Caller().ID, "person") {
		return api.Agent{}, denied
	}
	owner, err := c.owner(ctx, in.MachineID)
	if err != nil {
		return api.Agent{}, err
	}
	if ctx.Caller().ID != owner {
		return api.Agent{}, denied
	}
	r, err := insert(ctx, owner, in.MachineID, "queued", in.Launch)
	return r.Agent, err
}
func (c Config) register(ctx modkit.Context, in api.Launch) (api.Work, error) {
	machine := ctx.Caller().ID
	owner, err := c.owner(ctx, machine)
	if err != nil {
		return api.Work{}, err
	}
	r, err := insert(ctx, owner, machine, "starting", in)
	if err != nil {
		return api.Work{}, err
	}
	return c.issue(ctx, r)
}
func (c Config) poll(ctx modkit.Context, in api.PollInput) (api.PollResult, error) {
	machine := ctx.Caller().ID
	owner, err := c.owner(ctx, machine)
	if err != nil {
		return api.PollResult{}, err
	}
	if in.Active != nil {
		abandoned, err := storage.Query[row](ctx, "abandoned", map[string]any{"machine_id": machine, "person_id": owner, "active": *in.Active})
		if err != nil {
			return api.PollResult{}, err
		}
		for _, r := range abandoned {
			if _, err := c.finish(ctx, r, nil); err != nil {
				return api.PollResult{}, err
			}
		}
	}
	r, err := one[row](ctx, "claim", map[string]string{"machine_id": machine, "person_id": owner})
	if err == missing {
		return api.PollResult{}, nil
	}
	if err != nil {
		return api.PollResult{}, err
	}
	work, err := c.issue(ctx, r)
	if err != nil {
		return api.PollResult{}, err
	}
	return api.PollResult{Work: &work}, nil
}

// RevokeMachine drains both registered and worker-managed agents.
func (c Config) RevokeMachine(ctx context.Context, h *modkit.Host, machine string) error {
	return h.Service(ctx, api.Name, func(call modkit.Context) error {
		for {
			rows, err := storage.Query[row](call, "revokeMachine", map[string]string{"machine_id": machine})
			if err != nil || len(rows) == 0 {
				return err
			}
			for _, r := range rows {
				if _, err := c.finish(call, r, nil); err != nil {
					return err
				}
			}
		}
	})
}

func (c Config) issue(ctx modkit.Context, r row) (api.Work, error) {
	a := r.Agent
	// Revocation may have completed before the starting row was visible.
	// Once visible, a concurrent cleanup prevents bind or sees the credential.
	if owner, err := c.owner(ctx, a.MachineID); err != nil || owner != a.PersonID {
		_, _ = one[api.Agent](ctx, "fail", api.ByID{ID: a.ID})
		return api.Work{}, unavailable
	}
	token, id, err := c.Issue(ctx, strings.TrimPrefix(a.PersonID, "person:"), strings.TrimPrefix(a.ID, "agent:"), 24*time.Hour)
	if err == nil && token != "" && id != "" {
		bound, bindErr := one[api.Agent](ctx, "bind", map[string]string{"id": a.ID, "credential_id": id})
		if bindErr == nil {
			return api.Work{Agent: bound, Launch: r.Launch, Token: token}, nil
		}
	}
	// Stop may have won while auth was issuing the credential.
	if id != "" {
		cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		if err := c.Revoke(cleanup, id); err != nil {
			ctx.Logger().Error("agent credential cleanup failed", "agent", a.ID)
		}
	}
	_, _ = one[api.Agent](ctx, "fail", api.ByID{ID: a.ID})
	return api.Work{}, unavailable
}

func (c Config) finish(ctx modkit.Context, r row, err error) (api.Agent, error) {
	if err != nil {
		return api.Agent{}, err
	}
	if r.CredentialID != "" {
		if err := c.Revoke(ctx, r.CredentialID); err != nil {
			return api.Agent{}, unavailable
		}
		if _, err := storage.Query[api.Agent](ctx, "released", map[string]string{"id": r.Agent.ID, "credential_id": r.CredentialID}); err != nil {
			return api.Agent{}, err
		}
	}
	return r.Agent, nil
}
func (c Config) stop(ctx modkit.Context, in api.ByID) (api.Agent, error) {
	caller := ctx.Caller().ID
	if !is(caller, "person") && !is(caller, "agent") {
		return api.Agent{}, denied
	}
	r, err := one[row](ctx, "stop", map[string]string{"caller": caller, "id": in.ID})
	return c.finish(ctx, r, err)
}
func (c Config) report(ctx modkit.Context, in api.ReportInput) (api.Agent, error) {
	machine := ctx.Caller().ID
	owner, err := c.owner(ctx, machine)
	if err != nil {
		return api.Agent{}, err
	}
	if (in.State != "running" && in.State != "stopped" && in.State != "failed") || len(in.Output) > api.MaxOutput || strings.ContainsRune(in.Output, 0) {
		return api.Agent{}, invalid
	}
	if in.TranscriptComplete || in.Transcript != "" {
		if ctx.Caller() != ctx.Invoker() || ctx.Caller().Provider {
			return api.Agent{}, denied
		}
		if !in.TranscriptComplete || strings.TrimSpace(in.Transcript) == "" || len(in.Transcript) > api.MaxTranscript || strings.ContainsRune(in.Transcript, 0) {
			return api.Agent{}, invalid
		}
	}
	r, err := one[row](ctx, "report", map[string]string{"machine_id": machine, "person_id": owner, "id": in.ID, "state": in.State, "output": in.Output, "transcript": in.Transcript})
	// The stop transaction already requested revocation. Deliver the stop
	// even if auth is down. The terminal report retries revocation.
	if in.State == "running" {
		return r.Agent, err
	}
	return c.finish(ctx, r, err)
}

// Parent resolves only the credential bound to this agent and owner.
func Parent(ctx context.Context, h *modkit.Host, agent, person, credential string) (string, error) {
	var machine string
	err := h.Service(ctx, api.Name, func(call modkit.Context) error {
		var err error
		machine, err = one[string](call, "parent", map[string]string{"id": agent, "person_id": "person:" + person, "credential_id": credential})
		return err
	})
	return machine, err
}
