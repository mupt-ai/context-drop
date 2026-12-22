package pool

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"contextdrop.dev/context-drop/extensionapi"
)

// DefaultServer is hosted Context Drop.
const DefaultServer = "https://contextdrop.dev"

// Membership is this machine's place in an org, saved by `join`.
type Membership struct {
	Server     string `json:"server"`
	Org        string `json:"org"`
	Machine    string `json:"machine"`
	Credential string `json:"credential"`
}

// MembershipPath is where the membership lives under the Context Drop home.
func MembershipPath(home string) string { return filepath.Join(home, "org.json") }

// ErrNotJoined means this machine has not joined an org.
var ErrNotJoined = errors.New("this machine has not joined an org; run `cdrop setup`")

// LoadMembership reads the saved membership.
func LoadMembership(home string) (Membership, error) {
	var m Membership
	raw, err := os.ReadFile(MembershipPath(home))
	if errors.Is(err, os.ErrNotExist) {
		return m, ErrNotJoined
	}
	if err != nil {
		return m, err
	}
	if err := json.Unmarshal(raw, &m); err != nil {
		return m, fmt.Errorf("read %s: %w", MembershipPath(home), err)
	}
	if m.Server == "" || m.Org == "" || m.Machine == "" || m.Credential == "" {
		return m, fmt.Errorf("%s is incomplete; remove it, then run `cdrop setup`", MembershipPath(home))
	}
	return m, nil
}

// SaveMembership writes the membership readable only by this user.
func SaveMembership(home string, m Membership) error {
	if err := os.MkdirAll(home, 0o700); err != nil {
		return err
	}
	data, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		return err
	}
	path := MembershipPath(home)
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// JoinResponse is what the server returns to `join`.
type JoinResponse struct {
	Org        string `json:"org"`
	Machine    string `json:"machine"`
	Credential string `json:"credential"`
}

// Join exchanges an org's join token for a machine credential.
func Join(ctx context.Context, client *http.Client, server, token, machine string) (Membership, error) {
	server = strings.TrimRight(server, "/")
	var out JoinResponse
	err := do(ctx, client, server+"/v1/join", "", "", map[string]string{"token": token, "machine": machine}, &out)
	if err != nil {
		return Membership{}, err
	}
	return Membership{Server: server, Org: out.Org, Machine: out.Machine, Credential: out.Credential}, nil
}

// Signup makes an org with this machine as its first member. adminToken is needed only on a server
// without open sign-up.
func Signup(ctx context.Context, client *http.Client, server, org, machine, adminToken string) (Membership, error) {
	server = strings.TrimRight(server, "/")
	var out JoinResponse
	err := do(ctx, client, server+"/v1/signup", adminToken, "", map[string]string{"org": org, "machine": machine}, &out)
	if err != nil {
		return Membership{}, err
	}
	return Membership{Server: server, Org: out.Org, Machine: out.Machine, Credential: out.Credential}, nil
}

// DeviceStart is a request to add this machine to an org, for a person to approve in the browser.
type DeviceStart struct {
	// Code is what the person checks against the terminal, like ABCD-EFGH.
	Code string `json:"code"`
	// URL is the page where they approve it.
	URL string `json:"url"`
	// Poll is the secret this machine asks for the answer with.
	Poll string `json:"poll"`
}

// DevicePoll is the answer so far: not approved yet, or the membership.
type DevicePoll struct {
	Approved bool `json:"approved"`
	JoinResponse
}

// DeviceAsk is a machine asking to join: its name, and what it runs, which the person approving it sees.
type DeviceAsk struct {
	Machine string `json:"machine"`
	OS      string `json:"os,omitempty"`
	Version string `json:"version,omitempty"`
}

// StartDevice asks the server to add this machine once a person approves it in the browser.
func StartDevice(ctx context.Context, client *http.Client, server string, ask DeviceAsk) (DeviceStart, error) {
	var out DeviceStart
	return out, do(ctx, client, strings.TrimRight(server, "/")+"/v1/device/start", "", "", ask, &out)
}

