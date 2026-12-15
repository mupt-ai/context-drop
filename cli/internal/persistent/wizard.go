package persistent

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"contextdrop.dev/context-drop/internal/clikit"
	"contextdrop.dev/context-drop/internal/pool"
)

// The pages `cdrop agent create` and `cdrop agent edit` ask with when a person runs them at a terminal and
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

// askModel asks which model a persistent agent thinks with, and for the key it takes. It returns the model
// and key to send: both empty for the server's own model, or to keep what the agent has. was is the
// agent being changed, nil for a new one. saved, where not empty, is what a new one takes from saved
// credentials, and is the first choice.
func askModel(w clikit.Wizard, serverModel bool, saved string, was *Status) (model Model, key, summary string, err error) {
	const (
		keep = iota
		server
		savedOne
		endpoint
		provider
	)
	type entry struct {
		label string
		kind  int
		p     providerChoice
	}
	var entries []entry
	switch {
	case was != nil:
		entries = append(entries, entry{label: "Keep " + was.Model.Model, kind: keep})
	case saved != "":
		// What was saved comes before the server's model for an agent given nothing.
		entries = append(entries, entry{label: "Saved: " + saved, kind: savedOne})
	case serverModel:
		entries = append(entries, entry{label: "This server's model  (nothing to set up)", kind: server})
	}
	for _, p := range providerChoices {
		entries = append(entries, entry{label: p.name, kind: provider, p: p})
	}
	entries = append(entries, entry{label: "Another endpoint  (anything that speaks OpenAI's API)", kind: endpoint})
	labels := make([]string, len(entries))
	for i, e := range entries {
		labels[i] = e.label
	}
	i, err := w.Choose("Which Model?", "Pick whose model it thinks with. You bring the key; the server tries it, then keeps it sealed.", labels, 0)
	if err != nil {
		return Model{}, "", "", err
	}
	switch e := entries[i]; e.kind {
	case keep:
		return Model{}, "", "", nil
	case savedOne:
		return Model{}, "", saved, nil
	case server:
		return Model{}, "", "this server's", nil
	case endpoint:
		base, err := w.Ask("Endpoint", "The base URL of the API, like https://llm.example.com/v1.", "", func(v string) error {
			if u, err := url.Parse(strings.TrimSpace(v)); err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
				return errors.New("a URL that starts with https:// is needed")
			}
			return nil
		})
		if err != nil {
			return Model{}, "", "", err
		}
		id, err := w.Ask("Model Name", "The model's name, as that endpoint takes it.", "", given("a model"))
		if err != nil {
			return Model{}, "", "", err
		}
		key, err := w.Secret("API Key", "The key that endpoint takes.", given("a key"))
		host := strings.TrimSpace(base)
		if u, perr := url.Parse(host); perr == nil && u.Host != "" {
			host = u.Host
		}
		return Model{Provider: custom, Model: strings.TrimSpace(id), BaseURL: strings.TrimSpace(base)}, strings.TrimSpace(key), strings.TrimSpace(id) + " at " + host, err
	default:
		p := e.p
		if p.id == dari {
			return askRouter(w, was)
		}
		id, name := "", ""
		if len(p.models) > 0 {
			names := make([]string, 0, len(p.models)+1)
			for _, m := range p.models {
				names = append(names, m.name)
			}
			names = append(names, "Another model")
			if i, err = w.Choose("Which "+p.name+" Model?", "", names, 0); err != nil {
				return Model{}, "", "", err
			}
			if i < len(p.models) {
				// As it is known, without its price.
				id, name = p.models[i].id, p.models[i].short()
			}
		}
		if id == "" {
			if id, err = w.Ask(p.name+" Model", "The model's ID, as "+p.name+" names it.", "", given("a model")); err != nil {
				return Model{}, "", "", err
			}
			name = strings.TrimSpace(id)
		}
		model := Model{Provider: p.id, Model: strings.TrimSpace(id)}
		summary := name + " (" + p.name + ")"
		// Another model from the same provider runs on the key the agent has.
		if was != nil && was.OwnKey && was.Model.Provider == p.id {
			if i, err = w.Choose("Which Key?", "", []string{"The key it has", "A new key"}, 0); err != nil || i == 0 {
				return model, "", summary, err
			}
		}
		key, err := w.Secret(p.name+" API Key", "The server tries it with this model, then keeps it sealed.", given("a key"))
		return model, strings.TrimSpace(key), summary, err
	}
}

