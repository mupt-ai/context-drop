package cli

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"contextdrop.dev/context-drop/core/hireapi"
	"contextdrop.dev/context-drop/core/pool"
)

// The pages `cdrop hire create` and `cdrop hire edit` ask with when a person runs them at a terminal and
// leaves the rest unsaid: a name, whom it is for, its model, the machines it reaches, and an E2B key for its
// computer where the server has no account.
// Each is a list to choose from, so nobody needs to know a flag or a model's ID. Flags still say all of it
// for a script, and a command given flags asks nothing.

func given(what string) func(string) error {
	return func(v string) error {
		if strings.TrimSpace(v) == "" {
			return errors.New(what + " is needed")
		}
		return nil
	}
}

// askModel asks which model a hire thinks with, and for the key it takes. It returns the model
// and key to send: both empty for the server's own model, or to keep what the agent has. was is the
// agent being changed, nil for a new one. saved, where not empty, is what a new one takes from saved
// credentials, and is the first choice.
func (m *modelPages) askModel(w wizardPages) (model hireapi.Model, key, summary string, err error) {
	serverModel, saved, keys, was, plans, connect := m.serverModel, m.saved, m.keys, m.was, m.plans, m.connect
	m.useSaved = false
	const (
		keep = iota
		server
		savedOne
		subscription
		endpoint
		provider
	)
	type entry struct {
		label  string
		kind   int
		p      hireapi.ProviderChoice
		orgKey bool
		base   string
	}
	var entries []entry
	switch {
	case was != nil:
		entries = append(entries, entry{label: "Keep " + was.Model.Model, kind: keep})
	case saved != "" && len(keys) == 0:
		// What was saved comes before the server's model for an agent given nothing.
		entries = append(entries, entry{label: "Saved: " + saved, kind: savedOne})
	case serverModel && saved == "":
		entries = append(entries, entry{label: "This server's model  (nothing to set up)", kind: server})
	}
	for _, key := range keys {
		if key.Kind == hireapi.KindE2B || key.Subscription {
			continue
		}
		p := hireapi.ProviderChoice{ID: key.Kind, Name: key.Kind}
		for _, candidate := range hireapi.ProviderChoices {
			if candidate.ID == key.Kind {
				p = candidate
				break
			}
		}
		if key.Kind == hireapi.Custom {
			p.Name = key.BaseURL
		}
		entries = append(entries, entry{label: "Saved: " + p.Name + " (org key)", kind: provider, p: p, orgKey: true, base: key.BaseURL})
	}
	if len(plans) > 0 {
		// A plan the person pays for comes before every provider they would bring a key from.
		names := make([]string, len(plans))
		for i, p := range plans {
			names[i] = p.kind.Name
		}
		entries = append(entries, entry{label: "Subscription  (" + strings.Join(names, ", ") + ")", kind: subscription})
	}
	for _, p := range hireapi.ProviderChoices {
		// A Dari router is given by its key (--key): it is one of the pages only for an agent that is on one.
		if p.ID != hireapi.Dari || (was != nil && was.Model.Provider == hireapi.Dari) {
			entries = append(entries, entry{label: p.Name, kind: provider, p: p})
		}
	}
	entries = append(entries, entry{label: "Another endpoint  (anything that speaks OpenAI's API)", kind: endpoint})
	labels := make([]string, len(entries))
	for i, e := range entries {
		labels[i] = e.label
	}
	i, err := w.Choose("Which Model?", "Choosing a subscription lets this hire use your plan for every request it accepts. The server tests and seals any API key you provide.", labels, 0)
	if err != nil {
		return hireapi.Model{}, "", "", err
	}
	switch e := entries[i]; e.kind {
	case keep:
		return hireapi.Model{}, "", "", nil
	case savedOne:
		return hireapi.Model{}, "", saved, nil
	case server:
		return hireapi.Model{}, "", "this server's", nil
	case subscription:
		return askPlan(w, plans, connect)
	case endpoint:
		base, err := w.Ask("Endpoint", "The base URL of the API, like https://llm.example.com/v1.", "", func(v string) error {
			if u, err := url.Parse(strings.TrimSpace(v)); err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
				return errors.New("a URL that starts with https:// is needed")
			}
			return nil
		})
		if err != nil {
			return hireapi.Model{}, "", "", err
		}
		id, err := w.Ask("Model Name", "The model's name, as that endpoint takes it.", "", given("a model"))
		if err != nil {
			return hireapi.Model{}, "", "", err
		}
		key, err := w.Secret("API Key", "The key that endpoint takes.", given("a key"))
		host := strings.TrimSpace(base)
		if u, perr := url.Parse(host); perr == nil && u.Host != "" {
			host = u.Host
		}
		return hireapi.Model{Provider: hireapi.Custom, Model: strings.TrimSpace(id), BaseURL: strings.TrimSpace(base)}, strings.TrimSpace(key), strings.TrimSpace(id) + " at " + host, err
	default:
		p := e.p
		m.useSaved = e.orgKey
		if p.ID == hireapi.Dari {
			if e.orgKey {
				return hireapi.Model{Provider: hireapi.Dari, Model: hireapi.DariRouter, BaseURL: e.base}, "", "Dari (org key)", nil
			}
			return askRouter(w, was)
		}
		id, name := "", ""
		if len(p.Models) > 0 {
			names := make([]string, 0, len(p.Models)+1)
			for _, m := range p.Models {
				names = append(names, m.Name)
			}
			names = append(names, "Another model")
			if i, err = w.Choose("Which "+p.Name+" Model?", "", names, 0); err != nil {
				return hireapi.Model{}, "", "", err
			}
			if i < len(p.Models) {
				// As it is known, without its price.
				id, name = p.Models[i].ID, p.Models[i].Short()
			}
		}
		if id == "" {
			if id, err = w.Ask(p.Name+" Model", "The model's ID, as "+p.Name+" names it.", "", given("a model")); err != nil {
				return hireapi.Model{}, "", "", err
			}
			name = strings.TrimSpace(id)
		}
		model := hireapi.Model{Provider: p.ID, Model: strings.TrimSpace(id)}
		summary := name + " (" + p.Name + ")"
		if e.orgKey {
			model.BaseURL = e.base
			return model, "", name + " (" + p.Name + ", org key)", nil
		}
		// Another model from the same provider runs on the key the agent has.
		if was != nil && was.OwnKey && was.Model.Provider == p.ID {
			if i, err = w.Choose("Which Key?", "", []string{"The key it has", "A new key"}, 0); err != nil || i == 0 {
				return model, "", summary, err
			}
		}
		key, err := w.Secret(p.Name+" API Key", "The server tries it with this model, then keeps it sealed.", given("a key"))
		return model, strings.TrimSpace(key), summary, err
	}
}

