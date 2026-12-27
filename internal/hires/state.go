package hires

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/url"
	"slices"
	"strings"
	"time"

	"contextdrop.dev/context-drop/extensionapi"
	"contextdrop.dev/context-drop/internal/agents"
	"contextdrop.dev/context-drop/internal/pool"
)

// thinking is what a hire thinks with: its model, and the key or the saved credentials it is on.
type thinking struct {
	model                        Model
	sealed, fromWho              string
	sharedPlanAt, personalPlanAt time.Time
}

func (c hire) thinking() thinking {
	return thinking{c.Model, c.KeySealed, c.ModelFrom, c.SharedPlanAt, c.PersonalPlanAt}
}

// Model is the model a hire thinks with, and where it is served.
type Model struct {
	// Provider is anthropic, openai, google, xai, meta, openrouter, vercel-ai-gateway, dari for a Dari router (BaseURL is one of the
	// account's routers, empty for its default), a kind of subscription (see subscriptions.go), or custom for an
	// OpenAI-compatible endpoint at BaseURL.
	Provider string `json:"provider,omitempty"`
	Model    string `json:"model,omitempty"`
	BaseURL  string `json:"base_url,omitempty"`
	// Credential is an explicit saved slot; empty uses the historic provider slot.
	Credential string `json:"credential,omitempty"`
}

func (m Model) slot() string { return firstOf(m.Credential, m.Provider) }

// orgState is what the extension saves for an org: its hires, by name, and the credentials saved
// for them (see credentials.go), by whose they are: a person's ID, or CredsOrg for the org's own.
type orgState struct {
	// Only for revoking local grants after removal. Never used to route or authorize.
	Retired map[string]string `json:"retired,omitempty"`
	Agents  map[string]*hire  `json:"agents,omitempty"`
	Creds   map[string]*creds `json:"creds,omitempty"`
}

// Who a hire may message among people, and who may message it.
const (
	// PeopleOwner is the person it works for, and nobody else.
	PeopleOwner = "owner"
	// PeopleOrg is anyone in the org.
	PeopleOrg = "org"
)

// All, in a list of machines or channels, is every one.
const All = "*"