// askRouter asks which Dari router an agent thinks with, by its endpoint, and for the key to it. A router
// picks the model itself, so no model is asked for.
func askRouter(w clikit.Wizard, was *Status) (Model, string, string, error) {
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
		return Model{}, "", "", err
	}
	model, summary := Model{Provider: dari, Model: dariRouter, BaseURL: strings.TrimSpace(base)}, "your default Dari router"
	if model.BaseURL != "" {
		summary = "the Dari router at " + model.BaseURL
	}
	if was != nil && was.OwnKey && was.Model.Provider == dari {
		if i, err = w.Choose("Which Key?", "", []string{"The key it has", "A new key"}, 0); err != nil || i == 0 {
			return model, "", summary, err
		}
	}
	key, err := w.Secret("Dari API Key", "A Routing key, from API Keys in the dashboard. The server tries it, then keeps it sealed.", given("a key"))
	return model, strings.TrimSpace(key), summary, err
}

// settled says in the checklist what some pages came to, in place of their own lines: a few words under a
// label, where each page would leave its question and its answer.
func settled(w clikit.Wizard, label, value string, pages ...string) {
	w.Forget(pages...)
	w.Done(label, value)
}

// reaches says the machines an agent was given, as a person would.
func reaches(machines []string) string {
	switch {
	case len(machines) == 1 && machines[0] == All:
		return "every machine"
	case len(machines) == 1 && machines[0] == "mine":
		return "your machines"
	}
	return strings.Join(machines, ", ")
}

// askMachines asks which machines' agents it reads and messages.
func askMachines(ctx context.Context, w clikit.Wizard, c pool.Client, personal bool) ([]string, error) {
	// Only a personal agent has machines of its own; the org's is given every machine, or named ones.
	options, answers, def := []string{"Every machine in the org"}, [][]string{{All}}, 0
	if personal {
		options, answers, def = append(options, "Only my machines"), append(answers, []string{"mine"}), 1
	}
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
	needsE2B = "Every persistent agent has a computer of its own: a Linux sandbox on E2B, where it runs commands and keeps files between messages. This server has no E2B account, so it runs in yours. Keys are made at e2b.dev."
	movesE2B = "The key of the E2B account its computer runs in. Keys are made at e2b.dev."
)

// askE2B asks for the E2B key its computer runs with. Every persistent agent has a computer, so there is no
// asking whether.
func askE2B(w clikit.Wizard, desc string) (string, error) {
	key, err := w.Secret("E2B API Key", desc, given("a key"))
	return strings.TrimSpace(key), err
}

// needsComputer reports whether making or changing the agent failed for want of an E2B key.
func needsComputer(err error) bool {
	var perr *pool.Error
	return errors.As(err, &perr) && perr.Code == "e2b_required"
}

// openLink opens a browser URL; tests replace it so nothing opens a real browser.
var openLink = clikit.OpenBrowser

func approval(say func(...string)) func(string, pool.Approval) {
	return func(_ string, a pool.Approval) {
		say("An owner has to approve this. The page is open in your browser, or open it yourself:", "  "+a.URL, "It shows the code "+a.Code+".")
		_ = openLink(a.URL)
	}
}