// planChoice is a kind of subscription the server signs people in to, as the wizard offers it: the models the
// person's own serves, none until they are signed in to it, and usual, the one an agent on it starts with.
type planChoice struct {
	kind    hireapi.SubKind
	account string
	models  []hireapi.SubModel
	usual   string
}

// plansOf are the subscriptions a person can put an agent on, from what the server says is saved: every
// kind it takes, with what theirs serves where they are signed in to one.
func plansOf(c hireapi.Credentials) []planChoice {
	out := make([]planChoice, 0, len(c.Subscriptions))
	for _, k := range c.Subscriptions {
		p := planChoice{kind: k}
		if c.Mine != nil {
			for _, i := range *c.Mine {
				// One whose sign-in ended serves nothing until it is signed in to again.
				if i.Subscription && i.Kind == k.ID && i.Reconnect == "" {
					p.account, p.models, p.usual = i.Account, i.Models, i.Model
				}
			}
		}
		out = append(out, p)
	}
	return out
}

// askPlan asks which subscription an agent thinks with, signs the person in to it where they are not, and
// asks which of its models. It takes no key.
func askPlan(w wizardPages, plans []planChoice, connect func(hireapi.SubKind) ([]hireapi.SubModel, error)) (hireapi.Model, string, string, error) {
	p := plans[0]
	if len(plans) > 1 {
		labels, def := make([]string, len(plans)), -1
		for i, c := range plans {
			labels[i] = c.kind.Name
			if len(c.models) > 0 {
				labels[i] += "  (signed in" + map[bool]string{true: " as " + c.account}[c.account != ""] + ")"
				if def < 0 {
					def = i
				}
			}
		}
		i, err := w.Choose("Which Subscription?", "Your subscription pays for every request the hire accepts.", labels, max(def, 0))
		if err != nil {
			return hireapi.Model{}, "", "", err
		}
		p = plans[i]
	}
	if len(p.models) == 0 {
		models, err := connect(p.kind)
		if err != nil {
			return hireapi.Model{}, "", "", err
		}
		if len(models) == 0 {
			return hireapi.Model{}, "", "", fmt.Errorf("your %s subscription serves no model a hire can think with", p.kind.Name)
		}
		p.models, p.usual = models, models[0].ID
	}
	chosen := p.models[0]
	if len(p.models) > 1 {
		names, def := make([]string, len(p.models)), 0
		for i, m := range p.models {
			names[i] = m.Name
			if m.ID == p.usual {
				def = i
			}
		}
		i, err := w.Choose("Which "+p.kind.Name+" Model?", "", names, def)
		if err != nil {
			return hireapi.Model{}, "", "", err
		}
		chosen = p.models[i]
	}
	return hireapi.Model{Provider: p.kind.ID, Model: chosen.ID}, "", chosen.Name + " (your " + p.kind.Name + " subscription)", nil
}