// hire is one hire and everything it was given.
type hire struct {
	scopePolicy string   // derived from a consistent state snapshot; never serialized
	Name        string   `json:"name"`
	Names       []string `json:"names,omitempty"` // Preferred name first, then all previous addresses.
	// Session is its session on its machine, made with it: one made again under the same name is another
	// agent, which hears nothing meant for this one. Empty for one made before sessions were, whose session
	// is the one its name made.
	Session string `json:"session,omitempty"`
	// Host is a hash of the credential the server running it now gave its worker: the worker's calls act as this
	// hire only with that credential, so a worker still finishing a turn for one removed since never
	// acts as one made again under the name.
	Host         string `json:"host,omitempty"`
	ScopedWorker bool   `json:"scoped_worker,omitempty"`
	Permissions  `json:"permissions"`
	Owner        string `json:"owner,omitempty"`
	OwnerName    string `json:"owner_name,omitempty"`
	Model
	// KeySealed is a key of its own for the model's provider. Without one it thinks with saved credentials
	// (ModelFrom), or else the server's model and key.
	KeySealed string `json:"key_sealed,omitempty"`
	// ModelFrom is whose saved credentials it thinks with, in place of a key of its own: a person's
	// ID, or CredsOrg. Model is then what it asks them for.
	ModelFrom string `json:"model_from,omitempty"`
	// SharedPlanAt binds an administrator's explicit offer to pay to one sign-in.
	// Legacy shared ModelFrom values alone never authorize spending.
	SharedPlanAt time.Time `json:"shared_plan_at,omitzero"`
	// A named personal slot is also bound to its consent, without making it transferable to a shared hire.
	PersonalPlanAt  time.Time              `json:"personal_plan_at,omitzero"`
	Unsettled       string                 `json:"unsettled,omitempty"`
	UnsettledScope  string                 `json:"unsettled_scope,omitempty"`
	Scopes          []string               `json:"scopes,omitempty"`
	ScopeGeneration map[string]string      `json:"scope_generation,omitempty"`
	PaidHistory     map[string]paidHistory `json:"paid_history,omitempty"`
	Archived        []job                  `json:"archived_parked,omitempty"`
	By              string                 `json:"by,omitempty"`
	At              time.Time              `json:"at,omitzero"`
	// Empty means no machine access, including after a restart.
	Machines      []string                       `json:"machines"`
	MachineAccess map[string]machineAccessPolicy `json:"machine_access,omitempty"`
	People        string                         `json:"people,omitempty"`
	// Channels are the Slack channels it posts in and reads, by ID, beside the conversations people
	// messaged it in; All is every one. ChannelNames are how they were given, to show.
	Repos        []string `json:"repos,omitempty"`
	Channels     []string `json:"channels,omitempty"`
	ChannelNames []string `json:"channel_names,omitempty"`
	// Denied are the tools taken away from it.
	Denied []string `json:"denied,omitempty"`
	// EnabledWrites also holds explicit grants for opt-in reads. Keep the stored key.
	EnabledWrites []string `json:"enabled_writes,omitempty"`
	// Prompt is what whoever made it told it to do and be, added to its system prompt.
	Prompt string `json:"prompt,omitempty"`
	// Front is set for the org's hire that takes what people say to the org's app.
	Front bool `json:"front,omitempty"`
	// Sandbox gives it a computer of its own, an E2B sandbox, which the worker makes when it first needs
	// one and finds again by the hire's name. E2BSealed is the org's own E2B key.
	// E2BFrom is whose saved E2B key its computer is on, in place of one of its own.
	Sandbox   bool   `json:"sandbox,omitempty"`
	E2BSealed string `json:"e2b_sealed,omitempty"`
	E2BFrom   string `json:"e2b_from,omitempty"`
	// Convos are the Slack conversations people it takes messages from reached it in, newest last: it
	// may answer in them whatever its channels.
	Convos []string `json:"convos,omitempty"`
	// Failed is why its model could not answer the last message it had, if it could not.
	Failed string `json:"failed,omitempty"`
	// Pending are the messages it has not finished with, oldest first, so a server that stops in the
	// middle of one leaves it for the next to pick up. The first is the one it is working on.
	Pending []job `json:"pending,omitempty"`
	// Turn is the message it is working on now, by its ID: an app's message (see api.go) is answered only
	// while it is.
	Turn string `json:"turn,omitempty"`
	// APIKeys are the keys apps message it with over the API, and APIDone the apps' messages it finished
	// lately, newest last, so one sent again is not queued again.
	APIKeys []apiKey `json:"api_keys,omitempty"`
	APIDone []string `json:"api_done,omitempty"`
}

// maxPeerText is the longest message one hire sends another, in bytes.
const maxPeerText = 16 << 10

// maxConvos is how many conversations a hire remembers being reached in.
const maxConvos = 200

// job is one message for a hire.
type job struct {
	Grant *senderGrant `json:"sender_grant,omitempty"`
	ID    string       `json:"id"`
	Text  string       `json:"text"`
	At    time.Time    `json:"at"`
	// Steer names the turn this message was offered to, until it settles.
	Steer  string `json:"steer,omitempty"`
	Scope  string `json:"scope,omitempty"`
	Parked bool   `json:"parked,omitempty"`
	// Tries is a transport attempt identifier, not a model retry budget.
	Tries int `json:"tries,omitempty"`
	// API is set for a message an app sent over the API: where its answers go.
	API *apiRef `json:"api,omitempty"`
	// Files are the files it came with, which its server fetches when it starts on it (see attachments.go):
	// which files they are, never their bytes.
	Files []pool.Attachment `json:"files,omitempty"`
	// Requester is the ID of the person it is from, as the server knew them when it arrived
	// (pool.Origin.Requester), never as its text says: whose request the turn it starts works on. Empty
	// when the server knew of nobody in particular.
	Requester   string `json:"requester,omitempty"`
	MemberSince string `json:"member_since,omitempty"`
	Sender      string `json:"sender,omitempty"` // authenticated source identity
	OrgKey      string `json:"org_key,omitempty"`
	KeyOwner    string `json:"key_owner,omitempty"`
}

// maxPending is how many unfinished messages a hire holds; more are refused.
const maxPending = 200

// errRemade is a change made to a hire that was removed, and made again under its name, meanwhile.
var errRemade = errors.New("made again")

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