// send makes or changes the agent under a spinner. A change that waits for an owner says where they
// approve it, on the page, in place of printing over it.
func send(w clikit.Wizard, c pool.Client, title, path string, in Settings) (Status, error) {
	var st Status
	err := w.Work(title, func(ctx context.Context, say func(...string)) error {
		c.AskOwner = approval(say)
		return c.Post(ctx, path, in, &st)
	})
	if errors.Is(err, clikit.ErrAborted) {
		err = errLeft
	}
	return st, err
}

// errLeft is a person leaving while the server worked. What they asked for may have been done.
var errLeft = errors.New("you left before the server answered; `cdrop agent list` shows what it did")

// modelPages asks for a model, and asks again over the answers it left the first time: a second model's
// pages take the first one's out of the checklist, which would otherwise name a provider and a key that
// were not used.
type modelPages struct {
	w           clikit.Wizard
	serverModel bool
	// saved is what a new agent takes from saved credentials, where there is any.
	saved string
	was   *Status
}

func (m *modelPages) ask() (Model, string, error) {
	rec := &recorder{Wizard: m.w}
	model, key, summary, err := askModel(rec, m.serverModel, m.saved, m.was)
	// The checklist says the model that was settled on, not the pages that got there or the key.
	m.w.Forget(rec.titles...)
	if err == nil && summary != "" {
		m.w.Done("Model", summary)
	}
	return model, key, err
}

// recorder is a wizard that remembers the titles of what it asked.
type recorder struct {
	clikit.Wizard
	titles []string
}

func (r *recorder) Choose(title, desc string, options []string, def int) (int, error) {
	r.titles = append(r.titles, title)
	return r.Wizard.Choose(title, desc, options, def)
}

func (r *recorder) Ask(title, desc, def string, validate func(string) error) (string, error) {
	r.titles = append(r.titles, title)
	return r.Wizard.Ask(title, desc, def, validate)
}

func (r *recorder) Secret(title, desc string, validate func(string) error) (string, error) {
	r.titles = append(r.titles, title)
	return r.Wizard.Secret(title, desc, validate)
}

// why is an error as a person reads it. A provider's refusal comes wrapped in the JSON it was sent as;
// the sentence inside is what went wrong.
func why(err error) string {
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
func wizardFor(env clikit.CLI, cmd *cobra.Command) clikit.Wizard {
	if env.Wizard == nil {
		return nil
	}
	return env.Wizard(cmd, "A persistent agent")
}

// sendAsking sends in, and asks for what the server says is missing or wrong before sending again: an E2B
// key for its computer, a model where the server has none, or another model where the one picked was
// refused. send is what sends it.
func sendAsking(w clikit.Wizard, in Settings, model *modelPages, send func(Settings) (Status, error)) (Status, error) {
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
				if i, cerr := w.Choose(refused, why(err), []string{"Try another", "Cancel"}, 0); cerr != nil || i == 1 {
					return st, clikit.ErrAborted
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
			if i, cerr := w.Choose(failed, why(err), []string{"Choose another", "Cancel"}, 0); cerr != nil || i == 1 {
				return st, clikit.ErrAborted
			}
			w.Forget(failed)
		}
		if in.Model, in.Key, err = model.ask(); err != nil {
			return st, err
		}
	}
}