// signInPage signs the person in to a kind of subscription from the wizard: the link and the code are under
// its spinner until they have approved. It returns what their subscription then serves.
func signInPage(cmd *cobra.Command, w wizardPages, c pool.Client) func(hireapi.SubKind) ([]hireapi.SubModel, error) {
	return func(k hireapi.SubKind) ([]hireapi.SubModel, error) {
		err := w.Work("Signing In to "+k.Name, func(ctx context.Context, say func(...string)) error {
			start, err := startSignIn(ctx, c, k.ID)
			if err != nil {
				return err
			}
			lines := []string{"Open " + start.URL, "Enter the code " + start.Code}
			if openBrowser(start.URL) == nil {
				lines = append(lines, "The page is open in your browser.")
			}
			say(lines...)
			_, err = awaitSignIn(ctx, c, k.ID, start, func(why string) { say(append(slices.Clone(lines), why)...) })
			return err
		})
		if err != nil {
			return nil, err
		}
		for _, p := range plansOf(savedCredentials(cmd, c)) {
			if p.kind.ID == k.ID {
				return p.models, nil
			}
		}
		return nil, nil
	}
}

// askRouter asks which Dari router an agent thinks with, by its endpoint, and for the key to it. A router
// picks the model itself, so no model is asked for.
func askRouter(w wizardPages, was *hireapi.Status) (hireapi.Model, string, string, error) {
	var i int
	base, err := w.Ask("Which Router?", "Its endpoint, from the dashboard or `dari router get`. Leave it empty for your account's default router.", "", func(v string) error {
		if v = strings.TrimSpace(v); v == "" {
			return nil
		}
		if u, err := url.Parse(v); err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
			return errors.New("a URL that starts with https:// is needed, or nothing for the default router")
		}
		return nil
	})
	if err != nil {
		return hireapi.Model{}, "", "", err
	}
	model, summary := hireapi.Model{Provider: hireapi.Dari, Model: hireapi.DariRouter, BaseURL: strings.TrimSpace(base)}, "your default Dari router"
	if model.BaseURL != "" {
		summary = "the Dari router at " + model.BaseURL
	}
	if was != nil && was.OwnKey && was.Model.Provider == hireapi.Dari {
		if i, err = w.Choose("Which Key?", "", []string{"The key it has", "A new key"}, 0); err != nil || i == 0 {
			return model, "", summary, err
		}
	}
	key, err := w.Secret("Dari API Key", "A Routing key, from API Keys in the dashboard. The server tries it, then keeps it sealed.", given("a key"))
	return model, strings.TrimSpace(key), summary, err
}

// settled says in the checklist what some pages came to, in place of their own lines: a few words under a
// label, where each page would leave its question and its answer.
func settled(w wizardPages, label, value string, pages ...string) {
	w.Forget(pages...)
	w.Done(label, value)
}

// reaches says the machines an agent was given, as a person would.
func reaches(machines []string) string {
	switch {
	case len(machines) == 1 && machines[0] == hireapi.All:
		return "every machine"
	case len(machines) == 1 && machines[0] == "mine":
		return "your machines"
	}
	return strings.Join(machines, ", ")
}

