// Package api exposes the github relay client.
package api

import (
	"encoding/json"

	"contextdrop.dev/context-drop/extensions/api"
)

const (
	Name             = "github"
	ConnectMethod    = Name + ".connect"
	StatusMethod     = Name + ".status"
	DisconnectMethod = Name + ".disconnect"
	IncomingMethod   = Name + ".incoming"
	ReplyMethod      = Name + ".reply"
	EventsMethod     = Name + ".events"
	ReplyToMethod    = Name + ".reply_to"
	SendMethod       = Name + ".send"
	ReadMethod       = Name + ".read"
)

func Client() api.Client { return api.Client{Name: Name} }

const (
	ListMethod          = Name + ".list"
	ReadPRMethod        = Name + ".read_pr"
	ReadIssueMethod     = Name + ".read_issue"
	ReadFileMethod      = Name + ".read_file"
	ListRunsMethod      = Name + ".list_runs"
	IssueMethod         = Name + ".issue"
	ClosePRMethod       = Name + ".close_pr"
	RebasePRMethod      = Name + ".rebase_pr"
	RerunFailedCIMethod = Name + ".rerun_failed_ci"
)

type Result struct {
	Data json.RawMessage `json:"data"`
}
type ListInput struct {
	Page   int    `json:"page,omitempty"`
	Target string `json:"target"`
	Kind   string `json:"kind"`
}
type FileInput struct {
	Target string `json:"target"`
	Path   string `json:"path"`
	Ref    string `json:"ref"`
}
type RunsInput struct {
	Page   int    `json:"page,omitempty"`
	Target string `json:"target"`
	RunID  int64  `json:"run_id,omitempty"`
}
type RerunInput struct {
	Target string `json:"target"`
	RunID  int64  `json:"run_id"`
}
type IssueInput struct {
	Target string `json:"target"`
	Title  string `json:"title"`
	Text   string `json:"text"`
}
type PullInput struct {
	Target string `json:"target"`
	SHA    string `json:"sha"`
}

const (
	ReadJobLogMethod  = Name + ".read_job_log"
	UpdateIssueMethod = Name + ".update_issue"
	CloseIssueMethod  = Name + ".close_issue"
	WatchPRMethod     = Name + ".watch_pr"
)

type DetailInput struct {
	Account string `json:"account,omitempty"`
	View    string `json:"view,omitempty"`
	Target  string `json:"target"`
	Page    int    `json:"page,omitempty"`
	SHA     string `json:"sha,omitempty"`
}
type JobLogInput struct {
	Target string `json:"target"`
	JobID  int64  `json:"job_id"`
	Tail   int    `json:"tail,omitempty"`
}
type UpdateIssueInput struct {
	Target string  `json:"target"`
	Title  *string `json:"title,omitempty"`
	Text   *string `json:"text,omitempty"`
}
type WatchInput struct {
	Account  string    `json:"account,omitempty"`
	Target   string    `json:"target"`
	Previous *Snapshot `json:"previous,omitempty"`
}
type Snapshot struct {
	Account string `json:"account"`
	Node    string `json:"node"`
	SHA     string `json:"sha"`
	CI      string `json:"ci"`
	State   string `json:"state"`
	Reason  string `json:"reason"`
}
type Observation struct {
	Snapshot
	Changed  bool `json:"changed"`
	Terminal bool `json:"terminal"`
}

func (in DetailInput) ExpectedAccount() string { return in.Account }

func (in WatchInput) ExpectedAccount() string { return in.Account }