// PollDevice asks whether a request was approved yet; ok is false while it waits. A request that
// expired or was turned down is an error with code "expired".
func PollDevice(ctx context.Context, client *http.Client, server, poll string) (m Membership, ok bool, err error) {
	server = strings.TrimRight(server, "/")
	var out DevicePoll
	if err := do(ctx, client, server+"/v1/device/poll", "", "", map[string]string{"poll": poll}, &out); err != nil || !out.Approved {
		return m, false, err
	}
	return Membership{Server: server, Org: out.Org, Machine: out.Machine, Credential: out.Credential}, true, nil
}

// Invite is a join token any member made, and the command a new machine runs with it.
type Invite struct {
	Token   string    `json:"token"`
	Command string    `json:"command"`
	Expires time.Time `json:"expires"`
}

// Invite makes an invite to the org.
func (c Client) Invite(ctx context.Context) (Invite, error) {
	var out Invite
	return out, c.call(ctx, "invite", struct{}{}, &out)
}

// WebLogin mints a short-lived link that opens the org's dashboard: signed in as this machine, or on
// a server where people sign in, as the person, joining them to the org first if they are not in it.
func (c Client) WebLogin(ctx context.Context) (string, error) {
	var out struct {
		URL string `json:"url"`
	}
	if err := c.call(ctx, "web/login", struct{}{}, &out); err != nil {
		return "", err
	}
	return out.URL, nil
}

// Client calls the org's endpoints as this machine.
type Client struct {
	Membership
	HTTP *http.Client
	// AskOwner shows whoever runs the command that a change needs an owner's approval: why, and the
	// page and code to approve it with. The client then waits for the owner and makes the change.
	// Without AskOwner, such a change is refused.
	AskOwner func(why string, a Approval)
}

func (c Client) call(ctx context.Context, name string, in, out any) error {
	return c.do(ctx, c.HTTP, name, in, out)
}

// ApprovalHeader carries a machine's side of asking an owner to approve a change to the org: ApprovalAsk
// to ask for a request when the change needs one, then the request's Poll secret once it is approved.
const (
	ApprovalHeader = extensionapi.HeaderApproval
	ApprovalAsk    = "ask"
)

// Approval is a request for an owner to approve one change, in the browser.
type Approval = extensionapi.Approval

// approvalWait is how long the server lets a request for approval stand.
const approvalWait = 10 * time.Minute

// ErrUnsupported is a call the org's server does not have: one older than the call.
var ErrUnsupported = errors.New("the org's server does not have this call")

// do calls an org endpoint. A change an owner has to approve is asked for, waited on, and then made.
func (c Client) do(ctx context.Context, client *http.Client, path string, in, out any) error {
	url := c.Server + "/v1/" + c.Org + "/"
	if c.AskOwner == nil {
		return do(ctx, client, url+path, c.Credential, "", in, out)
	}
	err := do(ctx, client, url+path, c.Credential, ApprovalAsk, in, out)
	var perr *Error
	if !errors.As(err, &perr) || perr.Code != "approval_required" || perr.Approval == nil {
		return err
	}
	c.AskOwner(perr.Message, *perr.Approval)
	// An owner who was waiting for the request answers in a moment; one who has to be found takes a
	// while, up to the 10 minutes the server lets a request stand.
	asked := time.Now()
	for wait := 250 * time.Millisecond; ; wait = min(wait*3/2, 2*time.Second) {
		var answer struct {
			Approved bool `json:"approved"`
		}
		err := do(ctx, c.HTTP, url+"approvals/poll", c.Credential, "", map[string]string{"poll": perr.Approval.Poll}, &answer)
		// Only the server's answer ends the wait: a connection that drops, as when the server restarts,
		// is tried again while the request could still stand.
		if gone := new(Error); err != nil && (errors.As(err, &gone) || ctx.Err() != nil || time.Since(asked) > approvalWait) {
			return err
		}
		if answer.Approved {
			return do(ctx, client, url+path, c.Credential, perr.Approval.Poll, in, out)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(wait):
		}
	}
}

// List returns the org's agents that match sel.
func (c Client) List(ctx context.Context, sel Selector) ([]Listed, error) {
	var out []Listed
	return out, c.call(ctx, "list", sel, &out)
}

