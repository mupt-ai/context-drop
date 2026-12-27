package hires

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

// Settings is what a hire is made with, or changed by. On a change, a field left out keeps
// what it was.
type Settings struct {
	// Older clients must not silently turn a private request into an org key charge.
	ObsoleteScope *bool     `json:"personal,omitempty"`
	SenderPlan    bool      `json:"sender_plan,omitempty"`
	UsePlan       string    `json:"use_plan,omitempty"`
	PlanAt        time.Time `json:"plan_at,omitzero"`
	sharedPayer   string    // set only by the authenticated console edit handler
	Name          string    `json:"name"`

	// Key is a key of its own for the model, sealed once tried. Without one, a new agent thinks with saved
	// credentials (see credentials.go), or else the server's model. KeySaved puts one that has a key of its own,
	// or the server's model, on saved credentials: the provider's named, or the first there is.
	Key      string `json:"key,omitempty"`
	KeySaved bool   `json:"key_saved,omitempty"`
	Model
	// Machines are the machines whose agents it reads and messages: ["*"] for every one, ["mine"] for
	// its person's, or their names.
	Machines []string `json:"machines"`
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
	// Front makes it the org's hire that takes what people say to the app, or stops it being that.
	Front *bool `json:"front,omitempty"`
	// E2BKey is the org's own E2B key for its computer, where the server has no account of its own. Sandbox is
	// from when a hire could be without a computer: false is refused.
	// E2BSaved moves its computer to the saved E2B key, from a key of its own or the server's account.
	Sandbox  *bool  `json:"sandbox,omitempty"`
	E2BKey   string `json:"e2b_key,omitempty"`
	E2BSaved bool   `json:"e2b_saved,omitempty"`
}

// MaxPrompt is the most characters a hire's prompt may have.
const MaxPrompt = 20000

