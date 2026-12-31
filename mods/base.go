package mods

import (
	"context"
	"encoding/json"
	"strings"

	"contextdrop.dev/context-drop/mods/agents/agentapi"
)

// Base names cannot collide with deployed names. The same definitions supply
// offline discovery, machine RPC and calls from deployed mods.
const (
	BasePrefix = "base:"
	MaxDepth   = 4
)

type Definition struct {
	Name        string          `json:"name"`
	Description string          `json:"description"`
	Input       json.RawMessage `json:"input"`
	Output      json.RawMessage `json:"output"`
}

type ReadInput struct {
	ID string `json:"id"`
	agentapi.ReadOptions
}

type ReplyInput struct {
	ID   string `json:"id"`
	Text string `json:"text"`
}

// Delivery describes a requested route. Only the host can bind a report or
// an inbox message to an authenticated sender and its original recipient.
type Delivery struct {
	agentapi.SendRequest
	ReplyID, Report string
}

// Address restores the wire address for a host forwarding to another machine.
func (d Delivery) Address() string {
	if d.ReplyID != "" {
		return "web:" + d.ReplyID
	}
	if d.Report != "" {
		return "report:" + d.To + ":" + d.Report
	}
	return d.To
}

// Base is scoped to one invocation. Host functions close over the authenticated
// caller. No credential, grant, or depth comes from a mod's arguments.
type Base struct {
	List    func(context.Context, agentapi.Selector) (any, error)
	Read    func(context.Context, ReadInput) (any, error)
	Ask     func(context.Context, agentapi.AskRequest) (agentapi.AskResult, error)
	Deliver func(context.Context, Delivery) (agentapi.SendResponse, error)
}

type native struct {
	Definition
	run func(context.Context, Base, json.RawMessage, int) (any, error)
}

func bind[T any](name, description, input, output string, run func(context.Context, Base, T, int) (any, error)) native {
	return native{Definition{BasePrefix + name, description, json.RawMessage(input), json.RawMessage(output)}, func(ctx context.Context, b Base, raw json.RawMessage, depth int) (any, error) {
		var in T
		if len(raw) == 0 {
			raw = json.RawMessage("{}")
		}
		if err := json.Unmarshal(raw, &in); err != nil {
			return nil, agentapi.Errorf("bad_request", "invalid JSON: %v", err)
		}
		return run(ctx, b, in, depth)
	}}
}

const selectorSchema = `{"type":"object","properties":{"id":{"type":"string"},"all":{"type":"boolean"},"machine":{"type":"string"},"cwd":{"type":"string"},"kind":{"type":"string"}}}`
const sentSchema = `{"type":"object","required":["results"],"properties":{"results":{"type":"array","items":{"type":"object","properties":{"id":{"type":"string"},"delivered":{"type":"boolean"},"via":{"type":"string"},"error":{"type":"object"}}}},"duplicate":{"type":"boolean"}}}`