// askMachines asks which machines' agents it reads and messages.
func askMachines(ctx context.Context, w wizardPages, c pool.Client) ([]string, error) {
	options, answers, def := []string{"Every machine in the org", "No machines"}, [][]string{{hireapi.All}, {hireapi.None}}, 1
	i, err := w.Choose("Which Agents Can It Reach?", "It reads and messages the coding agents on these machines.", append(options, "Let me choose"), def)
	switch {
	case err != nil:
		return nil, err
	case i < len(answers):
		return answers[i], nil
	}
	machines, err := c.Machines(ctx)
	if err != nil {
		return nil, err
	}
	names := make([]string, len(machines))
	for i, m := range machines {
		names[i] = m.Name
	}
	for {
		on, err := w.Pick("Which Machines?", "tab when done.", names, nil)
		if err != nil {
			return nil, err
		}
		var picked []string
		for i, name := range names {
			if on[i] {
				picked = append(picked, name)
			}
		}
		if len(picked) > 0 {
			return picked, nil
		}
	}
}

// needsE2B is what the E2B key page says to someone making an agent on a server with no E2B account, and
// movesE2B to someone changing the key of an agent that has a computer.
const (
	needsE2B = "Every hire has a computer of its own: a Linux sandbox on E2B, where it runs commands and keeps files between messages. This server has no E2B account, so it runs in yours. Keys are made at e2b.dev."
	movesE2B = "The key of the E2B account its computer runs in. Keys are made at e2b.dev."
)

// askE2B asks for the E2B key its computer runs with. Every hire has a computer, so there is no
// asking whether.
func askE2B(w wizardPages, desc string) (string, error) {
	key, err := w.Secret("E2B API Key", desc, given("a key"))
	return strings.TrimSpace(key), err
}

// needsComputer reports whether making or changing the agent failed for want of an E2B key.
func needsComputer(err error) bool {
	var perr *pool.Error
	return errors.As(err, &perr) && perr.Code == "e2b_required"
}

func approvalOnPage(say func(...string)) func(string, pool.Approval) {
	return func(_ string, a pool.Approval) {
		say("An owner has to approve this. The page is open in your browser, or open it yourself:", "  "+a.URL, "It shows the code "+a.Code+".")
		_ = openBrowser(a.URL)
	}
}

// sendHire makes or changes the agent under a spinner. A change that waits for an owner says where they
// approve it, on the page, in place of printing over it.
func sendHire(w wizardPages, c pool.Client, title, path string, in hireapi.Settings) (hireapi.Status, error) {
	var st hireapi.Status
	err := w.Work(title, func(ctx context.Context, say func(...string)) error {
		c.AskOwner = approvalOnPage(say)
		return c.Post(ctx, path, in, &st)
	})
	if errors.Is(err, errCancelled) {
		err = errLeft
	}
	return st, err
}

// errLeft is a person leaving while the server worked. What they asked for may have been done.
var errLeft = errors.New("you left before the server answered; `cdrop hire list` shows what it did")

// modelPages asks for a model, and asks again over the answers it left the first time: a second model's
// pages take the first one's out of the checklist, which would otherwise name a provider and a key that
// were not used.
type modelPages struct {
	w           wizardPages
	serverModel bool
	// saved is what a new agent takes from saved credentials, where there is any.
	saved    string
	keys     []hireapi.SavedItem
	useSaved bool
	was      *hireapi.Status
	// plans are the subscriptions it can be put on, and connect signs the person in to one of them.
	plans   []planChoice
	connect func(hireapi.SubKind) ([]hireapi.SubModel, error)
}

func (m *modelPages) ask(in *hireapi.Settings) error {
	rec := &recordingPages{wizardPages: m.w}
	model, key, summary, err := m.askModel(rec)
	// The checklist says the model that was settled on, not the pages that got there or the key.
	m.w.Forget(rec.titles...)
	if err == nil && summary != "" {
		m.w.Done("Model", summary)
	}
	in.Model, in.Key, in.KeySaved = model, key, m.useSaved
	return err
}

// recordingPages is a wizard that remembers the titles of what it asked.
type recordingPages struct {
	wizardPages
	titles []string
}

