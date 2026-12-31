package hires

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"math"
	"slices"
	"strings"
	"time"

	"contextdrop.dev/context-drop/core/agentapi"
	"contextdrop.dev/context-drop/core/hireapi"
)

// thinking is what a hire thinks with: its model, and the key or the saved credentials it is on.
type thinking struct {
	Model  hireapi.Model `json:"model,omitzero"`
	Sealed string        `json:"sealed,omitempty"`
	From   string        `json:"from,omitempty"`
	PlanAt time.Time     `json:"plan_at,omitzero"`
}

func (c hire) thinking() thinking {
	return thinking{c.Model, c.KeySealed, c.ModelFrom, c.PlanAt}
}

// is reports whether t is what o is. The time of a sign-in is compared as a time: it is read from the record.
func (t thinking) is(o thinking) bool {
	return t.Model == o.Model && t.Sealed == o.Sealed && t.From == o.From && t.PlanAt.Equal(o.PlanAt)
}

func (c hire) consoleEnabled() bool { return !c.ConsoleDisabled }

func (c *hire) think(t thinking) {
	c.Model, c.KeySealed, c.ModelFrom, c.PlanAt = t.Model, t.Sealed, t.From, t.PlanAt
}

// orgState is what the extension saves for an org: its hires, by name, and the credentials saved
// for them (see credentials.go), by whose they are: a person's ID, or CredsOrg for the org's own.
type orgState struct {
	// Only for revoking local grants after removal. Never used to route or authorize.
	Retired map[string]string `json:"retired,omitempty"`
	Agents  map[string]*hire  `json:"agents,omitempty"`
	Creds   map[string]*creds `json:"creds,omitempty"`
}

// clearFront leaves the org with no front hire, for another to be it.
func (st *orgState) clearFront() {
	for _, c := range st.Agents {
		c.Front = false
	}
}

