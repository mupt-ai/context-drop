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

	"contextdrop.dev/context-drop/internal/extensions"
	"contextdrop.dev/context-drop/internal/pool"
)

// The pages `cdrop agent create` and `cdrop agent edit` ask with when a person runs them at a terminal and
// leaves the rest unsaid: a name, whom it is for, its model, the machines it reaches, and its computer.
// Each is a list to choose from, so nobody needs to know a flag or a model's ID. Flags still say all of it
// for a script, and a command given flags asks nothing.

// modelChoice is a model as the wizard offers it: a name people know it by, and the ID its provider takes.
type modelChoice struct{ name, id string }

// providerChoice is a provider a person can bring a key from, with the models offered for it. The first is
// the one used when none is named (defaultModels). A provider with none is asked for a model's ID.
type providerChoice struct {
	name, id string
	models   []modelChoice
}

var providerChoices = []providerChoice{
	{"Anthropic", "anthropic", []modelChoice{{"Claude Sonnet 5.5", "claude-sonnet-5-5"}, {"Claude Opus 5.5", "claude-opus-5-5"}, {"Claude Fable 5.2", "claude-fable-5-2"}, {"Claude Haiku 5.5", "claude-haiku-5-5"}}},
	{"OpenAI", "openai", []modelChoice{{"GPT-5.5", "gpt-5.5"}}},
	{"Google", "google", []modelChoice{{"Gemini Flash", "gemini-flash-latest"}, {"Gemini Pro", "gemini-pro-latest"}}},
	{"OpenRouter", "openrouter", nil},
}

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
// agent being changed, nil for a new one.
func askModel(w extensions.Wizard, serverModel bool, was *Status) (Model, string, error) {
	const (
		keep = iota
		server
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
		return Model{}, "", err
	}
	switch e := entries[i]; e.kind {
	case keep, server:
		return Model{}, "", nil
	case endpoint:
		base, err := w.Ask("Endpoint", "The base URL of the API, like https://llm.example.com/v1.", "", func(v string) error {
			if u, err := url.Parse(strings.TrimSpace(v)); err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
				return errors.New("a URL that starts with https:// is needed")
			}
			return nil
		})
		if err != nil {
			return Model{}, "", err
		}
		id, err := w.Ask("Model", "The model's name, as that endpoint takes it.", "", given("a model"))
		if err != nil {
			return Model{}, "", err
		}
		key, err := w.Secret("API Key", "The key that endpoint takes.", given("a key"))
		return Model{Provider: custom, Model: strings.TrimSpace(id), BaseURL: strings.TrimSpace(base)}, strings.TrimSpace(key), err
	default:
		p := e.p
		id := ""
		if len(p.models) > 0 {
			names := make([]string, 0, len(p.models)+1)
			for _, m := range p.models {
				names = append(names, m.name)
			}
			names = append(names, "Another model")
			if i, err = w.Choose("Which "+p.name+" Model?", "", names, 0); err != nil {
				return Model{}, "", err
			}
			if i < len(p.models) {
				id = p.models[i].id
			}
		}
		if id == "" {
			if id, err = w.Ask(p.name+" Model", "The model's ID, as "+p.name+" names it.", "", given("a model")); err != nil {
				return Model{}, "", err
			}
		}
		model := Model{Provider: p.id, Model: strings.TrimSpace(id)}
		// Another model from the same provider runs on the key the agent has.
		if was != nil && was.OwnKey && was.Model.Provider == p.id {
			if i, err = w.Choose("Which Key?", "", []string{"The key it has", "A new key"}, 0); err != nil || i == 0 {
				return model, "", err
			}
		}
		key, err := w.Secret(p.name+" API Key", "The server tries it with this model, then keeps it sealed.", given("a key"))
		return model, strings.TrimSpace(key), err
	}
}

