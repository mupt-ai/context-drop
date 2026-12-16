package persistent

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"slices"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"contextdrop.dev/context-drop/extensionapi"
)

const prepaid = "cdrop-prepaid"
const prepaidModel = "gpt-6-luna"

// Settings is what a persistent agent is made with, or changed by. On a change, a field left out keeps
// what it was.
type Settings struct {
	Spend         bool `json:"spend_prepaid_credits,omitempty"`
	SharedSpend   bool `json:"allow_shared_spending,omitempty"`
	ownerApproved bool
	Name          string `json:"name"`
	// Personal makes one that works for the person who added the machine making it. Only on create.
	Personal bool `json:"personal,omitempty"`
	// Key is a key for the model, sealed once tried; without one the server's model is used.
	Key string `json:"key,omitempty"`
	Model
	// Machines are the machines whose agents it reads and messages: ["*"] for every one, ["mine"] for
	// its person's, or their names.
	Machines []string `json:"machines,omitempty"`
	// People is who it messages directly and who messages it: "owner" or "org".
	People string `json:"people,omitempty"`
	// Channels are the Slack channels it posts in and reads, by ID, or ["*"] for every one; "none"
	// alone takes them all away. ChannelNames are how they were given, to show.
	Channels     []string `json:"channels,omitempty"`
	ChannelNames []string `json:"channel_names,omitempty"`
	Repos        []string `json:"repos,omitempty"`
	// Allow gives tools back, and Deny takes them away.
	Allow []string `json:"allow,omitempty"`
	Deny  []string `json:"deny,omitempty"`
	// Prompt is what it is told to do and be, added to its system prompt: empty takes it away, and left out
	// keeps what it was.
	Prompt *string `json:"prompt,omitempty"`
	// Front makes it the org's persistent agent that takes what people say to the app, or stops it being that.
	Front *bool `json:"front,omitempty"`
	// E2BKey is the org's own E2B key for its computer, where the server has no account of its own. Sandbox is
	// from when a persistent agent could be without a computer: false is refused.
	Sandbox *bool  `json:"sandbox,omitempty"`
	E2BKey  string `json:"e2b_key,omitempty"`
}

// MaxPrompt is the most characters a persistent agent's prompt may have.
const MaxPrompt = 20000