func (r *recordingPages) Choose(title, desc string, options []string, def int) (int, error) {
	r.titles = append(r.titles, title)
	return r.wizardPages.Choose(title, desc, options, def)
}

func (r *recordingPages) Ask(title, desc, def string, validate func(string) error) (string, error) {
	r.titles = append(r.titles, title)
	return r.wizardPages.Ask(title, desc, def, validate)
}

func (r *recordingPages) Secret(title, desc string, validate func(string) error) (string, error) {
	r.titles = append(r.titles, title)
	return r.wizardPages.Secret(title, desc, validate)
}

// whyFailed is an error as a person reads it. A provider's refusal comes wrapped in the JSON it was sent as;
// the sentence inside is what went wrong.
func whyFailed(err error) string {
	msg := err.Error()
	if m := providerMessage.FindStringSubmatch(msg); m != nil {
		if at := strings.Index(msg, "{"); at > 0 {
			return strings.TrimRight(strings.TrimSpace(msg[:at]), ":") + ": " + m[1]
		}
	}
	return msg
}

var providerMessage = regexp.MustCompile(`"message"\s*:\s*"((?:[^"\\]|\\.)*)"`)

// modelFailed reports whether making or changing the agent failed on its model or key: another may do.
func modelFailed(err error) bool {
	var perr *pool.Error
	return errors.As(err, &perr) && (perr.Code == "model" || perr.Code == "key_required")
}

// wizardFor opens the wizard for a command, or returns nil where there is no terminal for one.
func wizardFor(env hireEnv, cmd *cobra.Command) wizardPages {
	if env.wizard == nil {
		return nil
	}
	return env.wizard(cmd, "A hire")
}

// sendAsking sends in, and asks for what the server says is missing or wrong before sending again: an E2B
// key for its computer, a model where the server has none, or another model where the one picked was
// refused. send is what sends it.
func sendAsking(w wizardPages, in hireapi.Settings, model *modelPages, send func(hireapi.Settings) (hireapi.Status, error)) (hireapi.Status, error) {
	const failed = "That Model Did Not Work"
	for {
		st, err := send(in)
		var perr *pool.Error
		errors.As(err, &perr)
		switch {
		case needsComputer(err):
			// A key that was given and refused is said so, before another is asked for.
			if in.E2BKey != "" {
				const refused = "That E2B Key Did Not Work"
				if i, cerr := w.Choose(refused, whyFailed(err), []string{"Try another", "Cancel"}, 0); cerr != nil || i == 1 {
					return st, errCancelled
				}
				w.Forget(refused)
			}
			if in.E2BKey, err = askE2B(w, needsE2B); err != nil {
				return st, err
			}
			settled(w, "Computer", "an E2B sandbox, in your E2B account", "E2B API Key")
			continue
		case !modelFailed(err):
			return st, err
		case perr.Code != "key_required":
			if i, cerr := w.Choose(failed, whyFailed(err), []string{"Choose another", "Cancel"}, 0); cerr != nil || i == 1 {
				return st, errCancelled
			}
			w.Forget(failed)
		}
		if err = model.ask(&in); err != nil {
			return st, err
		}
	}
}

// createWizard asks for everything a new hire needs that was not said and makes it.
// in holds the settings the command's flags gave.
func createWizard(cmd *cobra.Command, env hireEnv, w wizardPages, c pool.Client, in hireapi.Settings, startHere, noOpen bool) (hireapi.Status, error) {
	// starts are the folders it may start agents in on this machine, where the person, on its pages or
	// by --start-here, lets it.
	h, starts := startHereOf(cmd.Context(), env, c), []string(nil)
	st, err := makeWithWizard(cmd, w, c, in, func(in hireapi.Settings) error {
		var err error
		switch {
		case startHere:
			// Said by flag, for the folder this is run in: it holds for an agent that reaches this machine.
			if !h.reaches(in.Machines, "") {
				w.Done("Starts", "no agents on "+c.Machine+", which it was not given")
				return nil
			}
			if starts, err = typedFolders([]string{"."}); err == nil {
				w.Done("Starts", "agents on "+c.Machine+", "+within(starts))
			}
		case h.asks(in):
			starts, err = askStarts(w, in.Name, c.Machine)
		}
		return err
	})
	if err != nil {
		return st, err
	}
	w.Note(fmt.Sprintf("\n%s is running as %s.\nSee what it was given with `cdrop hire list`.", st.Name, st.Agent))
	for _, a := range st.Apps {
		if a.InstallURL == "" {
			continue
		}
		where := cmp.Or(a.Title, a.Kind)
		if !noOpen && openBrowser(a.InstallURL) == nil {
			w.Note(fmt.Sprintf("\nApprove %s on %s (opened in your browser):\n  %s", a.Name, where, a.InstallURL))
		} else {
			w.Note(fmt.Sprintf("\nApprove %s on %s:\n  %s", a.Name, where, a.InstallURL))
		}
	}
	if starts != nil {
		// The agent is made first: a machine lets in only one there is.
		if _, err := h.let(st, starts); err != nil {
			w.Note(fmt.Sprintf("\n%s does not let it start agents yet: %v\nLet it with:\n  cdrop hire start-here %s", c.Machine, err, st.Name))
		}
	}
	return st, nil
}