// Use a function to build the table: reply calls back into the dispatcher.
// Each discovery returns fresh schema bytes, safe for the caller to edit.
func catalog() []native {
	return []native{
		bind("list", "List matching agents", selectorSchema,
			`{"type":"array","items":{"type":"object","properties":{"id":{"type":"string"},"status":{"type":"string"}}}}`,
			func(ctx context.Context, b Base, in agentapi.Selector, _ int) (any, error) {
				if b.List == nil {
					return nil, unavailable("list")
				}
				return b.List(ctx, in)
			}),
		bind("read", "Read an agent's transcript",
			`{"type":"object","required":["id"],"properties":{"id":{"type":"string"},"last":{"type":"integer"},"after":{"type":"string"},"tools":{"type":"integer"},"all":{"type":"boolean"}}}`,
			`{"type":"object","properties":{"agent":{"type":"object"},"entries":{"type":"array","items":{"type":"object"}},"cursor":{"type":"string"},"run":{"type":"integer"},"runs":{"type":"integer"}}}`,
			func(ctx context.Context, b Base, in ReadInput, _ int) (any, error) {
				if b.Read == nil {
					return nil, unavailable("read")
				}
				return b.Read(ctx, in)
			}),
		bind("ask", "Ask an agent a question without interrupting it",
			`{"type":"object","required":["id","question"],"properties":{"id":{"type":"string"},"question":{"type":"string"},"from":{"type":"string"}}}`,
			`{"type":"object","required":["id","answer"],"properties":{"id":{"type":"string"},"answer":{"type":"string"}}}`,
			func(ctx context.Context, b Base, in agentapi.AskRequest, _ int) (any, error) {
				if b.Ask == nil {
					return nil, unavailable("ask")
				}

				if strings.TrimSpace(in.Question) == "" {
					return nil, agentapi.Errorf("bad_request", "question is empty")
				}
				return b.Ask(ctx, in)
			}),
		bind("send", "Send a message to an agent, a group of agents, or a person",
			`{"type":"object","required":["text"],"oneOf":[{"required":["to"]},{"required":["target"]}],"properties":{"to":{"type":"string"},"target":`+selectorSchema+`,"text":{"type":"string"},"from":{"type":"string"},"idempotency_key":{"type":"string"}}}`, sentSchema, send),
		bind("reply", "Answer a message sent to you",
			`{"type":"object","required":["id","text"],"properties":{"id":{"type":"string"},"text":{"type":"string"}}}`, sentSchema,
			func(ctx context.Context, b Base, in ReplyInput, depth int) (any, error) {
				if in.ID == "" {
					return nil, agentapi.Errorf("bad_request", "missing message ID")
				}
				raw, _ := json.Marshal(agentapi.SendRequest{To: "web:" + in.ID, Text: in.Text})
				return b.Call(ctx, "base:send", raw, depth+1)
			}),
	}
}

func send(ctx context.Context, b Base, in agentapi.SendRequest, _ int) (any, error) {
	if in.To != "" && !in.Target.IsZero() {
		return nil, agentapi.Errorf("bad_request", "name who it is for one way: to, or a target")
	}
	if in.To == "" && in.Target.IsZero() {
		return nil, agentapi.Errorf("bad_request", "name a target: a person, a group, an agent ID, or all, machine, cwd, or kind")
	}
	if in.Target.ID != "" {
		in.To, in.Target = in.Target.ID, agentapi.Selector{}
	}
	d := Delivery{SendRequest: in}
	if dest, ok := strings.CutPrefix(in.To, "report:"); ok {
		d.To, d.Report, _ = strings.Cut(dest, ":")
		machine, _, valid := agentapi.SplitID(d.To)
		if !valid || !agentapi.IsAgentMachine(machine) || d.Report == "" {
			return nil, agentapi.Errorf("bad_request", "invalid report address")
		}
	} else if id, ok := strings.CutPrefix(in.To, "web:"); ok {
		if id == "" {
			return nil, agentapi.Errorf("not_found", "no web message to answer here")
		}
		d.To, d.ReplyID = "", id
	}
	if b.Deliver == nil {
		return nil, unavailable("send")
	}
	return b.Deliver(ctx, d)
}

func unavailable(name string) error {
	return agentapi.Errorf("unsupported", "this host cannot run base:%s", name)
}

// Discover returns a fresh, transport-independent catalog.
func Discover() []Definition {
	var out []Definition
	for _, m := range catalog() {
		out = append(out, m.Definition)
	}
	return out
}

func (b Base) Call(ctx context.Context, name string, input json.RawMessage, depth int) (any, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if depth > MaxDepth {
		return nil, agentapi.Errorf("bad_request", "mods called each other more than %d deep", MaxDepth)
	}
	for _, m := range catalog() {
		if m.Name == name {
			return m.run(ctx, b, input, depth)
		}
	}
	return nil, agentapi.Errorf("not_found", "unknown bundled mod %q", name)
}