var persistentName = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,40}$`)

// None, as the only channel, gives a persistent agent no channels.
const None = "none"

func bad(w http.ResponseWriter, format string, args ...any) {
	extensionapi.WriteError(w, http.StatusBadRequest, "bad_request", fmt.Sprintf(format, args...))
}

// binding is what an owner's approval of a change is for: the settings, with keys as hashes.
func binding(action string, in Settings) string {
	in.Key, in.E2BKey = digest(in.Key), digest(in.E2BKey)
	b, _ := json.Marshal(in)
	return action + " " + string(b)
}

func digest(s string) string {
	if s == "" {
		return ""
	}
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:8])
}

// apply makes the settings' changes to c, a persistent agent being made when fresh. It returns the error for the
// caller, if the settings ask for something that cannot be.
func (e *Ext) apply(org string, c *persistent, in Settings, fresh bool) error {
	if in.Machines != nil {
		switch {
		case len(in.Machines) == 1 && in.Machines[0] == "mine":
			if !c.Personal {
				return errors.New(`only a personal persistent agent has machines of its own ("mine"); name the machines, or give it every one with "*"`)
			}
			c.Machines = nil
		case slices.Contains(in.Machines, All):
			c.Machines = []string{All}
		default:
			for _, m := range in.Machines {
				if !e.host.HasMachine(org, m) {
					return fmt.Errorf("the org has no machine %s (`cdrop machines` lists them)", m)
				}
			}
			c.Machines = slices.Clone(in.Machines)
			sort.Strings(c.Machines)
		}
	}
	switch in.People {
	case "":
		if fresh {
			c.People = PeopleOrg
			if c.Personal {
				c.People = PeopleOwner
			}
		}
	case PeopleOwner, PeopleOrg:
		c.People = in.People
	case "me", "mine":
		c.People = PeopleOwner
	default:
		return fmt.Errorf(`people is "owner" (only the person it works for) or "org" (anyone in the org), not %q`, in.People)
	}
	if in.Repos != nil {
		switch {
		case len(in.Repos) == 0:
			return errors.New("use none to clear the repositories")
		case len(in.Repos) == 1 && in.Repos[0] == None:
			c.Repos = nil
		case len(in.Repos) == 1 && (in.Repos[0] == "all" || in.Repos[0] == All):
			c.Repos = []string{All}
		default:
			names := make([]string, 0, len(in.Repos))
			for _, raw := range in.Repos {
				n, err := e.normalizeRepo(raw)
				if err != nil {
					return err
				}
				names = append(names, n)
			}
			slices.Sort(names)
			c.Repos = slices.Compact(names)
		}
	}
	if in.Channels != nil {
		switch {
		case len(in.Channels) == 1 && in.Channels[0] == None:
			c.Channels, c.ChannelNames = nil, nil
		case slices.Contains(in.Channels, All):
			c.Channels, c.ChannelNames = []string{All}, []string{"all"}
		default:
			if len(in.ChannelNames) == 0 && e.host != nil && slices.ContainsFunc(in.Channels, func(s string) bool { return strings.HasPrefix(s, "#") }) {
				ids, err := e.host.Places(context.Background(), "", org, in.Channels)
				if err != nil {
					return err
				}
				c.Channels, c.ChannelNames = ids, slices.Clone(in.Channels)
			} else {
				c.Channels, c.ChannelNames = slices.Clone(in.Channels), slices.Clone(in.ChannelNames)
				if len(c.ChannelNames) != len(c.Channels) {
					c.ChannelNames = slices.Clone(in.Channels)
				}
			}
		}
	}
	if unknown := e.checkTools(context.Background(), org, append(slices.Clone(in.Allow), in.Deny...)); len(unknown) > 0 {
		return fmt.Errorf("no tool named %s (the tools are %s)", strings.Join(unknown, ", "), strings.Join(e.allTools(context.Background(), org), ", "))
	}
	applyToolChanges(c, in, e.defaultDeniedTools(context.Background(), org))
	if in.Prompt != nil {
		p := strings.TrimSpace(*in.Prompt)
		if n := utf8.RuneCountInString(p); n > MaxPrompt {
			return fmt.Errorf("its prompt is %d characters; the most is %d", n, MaxPrompt)
		}
		c.Prompt = p
	}
	if in.Front != nil {
		if *in.Front && c.Personal {
			return errors.New("a personal persistent agent takes its own person's DMs; only the org's can take what everyone says to the app")
		}
		c.Front = *in.Front
	}
	if key := strings.TrimSpace(in.E2BKey); key != "" {
		sealed, err := e.host.Seal(key)
		if err != nil {
			return err
		}
		c.E2BSealed = sealed
	}
	// Every persistent agent has a computer of its own, in the server's E2B account or one the org brings: it
	// is where it does its work. None is made without one, and none gives its up.
	if in.Sandbox != nil && !*in.Sandbox {
		return errors.New("every persistent agent has a computer of its own; it cannot be without one")
	}
	switch {
	case e.E2BKey != "" || c.E2BSealed != "":
		c.Sandbox = true
	case fresh || in.Sandbox != nil:
		return errNeedsComputer
	}
	// One made before every agent had a computer, on a server with no E2B account, stays as it is until it is
	// given a key.
	return nil
}

func applyToolChanges(c *persistent, in Settings, defDenied map[string]bool) {
	c.EnabledWrites = slices.Clone(c.EnabledWrites)
	for _, t := range in.Allow {
		if defDenied[t] && !slices.Contains(c.EnabledWrites, t) {
			c.EnabledWrites = append(c.EnabledWrites, t)
		}
	}
	c.EnabledWrites = slices.DeleteFunc(c.EnabledWrites, func(t string) bool { return slices.Contains(in.Deny, t) })
	slices.Sort(c.EnabledWrites)
	c.Denied = slices.Clone(c.Denied)
	c.Denied = slices.DeleteFunc(c.Denied, func(t string) bool { return slices.Contains(in.Allow, t) })
	for _, t := range in.Deny {
		if !defDenied[t] && !slices.Contains(c.Denied, t) {
			c.Denied = append(c.Denied, t)
		}
	}
	sort.Strings(c.Denied)
}

// computerKeyWorks tries an E2B key the org gave, and answers the request when E2B will not take it. The
// refusal is the one for a missing key, so a person is asked again.
func (e *Ext) computerKeyWorks(w http.ResponseWriter, r *http.Request, in Settings) bool {
	key := strings.TrimSpace(in.E2BKey)
	if key == "" {
		return true
	}
	if e.off() {
		noWorker(w)
		return false
	}
	switch refused, err := e.checkComputer(r.Context(), key); {
	case err != nil:
		// The worker did not answer: nothing is known of the key, so no other is asked for.
		extensionapi.WriteError(w, http.StatusBadGateway, "failed", fmt.Sprintf("could not try the E2B key: %v", err))
		return false
	case refused != "":
		extensionapi.WriteError(w, http.StatusBadRequest, "e2b_required", "E2B did not take that key: "+refused)
		return false
	}
	return true
}

func noWorker(w http.ResponseWriter) {
	extensionapi.WriteError(w, http.StatusServiceUnavailable, "no_worker", "this server has no worker to run persistent agents; set CONTEXT_DROP_AGENTS_WORKER to the address of one (see agents-worker)")
}

// errNeedsComputer is a persistent agent with no E2B account to have its computer in.
var errNeedsComputer = errors.New("a persistent agent has a computer of its own, an E2B sandbox, and this server has no E2B account for it: give a key from e2b.dev with --e2b-key")

// refused answers a create or edit whose settings will not do. One that only lacks an E2B key has a code of
// its own, so a person at a terminal is asked for the key.
func refused(w http.ResponseWriter, err error) {
	if errors.Is(err, errNeedsComputer) {
		extensionapi.WriteError(w, http.StatusBadRequest, "e2b_required", err.Error())
		return
	}
	bad(w, "%v", err)
}

// model works out the model a persistent agent runs with from what it asks for: a key of its own, the key it was
// given before, or the server's. It tries the model, so a wrong key fails here and not on the first
// message. It returns the model and the sealed key, empty for the server's.
func (e *Ext) model(w http.ResponseWriter, r *http.Request, org, name string, in Settings, was persistent) (Model, string, bool) {
	key, model := strings.TrimSpace(in.Key), in.Model
	if model.Provider == prepaid || in.Spend || in.SharedSpend {
		if !in.Personal && !in.SharedSpend || in.Personal && (in.SharedSpend || in.People == PeopleOrg || len(in.Machines) > 0 || len(in.Channels) > 0) {
			bad(w, "confirm who may spend org credits")
			return Model{}, "", false
		}
		if !in.ownerApproved || !in.Spend || in.E2BKey != "" || key != "" || model != (Model{Provider: prepaid}) {
			bad(w, "only an org owner can authorize prepaid credits with a managed computer")
			return Model{}, "", false
		}
		if !e.PrepaidReady(r.Context(), org) {
			bad(w, "prepaid inference or the managed computer is unavailable")
			return Model{}, "", false
		}
		return Model{Provider: prepaid, Model: prepaidModel}, "", true
	}
	if was.Provider == prepaid && model == (Model{}) && key == "" {
		if was.Personal && (in.People == PeopleOrg || len(in.Machines) > 0 && !slices.Equal(in.Machines, []string{"mine"}) || len(in.Channels) > 0 && !slices.Equal(in.Channels, []string{None})) {
			bad(w, "make a shared prepaid agent to allow others to spend org credits")
			return Model{}, "", false
		}
		if in.E2BKey != "" {
			bad(w, "prepaid agents use the managed computer")
			return Model{}, "", false
		}
		return was.Model, "", true
	}
	if key == "" && was.Provider == dariLink && model.Provider == "" && model.BaseURL == "" {
		// Nothing, or a model alone, on one on Dari Link is one of what its grant serves.
		model.Provider = dariLink
	}
	if model.Provider == dariLink {
		return e.linkModel(w, r, org, model, key, was)
	}
	named := model != Model{}
	// What Dari Link keeps sealed is its grant's refresh token, never a key for another provider.
	wasKey := was.KeySealed
	if was.Provider == dariLink {
		wasKey = ""
	}
	var err error
	switch {
	case key == "" && !named && (wasKey != "" || e.Key != ""):
		// Nothing about the model changes.
		return was.Model, wasKey, true
	case key == "" && wasKey != "":
		if key, err = e.host.Unseal(wasKey); err != nil {
			extensionapi.WriteError(w, http.StatusInternalServerError, "failed", err.Error())
			return Model{}, "", false
		}
	case key == "" && named:
		bad(w, "choosing a model takes a key of your own for it: add --key")
		return Model{}, "", false
	case key == "":
		extensionapi.WriteError(w, http.StatusBadRequest, "key_required", "this server has no model of its own for persistent agents, so you bring one: give a key from Anthropic, OpenAI, Google, xAI, Meta, OpenRouter, or Dari with --key")
		return Model{}, "", false
	}
	if !named && was.Provider != prepaid && was.Provider != dariLink {
		// A key alone on one that was on Dari Link is a key for its own provider.
		model = was.Model
	}
	if model, err = model.complete(key); err != nil {
		bad(w, "%v", err)
		return Model{}, "", false
	}
	if e.off() {
		noWorker(w)
		return Model{}, "", false
	}
	_ = http.NewResponseController(w).SetWriteDeadline(time.Now().Add(2 * time.Minute))
	if err := e.check(r.Context(), model, key); err != nil {
		extensionapi.WriteError(w, http.StatusBadGateway, "model", fmt.Sprintf("%s did not answer as %s: %v", model.Provider, model.Model, err))
		return Model{}, "", false
	}
	sealed, err := e.host.Seal(key)
	if err != nil {
		extensionapi.WriteError(w, http.StatusInternalServerError, "failed", err.Error())
		return Model{}, "", false
	}
	return model, sealed, true
}

// linkModel is a persistent agent's model when it is to think with Dari Link. A person connects the grant
// at Dari from the console; until then it has none, and its messages say so. Once connected, it thinks with
// Dari's router or one of the models the grant serves, as Dari says when it is chosen.
func (e *Ext) linkModel(w http.ResponseWriter, r *http.Request, org string, model Model, key string, was persistent) (Model, string, bool) {
	connected := was.Provider == dariLink && was.KeySealed != ""
	switch {
	case !e.linkOn():
		bad(w, "this server has no Dari Link app, so its persistent agents can't use Dari Link")
	case key != "":
		bad(w, "Dari Link connects at Dari, not with a key: choose Dari Link on the persistent agent's Model tab in the console")
	case model.BaseURL != "":
		bad(w, "Dari Link supplies the router endpoint: leave out --base-url")
	case model.Model != "" && model.Model != dariRouter && !connected:
		bad(w, "connect with Dari first: an agent on Dari Link thinks with a model of the plans you share, or Dari's router")
	case model.Model != "" && model.Model != was.Model.Model && connected:
		g, err := e.linkRefresh(r.Context(), org, was)
		if err != nil {
			extensionapi.WriteError(w, http.StatusBadGateway, "model", err.Error())
			return Model{}, "", false
		}
		if !g.serves(model.Model) {
			ids := []string{}
			for _, c := range g.choices(was.Model.Model) {
				ids = append(ids, c.ID)
			}
			bad(w, "the plans this agent shares through Dari don't serve %s now; they serve %s", model.Model, firstOf(strings.Join(ids, ", "), "nothing"))
			return Model{}, "", false
		}
		return Model{Provider: dariLink, Model: model.Model}, was.KeySealed, true
	case was.Provider == dariLink:
		return was.Model, was.KeySealed, true
	default:
		return Model{Provider: dariLink, Model: dariRouter}, "", true
	}
	return Model{}, "", false
}

// mayChange reports whether the caller may make a change to a persistent agent, and when not, has answered: a
// person's own persistent agent is theirs to change, and the org's waits for an owner's approval once the org has
// an owner.
func (e *Ext) mayChange(w http.ResponseWriter, r *http.Request, c extensionapi.Caller, ch persistent, action string, in Settings) bool {
	return e.allowChange(w, r, c, ch, action, binding(action, in))
}

func (e *Ext) allowChange(w http.ResponseWriter, r *http.Request, c extensionapi.Caller, ch persistent, action, what string) bool {
	if ch.Personal {
		if user, _ := e.host.Person(c.Org, c.Machine); user == "" || user != ch.Owner {
			extensionapi.WriteError(w, http.StatusForbidden, "forbidden", fmt.Sprintf("%s is %s's persistent agent; only they change it, from a machine they added", ch.Name, firstOf(ch.OwnerName, "someone else")))
			return false
		}
		return true
	}
	return e.host.Approved(w, r, c, Name+"."+action, what)
}

func (e *Ext) handleCreate(w http.ResponseWriter, r *http.Request, c extensionapi.Caller) {
	if !extensionapi.MachinesOnly(w, c) {
		return
	}
	var in Settings
	if !extensionapi.Decode(w, r, &in) {
		return
	}
	user, person := e.host.Person(c.Org, c.Machine)
	if in.Personal && user == "" {
		extensionapi.WriteError(w, http.StatusForbidden, "forbidden", "a personal persistent agent works for the person who added this machine, and this machine was added before the org knew people; sign in with `cdrop web`, or make the org's with no --personal")
		return
	}
	in.Name = strings.TrimSpace(in.Name)
	by := maker{user: user, name: firstOf(person, c.Machine), by: c.Machine}
	if e.create(w, r, c.Org, in, by, func(draft persistent) bool { return e.mayChange(w, r, c, draft, "create", in) }) {
		cur, err := e.get(c.Org, in.Name)
		if err != nil {
			extensionapi.WriteError(w, http.StatusInternalServerError, "failed", err.Error())
			return
		}
		apps := e.addApps(r.Context(), c.Org, by.name, cur)
		st := e.status(c.Org, cur)
		st.Apps = apps
		extensionapi.WriteJSON(w, http.StatusOK, st)
	}
}

// maker is who makes a persistent agent: the person it is made by, and for when it is personal, by their
// ID and name, and what the activity log calls whoever asked, a machine or a person.
type maker struct{ user, name, by string }

// create makes a persistent agent with in for m, once allowed says whoever asks may. It reports whether
// it did; when not, it has answered the request.
func (e *Ext) create(w http.ResponseWriter, r *http.Request, org string, in Settings, m maker, allowed func(draft persistent) bool) bool {
	// A server with no worker runs none: say so before asking for keys it would have no use for.
	if e.off() {
		noWorker(w)
		return false
	}
	in.Name = strings.TrimSpace(in.Name)
	if !validName(in.Name) {
		bad(w, "a persistent agent's name is lowercase letters, digits, and dashes, like ops or sam")
		return false
	}
	if cur, err := e.lookup(org, in.Name); err == nil {
		extensionapi.WriteError(w, http.StatusConflict, "exists", fmt.Sprintf("the org has a persistent agent named %s already (%s); change it with `cdrop agent edit %s`", in.Name, Machine(cur.Name), in.Name))
		return false
	} else if !errors.Is(err, errNoAgent) {
		extensionapi.WriteError(w, http.StatusInternalServerError, "failed", err.Error())
		return false
	}
	draft := &persistent{Name: in.Name, Session: newSession(), Personal: in.Personal, Owner: m.user, OwnerName: m.name, By: m.by, At: time.Now().UTC()}
	if err := e.apply(org, draft, in, true); err != nil {
		refused(w, err)
		return false
	}
	if !e.computerKeyWorks(w, r, in) {
		return false
	}
	if !allowed(*draft) {
		return false
	}
	model, sealed, ok := e.model(w, r, org, in.Name, in, persistent{})
	if !ok {
		return false
	}
	draft.KeySealed = sealed
	if sealed != "" || model.Provider == prepaid || model.Provider == dariLink {
		draft.Model = model
	}
	err := e.change(org, func(st *orgState) error {
		if st.named(in.Name) != nil {
			return errTaken
		}
		if !draft.Personal && in.Front == nil {
			// The org's first is the one people reach when they message the app.
			draft.Front = !slices.ContainsFunc(mapValues(st.Agents), func(o *persistent) bool { return o.Front })
		}
		if draft.Front {
			for _, o := range st.Agents {
				o.Front = false
			}
		}
		delete(st.Retired, in.Name)
		st.Agents[in.Name] = draft
		return nil
	})
	if errors.Is(err, errTaken) {
		extensionapi.WriteError(w, http.StatusConflict, "exists", err.Error())
		return false
	}
	if err != nil {
		extensionapi.WriteError(w, http.StatusInternalServerError, "failed", err.Error())
		return false
	}
	e.forget(org)
	e.host.Connection(r, org, m.by, "Persistent agent "+in.Name, model.Provider+" "+model.Model, true)
	e.host.Log().Info("persistent agent made", "org", org, "agent", in.Name, "personal", in.Personal, "by", m.by)
	e.wake()
	e.waitRunning(r.Context(), org, in.Name, 5*time.Second)
	return true
}

// addApps gives a new agent an app of its own at each source where the org can make one: people give it a
// channel by inviting the app there. One that fails leaves the agent made all the same, and its Messaging tab
// offers to make it.
func (e *Ext) addApps(ctx context.Context, org, by string, c persistent) []StatusApp {
	agent, name := c.id(org), c.Name
	var pending []StatusApp
	for _, s := range e.host.Sources(ctx, org, agent) {
		if !s.Ready || len(s.Apps) > 0 {
			continue
		}
		app, err := e.host.AddApp(ctx, s.Kind, org, by, agent, name)
		if err != nil {
			e.host.Log().Warn("persistent agent: its app was not made", "org", org, "agent", name, "source", s.Kind, "err", err)
			continue
		}
		if !app.Installed && app.InstallURL != "" {
			pending = append(pending, StatusApp{
				Kind:       s.Kind,
				Title:      firstOf(s.Title, s.Kind),
				Name:       firstOf(app.Name, name),
				InstallURL: app.InstallURL,
			})
		}
	}
	return pending
}

func (e *Ext) handleEdit(w http.ResponseWriter, r *http.Request, c extensionapi.Caller) {
	if !extensionapi.MachinesOnly(w, c) {
		return
	}
	var in Settings
	if !extensionapi.Decode(w, r, &in) {
		return
	}
	cur, err := e.lookup(c.Org, in.Name)
	if errors.Is(err, errNoAgent) {
		extensionapi.WriteError(w, http.StatusNotFound, "not_found", fmt.Sprintf("the org has no persistent agent named %s (`cdrop agent list`)", in.Name))
		return
	} else if err != nil {
		extensionapi.WriteError(w, http.StatusInternalServerError, "failed", err.Error())
		return
	}
	if e.edit(w, r, c.Org, cur, in, func() bool { return e.mayChange(w, r, c, cur, "edit", in) }) {
		e.answer(w, c.Org, cur.Name)
	}
}

// edit changes cur, one of the org's persistent agents, by in, once allowed says whoever asks may. It
// reports whether it did; when not, it has answered the request.
func (e *Ext) edit(w http.ResponseWriter, r *http.Request, org string, cur persistent, in Settings, allowed func() bool) bool {
	draft := cur
	draft.Machines, draft.Channels = slices.Clone(cur.Machines), slices.Clone(cur.Channels)
	if err := e.apply(org, &draft, in, false); err != nil {
		refused(w, err)
		return false
	}
	if !e.computerKeyWorks(w, r, in) {
		return false
	}
	if !allowed() {
		return false
	}
	model, sealed, ok := e.model(w, r, org, cur.Name, in, cur)
	if !ok {
		return false
	}
	// The same E2B key given again seals differently each time, and is no move to another account.
	if draft.E2BSealed != cur.E2BSealed && cur.E2BSealed != "" {
		was, err1 := e.host.Unseal(cur.E2BSealed)
		now, err2 := e.host.Unseal(draft.E2BSealed)
		if err1 == nil && err2 == nil && was == now {
			draft.E2BSealed = cur.E2BSealed
		}
	}
	defDenied := e.defaultDeniedTools(r.Context(), org)
	// A computer taken away, or moved to another E2B account, is thrown away.
	drop := false
	err := e.update(org, cur.Name, func(ch *persistent) error {
		if ch.Session != cur.Session || (ch.Provider == prepaid) != (cur.Provider == prepaid) {
			return errRemade // what was changed is gone
		}
		// What its server keeps as it runs, and its apps' keys, are the row's now, not the copy's from before
		// the checks above.
		pending, convos, failed, host, keyNow, linkNow := ch.Pending, ch.Convos, ch.Failed, ch.Host, ch.KeySealed, ch.Provider == dariLink
		if model.Provider == dariLink && cur.Provider == dariLink && !linkNow {
			return errModelMoved
		}
		turn, keys, done := ch.Turn, ch.APIKeys, ch.APIDone
		drop = ch.Sandbox && (!draft.Sandbox || draft.E2BSealed != ch.E2BSealed)
		if in.Repos == nil {
			draft.Repos = ch.Repos
		}
		applyToolChanges(ch, in, defDenied)
		draft.Denied, draft.EnabledWrites = ch.Denied, ch.EnabledWrites
		draft.Names = ch.Names // A rename may have committed during the model checks.
		*ch = draft
		ch.Pending, ch.Convos, ch.Failed, ch.Host = pending, convos, failed, host
		ch.Turn, ch.APIKeys, ch.APIDone = turn, keys, done
		ch.KeySealed = sealed
		if model.Provider == dariLink && cur.Provider == dariLink {
			// Still on Dari Link, it keeps the grant the row has: its refresh token may have turned over since cur
			// was read, as when Dari was asked whether it serves the model picked, or it was connected again.
			ch.KeySealed = keyNow
		}
		ch.Model = Model{}
		if sealed != "" || model.Provider == prepaid || model.Provider == dariLink {
			ch.Model = model
		}
		return nil
	})
	if err == nil && in.Repos != nil {
		e.host.ForgetRepoAgent(org, cur.workerKey())
	}
	if err == nil && sealed != cur.KeySealed {
		// Given another model, it is done with the Dari Link grant it had.
		e.revokeSealed(cur)
	}
	if err == nil && drop {
		e.throwAway(org, cur)
	}
	if err == nil && draft.Front {
		err = e.change(org, func(st *orgState) error {
			for n, o := range st.Agents {
				o.Front = n == cur.Name
			}
			return nil
		})
	}
	if errors.Is(err, errRemade) {
		extensionapi.WriteError(w, http.StatusConflict, "conflict", cur.Name+" was removed and made again while it was being changed; change the new one")
		return false
	}
	if errors.Is(err, errModelMoved) {
		extensionapi.WriteError(w, http.StatusConflict, "conflict", cur.Name+" was given another model while it was being changed; try again")
		return false
	}
	if err != nil {
		extensionapi.WriteError(w, http.StatusInternalServerError, "failed", err.Error())
		return false
	}
	e.forget(org)
	return true
}

func (e *Ext) handleRemove(w http.ResponseWriter, r *http.Request, c extensionapi.Caller) {
	if !extensionapi.MachinesOnly(w, c) {
		return
	}
	var in struct {
		Name string `json:"name"`
	}
	if !extensionapi.Decode(w, r, &in) {
		return
	}
	cur, err := e.lookup(c.Org, in.Name)
	if errors.Is(err, errNoAgent) {
		extensionapi.WriteError(w, http.StatusNotFound, "not_found", fmt.Sprintf("the org has no persistent agent named %s", in.Name))
		return
	} else if err != nil {
		extensionapi.WriteError(w, http.StatusInternalServerError, "failed", err.Error())
		return
	}
	if !e.mayChange(w, r, c, cur, "remove", Settings{Name: in.Name}) {
		return
	}
	_, apps, err := e.remove(r.Context(), c.Org, cur.Name)
	if err != nil {
		extensionapi.WriteError(w, http.StatusInternalServerError, "failed", err.Error())
		return
	}
	e.host.Connection(r, c.Org, c.Machine, "Persistent agent "+in.Name, "", false)
	extensionapi.WriteJSON(w, http.StatusOK, removedAnswer(cur.Name, apps))
}

// removedAnswer says a persistent agent was removed and, when an app of its would not go, which is left: it
// is removed all the same.
func removedAnswer(name string, apps error) map[string]string {
	out := map[string]string{"removed": name}
	if apps != nil {
		out["apps"] = oneLine(apps.Error(), 200)
	}
	return out
}

// answer writes a persistent agent's status.
func (e *Ext) answer(w http.ResponseWriter, org, name string) {
	cur, err := e.get(org, name)
	if err != nil {
		extensionapi.WriteError(w, http.StatusInternalServerError, "failed", err.Error())
		return
	}
	extensionapi.WriteJSON(w, http.StatusOK, e.status(org, cur))
}

func mapValues[K comparable, V any](m map[K]V) []V {
	out := make([]V, 0, len(m))
	for _, v := range m {
		out = append(out, v)
	}
	return out
}