// updateInbox changes pending inputs and wakes the current owner and its
// steering stream, even when this server is not the one hosting the hire.
func (e *Ext) updateInbox(ctx context.Context, org, name string, fn func(*hire) error) error {
	var st orgState
	err := e.host.UpdateAndSignal(ctx, Name, org, &st, steerTopic(org, name), func() error {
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

// session is the hire's session on its machine.
func (c hire) session(org string) string {
	if c.Session != "" {
		return c.Session
	}
	return agents.MakeID(agents.Pi, Name+"/"+org+"/"+c.Name)
}

// id is the hire's full agent ID, which stays its own: an answer or a route to it reaches nothing
// once it is gone, even when another is made under its name.
func (c hire) id(org string) string { return Machine(c.Name) + "/" + c.session(org) }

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
// worker of another, such as a removed agent of its name. Only one made before agents had sessions of their own,
// still served by a server from then, has none to check.
func (c hire) hosts(auth string) bool {
	return c.matchesHost(hostOf(auth))
}

func (c hire) matchesHost(fingerprint string) bool {
	if c.Host == "" {
		return c.Session == ""
	}
	return subtle.ConstantTimeCompare([]byte(c.Host), []byte(fingerprint)) == 1
}

// newSession makes a hire's session.
func newSession() string { return agents.MakeID(agents.Pi, newID()) }

// logName is the log a hire's conversation is kept in, apart from the org's state so that reading its
// hires does not read their conversations. Each has a log of its own, which one made again under its
// name never reads.
func (c hire) logName() string {
	if c.Session == "" {
		return Name + "-log/" + c.Name
	}
	return Name + "-log/" + c.Name + "/" + c.Session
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

// Tools are the core tools a hire can do, by the names its model calls them.
// Extension tools are added dynamically from the org server's extension registry.
var Tools = []string{"list_agents", "list_people", "list_machines", "read_agent", "message_agent", "ask_agent",
	"start_agent", "stop_agent", requestMachineAccess, "peek_pane", "send_keys", "list_sessions", "agent_messages", "message_app", "list_mods", "call_mod", "bash", "read", "write", "edit"}

// sandboxTools are the tools that run on its computer, which a hire without one does not have. They are
// pi-durable's own, which the worker has: the server only says which of them the agent may use.
var sandboxTools = []string{"bash", "read", "write", "edit"}

// A registry lookup also asks each extension for its connection status. Use one
// snapshot for a response, never shared across requests or authorization checks.
type toolCatalog []extensionapi.RegisteredTool

func (e *Ext) catalog(ctx context.Context, org string) toolCatalog {
	if e == nil || e.host == nil {
		return nil
	}
	return e.host.ExtensionTools(ctx, org, extensionapi.AudienceHires)
}

func (tools toolCatalog) names() []string {
	names := slices.Clone(Tools)
	for _, rt := range tools {
		if !slices.Contains(names, rt.Tool.Name) {
			names = append(names, rt.Tool.Name)
		}
	}
	return names
}

// agentTools returns the tools a hire is allowed to use in org (core tools plus
// connected registry extension tools, filtered by Deny/Allow/Sandbox/Repos/APIKeys).
// An extension that provides per-agent apps (Source, e.g. an agent's own Slack bot) is also
// active for this agent when the agent has an installed app of its own at that source.
func (e *Ext) agentTools(ctx context.Context, org string, c hire) []string {
	return e.agentToolsFrom(ctx, org, c, e.catalog(ctx, org))
}

func (e *Ext) agentToolsFrom(ctx context.Context, org string, c hire, extTools []extensionapi.RegisteredTool) []string {
	return agentToolsWithSources(c, extTools, func() []extensionapi.AgentSource { return e.host.Sources(ctx, org, c.id(org)) })
}

func agentToolsWithSources(c hire, extTools []extensionapi.RegisteredTool, sources func() []extensionapi.AgentSource) []string {
	out := c.tools()
	extByName := make(map[string]extensionapi.RegisteredTool, len(extTools))
	for _, rt := range extTools {
		extByName[rt.Tool.Name] = rt
	}
	var sourceApps map[string]bool
	hasSourceApp := func(extName string) bool {
		if sourceApps == nil {
			sourceApps = map[string]bool{}
			for _, src := range sources() {
				for _, app := range src.Apps {
					if app.Installed {
						sourceApps[src.Kind] = true
						break
					}
				}
			}
		}
		return sourceApps[extName]
	}
	extActive := func(rt extensionapi.RegisteredTool) bool {
		return rt.Connected || hasSourceApp(rt.Extension)
	}
	// Drop any tool owned by a registered extension that is currently disconnected,
	// or gated by DefaultDenied/RequiresRepos.
	filtered := out[:0]
	for _, name := range out {
		if rt, managed := extByName[name]; managed {
			if !extActive(rt) || !c.permitsExtension(rt.Tool) {
				continue
			}
		}
		filtered = append(filtered, name)
	}
	out = filtered
	// Append connected extension tools not already in core Tools.
	for _, rt := range extTools {
		name := rt.Tool.Name
		if slices.Contains(out, name) || !extActive(rt) {
			continue
		}
		if !c.permitsExtension(rt.Tool) {
			continue
		}
		out = append(out, name)
	}
	return out
}

func (e *Ext) agentHas(ctx context.Context, org string, c hire, tool string) bool {
	return slices.Contains(e.agentTools(ctx, org, c), tool)
}

// agentPermits reports whether c's configured policy permits tool, independent of whether the owning
// extension is currently connected in org.
func (e *Ext) agentPermits(ctx context.Context, org string, c hire, tool string) bool {
	if c.has(tool) {
		return true
	}
	if e == nil || e.host == nil {
		return false
	}
	for _, rt := range e.host.ExtensionTools(ctx, org, extensionapi.AudienceHires) {
		if rt.Tool.Name != tool {
			continue
		}
		return c.permitsExtension(rt.Tool)
	}
	return false
}

// Store the creation catalog alongside the denials so a server running the old
// schema preserves both when it rewrites the org. A colon cannot occur in a tool
// name. The marker alone represents an empty catalog; no marker means legacy.
const appCatalog = "app:"

func (c hire) needsGrant(t extensionapi.ToolSpec) bool {
	return t.DefaultDenied || (slices.Contains(c.Denied, appCatalog) && !slices.Contains(c.Denied, appCatalog+t.Name))
}

func (c hire) permitsExtension(t extensionapi.ToolSpec) bool {
	return (!t.RequiresRepos || len(c.Repos) > 0) && !slices.Contains(c.Denied, t.Name) &&
		(!c.needsGrant(t) || slices.Contains(c.EnabledWrites, t.Name))
}

// tools are the core tools a hire has: the ones not taken away, and those of a computer only with one.
func (c hire) tools() []string {
	out := []string{}
	for _, t := range Tools {
		if slices.Contains(c.Denied, t) || (!c.Sandbox && slices.Contains(sandboxTools, t)) || (t == appTool && len(c.APIKeys) == 0) {
			continue
		}
		out = append(out, t)
	}
	return out
}

func (c hire) has(tool string) bool { return slices.Contains(c.tools(), tool) }

// defaultModels are the model providers an org can bring a key for, with the model used when it names
// none.
var defaultModels = map[string]string{
	"anthropic":         "claude-sonnet-5-5",
	"openai":            "gpt-6.2-sol",
	"google":            "gemini-flash-latest",
	"xai":               "grok-4.7",
	"meta":              "muse-spark-1.3",
	"openrouter":        "",
	"vercel-ai-gateway": "",
	dari:                dariRouter,
	custom:              "",
}

// dari is the provider of a Dari router: the account's default one, or one at its own endpoint. A router
// picks the model for each request, so the model it is asked for is always dariRouter.
const (
	dari       = "dari"
	dariRouter = "dari/routing"
)

// custom is the provider of an OpenAI-compatible endpoint the org or the server names by URL.
const custom = "custom"

// providerOf guesses a key's provider from how it starts.
func providerOf(key string) string {
	switch {
	case strings.HasPrefix(key, "dari_"):
		return dari
	case strings.HasPrefix(key, "sk-ant-"):
		return "anthropic"
	case strings.HasPrefix(key, "sk-or-"):
		return "openrouter"
	case strings.HasPrefix(key, "AIza"):
		return "google"
	case strings.HasPrefix(key, "xai-"):
		return "xai"
	case strings.HasPrefix(key, "sk-"):
		return "openai"
	}
	return ""
}

// complete fills in what a model leaves out, and says what is still missing. key is the key it will
// be used with.
func (m Model) complete(key string) (Model, error) {
	m, err := m.providerEndpoint(key)
	if err != nil {
		return m, err
	}
	if m.Model == "" {
		m.Model = defaultModels[m.Provider]
	}
	if m.Model == "" {
		return m, errors.New("name the model with --model")
	}
	return m, nil
}

// providerEndpoint validates the destination independently of any hire's model.
func (m Model) providerEndpoint(key string) (Model, error) {
	m.Provider, m.Model, m.BaseURL = strings.TrimSpace(m.Provider), strings.TrimSpace(m.Model), strings.TrimRight(strings.TrimSpace(m.BaseURL), "/")
	if m.Provider == "" && providerOf(key) == dari {
		// A Dari key, with a router's endpoint or for the default one.
		m.Provider = dari
	}
	if m.BaseURL != "" && m.Provider == "" {
		m.Provider = custom
	}
	if m.Provider == "" {
		m.Provider = providerOf(key)
	}
	_, ok := defaultModels[m.Provider]
	switch {
	case isSub(m.Provider):
		return m, errors.New("a subscription is signed in to, not given a key: connect it under Credentials in the console, or with `cdrop hire credentials connect`")
	case m.Provider == "":
		return m, errors.New("say whose key that is with --provider: anthropic, openai, google, xai, meta, openrouter, vercel-ai-gateway, or dari; or give an OpenAI-compatible endpoint with --base-url")
	case !ok:
		return m, errors.New("provider is anthropic, openai, google, xai, meta, openrouter, vercel-ai-gateway, or dari; or give an OpenAI-compatible endpoint with --base-url")
	case m.Provider == custom && m.BaseURL == "":
		return m, errors.New("a custom provider needs --base-url")
	case m.Provider != custom && m.Provider != dari && m.BaseURL != "":
		return m, errors.New("--base-url is for an endpoint of your own, or a Dari router's; leave out --provider with it")
	case m.Provider == dari && m.Model != "" && m.Model != dariRouter:
		return m, fmt.Errorf("a Dari router picks the model itself: leave out --model (it is asked for %s)", dariRouter)
	}
	if m.BaseURL != "" {
		if u, err := url.Parse(m.BaseURL); err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
			return m, fmt.Errorf("%s is not an endpoint: give one that starts with https://", m.BaseURL)
		}
	}
	return m, nil
}

// AuthorizeFollowUp requires the worker fingerprint at issue only. Later
// calls authenticate the sealed instance ID, never the current worker.
func (e *Ext) AuthorizeFollowUp(org, id, fingerprint, repo string, tool, read extensionapi.ToolSpec) bool {
	machine, _, ok := pool.SplitID(id)
	if !ok || !pool.IsAgentMachine(machine) {
		return false
	}
	c, err := e.get(org, strings.TrimPrefix(machine, pool.AgentPrefix))
	if err != nil || c.Session == "" || c.id(org) != id || (fingerprint != "" && !c.matchesHost(fingerprint)) {
		return false
	}
	// Turn restrictions apply to the originating call, not unrelated later turns.
	for _, t := range []extensionapi.ToolSpec{tool, read} {
		if !c.permitsExtension(t) || (fingerprint != "" && c.mayCallNow(t.Name, "") != "") {
			return false
		}
	}
	return repo == "" || slices.Contains(c.Repos, "*") || slices.Contains(c.Repos, repo)
}

// Permissions are independent of the model and of the machine allowlist.
// Only imported records can delegate the creator's identity or receive their DMs.
type Permissions struct {
	CreatorEdits    bool `json:"creator_edits"`
	PrivateHistory  bool `json:"private_history"`
	MemberConsole   bool `json:"member_console"`
	DelegateCreator bool `json:"delegate_creator"`
	CreatorDM       bool `json:"creator_dm"`
	OrgKeys         bool `json:"org_keys"`
}

// Decode at the record boundary so reads, cached lists and transactional updates
// agree before the first write. Never infer grants from an empty new allowlist.
func (c *hire) UnmarshalJSON(data []byte) error {
	type record hire
	var in struct {
		*record
		Legacy bool            `json:"personal"`
		Policy json.RawMessage `json:"permissions"`
	}
	in.record = (*record)(c)
	if err := json.Unmarshal(data, &in); err != nil {
		return err
	}
	if in.Policy != nil {
		if string(in.Policy) == "null" {
			return errors.New("missing hire permissions")
		}
		return json.Unmarshal(in.Policy, &c.Permissions)
	}
	if in.Legacy {
		c.Permissions = Permissions{CreatorEdits: true, PrivateHistory: true, DelegateCreator: true, CreatorDM: true}
		if c.Machines == nil {
			c.Machines = []string{"mine"}
		}
	} else {
		c.Permissions = Permissions{MemberConsole: true, OrgKeys: true}
		if c.Machines == nil {
			c.Machines = []string{All}
		}
	}
	return nil
}