// makeWithWizard asks for what in lacks and makes the agent. more, where not nil, asks whatever else
// the command wants to know once the agent's name and machines are settled, before it is made.
func makeWithWizard(cmd *cobra.Command, w wizardPages, c pool.Client, in hireapi.Settings, more func(hireapi.Settings) error) (hireapi.Status, error) {
	ctx := cmd.Context()
	var l hireapi.List
	if err := c.Post(ctx, "agents/list", struct{}{}, &l); err != nil {
		return hireapi.Status{}, err
	}
	var err error
	if in.Name == "" {
		def := ""
		if len(l.Agents) == 0 {
			def = "ops"
		}
		if in.Name, err = w.Ask("Name It", "A short name, like ops. People see it in `cdrop list` and the console.", def, func(v string) error {
			v = strings.TrimSpace(v)
			if !hireapi.ValidName(v) {
				return errors.New("lowercase letters, digits, and dashes, starting with a letter or digit")
			}
			for _, a := range l.Agents {
				if a.Name == v {
					return fmt.Errorf("there is already one named %s", v)
				}
			}
			return nil
		}); err != nil {
			return hireapi.Status{}, err
		}
		in.Name = strings.TrimSpace(in.Name)
		settled(w, "Name", in.Name, "Name It")
	}

	// What is saved serves a new agent with nothing asked: the model page offers it first, and its computer
	// is on the saved E2B key.
	has := savedCredentials(cmd, c)
	savedModel, savedComputer := savedFor(has)
	flagKey, flagE2B := in.Key, in.E2BKey
	model := &modelPages{w: w, serverModel: l.ServerModel, saved: savedModel, connect: signInPage(cmd, w, c)}
	model.plans = plansOf(has)
	model.keys = has.Org
	if in.Key == "" && !in.KeySaved && in.Model == (hireapi.Model{}) {
		if err = model.ask(&in); err != nil {
			return hireapi.Status{}, err
		}
	}
	if in.Machines == nil {
		if in.Machines, err = askMachines(ctx, w, c); err != nil {
			return hireapi.Status{}, err
		}
		settled(w, "Reaches", reaches(in.Machines), "Which Agents Can It Reach?", "Which Machines?")
	}
	if hireapi.IsSub(in.Provider) || in.Key != "" {
		savedComputer = ""
	}
	if more != nil {
		if err := more(in); err != nil {
			return hireapi.Status{}, err
		}
	}
	switch {
	case in.E2BKey != "":
	case savedComputer != "" || in.E2BSaved:
		w.Done("Computer", cmp.Or(savedComputer, "an E2B sandbox, on the saved E2B key"))
	case !l.ServerSandbox:
		if in.E2BKey, err = askE2B(w, needsE2B); err != nil {
			return hireapi.Status{}, err
		}
		settled(w, "Computer", "an E2B sandbox, in your E2B account", "E2B API Key")
	default:
		w.Done("Computer", "an E2B sandbox, in this server's account")
	}
	asked := time.Now()
	// Reuse only with explicit consent and the server's owner approval.
	const saveTitle = "Save Keys for the Organization?"
	save := -1
	st, err := sendAsking(w, in, model, func(in hireapi.Settings) (hireapi.Status, error) {
		keys := hireapi.SaveCredentials{Org: true}
		if in.Key != flagKey {
			keys.Key = in.Key
			keys.Provider, keys.BaseURL = in.Provider, in.BaseURL
		}
		if in.E2BKey != flagE2B {
			keys.E2BKey = in.E2BKey
		}
		if !hireapi.IsSub(in.Provider) && has.Org != nil && (keys.Key != "" || keys.E2BKey != "") {
			if save < 0 {
				picked, err := w.Choose(saveTitle, "", []string{"Save them for shared agents (owner approval required)", "Only for " + in.Name}, 1)
				if err != nil {
					return hireapi.Status{}, err
				}
				save = picked
				settled(w, "Keys", map[int]string{0: "saved for the organization", 1: "only for " + in.Name}[save], saveTitle)
			}
			if save == 0 {
				if err := w.Work("Saving Organization Keys", func(ctx context.Context, _ func(...string)) error {
					return c.Post(ctx, "agents/credentials/set", keys, nil)
				}); err != nil {
					return hireapi.Status{}, err
				}
				if keys.Key != "" {
					in.Key = ""
				}
				if keys.E2BKey != "" {
					in.E2BKey = ""
				}
			}
		}
		return sendHire(w, c, "Making "+in.Name, "agents/create", in)
	})
	if errors.Is(err, errLeft) {
		// The server saves the agent before it answers: one of the name that this machine made just now
		// was made by this. Another machine's, made meanwhile under the name, is not.
		var now hireapi.List
		if c.Post(ctx, "agents/list", struct{}{}, &now) == nil {
			for _, a := range now.Agents {
				if a.Name == in.Name && a.By == c.Machine && !a.At.Before(asked.Add(-time.Minute)) {
					return a, nil
				}
			}
		}
	}
	return st, err
}