// hire is one hire and everything it was given.
type hire struct {
	TriggerRules    map[string][]hireapi.TriggerRule `json:"trigger_rules,omitempty"`
	TriggerAccounts map[string]string                `json:"trigger_accounts,omitempty"`
	Triggers        map[string]bool                  `json:"triggers,omitempty"`
	RecentEvents    []string                         `json:"recent_events,omitempty"`
	// scopePolicy and turnPolicy are bindPolicy's, from the same state the record was read in. They are never stored.
	scopePolicy, turnPolicy string

	Name  string   `json:"name"`
	Names []string `json:"names,omitempty"` // Preferred name first, then all previous addresses.
	// Session is its session on its machine, made with it: one made again under the same name is another
	// agent, which hears nothing meant for this one. Empty for one made before sessions were, whose session
	// is the one its name made.
	Session string `json:"session,omitempty"`
	// Host is a hash of the credential the server running it now gave its worker: the worker's calls act as this
	// hire only with that credential, so a worker still finishing a turn for one removed since never
	// acts as one made again under the name.
	Host string `json:"host,omitempty"`
	// Was is what is left of its having been one person's alone (see upgrade.go).
	Was wasPersonal `json:"permissions"`
	hireapi.Model
	// KeySealed is a key of its own for the model's provider. Without one it thinks with saved credentials
	// (ModelFrom), or else the server's model and key.
	KeySealed string `json:"key_sealed,omitempty"`
	// ModelFrom is whose saved credentials it thinks with, in place of a key of its own: a person's
	// ID, or CredsOrg. Model is then what it asks them for.
	ModelFrom string `json:"model_from,omitempty"`
	// PlanAt is when the person whose subscription it thinks with signed in to it: they put that sign-in on the hire,
	// and no later one. ModelFrom alone never authorizes spending it.
	PlanAt time.Time `json:"shared_plan_at,omitzero"`
	// Unsettled is a sender-paid message, and its scope, that the worker was given and has not confirmed the end of.
	Unsettled      string   `json:"unsettled,omitempty"`
	UnsettledScope string   `json:"unsettled_scope,omitempty"`
	Scopes         []string `json:"scopes,omitempty"`
	// BroughtIn is set once what was said in the org's old chats is in its one memory, and OlderTries counts the turns
	// that could not read it all (see older.go).
	BroughtIn  bool `json:"brought_in,omitempty"`
	OlderTries int  `json:"older_tries,omitempty"`
	// ScopeGeneration points from a journal an older server retired to the input that ended it.
	ScopeGeneration map[string]string `json:"scope_generation,omitempty"`
	// Preserve archives written by older servers.
	Archived []job `json:"archived_parked,omitempty"`
	// Activity is, by person, the recent conversations of their own they had before the org's shared memory. It is
	// only read.
	Activity map[string]activityHistory `json:"activity,omitempty"`
	// PaidHistory is, by person, the scopes of the messages their subscription paid for lately.
	PaidHistory map[string]paidHistory `json:"paid_history,omitempty"`
	By          string                 `json:"by,omitempty"`
	At          time.Time              `json:"at,omitzero"`
	// Empty means no machine access, including after a restart.
	Machines      []string                       `json:"machines"`
	MachineAccess map[string]machineAccessPolicy `json:"machine_access,omitempty"`
	// Channels are the channels it posts in and reads, by ID, beside the conversations people
	// messaged it in; All is every one. ChannelNames are how they were given, to show.
	Repos        []string `json:"repos,omitempty"`
	Channels     []string `json:"channels,omitempty"`
	ChannelNames []string `json:"channel_names,omitempty"`
	// Denied are the tools taken away from it. Grants is set once its grants are in today's names (see renameGrants).
	Denied []string `json:"denied,omitempty"`
	Grants int      `json:"grants,omitempty"`
	// EnabledWrites also holds explicit grants for opt-in reads. Keep the stored key.
	EnabledWrites []string `json:"enabled_writes,omitempty"`
	// Prompt is what the org's owners told it to do and be, added to its system prompt.
	Prompt string `json:"prompt,omitempty"`
	// Front is set for the org's hire that takes what people say to the org's app.
	Front bool `json:"front,omitempty"`
	// ConsoleDisabled disables new console direct messages for this hire; zero value means enabled by default.
	ConsoleDisabled bool `json:"console_disabled,omitempty"`
	// Sandbox gives it a computer of its own, an E2B sandbox, which the worker makes when it first needs
	// one and finds again by the hire's name. E2BSealed is the org's own E2B key.
	// E2BFrom is whose saved E2B key its computer is on, in place of one of its own.
	Sandbox   bool   `json:"sandbox,omitempty"`
	E2BSealed string `json:"e2b_sealed,omitempty"`
	E2BFrom   string `json:"e2b_from,omitempty"`
	// Computer tells the computer it works on for the org from the ones it had there before, empty for the first: once
	// a repository is taken from it, it starts on another, since what it cloned stays on a computer.
	Computer string `json:"computer,omitempty"`
	// Convos are the conversations people reached it in, newest last: it
	// may answer in them whatever its channels.
	Convos []string `json:"convos,omitempty"`
	// Recent holds only counts and outcomes. No sender, message, tool or error text.
	Recent []activitySummary `json:"recent,omitempty"`
	// Failed is why the last message failed, if it did.
	Failed string `json:"failed,omitempty"`
	// Delegates are the sessions it started, and Reports the return addresses it gave them since (see delegation.go).
	Delegates []delegation `json:"delegates,omitempty"`
	Reports   []delegation `json:"reports,omitempty"`
	// Pending are the messages it has not finished with, oldest first, so a server that stops in the
	// middle of one leaves it for the next to pick up.
	Pending []job `json:"pending,omitempty"`
	// Turn is the message it is working on now, by its ID: an app's message (see app.go) is answered only
	// while it is.
	Turn string `json:"turn,omitempty"`
}

type activitySummary struct {
	At       time.Time `json:"at"`
	Messages int       `json:"messages"`
	Failed   bool      `json:"failed,omitempty"`
}

// maxConvos is how many conversations a hire remembers being reached in.
const maxConvos = 200

// turnMachineAccess is the hire's effective machine access snapshot taken when a turn is claimed.
// An in-flight turn uses it to finish safely when machine grants expand mid-turn without gaining
// expanded permissions before the next turn.
type turnMachineAccess struct {
	Machines      []string                       `json:"machines"`
	MachineAccess map[string]machineAccessPolicy `json:"machine_access,omitempty"`
}