// createWizard asks for everything a new persistent agent needs that was not said and makes it.
// in holds the settings the command's flags gave.
func createWizard(cmd *cobra.Command, env clikit.CLI, w clikit.Wizard, c pool.Client, in Settings, askPersonal, startHere, noOpen bool) (Status, error) {
	// starts is set where the person, on its page or by --start-here, lets it start agents on this machine.
	// starts are the folders it may start agents in on this machine, where the person, on its pages or
	// by --start-here, lets it.
	h, starts := hereOf(cmd.Context(), env, c), []string(nil)
	st, err := makeWithWizard(cmd, w, c, in, askPersonal, func(in Settings) error {
		var err error
		switch {
		case startHere:
			// Said by flag, for the folder this is run in: it holds for an agent that reaches this machine.
			if !h.reaches(in.Machines, h.maker(in.Personal)) {
				w.Done("Starts", "no agents on "+c.Machine+", which it was not given")
				return nil
			}
			if starts, err = folders([]string{"."}); err == nil {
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
	w.Note(fmt.Sprintf("\n%s is running as %s.\nSee what it was given with `cdrop agent list`.", st.Name, st.Agent))
	for _, a := range st.Apps {
		if a.InstallURL == "" {
			continue
		}
		where := firstOf(a.Title, a.Kind)
		if !noOpen && openLink(a.InstallURL) == nil {
			w.Note(fmt.Sprintf("\nApprove %s on %s (opened in your browser):\n  %s", a.Name, where, a.InstallURL))
		} else {
			w.Note(fmt.Sprintf("\nApprove %s on %s:\n  %s", a.Name, where, a.InstallURL))
		}
	}
	if starts != nil {
		// The agent is made first: a machine lets in only one there is.
		if _, err := h.let(st, starts); err != nil {
			w.Note(fmt.Sprintf("\n%s does not let it start agents yet: %v\nLet it with:\n  cdrop agent start-here %s", c.Machine, err, st.Name))
		}
	}
	return st, nil
}

// makeWithWizard asks for what in lacks and makes the agent. more, where not nil, asks whatever else
// the command wants to know once the agent's name and machines are settled, before it is made.
func makeWithWizard(cmd *cobra.Command, w clikit.Wizard, c pool.Client, in Settings, askPersonal bool, more func(Settings) error) (Status, error) {
	ctx := cmd.Context()
	var l List
	if err := c.Post(ctx, "agents/list", struct{}{}, &l); err != nil {
		return Status{}, err
	}
	var err error
	if in.Name == "" {
		def := ""
		if len(l.Agents) == 0 {
			def = "ops"
		}
		if in.Name, err = w.Ask("Name It", "A short name, like ops. People see it in `cdrop list` and the console.", def, func(v string) error {
			v = strings.TrimSpace(v)
			if !persistentName.MatchString(v) {
				return errors.New("lowercase letters, digits, and dashes, starting with a letter or digit")
			}
			for _, a := range l.Agents {
				if a.Name == v {
					return fmt.Errorf("there is already one named %s", v)
				}
			}
			return nil
		}); err != nil {
			return Status{}, err
		}
		in.Name = strings.TrimSpace(in.Name)
		settled(w, "Name", in.Name, "Name It")
	}
	if askPersonal {
		i, err := w.Choose("Who Is It For?", "", []string{
			"The org: anyone in it may message it",
			"Just me: it hears from me and messages only me",
		}, 0)
		if err != nil {
			return Status{}, err
		}
		in.Personal = i == 1
		settled(w, "For", map[bool]string{false: "the org", true: "you"}[in.Personal], "Who Is It For?")
	}
	// What is saved serves a new agent with nothing asked: the model page offers it first, and its computer
	// is on the saved E2B key.
	has := saved(cmd, c)
	savedModel, savedComputer := savedFor(has, in.Personal)
	flagKey, flagE2B := in.Key, in.E2BKey
	model := &modelPages{w: w, serverModel: l.ServerModel, saved: savedModel}
	if in.Key == "" && !in.KeySaved && in.Model == (Model{}) {
		if in.Model, in.Key, err = model.ask(); err != nil {
			return Status{}, err
		}
	}
	if in.Machines == nil {
		if in.Machines, err = askMachines(ctx, w, c, in.Personal); err != nil {
			return Status{}, err
		}
		settled(w, "Reaches", reaches(in.Machines), "Which Agents Can It Reach?", "Which Machines?")
	}
	if more != nil {
		if err := more(in); err != nil {
			return Status{}, err
		}
	}
	switch {
	case in.E2BKey != "":
	case savedComputer != "" || in.E2BSaved:
		w.Done("Computer", firstOf(savedComputer, "an E2B sandbox, on the saved E2B key"))
	case !l.ServerSandbox:
		if in.E2BKey, err = askE2B(w, needsE2B); err != nil {
			return Status{}, err
		}
		settled(w, "Computer", "an E2B sandbox, in your E2B account", "E2B API Key")
	default:
		w.Done("Computer", "an E2B sandbox, in this server's account")
	}
	asked := time.Now()
	// A key typed here is saved as its person's where they say so, and the agent made on the saved one: the
	// next agent then asks for nothing. They are asked once, with the first key there is to save.
	const saveTitle = "Save Your Keys?"
	save := -1
	st, err := sendAsking(w, in, model, func(in Settings) (Status, error) {
		keys := SaveCredentials{Model: in.Model}
		if in.Key != flagKey {
			keys.Key = in.Key
		}
		if in.E2BKey != flagE2B {
			keys.E2BKey = in.E2BKey
		}
		if has.Mine != nil && (keys.Key != "" || keys.E2BKey != "") {
			if save < 0 {
				picked, err := w.Choose(saveTitle, "", []string{"Save them as mine: the next agent I make asks for nothing", "Only for " + in.Name}, 0)
				if err != nil {
					return Status{}, err
				}
				save = picked
				settled(w, "Keys", map[int]string{0: "saved as yours", 1: "only for " + in.Name}[save], saveTitle)
			}
			if save == 0 {
				if err := w.Work("Saving Your Keys", func(ctx context.Context, _ func(...string)) error {
					return c.Post(ctx, "agents/credentials/set", keys, nil)
				}); err != nil {
					return Status{}, err
				}
				if keys.Key != "" {
					in.Key = ""
				}
				if keys.E2BKey != "" {
					in.E2BKey = ""
				}
			}
		}
		return send(w, c, "Making "+in.Name, "agents/create", in)
	})
	if errors.Is(err, errLeft) {
		// The server saves the agent before it answers: one of the name that this machine made just now
		// was made by this. Another machine's, made meanwhile under the name, is not.
		var now List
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

// editWizard asks what to change about a persistent agent, and changes it.
func editWizard(cmd *cobra.Command, w clikit.Wizard, c pool.Client, name string) (Status, error) {
	ctx := cmd.Context()
	var l List
	if err := c.Post(ctx, "agents/list", struct{}{}, &l); err != nil {
		return Status{}, err
	}
	var was *Status
	for i := range l.Agents {
		if l.Agents[i].Name == name {
			was = &l.Agents[i]
		}
	}
	if was == nil {
		return Status{}, fmt.Errorf("the org has no persistent agent named %s; `cdrop agent list` shows the ones it has", name)
	}
	in := Settings{Name: name}
	model := &modelPages{w: w, serverModel: l.ServerModel, was: was}
	i, err := w.Choose("Change What About "+name+"?", "It starts again with the change before its next message.",
		[]string{"Its model  (now " + was.Model.Model + ")", "The machines it reaches", "The E2B key its computer runs with"}, 0)
	if err != nil {
		return Status{}, err
	}
	switch i {
	case 0:
		if in.Model, in.Key, err = model.ask(); err != nil {
			return Status{}, err
		}
		if in.Key == "" && in.Model == (Model{}) {
			return *was, nil // kept
		}
	case 1:
		if in.Machines, err = askMachines(ctx, w, c, was.Personal); err != nil {
			return Status{}, err
		}
	case 2:
		// Another account is another computer: the one it has does not move.
		if was.Sandbox {
			i, err := w.Choose("Move Its Computer?", "With another key its computer is made anew in that E2B account. The one it has now is thrown away, with every file on it.",
				[]string{"Keep the computer it has", "Throw it away and use another key"}, 0)
			if err != nil {
				return Status{}, err
			}
			if i == 0 {
				return *was, nil
			}
		}
		if in.E2BKey, err = askE2B(w, movesE2B); err != nil {
			return Status{}, err
		}
	}
	return sendAsking(w, in, model, func(in Settings) (Status, error) { return send(w, c, "Changing "+name, "agents/edit", in) })
}