// ListView returns the agents `cdrop list` shows, picked on the server so a large org sends only
// those. A server older than the call answers ErrUnsupported; List has every agent.
func (c Client) ListView(ctx context.Context, q ListQuery) (ListPage, error) {
	var out ListPage
	err := c.call(ctx, "list/view", q, &out)
	if q.StartedBy != "" && (errors.Is(err, ErrUnsupported) || err == nil && out.StartedBy != q.StartedBy) {
		return ListPage{}, errors.New("update the org server to use --started-by")
	}
	return out, err
}

// Read returns an agent's transcript.
func (c Client) Read(ctx context.Context, id string, opts ReadOptions) (ReadResult, error) {
	var out ReadResult
	return out, c.call(ctx, "read", struct {
		ID string `json:"id"`
		ReadOptions
	}{id, opts}, &out)
}

// Send delivers a message to the selected agents.
func (c Client) Send(ctx context.Context, req SendRequest) (SendResponse, error) {
	var out SendResponse
	err := c.call(ctx, "send", req, &out)
	// A server from before people takes only a place an extension knows, and says no extension sends to the
	// person's ID itself. A newer one looks the ID up first, so it names the place it found, if any.
	var perr *Error
	if errors.As(err, &perr) && perr.Code == "unsupported" && req.To != "" && !IsPeopleTarget(req.To) &&
		strings.Contains(perr.Message, fmt.Sprintf("%q", req.To)) {
		return out, &Error{Code: "unsupported", Message: fmt.Sprintf("the org's server is too old to send to a person (%q): update it, or send to a place its extensions know, such as @their-handle", req.To)}
	}
	return out, err
}

// Peek reads the screen of an agent on a joined machine.
func (c Client) Peek(ctx context.Context, in PeekRequest) (PeekResult, error) {
	var out PeekResult
	return out, c.call(ctx, CallPeek, in, &out)
}

// Keys sends a single named control key to an agent on a joined machine.
func (c Client) Keys(ctx context.Context, in KeysRequest) error {
	return c.call(ctx, CallKeys, in, nil)
}

// ReportSent tells the org about messages delivered on this machine, from one of its agents to others.
func (c Client) ReportSent(ctx context.Context, report SentReport) error {
	return c.call(ctx, "messages", report, nil)
}

// Ask has a copy of one agent answer a question, without interrupting it. An answer can take
// minutes to answer, so it waits as long as Post.
func (c Client) Ask(ctx context.Context, req AskRequest) (AskResult, error) {
	var out AskResult
	return out, c.Post(ctx, "ask", req, &out)
}

// NameRequest asks the org server's model to name an agent: Prompt is what the agent is doing (see
// agents.Namer).
type NameRequest struct {
	Prompt string `json:"prompt"`
}

// NameResult is the model's reply, which the machine cleans into a name.
type NameResult struct {
	Name string `json:"name"`
}

// Name has the org server's model name an agent. It fails with code "unsupported" on a server with no
// model.
func (c Client) Name(ctx context.Context, prompt string) (string, error) {
	var out NameResult
	return out.Name, c.call(ctx, "name", NameRequest{Prompt: prompt}, &out)
}

// Start starts an agent on another machine, if that machine lets the org start agents.
func (c Client) Start(ctx context.Context, req StartRequest) (StartResult, error) {
	var out StartResult
	path := "start"
	if req.Group != "" {
		path = "start/group"
	} else if req.Worktree != nil {
		path = "start/worktree"
	}
	return out, c.Post(ctx, path, req, &out)
}

// Sessions lists the sessions of the multiplexer another machine starts agents in, if it lets the caller
// start agents there. A server from before the call answers ErrUnsupported.
func (c Client) Sessions(ctx context.Context, req SessionsRequest) (SessionsResult, error) {
	var out SessionsResult
	return out, c.Post(ctx, "start/sessions", req, &out)
}

// Stop stops agents on other machines, each if its machine lets the caller start agents there. A
// server from before the call answers ErrUnsupported, and a machine from before it an "unsupported"
// Error in its agent's result.
func (c Client) Stop(ctx context.Context, req StopRequest) (StopResponse, error) {
	var out StopResponse
	path := "stop"
	if req.RemoveWorktree {
		path = "stop/worktree"
	}
	return out, c.Post(ctx, path, req, &out)
}