// askMachines asks which machines' agents it reads and messages.
func askMachines(ctx context.Context, w extensions.Wizard, c pool.Client, personal bool) ([]string, error) {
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

// askComputer asks whether it has a computer of its own, and for an E2B key where the server has none.
func askComputer(w extensions.Wizard, serverSandbox bool, was *Status) (*bool, string, error) {
	def := 1
	if serverSandbox || (was != nil && was.Sandbox) {
		def = 0
	}
	i, err := w.Choose("Give It a Computer?", "A Linux sandbox of its own, on E2B, where it runs commands and keeps files between messages.", []string{"Yes", "No"}, def)
	if err != nil {
		return nil, "", err
	}
	yes := i == 0
	key := ""
	if yes && !serverSandbox && (was == nil || !was.OwnE2B) {
		if key, err = w.Secret("E2B API Key", "This server has no E2B account of its own, so its computer runs in yours. Keys are made at e2b.dev.", given("a key")); err != nil {
			return nil, "", err
		}
	}
	return &yes, strings.TrimSpace(key), nil
}

// send makes or changes the agent under a spinner. A change that waits for an owner says where they
// approve it, on the page, in place of printing over it.
func send(w extensions.Wizard, c pool.Client, title, path string, in Settings) (Status, error) {
	var st Status
	err := w.Work(title, func(ctx context.Context, say func(...string)) error {
		c.AskOwner = func(_ string, a pool.Approval) {
			say("An owner has to approve this. The page is open in your browser, or open it yourself:", "  "+a.URL, "It shows the code "+a.Code+".")
			_ = extensions.OpenBrowser(a.URL)
		}
		return c.Post(ctx, path, in, &st)
	})
	if errors.Is(err, extensions.ErrAborted) {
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
	w           extensions.Wizard
	serverModel bool
	was         *Status
	titles      []string
}

func (m *modelPages) ask() (Model, string, error) {
	m.w.Forget(m.titles...)
	rec := &recorder{Wizard: m.w}
	model, key, err := askModel(rec, m.serverModel, m.was)
	m.titles = rec.titles
	return model, key, err
}

// recorder is a wizard that remembers the titles of what it asked.
type recorder struct {
	extensions.Wizard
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
func wizardFor(env extensions.CLI, cmd *cobra.Command) extensions.Wizard {
	if env.Wizard == nil {
		return nil
	}
	return env.Wizard(cmd, "A persistent agent")
}

// sendWithModel sends in, and where the model or its key was refused, asks for another and sends again.
func sendWithModel(w extensions.Wizard, c pool.Client, title, path string, in Settings, model *modelPages) (Status, error) {
	const failed = "That Model Did Not Work"
	for {
		st, err := send(w, c, title, path, in)
		if err == nil || !modelFailed(err) {
			return st, err
		}
		if i, cerr := w.Choose(failed, why(err), []string{"Choose another", "Cancel"}, 0); cerr != nil || i == 1 {
			return st, extensions.ErrAborted
		}
		w.Forget(failed)
		if in.Model, in.Key, err = model.ask(); err != nil {
			return st, err
		}
	}
}

// createWizard asks for everything a new persistent agent needs that was not said, and makes it. name
// and personal are what the command line gave; in holds the settings its flags gave.
func createWizard(cmd *cobra.Command, w extensions.Wizard, c pool.Client, in Settings, askPersonal bool) (Status, error) {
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
		if in.Name, err = w.Ask("Name It", "A short name, like ops. People see it on Slack and in `cdrop list`.", def, func(v string) error {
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
	}
	model := &modelPages{w: w, serverModel: l.ServerModel}
	if in.Key == "" && in.Model == (Model{}) {
		if in.Model, in.Key, err = model.ask(); err != nil {
			return Status{}, err
		}
	}
	if in.Machines == nil {
		if in.Machines, err = askMachines(ctx, w, c, in.Personal); err != nil {
			return Status{}, err
		}
	}
	if in.Sandbox == nil {
		if in.Sandbox, in.E2BKey, err = askComputer(w, l.ServerSandbox, nil); err != nil {
			return Status{}, err
		}
	}
	asked := time.Now()
	st, err := sendWithModel(w, c, "Making "+in.Name, "agents/create", in, model)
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
func editWizard(cmd *cobra.Command, w extensions.Wizard, c pool.Client, name string) (Status, error) {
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
		[]string{"Its model  (now " + was.Model.Model + ")", "The machines it reaches", "Its computer"}, 0)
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
		if in.Sandbox, in.E2BKey, err = askComputer(w, l.ServerSandbox, was); err != nil {
			return Status{}, err
		}
	}
	return sendWithModel(w, c, "Changing "+name, "agents/edit", in, model)
}
