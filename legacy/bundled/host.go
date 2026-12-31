// Package bundled supplies the client facets of the default communication mods.
package bundled

import (
	"context"
	"encoding/json"
	"io"
	"strings"
	"time"

	"contextdrop.dev/context-drop/legacy/agentapi"
	"contextdrop.dev/context-drop/legacy/client/agents"
	"contextdrop.dev/context-drop/legacy/mods"
	"github.com/spf13/cobra"
)

// Host supplies the machine and terminal services available to the client
// commands. Only the client uses Cobra. The shared mod contract lives in mods.
type Host struct {
	WaitEvery         time.Duration
	OrgList           func(*cobra.Command, agentapi.Membership, agentapi.ListQuery, bool) error
	ListConversations func(*cobra.Command, []string, time.Duration, bool) error
	CheckStatuses     func([]string) error
	SearchWords       func([]string) []string
	PrintWarnings     func(io.Writer, agents.Index)
	Where             func(agents.Session) string
	ErrListTooLong    func(int) error
	PrintSessions     func(*cobra.Command, []agents.Session, int, bool) error
	YourMessagesWith  func(*cobra.Command, string, int, bool) error
	Events            func(*cobra.Command, string, int, bool, bool, bool) error
	WriteMessages     func(io.Writer, []agents.Message) error

	OrgRead func(context.Context, agentapi.Membership, string, string, agentapi.ReadOptions) (agentapi.ReadResult, error)

	OrgID           func(string) (agentapi.Membership, string, string, bool, error)
	OrgMembership   func() (agentapi.Membership, error)
	Joined          func() (agentapi.Membership, bool, error)
	WithFiles       func(string, []string) (string, error)
	Discover        func(context.Context) (*agents.Env, []agents.Provider, agents.Index, error)
	SelfPID         func() int
	PriorMatches    func(context.Context, *agents.Env, []agents.Provider, agents.Index, agents.Session, string, time.Time) int
	SayFailed       func(io.Writer, string, ...any)
	SayDone         func(io.Writer, string, ...any)
	NewEnv          func() (*agents.Env, error)
	PrintEntries    func(io.Writer, []agentapi.Entry)
	PrintReadHeader func(io.Writer, string, string, string, string)

	CallerAgent func(context.Context) string

	WriteJSON func(io.Writer, any) error
	Plain     func(...*string)
	SaySent   func(*cobra.Command, string, agentapi.SendResponse) error
	OrgClient func(*cobra.Command, agentapi.Membership) agentapi.Client

	OnThisMachine func(agentapi.Membership, string) (string, bool)
	Mine          func(context.Context, agentapi.Membership, agentapi.Selector) []agentapi.Agent
	ErrNoGroup    error

	KeyEnv     string
	AsPerson   func(*cobra.Command, string) (func(string, string, any, any) error, error)
	ReportSent func(context.Context, agents.Session, string, string, string, []Outcome)
	Filters    func(*cobra.Command, string) Filters
}

type Filters struct {
	Machine, Cwd       func() string
	Apply              func(context.Context, *agents.Env, []agents.Session) []agents.Session
	Set, Local, OrgSet func() bool
	Selector           func() (agentapi.Selector, error)
	Targets            func(context.Context, *agents.Env, agents.Index) []agents.Session
}

type Outcome struct {
	Session agents.Session
	Via     string
	At      time.Time
	Err     error
}

type Tool func(context.Context, agentapi.Client, json.RawMessage) (any, error)

func (h Host) Tools() map[string]Tool {
	return map[string]Tool{"ask": h.askTool, "send": h.sendTool, "read": h.readTool, "members": h.membersTool}
}

func (h Host) Commands() []*cobra.Command {
	factories := map[string]func() *cobra.Command{"list": h.newListCommand, "read": h.newReadCommand, "ask": h.newAskCommand, "send": h.newSendCommand, "reply": h.newReplyCommand}
	var commands []*cobra.Command
	for _, d := range mods.Discover() {
		factory := factories[strings.TrimPrefix(d.Name, mods.BasePrefix)]
		if factory == nil {
			continue
		}
		cmd := factory()
		if cmd.Short == "" {
			cmd.Short = d.Description
		}
		commands = append(commands, cmd)
	}
	return commands
}