// job is one message for a hire.
type job struct {
	Human      bool   `json:"human,omitempty"` // verified delivery, never a forwarded requester
	WebMessage string `json:"web_message,omitempty"`
	// ReplyAgent is the agent on a machine it is from, and ReportRoute the return address that agent answered at.
	ReplyAgent  string `json:"reply_agent,omitempty"`
	ReportRoute string `json:"report_route,omitempty"`
	// Address is the chat its answer belongs in: the one it was sent in, or, for a report, the one the work was
	// asked for in (see delegation.go).
	Address string `json:"address,omitempty"`
	Prefix  string `json:"prefix,omitempty"`
	// For is whom a report is for: whoever asked for the work, nobody in particular when that was several.
	For *asker `json:"for,omitempty"`
	// Org is set for the org's own word, which no person or machine sent (see agentapi.Origin).
	Org bool `json:"org,omitempty"`
	// Outside is set for what another hire passed on from outside the org (see agentapi.Origin).
	Outside bool         `json:"outside,omitempty"`
	Grant   *senderGrant `json:"sender_grant,omitempty"`
	ID      string       `json:"id"`
	Text    string       `json:"text"`
	At      time.Time    `json:"at"`
	// Direct marks a person's own log, which their direct messages went to before the org's shared memory.
	Direct bool `json:"direct,omitempty"`
	// Steer names the turn this message was offered to, until it settles.
	Steer string `json:"steer,omitempty"`
	// Scope is the conversation it is worked on in, once it is started or offered to a turn.
	Scope string `json:"scope,omitempty"`
	// Policy is what the hire was set up as when this turn was claimed, in the org's log, whose name does not say.
	Policy string `json:"policy,omitempty"`
	// Thinks is what the hire thought with when this turn was claimed: a turn ends on the model it started with.
	Thinks *thinking `json:"thinks,omitempty"`
	// TurnAccess records the machine access active when this turn was claimed (see machine_access.go).
	TurnAccess *turnMachineAccess `json:"turn_access,omitempty"`
	// OpenUntil is when this turn stops taking in chats it has nothing from yet (see steer.go).
	OpenUntil    time.Time `json:"open_until,omitzero"`
	LegacyParked bool      `json:"parked,omitempty"`
	// Tries counts the times the worker was given it, which tells one attempt from another. It is no limit.
	Tries int `json:"tries,omitempty"`
	// App is set for a message an app sent with a key to this hire alone (OrgKey): where its answers go.
	App *agentapi.App `json:"api,omitempty"`
	// Files are the files it came with, which its server fetches when it starts on it (see attachments.go):
	// which files they are, never their bytes.
	Files []agentapi.Attachment `json:"files,omitempty"`
	// Requester is the ID of the person it is from, as the server knew them when it arrived
	// (agentapi.Origin.Requester), never as its text says: whose request the turn it starts works on. Empty
	// when the server knew of nobody in particular.
	Requester   string `json:"requester,omitempty"`
	MemberSince string `json:"member_since,omitempty"`
	// Sender is where it came from, as whoever took it authenticated that (agentapi.Origin.Sender). It keeps
	// conversations apart, and grants nothing.
	Sender string `json:"sender,omitempty"`
	// OrgKey is the ID of the org API key it was sent with, and KeyOwner whose key that is, empty for an app's.
	OrgKey   string `json:"org_key,omitempty"`
	KeyOwner string `json:"key_owner,omitempty"`
}

// maxPending is how many unfinished messages a hire holds; more are refused.
const maxPending = 200

// errNoChange makes an update write nothing.
var errNoChange = errors.New("no change")

// errNoAgent is a hire that is not there, or no longer.
var errNoAgent = errors.New("no such hire")

func (e *Ext) all(org string) (orgState, error) {
	var st orgState
	_, err := e.host.Get(Name, org, &st)
	return st, err
}

// get returns one of the org's hires, or errNoAgent.
func (e *Ext) get(org, name string) (hire, error) {
	st, err := e.all(org)
	if err != nil {
		return hire{}, err
	}
	c := st.Agents[name]
	if c == nil {
		return hire{}, errNoAgent
	}
	e.bindPolicy(st, c)
	return *c, nil
}

// byID is the hire with this full ID, or errNoAgent, even when another has its name now.
func (e *Ext) byID(org, id string) (hire, error) {
	machine, _, _ := agentapi.SplitID(id)
	c, err := e.get(org, strings.TrimPrefix(machine, agentapi.AgentPrefix))
	if err == nil && c.id(org) != id {
		return hire{}, errNoAgent
	}
	return c, err
}

// update changes one hire; it fails with errNoAgent when the hire is gone.
func (e *Ext) update(org, name string, fn func(*hire) error) error {
	return e.change(org, func(st *orgState) error {
		c := st.Agents[name]
		if c == nil {
			return errNoAgent
		}
		return fn(c)
	})
}