// Post calls any org endpoint by path, such as "mods/deploy" or "call/standup". Mods can run for up
// to 15 minutes, so it waits longer than the other calls.
func (c Client) Post(ctx context.Context, path string, in, out any) error {
	client := c.HTTP
	if client == nil {
		client = &http.Client{Timeout: 16 * time.Minute}
	}
	return c.do(ctx, client, path, in, out)
}

// Leave removes this machine from the org.
func (c Client) Leave(ctx context.Context) error {
	return c.call(ctx, "leave", struct{}{}, nil)
}

// MachineInfo is a machine in an org, as `machines` and the console show it.
type MachineInfo struct {
	Name     string `json:"name"`
	Online   bool   `json:"online"`
	JoinedAt string `json:"joined_at"`
	// LastSeen is when the machine last reported its agents, in Unix milliseconds; 0 if it never has.
	LastSeen int64 `json:"last_seen,omitempty"`
	Agents   int   `json:"agents"`
	// AddedBy is the name of the person the machine belongs to, if one does, and AddedByID their ID:
	// whoever approved it, made the invite it joined with, or added the machine that made that invite.
	AddedBy   string `json:"added_by,omitempty"`
	AddedByID string `json:"added_by_id,omitempty"`
	// AddedByMachine is the machine whose invite it joined with, if it joined with one.
	AddedByMachine string `json:"added_by_machine,omitempty"`
	// Accept is whose messages its daemon accepts (org, mine, or none); empty when it has not said.
	Accept string `json:"accept,omitempty"`
	// Node is the tailnet device the machine is bound to, on a server inside a tailnet.
	Node string `json:"node,omitempty"`
	// Startable is set when the machine that asked for the list may start agents on this one: it is this
	// one, or this one's daemon said so when it connected (AllowStartHeader). A daemon from before it
	// said leaves it unset.
	Startable bool `json:"startable,omitempty"`
	// AllowStart is the list that daemon gave, which the server reads Startable from.
	AllowStart []string `json:"-"`
	// Removable is set when whoever asked for the list may remove the machine.
	Removable bool `json:"removable,omitempty"`
	// The console's list says what picture a machine shows: Photo is where the page finds it, empty
	// for the default computer. PhotoSource is "person" when it follows the photo of PhotoPerson, an
	// ID of someone in the org, "upload" for one uploaded for it, or "laptop" or "server" for one of
	// the page's drawings, which has no Photo. PhotoEditable is set when whoever asked may change it.
	Photo         string `json:"photo,omitempty"`
	PhotoSource   string `json:"photo_source,omitempty"`
	PhotoPerson   string `json:"photo_person,omitempty"`
	PhotoEditable bool   `json:"photo_editable,omitempty"`
}

// Machines lists the org's machines.
func (c Client) Machines(ctx context.Context) ([]MachineInfo, error) {
	var out []MachineInfo
	return out, c.call(ctx, "machines", struct{}{}, &out)
}

// RemoveMachine takes another machine out of the org, as Leave does for this one.
func (c Client) RemoveMachine(ctx context.Context, name string) error {
	return c.call(ctx, "machines/remove", map[string]string{"name": name}, nil)
}

// do posts in to url as JSON and reads the answer into out. approval is the caller's side of an owner's
// approval (ApprovalHeader), or empty.
func do(ctx context.Context, client *http.Client, url, credential, approval string, in, out any) error {
	if client == nil {
		client = &http.Client{Timeout: 2 * time.Minute}
	}
	body, err := json.Marshal(in)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	if scope := Task(ctx); scope != "" {
		req.Header.Set(TaskHeader, string(scope))
	}
	if credential != "" {
		req.Header.Set("Authorization", "Bearer "+credential)
	}
	if approval != "" {
		req.Header.Set(ApprovalHeader, approval)
	}
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 64<<20))
	if err != nil {
		return err
	}
	if resp.StatusCode/100 != 2 {
		var e struct {
			Error *Error `json:"error"`
		}
		if json.Unmarshal(raw, &e) == nil && e.Error != nil {
			return e.Error
		}
		if resp.StatusCode == http.StatusNotFound {
			return fmt.Errorf("%w: %s", ErrUnsupported, strings.TrimSpace(string(raw)))
		}
		return fmt.Errorf("%s: %s", resp.Status, strings.TrimSpace(string(raw)))
	}
	if out == nil {
		return nil
	}
	return json.Unmarshal(raw, out)
}
