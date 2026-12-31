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
	Target string `json:"target"`
	Kind   string `json:"kind"`
}
type FileInput struct {
	Target string `json:"target"`
	Path   string `json:"path"`
	Ref    string `json:"ref"`
}
type RunsInput struct {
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