// updateInbox wakes the lease owner after commit, including on another server.
func (e *Ext) updateInbox(ctx context.Context, org, name string, fn func(*hire) error) error {
	var st orgState
	err := e.host.UpdateAndSignal(ctx, Name, org, &st, inboxTopic(org, name), func() error {
		c := st.Agents[name]
		if c == nil {
			return errNoAgent
		}
		e.bindPolicy(st, c)
		return fn(c)
	})
	if errors.Is(err, errNoChange) {
		return nil
	}
	return err
}

// change changes the org's hires.
func (e *Ext) change(org string, fn func(*orgState) error) error {
	var st orgState
	err := e.host.Update(context.Background(), Name, org, &st, func() error {
		if st.Agents == nil {
			st.Agents = map[string]*hire{}
		}
		return fn(&st)
	})
	if errors.Is(err, errNoChange) {
		return nil
	}
	return err
}

// turnJob is the message the hire is working on now, or nil.
func (c hire) turnJob() *job {
	if c.Turn == "" {
		return nil
	}
	for i := range c.Pending {
		if c.Pending[i].ID == c.Turn {
			return &c.Pending[i]
		}
	}
	return nil
}

// session is the hire's session on its machine.
func (c hire) session(org string) string {
	if c.Session != "" {
		return c.Session
	}
	return agentapi.MakeID(agentapi.Pi, Name+"/"+org+"/"+c.Name)
}

// id is the hire's full agent ID, which stays its own: an answer or a route to it reaches nothing
// once it is gone, even when another is made under its name.
func (c hire) id(org string) string { return hireapi.Machine(c.Name) + "/" + c.session(org) }

// workerKey is what the worker keeps the hire's files and finds its computer by: its own, so one made
// again under the name never finds this one's. One made before sessions were keeps its name.
func (c hire) workerKey() string {
	if c.Session == "" {
		return c.Name
	}
	return c.Name + "/" + c.Session
}

// hostOf is what Host holds for a credential.
func hostOf(credential string) string {
	sum := sha256.Sum256([]byte(strings.TrimPrefix(credential, "Bearer ")))
	return hex.EncodeToString(sum[:])
}

// hosts reports whether a call made with auth, its Authorization header, is the hire's own: made with
// the credential its server gave the worker. One not yet served has no worker, and takes no call: what calls is a
// worker of another, such as a removed agent of its name.
func (c hire) hosts(auth string) bool { return c.matchesHost(hostOf(auth)) }

func (c hire) matchesHost(fingerprint string) bool {
	return c.Host != "" && subtle.ConstantTimeCompare([]byte(c.Host), []byte(fingerprint)) == 1
}

// newSession makes a hire's session.
func newSession() string { return agentapi.MakeID(agentapi.Pi, newID()) }

// logName is the log a hire's conversation is kept in, apart from the org's state so that reading its
// hires does not read their conversations. Each has a log of its own, which one made again under its
// name never reads.
func (c hire) logName() string {
	return Name + "-log/" + c.workerKey()
}

// forgetSession deletes a hire's conversation.
func (e *Ext) forgetSession(org string, c hire) error {
	for _, scope := range append(slices.Clone(c.Scopes), "") {
		if err := e.host.Trim(c.scopedLog(scope), org, math.MaxInt64); err != nil {
			return err
		}
	}
	return nil
}

// UnmarshalJSON retires inputs parked by older servers before any reader can
// dispatch them. The next state write persists the same deterministic rotation.
func (st *orgState) UnmarshalJSON(data []byte) error {
	type saved orgState
	var state saved
	if err := json.Unmarshal(data, &state); err != nil {
		return err
	}
	*st = orgState(state)
	for _, c := range st.Agents {
		if c == nil || !slices.ContainsFunc(c.Pending, func(j job) bool { return j.LegacyParked }) {
			continue
		}
		for {
			i := slices.IndexFunc(c.Pending, func(j job) bool { return j.LegacyParked })
			if i < 0 {
				break
			}
			j := c.Pending[i]
			c.failUncertain(j, j.At)
		}
		// A different turn may have skipped blocked inputs, even between
		// offers. Keep that turn and all its offers together for recovery.
		if c.turnJob() != nil {
			slices.SortStableFunc(c.Pending, func(a, b job) int {
				if c.taken(a) == c.taken(b) {
					return 0
				}
				if c.taken(a) {
					return -1
				}
				return 1
			})
		}
	}
	return nil
}
