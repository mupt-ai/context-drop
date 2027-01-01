// Package api provides the typed agents relay client. All identity fields are prefixed.
package api

import (
	"time"

	"contextdrop.dev/context-drop/modkit"
)

const (
	Name           = "agents"
	StartMethod    = Name + ".start"
	RegisterMethod = Name + ".register"
	GetMethod      = Name + ".get"
	ListMethod     = Name + ".list"
	PollMethod     = Name + ".poll"
	ReportMethod   = Name + ".report"
	StopMethod     = Name + ".stop"
	ReadMethod     = Name + ".read"
)

type Agent struct {
	ID        string    `json:"id"`
	PersonID  string    `json:"person_id"`
	MachineID string    `json:"machine_id"`
	Kind      string    `json:"kind"`
	Name      string    `json:"name"`
	State     string    `json:"state"`
	CreatedAt time.Time `json:"created_at"`
	UpdatedAt time.Time `json:"updated_at"`
}
type Launch struct {
	Kind   string   `json:"kind"`
	Name   string   `json:"name,omitempty"`
	Dir    string   `json:"dir,omitempty"`
	Args   []string `json:"args,omitempty"`
	Prompt string   `json:"prompt,omitempty"`
}
type StartInput struct {
	MachineID string `json:"machine_id"`
	Launch    Launch `json:"launch"`
}
type ByID struct {
	ID string `json:"id"`
}
type ListInput struct {
	MachineID string `json:"machine_id,omitempty"`
	After     string `json:"after,omitempty"`
}
type Work struct {
	Agent  Agent  `json:"agent"`
	Launch Launch `json:"launch"`
	Token  string `json:"token"`
}

// Only a machine's supervising worker supplies a complete child inventory.
type PollInput struct {
	Active *[]string `json:"active,omitempty"`
}
type PollResult struct {
	Work *Work `json:"work,omitempty"`
}
type ReportInput struct {
	ID     string `json:"id"`
	State  string `json:"state"`
	Output string `json:"output,omitempty"`
	// Only for opted-in registrations. Omit both to clear the previous copy.
	Transcript         string `json:"transcript,omitempty"`
	TranscriptComplete bool   `json:"transcript_complete,omitempty"`
}
type Snapshot struct {
	Agent  Agent  `json:"agent"`
	Output string `json:"output"`
}

const MaxOutput = 32 << 10
const MaxTranscript = 128 << 10

func Start(ctx modkit.Invoker, in StartInput) (Agent, error) {
	return modkit.Invoke[Agent](ctx, StartMethod, in)
}
func Register(ctx modkit.Invoker, in Launch) (Work, error) {
	return modkit.Invoke[Work](ctx, RegisterMethod, in)
}
func Poll(ctx modkit.Invoker) (PollResult, error) {
	return modkit.Invoke[PollResult](ctx, PollMethod, struct{}{})
}
func PollWorker(ctx modkit.Invoker, active []string) (PollResult, error) {
	if active == nil {
		active = []string{}
	}
	return modkit.Invoke[PollResult](ctx, PollMethod, PollInput{Active: &active})
}
func Report(ctx modkit.Invoker, in ReportInput) (Agent, error) {
	return modkit.Invoke[Agent](ctx, ReportMethod, in)
}
func Stop(ctx modkit.Invoker, id string) (Agent, error) {
	return modkit.Invoke[Agent](ctx, StopMethod, ByID{id})
}
func Get(ctx modkit.Invoker, id string) (Agent, error) {
	return modkit.Invoke[Agent](ctx, GetMethod, ByID{id})
}
func Read(ctx modkit.Invoker, id string) (Snapshot, error) {
	return modkit.Invoke[Snapshot](ctx, ReadMethod, ByID{id})
}
func List(ctx modkit.Invoker, in ListInput) ([]Agent, error) {
	return modkit.Invoke[[]Agent](ctx, ListMethod, in)
}