// editWizard asks what to change about a hire, and changes it.
func editWizard(cmd *cobra.Command, w wizardPages, c pool.Client, name string) (hireapi.Status, error) {
	ctx := cmd.Context()
	var l hireapi.List
	if err := c.Post(ctx, "agents/list", struct{}{}, &l); err != nil {
		return hireapi.Status{}, err
	}
	var was *hireapi.Status
	for i := range l.Agents {
		if l.Agents[i].Name == name {
			was = &l.Agents[i]
		}
	}
	if was == nil {
		return hireapi.Status{}, fmt.Errorf("the org has no hire named %s; `cdrop hire list` shows the ones it has", name)
	}
	in := hireapi.Settings{Name: name}
	model := &modelPages{w: w, serverModel: l.ServerModel, was: was, connect: signInPage(cmd, w, c)}
	if was.CreatorEdits {
		model.plans = plansOf(savedCredentials(cmd, c))
	}
	if was.OrgKeys {
		model.keys = savedCredentials(cmd, c).Org
	}
	i, err := w.Choose("Change What About "+name+"?", "It starts again with the change before its next message.",
		[]string{"Its model  (now " + was.Model.Model + ")", "The machines it reaches", "The E2B key its computer runs with"}, 0)
	if err != nil {
		return hireapi.Status{}, err
	}
	switch i {
	case 0:
		if err = model.ask(&in); err != nil {
			return hireapi.Status{}, err
		}
		if in.Key == "" && in.Model == (hireapi.Model{}) {
			return *was, nil // kept
		}
	case 1:
		if in.Machines, err = askMachines(ctx, w, c); err != nil {
			return hireapi.Status{}, err
		}
	case 2:
		// Another account is another computer: the one it has does not move.
		if was.Sandbox {
			i, err := w.Choose("Move Its Computer?", "With another key its computer is made anew in that E2B account. The one it has now is thrown away, with every file on it.",
				[]string{"Keep the computer it has", "Throw it away and use another key"}, 0)
			if err != nil {
				return hireapi.Status{}, err
			}
			if i == 0 {
				return *was, nil
			}
		}
		if in.E2BKey, err = askE2B(w, movesE2B); err != nil {
			return hireapi.Status{}, err
		}
	}
	return sendAsking(w, in, model, func(in hireapi.Settings) (hireapi.Status, error) {
		return sendHire(w, c, "Changing "+name, "agents/edit", in)
	})
}