var hireName = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,40}$`)

// None, as the only channel, gives a hire no channels.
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

func canonicalPeople(value string) string {
	if value == "me" || value == "mine" {
		return PeopleOwner
	}
	return value
}

// apply makes the settings' changes to c, a hire being made when fresh. It returns the error for the
// caller, if the settings ask for something that cannot be.
func (e *Ext) apply(org string, c *hire, in Settings, fresh bool) error {
	if in.ObsoleteScope != nil {
		return errors.New("update cdrop and specify permissions instead of a hire type")
	}
	if in.Machines != nil {
		switch {
		case len(in.Machines) == 1 && in.Machines[0] == "mine":
			if !c.DelegateCreator {
				return errors.New("name machines explicitly instead of mine")
			}
			c.Machines = []string{"mine"}
		case len(in.Machines) == 1 && in.Machines[0] == None:
			c.Machines = []string{}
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
	switch people := canonicalPeople(in.People); people {
	case "":
		if fresh {
			c.People = PeopleOrg
			if c.Owner != "" && !in.SenderPlan {
				c.People = PeopleOwner
			}
		}
	case PeopleOwner, PeopleOrg:
		c.People = people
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
	if fresh || len(in.Allow)+len(in.Deny) > 0 {
		tools := e.catalog(context.Background(), org)
		if fresh {
			c.setAppDefaults(tools)
		}
		in.Allow, in.Deny = tools.expandTools(in.Allow), tools.expandTools(in.Deny)
		names := tools.names()
		var unknown []string
		for _, n := range append(slices.Clone(in.Allow), in.Deny...) {
			if !slices.Contains(names, n) {
				unknown = append(unknown, n)
			}
		}
		if len(unknown) > 0 {
			return fmt.Errorf("no tool named %s (the tools are %s)", strings.Join(unknown, ", "), strings.Join(names, ", "))
		}
		applyToolChanges(c, in, c.defaultDeniedTools(tools))
	}
	if in.Prompt != nil {
		p := strings.TrimSpace(*in.Prompt)
		if n := utf8.RuneCountInString(p); n > MaxPrompt {
			return fmt.Errorf("its prompt is %d characters; the most is %d", n, MaxPrompt)
		}
		c.Prompt = p
	}
	if in.Front != nil {
		if *in.Front && (in.SenderPlan || c.ModelFrom == senderPlan) {
			return errors.New("a sender-funded hire only takes messages in the console")
		}
		if *in.Front && c.CreatorEdits {
			return errors.New("app routing requires administrator control")
		}
		c.Front = *in.Front
	}
	if key := strings.TrimSpace(in.E2BKey); key != "" {
		sealed, err := e.host.Seal(key)
		if err != nil {
			return err
		}
		c.E2BSealed, c.E2BFrom = sealed, ""
	}
	// Every hire has a computer of its own, in the server's E2B account or one the org brings: it
	// is where it does its work. None is made without one, and none gives its up.
	if in.Sandbox != nil && !*in.Sandbox {
		return errors.New("every hire has a computer of its own; it cannot be without one")
	}
	switch {
	case e.E2BKey != "" || c.E2BSealed != "" || c.E2BFrom != "":
		c.Sandbox = true
	case fresh || in.Sandbox != nil:
		return errNeedsComputer
	}
	// One made before every agent had a computer, on a server with no E2B account, stays as it is until it is
	// given a key.
	return nil
}

func (c *hire) setAppDefaults(tools []extensionapi.RegisteredTool) {
	c.Denied = append(c.Denied, appCatalog)
	for _, rt := range tools {
		if rt.Tool.DefaultDenied {
			continue
		}
		// Older servers enforce the literal denials and ignore the catalog entries.
		c.Denied = append(c.Denied, appCatalog+rt.Tool.Name)
		if !rt.Tool.HireDefault {
			c.Denied = append(c.Denied, rt.Tool.Name)
		}
	}
}

// expandTools writes the tools a person named as the tools' own names: an extension's name is every tool
// it has now, and "<name>:read" the ones that change nothing. A tool it gets later is not among them.
func (tools toolCatalog) expandTools(given []string) []string {
	var out []string
	names := tools.names()
	for _, g := range given {
		ext, reads := strings.CutSuffix(g, ":read")
		n := len(out)
		if !slices.Contains(names, g) {
			for _, rt := range tools {
				if rt.Extension == ext && (rt.Tool.Safe || !reads) {
					out = append(out, rt.Tool.Name)
				}
			}
		}
		if len(out) == n {
			out = append(out, g)
		}
	}
	return out
}

// DropTools takes tools that are no longer what they were back from every hire that was given them.
func (e *Ext) DropTools(_ context.Context, org string, tools []string) error {
	gone := func(t string) bool { return slices.Contains(tools, t) }
	return e.change(org, func(st *orgState) error {
		changed := false
		for _, c := range st.Agents {
			if !slices.ContainsFunc(c.EnabledWrites, gone) && !slices.ContainsFunc(c.Denied, gone) {
				continue
			}
			c.EnabledWrites = slices.DeleteFunc(slices.Clone(c.EnabledWrites), gone)
			c.Denied = slices.DeleteFunc(slices.Clone(c.Denied), gone)
			changed = true
		}
		if !changed {
			return errNoChange
		}
		return nil
	})
}

func applyToolChanges(c *hire, in Settings, defDenied map[string]bool) {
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
	extensionapi.WriteError(w, http.StatusServiceUnavailable, "no_worker", "this server has no worker to run hires; set CONTEXT_DROP_AGENTS_WORKER to the address of one (see hires-worker)")
}

// errNeedsComputer is a hire with no E2B account to have its computer in.
var errNeedsComputer = errors.New("a hire has a computer of its own, an E2B sandbox, and this server has no E2B account for it: give a key from e2b.dev with --e2b-key, or save one for shared agents with `cdrop hire credentials set --org --e2b-key KEY`")

// refused answers a create or edit whose settings will not do. One that only lacks an E2B key has a code of
// its own, so a person at a terminal is asked for the key.
func refused(w http.ResponseWriter, err error) {
	if errors.Is(err, errNeedsComputer) {
		extensionapi.WriteError(w, http.StatusBadRequest, "e2b_required", err.Error())
		return
	}
	bad(w, "%v", err)
}

// model works out the model a hire runs with from what it asks for: a key of its own, the key it
// had before, saved credentials, or the server's. who is the person asking, whose saved credentials it may be
// put on beside the org's (see credentialSource), and fresh is set for one being made. It tries the model, so a wrong
// key fails here and not on the first message. It returns the model, the sealed key (empty for none of its
// own), and whose saved credentials it thinks with (empty for none).
func (e *Ext) model(w http.ResponseWriter, r *http.Request, org string, in Settings, was hire, who string, fresh bool) (Model, string, string, bool) {
	if in.SenderPlan {
		if !fresh || !e.SenderPlans || in.KeySaved || in.Key != "" || in.Model != (Model{}) {
			bad(w, "sender subscriptions require a new hire, an enabled server and no fixed model or key")
			return Model{}, "", "", false
		}
		return in.Model, "", senderPlan, true
	}
	if was.ModelFrom == senderPlan && (in.Model != (Model{}) || in.Key != "" || in.KeySaved) {
		bad(w, "a sender-funded hire cannot switch payment modes")
		return Model{}, "", "", false
	}
	key, model := strings.TrimSpace(in.Key), in.Model
	if key != "" && (in.KeySaved || model.Credential != "") {
		bad(w, "give it a key of its own or put it on saved credentials, not both")
		return Model{}, "", "", false
	}
	if model.Credential != "" && model.Provider == "" {
		bad(w, "name the provider for a saved credential")
		return Model{}, "", "", false
	}
	named := model != Model{}
	// A partial model edit must neither spend the current payer's subscription
	// by inference nor fall through to the most recent organization key.
	if isSub(was.Provider) && named && model.Provider == "" && key == "" {
		bad(w, "name the provider when changing a subscription model")
		return Model{}, "", "", false
	}
	// wasKeyed is whether it was on a provider a key is for, and wasTaken on one this server takes at all. What
	// was kept for one it does not take is never used as a key for another.
	_, wasKeyed := defaultModels[was.Provider]
	wasTaken := wasKeyed || isSub(was.Provider)
	wasKey, wasFrom := was.KeySealed, was.ModelFrom
	if untaken(was.Provider) {
		wasKey, wasFrom = "", ""
	}
	// from is whose saved key it comes to think with.
	// sub is the subscription of theirs it comes to think with instead, where that is what was found.
	from := ""
	var sub *savedKey
	// unread is what was saved not being readable when it was looked for: nothing is then decided as if
	// nothing were saved, and unreadable answers for it.
	var unread error
	unreadable := func() bool {
		if unread != nil {
			extensionapi.WriteError(w, http.StatusInternalServerError, "failed", unread.Error())
		}
		return unread != nil
	}
	scope := was.credentialSource(who, model.Provider)
	if isSub(model.Provider) && in.sharedPayer != "" && in.sharedPayer != CredsOrg {
		scope = in.sharedPayer
	} else if isSub(model.Provider) && in.PlanAt.IsZero() && was.Credential != "" && was.Provider == model.Provider &&
		firstOf(model.Credential, was.Credential) == was.Credential && !was.SharedPlanAt.IsZero() && was.ModelFrom == who && who != CredsOrg {
		// The approved CLI edit may keep the same payer and sign-in, not pick a new one.
		scope = who
	}
	saved := func(provider string) bool {
		// Once something saved could not be read, nothing else is looked for in its place.
		if unread != nil {
			return false
		}
		st, err := e.all(org)
		if err != nil {
			unread = err
			return false
		}
		k, err := e.pick(st, org, scope, firstOf(model.Credential, provider))
		if err != nil {
			unread = err
			return false
		}
		if k == nil || (provider != "" && k.Provider != provider) {
			return false
		}
		if k.Sub != nil {
			// A subscription is not opened here: it is named, and its sign-in goes with each message.
			sub, from, model.Provider = k, scope, k.Provider
			if model.Model == "" {
				model.Model = k.Model.Model
			}
			return true
		}
		plain, err := e.host.Unseal(k.Sealed)
		if err != nil {
			// A key that is saved and cannot be opened is not a key that was never saved.
			unread = fmt.Errorf("the saved %s key could not be read, try again: %w", k.Provider, err)
			return false
		}
		key, from = plain, scope
		if model.Provider == "" {
			model.Provider = k.Provider
		}
		if model.BaseURL == "" && model.Provider == k.Provider {
			model.BaseURL = k.BaseURL
		}
		// An org key never follows an endpoint supplied by a hire. Validate
		// the hire's own model, not a model recorded by an older key save.
		if strings.TrimRight(strings.TrimSpace(model.BaseURL), "/") != k.BaseURL {
			return false
		}
		return true
	}
	if named && key == "" && !in.KeySaved && model.Credential == "" && was.Credential != "" &&
		firstOf(model.Provider, was.Provider) == was.Provider {
		model.Provider, model.Credential = was.Provider, was.Credential
	}
	var err error
	switch {
	case key != "":
	case in.KeySaved || model.Credential != "":
		// With no model named, it stays on the one it has where a key is saved for its provider.
		stays := false
		if !named && wasTaken {
			if model = was.Model; saved(was.Provider) {
				stays = true
			} else {
				model = Model{}
			}
		}
		if !stays && !saved(model.Provider) {
			if unreadable() {
				return Model{}, "", "", false
			}
			bad(w, "nothing is saved for it to think with: save a key with `cdrop hire credentials set --org --key KEY`, or sign in to a plan you pay for with `cdrop hire credentials connect`")
			return Model{}, "", "", false
		}
	case !named && (was.KeySealed != "" || was.ModelFrom != "" || untaken(was.Provider)):
		// Nothing about the model changes, on a provider this server does not take either: it stays there,
		// saying so, until it is given another.
		return was.Model, was.KeySealed, was.ModelFrom, true
	case !named && fresh && saved(""):
		// A new agent given nothing thinks with what was saved.
	case !named && e.Key != "":
		if unreadable() {
			return Model{}, "", "", false
		}
		return was.Model, "", "", true
	case !named:
		if unreadable() {
			return Model{}, "", "", false
		}
		extensionapi.WriteError(w, http.StatusBadRequest, "key_required", "this server has no model of its own for hires, so you bring one: give a key from Anthropic, OpenAI, Google, xAI, Meta, OpenRouter, or Dari with --key, or save one for shared agents with `cdrop hire credentials set --org --key KEY`")
		return Model{}, "", "", false
	case wasKey != "" && firstOf(model.Provider, was.Provider) == was.Provider && !isSub(model.Provider):
		if model.BaseURL != "" && strings.TrimRight(strings.TrimSpace(model.BaseURL), "/") != was.BaseURL {
			bad(w, "supply a new key to change endpoints")
			return Model{}, "", "", false
		}
		model.Provider, model.BaseURL = was.Provider, was.BaseURL
		if key, err = e.host.Unseal(wasKey); err != nil {
			extensionapi.WriteError(w, http.StatusInternalServerError, "failed", err.Error())
			return Model{}, "", "", false
		}
	case wasFrom != "" && wasFrom == scope && firstOf(model.Provider, was.Provider) == was.Provider && saved(was.Provider):
		// Another model of the provider whose saved key it thinks with.
	case saved(model.Provider):
		// Another provider's model takes that provider's saved key, of the org's or of whoever asks.
	case isSub(model.Provider):
		if unreadable() {
			return Model{}, "", "", false
		}
		bad(w, "you have no %s subscription connected: connect one under Credentials in the console, or with `cdrop hire credentials connect`", e.subName(r.Context(), model.Provider))
		return Model{}, "", "", false
	default:
		if unreadable() {
			return Model{}, "", "", false
		}
		bad(w, "choosing a model takes a key for it: add --key, or save one with `cdrop hire credentials set --org --key KEY`")
		return Model{}, "", "", false
	}
	if sub != nil {
		// A subscription serves the models it lists, and is not tried: nothing is spent on a plan to make a hire.
		switch {
		case !in.PlanAt.IsZero() && !sub.At.Equal(in.PlanAt), model.Credential != "" && in.PlanAt.IsZero() &&
			(model.Credential != was.Credential || was.Provider != model.Provider || from != was.ModelFrom ||
				(was.SharedPlanAt.IsZero() && was.PersonalPlanAt.IsZero()) || !was.matchesPlan(sub)):
			bad(w, "Your sign-in changed. Reload and confirm your subscription again.")
		case sub.Sub.Ended:
			bad(w, "that %s sign-in ended: %s", sub.Sub.Name, subAgain)
		case model.BaseURL != "":
			bad(w, "a subscription has no endpoint: leave out --base-url")
		case !slices.Contains(sub.Sub.Models, model.Model):
			bad(w, "that %s subscription does not serve %s; it serves %s", sub.Sub.Name, firstOf(model.Model, "a model"), firstOf(strings.Join(sub.Sub.Models, ", "), "none: sign in to it again"))
		default:
			return Model{Provider: sub.Provider, Model: model.Model, Credential: model.Credential}, "", from, true
		}
		return Model{}, "", "", false
	}
	if !named && from == "" && (was.Provider == "" || wasKeyed) {
		// A key alone on one that was on a subscription is a key for its own provider.
		model = was.Model
	}
	if model, err = model.complete(key); err != nil {
		bad(w, "%v", err)
		return Model{}, "", "", false
	}
	if e.off() {
		noWorker(w)
		return Model{}, "", "", false
	}
	_ = http.NewResponseController(w).SetWriteDeadline(time.Now().Add(2 * time.Minute))
	if err := e.check(r.Context(), model, key); err != nil {
		extensionapi.WriteError(w, http.StatusBadGateway, "model", fmt.Sprintf("%s did not answer as %s: %v", model.Provider, model.Model, err))
		return Model{}, "", "", false
	}
	if from != "" {
		return model, "", from, true
	}
	sealed, err := e.host.Seal(key)
	if err != nil {
		extensionapi.WriteError(w, http.StatusInternalServerError, "failed", err.Error())
		return Model{}, "", "", false
	}
	return model, sealed, "", true
}

// computer works out whose saved E2B key an agent's computer is on, where it is to be on one: a new agent given
// no key of its own, or one moved there. It reports whether it could; when not, it has answered.
func (e *Ext) computer(w http.ResponseWriter, org string, draft *hire, in Settings, fresh bool) bool {
	if strings.TrimSpace(in.E2BKey) != "" {
		if in.E2BSaved {
			bad(w, "give its computer a key of its own or put it on the saved one, not both")
			return false
		}
		return true
	}
	if !fresh && !in.E2BSaved {
		return true
	}
	if !draft.OrgKeys {
		if in.E2BSaved {
			bad(w, "using a saved sandbox requires owner approval")
			return false
		}
		return true
	}
	st, err := e.all(org)
	if err != nil {
		extensionapi.WriteError(w, http.StatusInternalServerError, "failed", err.Error())
		return false
	}
	if cr := st.Creds[CredsOrg]; cr != nil && cr.E2B != "" {
		draft.E2BFrom, draft.E2BSealed = CredsOrg, ""
	} else if in.E2BSaved {
		bad(w, "no E2B key is saved for its computer: save one with `cdrop hire credentials set --org --e2b-key KEY`")
		return false
	}
	return true
}

// mayChange reports whether the caller may make a change to a hire, and when not, has answered: a
// person's own hire is theirs to change, and the org's waits for an owner's approval once the org has
// an owner.
func (e *Ext) mayChange(w http.ResponseWriter, r *http.Request, c extensionapi.Caller, ch hire, action string, in Settings) bool {
	return e.allowChange(w, r, c, ch, action, binding(action, in))
}

func (e *Ext) allowChange(w http.ResponseWriter, r *http.Request, c extensionapi.Caller, ch hire, action, what string) bool {
	if ch.CreatorEdits {
		if user, _ := e.host.Person(c.Org, c.Machine); user == "" || user != ch.Owner {
			extensionapi.WriteError(w, http.StatusForbidden, "forbidden", fmt.Sprintf("%s is %s's hire; only they change it, from a machine they added", ch.Name, firstOf(ch.OwnerName, "someone else")))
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
	if (isSub(in.Provider) || canonicalPeople(in.People) == PeopleOwner) && user == "" {
		extensionapi.WriteError(w, http.StatusForbidden, "forbidden", "sign in to bind a creator")
		return
	}
	in.Name = strings.TrimSpace(in.Name)
	by := maker{admin: true, user: user, name: firstOf(person, c.Machine), by: c.Machine}
	if e.create(w, r, c.Org, in, by, func(draft hire) bool { return e.mayChange(w, r, c, draft, "create", in) }) {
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

// A machine request requires a separate approval before it may use admin resources.
type maker struct {
	user, name, by string
	admin          bool
}

// create makes a hire with in for m, once allowed says whoever asks may. It reports whether
// it did; when not, it has answered the request.
func (e *Ext) create(w http.ResponseWriter, r *http.Request, org string, in Settings, m maker, allowed func(draft hire) bool) bool {
	// A server with no worker runs none: say so before asking for keys it would have no use for.
	if e.off() {
		noWorker(w)
		return false
	}
	in.Name = strings.TrimSpace(in.Name)
	if !validName(in.Name) {
		bad(w, "a hire's name is lowercase letters, digits, and dashes, like ops or sam")
		return false
	}
	if cur, err := e.lookup(org, in.Name); err == nil {
		extensionapi.WriteError(w, http.StatusConflict, "exists", fmt.Sprintf("the org has a hire named %s already (%s); change it with `cdrop hire edit %s`", in.Name, Machine(cur.Name), in.Name))
		return false
	} else if !errors.Is(err, errNoAgent) {
		extensionapi.WriteError(w, http.StatusInternalServerError, "failed", err.Error())
		return false
	}
	draft := &hire{Name: in.Name, Session: newSession(), Owner: m.user, OwnerName: m.name, By: m.by, At: time.Now().UTC()}
	// A fixed subscription can only be controlled by its payer. No grant
	// makes the hire speak as its creator or inherit their start rights.
	usesAdminResources := in.SenderPlan || (in.Front != nil && *in.Front) || in.E2BSaved ||
		(!isSub(in.Provider) && (in.KeySaved || strings.TrimSpace(in.Key) == ""))
	draft.CreatorEdits = m.user != "" && (!m.admin || !usesAdminResources)
	draft.MemberConsole = in.SenderPlan
	draft.PrivateHistory = m.user != "" && !in.SenderPlan
	draft.OrgKeys = m.admin && !draft.CreatorEdits
	draft.Machines = []string{}
	if isSub(in.Provider) && !draft.CreatorEdits {
		bad(w, "a subscription requires payer control")
		return false
	}
	if !e.computer(w, org, draft, in, true) {
		return false
	}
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
	model, sealed, from, ok := e.model(w, r, org, in, *draft, m.user, true)
	if !ok {
		return false
	}
	draft.KeySealed, draft.ModelFrom = sealed, from
	if sealed != "" || from != "" {
		draft.Model = model
	}
	if isSub(model.Provider) && model.Credential != "" {
		draft.PersonalPlanAt = in.PlanAt.UTC()
	}
	err := e.change(org, func(st *orgState) error {
		if st.named(in.Name) != nil {
			return errTaken
		}

		if !in.PlanAt.IsZero() && isSub(model.Provider) && !planUnchanged(st, from, model, in.PlanAt) {
			return errCredentialChanged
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
		return credsChanged(w, err)
	}
	e.forget(org)
	e.host.Connection(r, org, m.by, "Hire "+in.Name, model.Provider+" "+model.Model, true)
	e.host.Log().Info("hire made", "org", org, "agent", in.Name, "by", m.by)
	e.wake()
	e.waitRunning(r.Context(), org, in.Name, 5*time.Second)
	return true
}

// addApps gives a new agent an app of its own at each source where the org can make one: people give it a
// channel by inviting the app there. One that fails leaves the agent made all the same, and its Messaging tab
// offers to make it.
func (e *Ext) addApps(ctx context.Context, org, by string, c hire) []StatusApp {
	if c.ModelFrom == senderPlan {
		return nil
	}
	agent, name := c.id(org), c.Name
	var pending []StatusApp
	for _, s := range e.host.Sources(ctx, org, agent) {
		if !s.Ready || len(s.Apps) > 0 {
			continue
		}
		app, err := e.host.AddApp(ctx, s.Kind, org, by, agent, name)
		if err != nil {
			e.host.Log().Warn("hire: its app was not made", "org", org, "agent", name, "source", s.Kind, "err", err)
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
		extensionapi.WriteError(w, http.StatusNotFound, "not_found", fmt.Sprintf("the org has no hire named %s (`cdrop hire list`)", in.Name))
		return
	} else if err != nil {
		extensionapi.WriteError(w, http.StatusInternalServerError, "failed", err.Error())
		return
	}
	who, _ := e.host.Person(c.Org, c.Machine)
	if e.edit(w, r, c.Org, cur, in, who, func() bool { return e.mayChange(w, r, c, cur, "edit", in) }) {
		e.answer(w, c.Org, cur.Name)
	}
}

// edit changes cur, one of the org's hires, by in, once allowed says whoever asks may. who is the
// person asking, whose saved credentials it may be put on. It reports whether it did; when not, it has answered
// the request.
func (e *Ext) edit(w http.ResponseWriter, r *http.Request, org string, cur hire, in Settings, who string, allowed func() bool) bool {
	draft := cur
	draft.Machines, draft.Channels = slices.Clone(cur.Machines), slices.Clone(cur.Channels)
	if !e.computer(w, org, &draft, in, false) {
		return false
	}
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
	model, sealed, from, ok := e.model(w, r, org, in, cur, who, false)
	if !ok {
		return false
	}
	// The key it had, sealed again for the model it names, is the one it has: it is kept as it was, so that
	// nothing reads it as a new key.
	if sealed != cur.KeySealed && sealed != "" && cur.KeySealed != "" && strings.TrimSpace(in.Key) == "" {
		was, err1 := e.host.Unseal(cur.KeySealed)
		now, err2 := e.host.Unseal(sealed)
		if err1 == nil && err2 == nil && was == now {
			sealed = cur.KeySealed
		}
	}
	// The same E2B key given again seals differently each time, and is no move to another account.
	if draft.E2BSealed != cur.E2BSealed && cur.E2BSealed != "" && draft.E2BSealed != "" {
		was, err1 := e.host.Unseal(cur.E2BSealed)
		now, err2 := e.host.Unseal(draft.E2BSealed)
		if err1 == nil && err2 == nil && was == now {
			draft.E2BSealed = cur.E2BSealed
		}
	}
	// Its computer moves when the key it is on is another one, wherever each is kept: its own, a saved one, or
	// the server's.
	moved := draft.E2BSealed != cur.E2BSealed || draft.E2BFrom != cur.E2BFrom
	if moved {
		was, err1 := e.e2bKey(org, cur)
		now, err2 := e.e2bKey(org, draft)
		// A key that could not be read may be the same one: the computer is not thrown away for it.
		for _, err := range []error{err1, err2} {
			if errors.Is(err, errUnread) {
				extensionapi.WriteError(w, http.StatusInternalServerError, "failed", err.Error())
				return false
			}
		}
		moved = !(err1 == nil && err2 == nil && was == now)
	}
	tools := e.catalog(r.Context(), org)
	in.Allow, in.Deny = tools.expandTools(in.Allow), tools.expandTools(in.Deny)
	defDenied := cur.defaultDeniedTools(tools)
	// A computer taken away, or moved to another E2B account, is thrown away.
	drop := false
	switch {
	case in.sharedPayer != "":
		draft.SharedPlanAt, draft.PersonalPlanAt = in.PlanAt.UTC(), time.Time{}
	case isSub(model.Provider) && model.Credential != "" && !in.PlanAt.IsZero():
		draft.PersonalPlanAt, draft.SharedPlanAt = in.PlanAt.UTC(), time.Time{}
	case !isSub(model.Provider) || model.Credential == "" && !in.PlanAt.IsZero():
		draft.SharedPlanAt, draft.PersonalPlanAt = time.Time{}, time.Time{}
	}
	errBusy := errors.New("Wait for outstanding messages to finish before switching subscriptions.")
	errChanged := errors.New("billing or grants changed during validation")
	err := e.change(org, func(st *orgState) error {
		ch := st.Agents[cur.Name]
		if ch == nil || ch.Session != cur.Session {
			return errRemade // what was changed is gone
		}
		// A provider check can take minutes. Do not restore a disconnected
		// payer, or overwrite a newer machine revocation with a stale list.
		if ch.thinking() != cur.thinking() || ch.E2BFrom != cur.E2BFrom || ch.E2BSealed != cur.E2BSealed || ch.Sandbox != cur.Sandbox ||
			(in.Machines != nil && !slices.Equal(ch.Machines, cur.Machines)) {
			return errChanged
		}
		at := in.PlanAt
		if at.IsZero() && model.Credential != "" && isSub(model.Provider) && (in.Model != (Model{}) || in.KeySaved) {
			at = draft.PersonalPlanAt
			if at.IsZero() {
				at = draft.SharedPlanAt
			}
		}
		if !at.IsZero() && isSub(model.Provider) && !planUnchanged(st, from, model, at) {
			return errChanged
		}
		if (isSub(ch.Provider) || isSub(model.Provider)) &&
			ch.thinking() != (thinking{model, sealed, from, draft.SharedPlanAt, draft.PersonalPlanAt}) &&
			(len(ch.Pending) != 0 || ch.Turn != "" || ch.Unsettled != "") {
			return errBusy
		}
		if in.Front != nil && *in.Front {
			for _, other := range st.Agents {
				other.Front = false
			}
		}
		// What its server keeps as it runs, and its apps' keys, are the row's now, not the copy's from before
		// the checks above.
		pending, convos, failed, host := ch.Pending, ch.Convos, ch.Failed, ch.Host
		turn, keys, done := ch.Turn, ch.APIKeys, ch.APIDone
		drop = ch.Sandbox && (!draft.Sandbox || moved)
		// A model check may have raced a revocation. Never reinstate stale grants.
		if in.Machines == nil {
			draft.Machines = ch.Machines
		}
		if in.People == "" {
			draft.People = ch.People
		}
		if in.Front == nil {
			draft.Front = ch.Front
		}
		if in.Channels == nil {
			draft.Channels, draft.ChannelNames = ch.Channels, ch.ChannelNames
		}
		if in.Repos == nil {
			draft.Repos = ch.Repos
		}
		applyToolChanges(ch, in, defDenied)
		draft.Denied, draft.EnabledWrites = ch.Denied, ch.EnabledWrites
		draft.MachineAccess = ch.MachineAccess
		draft.Names = ch.Names // A rename may have committed during the model checks.
		draft.Unsettled, draft.UnsettledScope = ch.Unsettled, ch.UnsettledScope
		draft.Scopes, draft.ScopedWorker = ch.Scopes, ch.ScopedWorker
		draft.ScopeGeneration, draft.Archived = ch.ScopeGeneration, ch.Archived
		draft.PaidHistory = ch.PaidHistory
		*ch = draft
		ch.Pending, ch.Convos, ch.Failed, ch.Host = pending, convos, failed, host
		ch.Turn, ch.APIKeys, ch.APIDone = turn, keys, done
		ch.KeySealed, ch.ModelFrom = sealed, from
		ch.Model = Model{}
		if sealed != "" || from != "" || untaken(model.Provider) {
			ch.Model = model
		}
		// Why its model failed is said of the model it had: another, or a key given for it, which was tried
		// before it was kept, has not failed yet. Its next message says how that one fares. The key it had,
		// sealed again for the model it names, is no new key.
		if ch.thinking() != cur.thinking() || strings.TrimSpace(in.Key) != "" {
			ch.Failed = ""
		}
		return nil
	})
	if err == nil && in.Repos != nil {
		e.host.ForgetRepoAgent(org, cur.workerKey())
	}
	if err == nil && drop {
		e.throwAway(org, cur)
	}
	if errors.Is(err, errBusy) {
		extensionapi.WriteError(w, http.StatusConflict, "busy", errBusy.Error())
		return false
	}
	if errors.Is(err, errChanged) {
		extensionapi.WriteError(w, http.StatusConflict, "conflict", "The hire's settings changed. Reload before editing again.")
		return false
	}
	if errors.Is(err, errRemade) {
		extensionapi.WriteError(w, http.StatusConflict, "conflict", cur.Name+" was removed and made again while it was being changed; change the new one")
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
		extensionapi.WriteError(w, http.StatusNotFound, "not_found", fmt.Sprintf("the org has no hire named %s", in.Name))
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
	e.host.Connection(r, c.Org, c.Machine, "Hire "+in.Name, "", false)
	extensionapi.WriteJSON(w, http.StatusOK, removedAnswer(cur.Name, apps))
}

// removedAnswer says a hire was removed and, when an app of its would not go, which is left: it
// is removed all the same.
func removedAnswer(name string, apps error) map[string]string {
	out := map[string]string{"removed": name}
	if apps != nil {
		out["apps"] = oneLine(apps.Error(), 200)
	}
	return out
}

// answer writes a hire's status.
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
