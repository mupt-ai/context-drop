package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/spf13/cobra"

	"contextdrop.dev/context-drop/core/hireapi"
	"contextdrop.dev/context-drop/core/pool"
	"contextdrop.dev/context-drop/extensions/sdk"
)

// scripted is a person at the wizard: for each page's title, what they answer, in the order the page comes
// up. An int picks an option, a string is typed, and []string are the items checked.
type scripted struct {
	t       *testing.T
	answers map[string][]any
	asked   []string
	// options are what each choice page offered, by title, the last time it came up.
	options map[string][]string
	said    []string
	forgot  []string
	notes   []string
	// done is the checklist's short lines, by label.
	done   map[string]string
	closed bool
	// leaves is the work, by title, the person leaves while it runs: it finishes, and they are gone.
	leaves string
}

func (s *scripted) next(title string) any {
	s.t.Helper()
	s.asked = append(s.asked, title)
	q := s.answers[title]
	if len(q) == 0 {
		s.t.Fatalf("the wizard asked %q, which the script has no answer for (asked so far: %v)", title, s.asked)
	}
	s.answers[title] = q[1:]
	return q[0]
}

func (s *scripted) Choose(title, _ string, options []string, _ int) (int, error) {
	if s.options == nil {
		s.options = map[string][]string{}
	}
	s.options[title] = options
	switch a := s.next(title).(type) {
	case error: // the person leaves the page
		return 0, a
	case int:
		return a, nil
	case string: // the option that starts with it
		for i, o := range options {
			if strings.HasPrefix(o, a) {
				return i, nil
			}
		}
		s.t.Fatalf("%q offers %v, none starting with %q", title, options, a)
	}
	return 0, nil
}

func (s *scripted) Ask(title, _, _ string, validate func(string) error) (string, error) {
	v := s.next(title).(string)
	if validate != nil {
		if err := validate(v); err != nil {
			s.t.Fatalf("%q refused %q: %v", title, v, err)
		}
	}
	return v, nil
}

func (s *scripted) Secret(title, desc string, validate func(string) error) (string, error) {
	return s.Ask(title, desc, "", validate)
}

func (s *scripted) Pick(title, _ string, items []string, _ []bool) ([]bool, error) {
	want := s.next(title).([]string)
	on := make([]bool, len(items))
	for i, it := range items {
		for _, w := range want {
			on[i] = on[i] || it == w
		}
	}
	return on, nil
}

func (s *scripted) Work(title string, work func(context.Context, func(...string)) error) error {
	err := work(context.Background(), func(lines ...string) { s.said = append(s.said, lines...) })
	if title == s.leaves {
		return errCancelled
	}
	return err
}

func (s *scripted) Forget(titles ...string) { s.forgot = append(s.forgot, titles...) }
func (s *scripted) Done(label, value string) {
	if s.done == nil {
		s.done = map[string]string{}
	}
	s.done[label] = value
}
func (s *scripted) Note(text string) { s.notes = append(s.notes, text) }
func (s *scripted) Close()           { s.closed = true }

// agentsServer is an org server as the agent commands see it: it lists what it was told to, and keeps what it
// was sent. refuse answers the next creates and edits with errors, in order.
type agentsServer struct {
	mu     sync.Mutex
	list   hireapi.List
	sent   []hireapi.Settings
	refuse []*pool.Error
	// removed are the saved credentials the commands asked to take away.
	removed []hireapi.RemoveCredentials
	url     string
	// by is the machine the server records as having made an agent.
	by string
	// letStart, where set, changes this machine's list of who may start agents on it, which is starters.
	letStart func(who string, on bool) (bool, error)
	starters []string
	// owner is the name of the person who added the laptop, the machine the commands run on.
	owner string
	// folders are the folders each agent may start agents in on the laptop, and shared the ones it shares.
	folders map[string][]string
	shared  []string
	// args are the agents that may give the agents they start on the laptop arguments of their own.
	args []string
	// apps are pending source apps returned by /agents/create.
	apps []hireapi.StatusApp
	// hireApps is what /agents/app answers, and appAsked what it was asked.
	hireApps []hireapi.HireApp
	appAsked []hireapi.AppRequest
	// creds are the saved credentials it lists, nil for a server from before there were any, and saved the keys
	// it was sent to save.
	creds *hireapi.Credentials
	saved []hireapi.SaveCredentials
	// signIns are the kinds of subscription a sign-in was started for, and finishes what asking whether it is
	// done answers, in order: an error, or how it stands.
	signIns  []string
	finishes []any
	// signed is what a sign-in that is done leaves among the person's saved credentials.
	signed *hireapi.SavedItem
}

// hasSaved reports whether the person's saved credentials have one of a kind.
func (a *agentsServer) hasSaved(kind string) bool {
	return a.creds != nil && slices.ContainsFunc(a.creds.Org, func(i hireapi.SavedItem) bool { return i.Kind == kind })
}

// keepsList gives the machine a list of who may start agents on it that the commands change, as the
// daemon's is; with fail, changing it fails.
func (a *agentsServer) keepsList(fail error, who ...string) {
	a.starters = who
	a.letStart = func(who string, on bool) (bool, error) {
		has := slices.Contains(a.starters, who)
		switch {
		case fail != nil:
			return false, fail
		case on == has:
			return false, nil
		case on:
			a.starters = append(a.starters, who)
		default:
			a.starters = slices.DeleteFunc(a.starters, func(w string) bool { return w == who })
		}
		return true, nil
	}
}

func newAgentsServer(t *testing.T, list hireapi.List) *agentsServer {
	a := &agentsServer{list: list, by: "laptop"}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		a.mu.Lock()
		defer a.mu.Unlock()
		switch r.URL.Path {
		case "/v1/acme/agents/list":
			_ = json.NewEncoder(w).Encode(a.list)
		case "/v1/acme/machines":
			_ = json.NewEncoder(w).Encode([]pool.MachineInfo{{Name: "laptop", AddedBy: a.owner}, {Name: "ci-runner"}, {Name: "devbox"}})
		case "/v1/acme/agents/remove":
			_ = json.NewEncoder(w).Encode(struct{}{})
		case "/v1/acme/agents/app":
			var in hireapi.AppRequest
			_ = json.NewDecoder(r.Body).Decode(&in)
			a.appAsked = append(a.appAsked, in)
			_ = json.NewEncoder(w).Encode(map[string]any{"name": in.Name, "apps": a.hireApps})
		case "/v1/acme/agents/credentials/remove":
			var in hireapi.RemoveCredentials
			_ = json.NewDecoder(r.Body).Decode(&in)
			a.removed = append(a.removed, in)
			_ = json.NewEncoder(w).Encode(a.creds)
		case "/v1/acme/agents/credentials/connect":
			var in hireapi.SubAsk
			_ = json.NewDecoder(r.Body).Decode(&in)
			a.signIns = append(a.signIns, in.Kind)
			_ = json.NewEncoder(w).Encode(hireapi.SubConnect{Kind: in.Kind, Name: "ChatGPT", URL: "https://auth.example.com/device", Code: "WXYZ-1234", Interval: 1, Expires: time.Now().Add(time.Minute)})
		case "/v1/acme/agents/credentials/connect/finish":
			next := a.finishes[0]
			a.finishes = a.finishes[1:]
			if e, ok := next.(*pool.Error); ok {
				sdk.WriteError(w, http.StatusBadGateway, e.Code, e.Message)
				return
			}
			if done, ok := next.(hireapi.SubFinished); ok && done.Status == "connected" && a.signed != nil {
				mine := append(slices.Clone(*a.creds.Mine), *a.signed)
				a.creds.Mine = &mine
			}
			_ = json.NewEncoder(w).Encode(next)
		case "/v1/acme/agents/credentials/list", "/v1/acme/agents/credentials/set":
			if a.creds == nil {
				http.NotFound(w, r)
				return
			}
			var in hireapi.SaveCredentials
			_ = json.NewDecoder(r.Body).Decode(&in)
			if strings.HasSuffix(r.URL.Path, "/set") {
				a.saved = append(a.saved, in)
				mine := a.creds.Org
				if in.Key != "" {
					mine = append(mine, hireapi.SavedItem{Kind: in.Provider, Model: in.Model.Model, At: time.Now()})
				}
				if in.E2BKey != "" {
					mine = append(mine, hireapi.SavedItem{Kind: hireapi.KindE2B, At: time.Now()})
				}
				a.creds.Org = mine
			}
			_ = json.NewEncoder(w).Encode(a.creds)
		case "/v1/acme/agents/create", "/v1/acme/agents/edit":
			var in hireapi.Settings
			_ = json.NewDecoder(r.Body).Decode(&in)
			a.sent = append(a.sent, in)
			// As the server does: a computer first, then anything the test has it refuse.
			if strings.HasSuffix(r.URL.Path, "/create") && !a.list.ServerSandbox && in.E2BKey == "" && !a.hasSaved(hireapi.KindE2B) {
				sdk.WriteError(w, http.StatusBadRequest, "e2b_required", "this server has no E2B account")
				return
			}
			if in.E2BKey == "e2b_wrong" {
				sdk.WriteError(w, http.StatusBadRequest, "e2b_required", "E2B did not take that key: 401: Invalid API key")
				return
			}
			if len(a.refuse) > 0 {
				e := a.refuse[0]
				a.refuse = a.refuse[1:]
				if e != nil {
					sdk.WriteError(w, http.StatusBadGateway, e.Code, e.Message)
					return
				}
			}
			m := in.Model
			if m.Model == "" {
				m.Model = "server-model"
			}
			st := hireapi.Status{Name: in.Name, Agent: hireapi.Machine(in.Name) + "/pi-0a1b2c3d", Model: m, Machines: in.Machines, By: a.by, At: time.Now()}
			if strings.HasSuffix(r.URL.Path, "/create") {
				st.Apps = slices.Clone(a.apps)
				a.list.Agents = append(a.list.Agents, st)
			}
			_ = json.NewEncoder(w).Encode(st)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	a.url = srv.URL
	return a
}

// run runs `cdrop hire ARGS` for a person at a terminal who answers as the script says.
func (a *agentsServer) run(t *testing.T, s *scripted, args ...string) (string, error) {
	t.Helper()
	s.t = t
	env := hireEnv{
		org: func() (pool.Membership, error) {
			return pool.Membership{Server: a.url, Org: "acme", Machine: "laptop", Credential: "c"}, nil
		},
		wizard:       func(*cobra.Command, string) wizardPages { return s },
		letStart:     a.letStart,
		starters:     func() ([]string, bool) { return a.starters, a.letStart != nil },
		startFolders: func(who string) ([]string, []string) { return a.folders[who], a.shared },
		setStartFolders: func(who string, dirs []string) error {
			if a.folders == nil {
				a.folders = map[string][]string{}
			}
			a.folders[who] = dirs
			return nil
		},
		startArgs: func(who string) bool { return slices.Contains(a.args, who) },
		setStartArgs: func(who string, on bool) error {
			a.args = slices.DeleteFunc(a.args, func(w string) bool { return w == who })
			if on {
				a.args = append(a.args, who)
			}
			return nil
		},
	}
	cmd := hireCommand(env)
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&out)
	cmd.SetArgs(args)
	err := cmd.Execute()
	return out.String(), err
}

// With no name, `hire create` asks for everything, each a list to pick from, and makes what was picked.
func TestCreateWithNoNameAsksForEverythingAndMakesIt(t *testing.T) {
	srv := newAgentsServer(t, hireapi.List{})
	s := &scripted{answers: map[string][]any{
		"Name It": {"ops"},

		"Which Model?":               {"Anthropic"},
		"Which Anthropic Model?":     {"Claude Opus 5.5"},
		"Anthropic API Key":          {"sk-ant-secret"},
		"Which Agents Can It Reach?": {"Let me choose"},
		"Which Machines?":            {[]string{}, []string{"laptop", "devbox"}}, // none at first: asked again
		"E2B API Key":                {"e2b_org_key"},
	}}
	out, err := srv.run(t, s, "create")
	if err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	if len(srv.sent) != 1 {
		t.Fatalf("sent %d creates, want 1", len(srv.sent))
	}
	got := srv.sent[0]
	// Every agent has a computer: with no E2B account on the server, the key for it is asked for, not whether.
	want := hireapi.Settings{Name: "ops", Key: "sk-ant-secret", Model: hireapi.Model{Provider: "anthropic", Model: "claude-opus-5-5"},
		Machines: []string{"laptop", "devbox"}, E2BKey: "e2b_org_key"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("made %+v, want %+v", got, want)
	}
	if !s.running("ops") || !s.closed {
		t.Fatalf("closed %v, notes %v, said:\n%s", s.closed, s.notes, out)
	}
	// The checklist says what each run of pages came to, in a few words, and never a key.
	if want := map[string]string{"Name": "ops", "Model": "Claude Opus 5.5 (Anthropic)", "Reaches": "laptop, devbox",
		"Computer": "an E2B sandbox, in your E2B account"}; !reflect.DeepEqual(s.done, want) {
		t.Fatalf("the checklist says %v, want %v", s.done, want)
	}
	for _, page := range []string{"Name It", "Which Model?", "Which Anthropic Model?", "Anthropic API Key", "Which Machines?", "E2B API Key"} {
		if !slices.Contains(s.forgot, page) {
			t.Errorf("the page %q is left in the checklist", page)
		}
	}
	// Only a personal agent has machines of its own, so the org's is not offered them.
	if o := s.options["Which Agents Can It Reach?"]; !reflect.DeepEqual(o, []string{"Every machine in the org", "No machines", "Let me choose"}) {
		t.Fatalf("offered %v for the org's agent", o)
	}
	// A server with no model of its own offers none, and every provider a key is brought from is there to pick:
	// all but a Dari router, which is given by its key.
	if o := s.options["Which Model?"]; len(o) != len(hireapi.ProviderChoices) || strings.Contains(o[0], "server") || slices.Contains(o, "Dari") {
		t.Fatalf("offered %v", o)
	}
}

// With credentials saved, a new agent is asked for no key: the model page offers what is saved first, and its
// computer is on the saved E2B key.
func TestCreateWithSavedCredentialsAsksForNoKey(t *testing.T) {
	srv := newAgentsServer(t, hireapi.List{ServerModel: true})
	srv.creds = &hireapi.Credentials{Org: []hireapi.SavedItem{{Kind: "anthropic", Model: "claude-opus-5-5"}, {Kind: hireapi.KindE2B}}, Mine: &[]hireapi.SavedItem{}}
	s := &scripted{answers: map[string][]any{
		"Name It": {"ops"},

		"Which Model?":               {"Saved"},
		"Which Anthropic Model?":     {"Claude Opus 5.5"},
		"Which Agents Can It Reach?": {"Every machine"},
	}}
	out, err := srv.run(t, s, "create")
	if err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	if want := (hireapi.Settings{Name: "ops", KeySaved: true, Model: hireapi.Model{Provider: "anthropic", Model: "claude-opus-5-5"}, Machines: []string{"*"}}); len(srv.sent) != 1 || !reflect.DeepEqual(srv.sent[0], want) {
		t.Fatalf("made %+v, want %+v", srv.sent, want)
	}
	if s.done["Model"] != "Claude Opus 5.5 (Anthropic, org key)" || s.done["Computer"] != "an E2B sandbox, on the org's saved E2B key" {
		t.Fatalf("the checklist says %v", s.done)
	}
	// What is saved comes before the server's model, so that is not offered beside it.
	if o := s.options["Which Model?"]; len(o) != len(hireapi.ProviderChoices)+1 || strings.Contains(o[1], "server") {
		t.Fatalf("offered %v", o)
	}
	if len(srv.saved) != 0 {
		t.Fatalf("saved %+v, with nothing typed", srv.saved)
	}
}

// The keys a person types making their first agent are saved for the org where they say so, once, and the agent
// is made on the saved ones: the next asks for none.
func TestKeysTypedInTheWizardAreSavedForTheNextAgent(t *testing.T) {
	srv := newAgentsServer(t, hireapi.List{})
	srv.creds = &hireapi.Credentials{Mine: &[]hireapi.SavedItem{}, Org: []hireapi.SavedItem{}}
	first := &scripted{answers: map[string][]any{
		"Name It": {"ops"},

		"Which Model?":                    {"Anthropic"},
		"Which Anthropic Model?":          {"Claude Opus 5.5"},
		"Anthropic API Key":               {"sk-ant-secret"},
		"Which Agents Can It Reach?":      {"Every machine"},
		"E2B API Key":                     {"e2b_my_key"},
		"Save Keys for the Organization?": {"Save them"},
	}}
	if out, err := srv.run(t, first, "create"); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	model := hireapi.Model{Provider: "anthropic", Model: "claude-opus-5-5"}
	if want := []hireapi.SaveCredentials{{Org: true, Key: "sk-ant-secret", Model: hireapi.Model{Provider: model.Provider}, E2BKey: "e2b_my_key"}}; !reflect.DeepEqual(srv.saved, want) {
		t.Fatalf("saved %+v, want %+v", srv.saved, want)
	}
	// The agent holds no key: it names the model, and the server finds the saved key for it.
	if want := (hireapi.Settings{Name: "ops", Model: model, Machines: []string{"*"}}); len(srv.sent) != 1 || !reflect.DeepEqual(srv.sent[0], want) {
		t.Fatalf("made %+v, want %+v", srv.sent, want)
	}
	if first.done["Keys"] != "saved for the organization" || !slices.Contains(first.forgot, "Save Keys for the Organization?") {
		t.Fatalf("the checklist says %v, having forgotten %v", first.done, first.forgot)
	}
	second := &scripted{answers: map[string][]any{
		"Name It": {"docs"},

		"Which Model?":               {"Saved"},
		"Which Anthropic Model?":     {"Claude Haiku 5.5"},
		"Which Agents Can It Reach?": {"Every machine"},
	}}
	if out, err := srv.run(t, second, "create"); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	if want := (hireapi.Settings{Name: "docs", KeySaved: true, Model: hireapi.Model{Provider: "anthropic", Model: "claude-haiku-5-5"}, Machines: []string{"*"}}); len(srv.sent) != 2 || !reflect.DeepEqual(srv.sent[1], want) {
		t.Fatalf("made %+v, want %+v", srv.sent[1:], want)
	}
	if len(srv.saved) != 1 {
		t.Fatalf("saved again: %+v", srv.saved)
	}
}

// Keys kept only for the agent are sent with it, as before there was anything to save.
func TestKeysTypedInTheWizardCanBeTheAgentsOwn(t *testing.T) {
	srv := newAgentsServer(t, hireapi.List{ServerSandbox: true})
	srv.creds = &hireapi.Credentials{Mine: &[]hireapi.SavedItem{}, Org: []hireapi.SavedItem{}}
	s := &scripted{answers: map[string][]any{
		"Name It": {"ops"},

		"Which Model?":                    {"Anthropic"},
		"Which Anthropic Model?":          {"Claude Opus 5.5"},
		"Anthropic API Key":               {"sk-ant-secret"},
		"Which Agents Can It Reach?":      {"Every machine"},
		"Save Keys for the Organization?": {"Only for ops"},
	}}
	if out, err := srv.run(t, s, "create"); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	if len(srv.saved) != 0 || len(srv.sent) != 1 || srv.sent[0].Key != "sk-ant-secret" {
		t.Fatalf("saved %+v, made %+v", srv.saved, srv.sent)
	}
}

// `--key saved` and `--e2b-key saved` put an agent on saved credentials, and the list says whose it is on.
func TestSavedInPlaceOfAKeyPutsAnAgentOnSavedCredentials(t *testing.T) {
	srv := newAgentsServer(t, hireapi.List{ServerSandbox: true})
	out, err := srv.run(t, &scripted{}, "edit", "ops", "--key", "saved", "--e2b-key", "saved")
	if err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	if want := (hireapi.Settings{Name: "ops", KeySaved: true, E2BSaved: true}); len(srv.sent) != 1 || !reflect.DeepEqual(srv.sent[0], want) {
		t.Fatalf("sent %+v, want %+v", srv.sent, want)
	}
	var said bytes.Buffer
	describeHire(&said, hireapi.Status{Name: "ops", Agent: "agent-ops", Model: hireapi.Model{Provider: "anthropic", Model: "claude-opus-5-5"}, OwnKey: true, KeyFrom: "Sam",
		Sandbox: true, OwnE2B: true, E2BFrom: hireapi.CredsOrg}, "")
	for _, want := range []string{"claude-opus-5-5 (anthropic, Sam's saved key)", "on the org's saved E2B key"} {
		if !strings.Contains(said.String(), want) {
			t.Errorf("it says\n%s\nwithout %q", said.String(), want)
		}
	}
}

// `hire credentials` lists what is saved and the agents on each, saves keys, and never shows one.
func TestCredentialsListsAndSavesWithoutShowingAKey(t *testing.T) {
	srv := newAgentsServer(t, hireapi.List{})
	srv.creds = &hireapi.Credentials{Name: "Sam", Mine: &[]hireapi.SavedItem{{Kind: "anthropic", Model: "claude-opus-5-5", UsedBy: []string{"ops"}}},
		Org: []hireapi.SavedItem{{Kind: hireapi.KindE2B, UsedBy: []string{"ops", "docs"}}}}
	out, err := srv.run(t, &scripted{}, "credentials")
	if err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	for _, want := range []string{"Sam\n", "anthropic API key  (ops)", "Org acme\n", "an E2B key, for agents' computers  (ops, docs)"} {
		if !strings.Contains(out, want) {
			t.Errorf("it says\n%s\nwithout %q", out, want)
		}
	}
	if _, err := srv.run(t, &scripted{}, "credentials", "set", "--key", "sk-ant-secret"); err == nil || len(srv.saved) > 0 {
		t.Fatal("private key save allowed")
	}
	out, err = srv.run(t, &scripted{}, "credentials", "set", "--org", "--key", "sk-ant-secret", "--provider", "anthropic")
	if err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	if want := []hireapi.SaveCredentials{{Org: true, Key: "sk-ant-secret", Model: hireapi.Model{Provider: "anthropic"}}}; !reflect.DeepEqual(srv.saved, want) {
		t.Fatalf("saved %+v, want %+v", srv.saved, want)
	}
	if strings.Contains(out, "sk-ant-secret") || !strings.Contains(out, "anthropic") {
		t.Fatalf("it says\n%s", out)
	}
}

// `hire credentials connect` signs a person in to a plan of their own: it shows the link and the code, and waits
// through the provider not answering until they have approved.
func TestConnectShowsTheCodeAndWaitsUntilThePersonHasSignedIn(t *testing.T) {
	oldOpen, oldTick := openBrowser, subTick
	var opened []string
	openBrowser, subTick = func(link string) error { opened = append(opened, link); return nil }, time.Millisecond
	t.Cleanup(func() { openBrowser, subTick = oldOpen, oldTick })

	srv := newAgentsServer(t, hireapi.List{})
	srv.creds = &hireapi.Credentials{Name: "Sam", Mine: &[]hireapi.SavedItem{}, Subscriptions: []hireapi.SubKind{{ID: "openai_codex", Name: "ChatGPT"}}}
	srv.finishes = []any{hireapi.SubFinished{Status: "pending", RetryAfter: 1}, &pool.Error{Code: "provider", Message: "ChatGPT could not be asked whether you signed in: it could not be reached"},
		hireapi.SubFinished{Status: "connected", Name: "ChatGPT", Account: "sam@example.com"}}
	out, err := srv.run(t, &scripted{}, "credentials", "connect")
	if err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	for _, want := range []string{"Open https://auth.example.com/device", "Enter the code WXYZ-1234", "Still waiting", "Connected ChatGPT as sam@example.com"} {
		if !strings.Contains(out, want) {
			t.Errorf("it says\n%s\nwithout %q", out, want)
		}
	}
	if !slices.Equal(srv.signIns, []string{"openai_codex"}) || !slices.Equal(opened, []string{"https://auth.example.com/device"}) || len(srv.finishes) != 0 {
		t.Fatalf("signed in to %v, opened %v, with %d answers unasked", srv.signIns, opened, len(srv.finishes))
	}

	// With more than one kind and nobody to ask, it says which there are; one that ran out is said as it is.
	srv.creds.Subscriptions = append(srv.creds.Subscriptions, hireapi.SubKind{ID: "xai_grok", Name: "Grok"})
	if out, err := srv.run(t, &scripted{}, "credentials", "connect"); err == nil || !strings.Contains(err.Error(), "openai_codex, xai_grok") {
		t.Fatalf("with two kinds and none named: %v\n%s", err, out)
	}
	srv.finishes = []any{&pool.Error{Code: "expired", Message: "that sign-in ran out or was finished already: start it again"}}
	if out, err := srv.run(t, &scripted{}, "credentials", "connect", "grok"); err == nil || !strings.Contains(err.Error(), "ran out") || srv.signIns[1] != "xai_grok" {
		t.Fatalf("a sign-in that ran out: %v\n%s", err, out)
	}

	// What is listed says whose account a subscription is, and when it must be signed in to again.
	srv.creds.Mine = &[]hireapi.SavedItem{{Kind: "openai_codex", Subscription: true, Name: "ChatGPT", Account: "sam@example.com", Model: "openai/gpt-6.3-astra", UsedBy: []string{"ops"}},
		{Kind: "xai_grok", Subscription: true, Name: "Grok", Reconnect: "sign_in"}}
	out, err = srv.run(t, &scripted{}, "credentials")
	for _, want := range []string{"your ChatGPT subscription, sam@example.com: openai/gpt-6.3-astra  (ops)", "your Grok subscription: its sign-in ended, sign in again with `cdrop hire credentials connect xai_grok`"} {
		if err != nil || !strings.Contains(out, want) {
			t.Errorf("%v: it says\n%s\nwithout %q", err, out, want)
		}
	}
}

// A subscription is the first thing the wizard offers to think with, before every provider a key is brought
// from: one the person is signed in to asks which of its models, and takes no key.
func TestTheWizardPutsAnAgentOnASubscriptionThePersonIsSignedInTo(t *testing.T) {
	srv := newAgentsServer(t, hireapi.List{ServerSandbox: true})
	astra, sol := hireapi.SubModel{ID: "openai/gpt-6.3-astra", Name: "gpt-6.3-astra"}, hireapi.SubModel{ID: "openai/gpt-6.2-sol", Name: "gpt-6.2-sol"}
	srv.creds = &hireapi.Credentials{Subscriptions: []hireapi.SubKind{{ID: "openai_codex", Name: "ChatGPT"}, {ID: "xai_grok", Name: "Grok"}}, Org: []hireapi.SavedItem{},
		Mine: &[]hireapi.SavedItem{{Kind: "openai_codex", Subscription: true, Name: "ChatGPT", Account: "sam@example.com", Model: astra.ID, Models: []hireapi.SubModel{astra, sol}}}}
	s := &scripted{answers: map[string][]any{
		"Name It": {"ops"},

		"Which Model?":               {"Subscription"},
		"Which Subscription?":        {"ChatGPT"},
		"Which ChatGPT Model?":       {"gpt-6.2-sol"},
		"Which Agents Can It Reach?": {"No machines"},
	}}
	out, err := srv.run(t, s, "create")
	if err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	if want := (hireapi.Settings{Name: "ops", Model: hireapi.Model{Provider: "openai_codex", Model: sol.ID}, Machines: []string{hireapi.None}}); len(srv.sent) != 1 || !reflect.DeepEqual(srv.sent[0], want) {
		t.Fatalf("made %+v, want %+v", srv.sent, want)
	}
	if o := s.options["Which Model?"]; len(o) < 2 || o[0] != "Subscription  (ChatGPT, Grok)" || o[1] != "Anthropic" {
		t.Fatalf("offered %v, want the subscription before every provider", o)
	}
	if o := s.options["Which Subscription?"]; !reflect.DeepEqual(o, []string{"ChatGPT  (signed in as sam@example.com)", "Grok"}) {
		t.Fatalf("offered the subscriptions %v", o)
	}
	if s.done["Model"] != "gpt-6.2-sol (your ChatGPT subscription)" || len(srv.signIns) != 0 {
		t.Fatalf("the checklist says %v, after %d sign-ins", s.done, len(srv.signIns))
	}
}

// One the person is not signed in to is signed in to from the wizard: the link and the code are on the page
// until they approve, and the agent is put on what the subscription then serves.
func TestTheWizardSignsAPersonInToASubscriptionTheyChoose(t *testing.T) {
	oldOpen, oldTick := openBrowser, subTick
	openBrowser, subTick = func(string) error { return nil }, time.Millisecond
	t.Cleanup(func() { openBrowser, subTick = oldOpen, oldTick })

	srv := newAgentsServer(t, hireapi.List{ServerSandbox: true})
	srv.creds = &hireapi.Credentials{Subscriptions: []hireapi.SubKind{{ID: "openai_codex", Name: "ChatGPT"}}, Org: []hireapi.SavedItem{}, Mine: &[]hireapi.SavedItem{}}
	srv.finishes = []any{hireapi.SubFinished{Status: "pending", RetryAfter: 1}, hireapi.SubFinished{Status: "connected", Name: "ChatGPT"}}
	srv.signed = &hireapi.SavedItem{Kind: "openai_codex", Subscription: true, Name: "ChatGPT", Model: "openai/gpt-6.3-astra", Models: []hireapi.SubModel{{ID: "openai/gpt-6.3-astra", Name: "gpt-6.3-astra"}}}
	s := &scripted{answers: map[string][]any{
		"Name It": {"ops"},

		"Which Model?":               {"Subscription"},
		"Which Agents Can It Reach?": {"No machines"},
	}}
	out, err := srv.run(t, s, "create")
	if err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	// One kind and one model are not asked about.
	if want := (hireapi.Settings{Name: "ops", Model: hireapi.Model{Provider: "openai_codex", Model: "openai/gpt-6.3-astra"}, Machines: []string{hireapi.None}}); len(srv.sent) != 1 || !reflect.DeepEqual(srv.sent[0], want) {
		t.Fatalf("made %+v, want %+v", srv.sent, want)
	}
	if !slices.Equal(srv.signIns, []string{"openai_codex"}) || len(srv.finishes) != 0 {
		t.Fatalf("signed in to %v, with %d answers unasked", srv.signIns, len(srv.finishes))
	}
	for _, want := range []string{"Open https://auth.example.com/device", "Enter the code WXYZ-1234"} {
		if !slices.Contains(s.said, want) {
			t.Errorf("the page said %v, without %q", s.said, want)
		}
	}
}

// A model the server could not reach is said on the page, and another is picked without starting over.
func TestAModelThatDoesNotAnswerIsPickedAgain(t *testing.T) {
	srv := newAgentsServer(t, hireapi.List{ServerModel: true, ServerSandbox: true})
	srv.refuse = []*pool.Error{{Code: "model", Message: `openai did not answer as gpt-6.2-sol: model_error: 401 {"error":{"message":"Incorrect API key provided","type":"invalid_request_error"}}`}}
	s := &scripted{answers: map[string][]any{
		"Name It": {"ops"},

		"Which Model?":               {"OpenAI", "This server's model"},
		"Which OpenAI Model?":        {"GPT-6.2 Sol"},
		"OpenAI API Key":             {"sk-wrong"},
		"Which Agents Can It Reach?": {"No machines"},
		"That Model Did Not Work":    {"Choose another"},
	}}
	out, err := srv.run(t, s, "create")
	if err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	if len(srv.sent) != 2 {
		t.Fatalf("sent %d creates, want the refused one and another", len(srv.sent))
	}
	first, second := srv.sent[0], srv.sent[1]
	if first.Model.Model != "gpt-6.2-sol" || first.Key != "sk-wrong" || !reflect.DeepEqual(first.Machines, []string{hireapi.None}) {
		t.Fatalf("first %+v", first)
	}
	// The checklist names the model that was settled on, not the one that was refused.
	if s.done["Model"] != "this server's" || !slices.Contains(s.forgot, "That Model Did Not Work") {
		t.Fatalf("the checklist says %v, having forgotten %v", s.done, s.forgot)
	}
	// The server's own model: no key and no model named. What was answered before is kept.
	if second.Key != "" || second.Model != (hireapi.Model{}) || second.E2BKey != "" {
		t.Fatalf("second %+v", second)
	}
}

// running reports whether the wizard's notes say the agent is made and running.
func (s *scripted) running(name string) bool {
	return slices.ContainsFunc(s.notes, func(n string) bool { return strings.Contains(n, name+" is running as agent-"+name+"/") })
}

// onServerModel answers the pages for the org's agent on the server's own model.
func onServerModel() map[string][]any {
	return map[string][]any{
		"Name It": {"ops"},

		"Which Model?":               {"This server's model"},
		"Which Agents Can It Reach?": {"Every machine"},
	}
}

// Someone who leaves while the server makes the agent is told of the agent it made, not that nothing
// changed.
func TestLeavingWhileItIsMadeStillSaysItWasMade(t *testing.T) {
	srv := newAgentsServer(t, hireapi.List{ServerModel: true, ServerSandbox: true})
	s := &scripted{leaves: "Making ops", answers: onServerModel()}
	out, err := srv.run(t, s, "create")
	if err != nil || !s.running("ops") {
		t.Fatalf("%v, notes %v\n%s", err, s.notes, out)
	}
	// One another machine made under the name meanwhile is not this command's.
	srv.list.Agents, srv.by = nil, "someone-elses"
	s = &scripted{leaves: "Making ops", answers: onServerModel()}
	if out, err := srv.run(t, s, "create"); err == nil || s.running("ops") {
		t.Fatalf("another machine's agent was reported as made here: %v\n%s", err, out)
	}
	// Where it was not made, they are told to look, not that nothing happened.
	srv.list.Agents, srv.by = nil, "laptop"
	srv.refuse = []*pool.Error{{Code: "failed", Message: "the database is down"}}
	s = &scripted{leaves: "Making ops", answers: onServerModel()}
	if _, err := srv.run(t, s, "create"); err == nil || !strings.Contains(err.Error(), "cdrop hire list") {
		t.Fatalf("left with nothing made: %v, want a pointer to `cdrop hire list`", err)
	}
}

// Changing the E2B key of an agent that has a computer says that the computer does not move, and asks
// before throwing it away.
func TestChangingTheE2BKeyAsksBeforeThrowingTheComputerAway(t *testing.T) {
	srv := newAgentsServer(t, hireapi.List{ServerSandbox: true, Agents: []hireapi.Status{{Name: "ops", Sandbox: true, Model: hireapi.Model{Provider: "anthropic", Model: "claude-sonnet-5-5"}}}})
	s := &scripted{answers: map[string][]any{
		"Change What About ops?": {"The E2B key"},
		"Move Its Computer?":     {"Keep the computer"},
	}}
	if out, err := srv.run(t, s, "edit", "ops"); err != nil || len(srv.sent) != 0 {
		t.Fatalf("keeping its computer sent %v: %v\n%s", srv.sent, err, out)
	}
	s = &scripted{answers: map[string][]any{
		"Change What About ops?": {"The E2B key"},
		"Move Its Computer?":     {"Throw it away"},
		"E2B API Key":            {"e2b_other"},
	}}
	if out, err := srv.run(t, s, "edit", "ops"); err != nil || len(srv.sent) != 1 || srv.sent[0].E2BKey != "e2b_other" {
		t.Fatalf("sent %+v: %v\n%s", srv.sent, err, out)
	}
}

// `hire edit NAME` with no flags asks what to change. Another model from the same provider runs on the
// key the agent already has.
func TestEditWithNoFlagsChangesTheModelAndKeepsTheKey(t *testing.T) {
	srv := newAgentsServer(t, hireapi.List{Agents: []hireapi.Status{{Name: "ops", Model: hireapi.Model{Provider: "anthropic", Model: "claude-sonnet-5-5"}, OwnKey: true}}})
	s := &scripted{answers: map[string][]any{
		"Change What About ops?": {"Its model"},
		"Which Model?":           {"Anthropic"},
		"Which Anthropic Model?": {"Claude Haiku 5.5"},
		"Which Key?":             {"The key it has"},
	}}
	out, err := srv.run(t, s, "edit", "ops")
	if err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	want := hireapi.Settings{Name: "ops", Model: hireapi.Model{Provider: "anthropic", Model: "claude-haiku-5-5"}}
	if len(srv.sent) != 1 || !reflect.DeepEqual(srv.sent[0], want) {
		t.Fatalf("sent %+v, want %+v", srv.sent, want)
	}
	if o := s.options["Which Model?"]; !strings.HasPrefix(o[0], "Keep claude-sonnet-5-5") {
		t.Fatalf("offered %v, want keeping the model it has first", o)
	}

	// Flags say all of it: nothing is asked.
	s = &scripted{answers: map[string][]any{}}
	if out, err := srv.run(t, s, "edit", "ops", "--machines", "laptop"); err != nil || len(s.asked) != 0 {
		t.Fatalf("with flags it asked %v: %v\n%s", s.asked, err, out)
	}
}

// An E2B key that E2B will not take is said on the page, and another is asked for.
func TestAnE2BKeyThatIsRefusedIsAskedForAgain(t *testing.T) {
	srv := newAgentsServer(t, hireapi.List{ServerModel: true})
	answers := onServerModel()
	answers["E2B API Key"] = []any{"e2b_wrong", "e2b_right"}
	answers["That E2B Key Did Not Work"] = []any{"Try another"}
	s := &scripted{answers: answers}
	out, err := srv.run(t, s, "create")
	if err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	if len(srv.sent) != 2 || srv.sent[0].E2BKey != "e2b_wrong" || srv.sent[1].E2BKey != "e2b_right" {
		t.Fatalf("sent %+v", srv.sent)
	}
}

// With a name, `hire create` asks only for a model, and only where the server has none.
func TestCreateWithANameAsksOnlyForAModelTheServerLacks(t *testing.T) {
	srv := newAgentsServer(t, hireapi.List{})
	srv.refuse = []*pool.Error{{Code: "key_required", Message: "this server has no model of its own"}}
	s := &scripted{answers: map[string][]any{
		"E2B API Key":         {"e2b_org_key"},
		"Which Model?":        {"Google"},
		"Which Google Model?": {"Gemini 4 Neon"},
		"Google API Key":      {"AIza-key"},
	}}
	out, err := srv.run(t, s, "create", "ops")
	if err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	// It is refused for want of a computer's key, then of a model, and is asked for each in turn.
	last := srv.sent[len(srv.sent)-1]
	if last.Model != (hireapi.Model{Provider: "google", Model: "gemini-4-neon"}) || last.Key != "AIza-key" || last.E2BKey != "e2b_org_key" {
		t.Fatalf("sent %+v", srv.sent)
	}
}

// A provider's refusal reads as its sentence, not the JSON it came in.
func TestAProvidersRefusalReadsAsASentence(t *testing.T) {
	got := whyFailed(&pool.Error{Code: "model", Message: `anthropic did not answer as claude-opus-5-5: model_error: 401 {"type":"error","error":{"type":"authentication_error","message":"invalid x-api-key"},"request_id":"req_1"}`})
	if want := "anthropic did not answer as claude-opus-5-5: model_error: 401: invalid x-api-key"; got != want {
		t.Fatalf("%q, want %q", got, want)
	}
	if got := whyFailed(&pool.Error{Code: "model", Message: "openai did not answer as gpt-6.2-sol: the model did not answer within 90 seconds"}); !strings.HasSuffix(got, "within 90 seconds") {
		t.Fatalf("a plain error was changed: %q", got)
	}
}

// The models offered come from models.json: each provider the worker runs is there with its
// current models, and the first offered is the one the server uses when none is named.
func TestTheModelsOfferedAreTheCatalogsWithTheUsualOneFirst(t *testing.T) {
	want := map[string][]string{
		"anthropic":         {"claude-sonnet-5-5", "claude-opus-5-5", "claude-fable-5-2", "claude-haiku-5-5"},
		"openai":            {"gpt-6.2-sol", "gpt-6.3-astra", "gpt-6.1-terra", "gpt-6-luna"},
		"google":            {"gemini-flash-latest", "gemini-4-argon", "gemini-4-carbon", "gemini-4-neon", "gemini-4-hydrogen"},
		"xai":               {"grok-4.7"},
		"meta":              {"muse-spark-1.3", "muse-wonder-1.0", "muse-ember-1.1"},
		"openrouter":        nil,
		"vercel-ai-gateway": nil,
		"dari":              {"dari/routing"},
	}
	if len(hireapi.ProviderChoices) != len(want) {
		t.Fatalf("%d providers offered, want %d", len(hireapi.ProviderChoices), len(want))
	}
	for _, p := range hireapi.ProviderChoices {
		var ids []string
		for _, m := range p.Models {
			ids = append(ids, m.ID)
		}
		if !reflect.DeepEqual(ids, want[p.ID]) {
			t.Errorf("%s offers %v, want %v", p.ID, ids, want[p.ID])
		}
		def, ok := hireapi.DefaultModels[p.ID]
		if !ok {
			t.Errorf("%s is offered, and the server knows no such provider", p.ID)
		}
		if len(p.Models) > 0 && p.Models[0].ID != def {
			t.Errorf("%s offers %s first, and the server's usual one is %s", p.ID, p.Models[0].ID, def)
		}
	}
	// A model reads with its price.
	if got := hireapi.ProviderChoices[1].Models[0].Name; got != "GPT-6.2 Sol  ($2 in, $10 out per million tokens)" {
		t.Errorf("OpenAI's first reads %q", got)
	}
}

// opsID is the full ID of the hire ops the stand-in server makes.
const opsID = "agent-ops/pi-0a1b2c3d"

// `hire create` asks whether the agent may start agents on the machine it is made from, and in which
// folders. A yes puts it on that machine's list, by its full ID, with those folders,
// once it is made. A no, an agent that was not given this machine, one without the tool, and a machine that
// already lets it in leave both alone.
func TestCreateAsksWhetherAndWhereItStartsAgentsOnThisMachine(t *testing.T) {
	const asked, where = "Can It Start Agents Here?", "Where Can It Start Them?"
	here, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	other := t.TempDir()
	for _, tc := range []struct {
		name     string
		machines string
		answers  map[string][]any
		args     []string
		already  []string
		let      []string
		folders  []string
	}{
		{name: "yes, in this folder", machines: "Every machine in the org", answers: map[string][]any{asked: {"Yes, on laptop"}, where: {"This folder"}},
			let: []string{opsID}, folders: []string{here}},
		{name: "yes, in another folder", machines: "Every machine in the org",
			answers: map[string][]any{asked: {"Yes, on laptop"}, where: {"Another folder"}, "Which Folder?": {other}}, let: []string{opsID}, folders: []string{other}},
		{name: "yes, anywhere", machines: "Every machine in the org", answers: map[string][]any{asked: {"Yes, on laptop"}, where: {"Anywhere on laptop"}},
			let: []string{opsID}, folders: []string{"/"}},
		{name: "no", machines: "Every machine in the org", answers: map[string][]any{asked: {"No"}}},
		{name: "another machine only", machines: "devbox"},
		{name: "without the tool", machines: "Every machine in the org", args: []string{"--deny", "start_agent"}},
		{name: "a machine that lets the org", machines: "Every machine in the org", already: []string{pool.StartOrg}},
		{name: "said by flag, for this folder", machines: "Every machine in the org", args: []string{"--start-here"}, let: []string{opsID}, folders: []string{here}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := newAgentsServer(t, hireapi.List{ServerModel: true, ServerSandbox: true})
			var let []string
			srv.starters = tc.already
			srv.letStart = func(who string, on bool) (bool, error) {
				// Only an agent there is gets let in.
				if len(srv.sent) != 1 || !on {
					t.Errorf("asked to let %s in (%v) after %d creates", who, on, len(srv.sent))
				}
				let = append(let, who)
				return true, nil
			}
			answers := map[string][]any{"Name It": {"ops"}, "Which Model?": {"This server's model"}, "Which Agents Can It Reach?": {tc.machines}}
			if tc.machines == "devbox" {
				answers["Which Agents Can It Reach?"], answers["Which Machines?"] = []any{"Let me choose"}, []any{[]string{"devbox"}}
			}
			maps.Copy(answers, tc.answers)
			s := &scripted{answers: answers}
			if out, err := srv.run(t, s, append([]string{"create"}, tc.args...)...); err != nil {
				t.Fatalf("%v\n%s", err, out)
			}
			if !slices.Equal(let, tc.let) || !slices.Equal(srv.folders[opsID], tc.folders) {
				t.Fatalf("let %v start agents here in %v, want %v in %v", let, srv.folders[opsID], tc.let, tc.folders)
			}
			if _, was := s.options[asked]; was != (tc.answers != nil) {
				t.Fatalf("the page was asked: %v", was)
			}
			if said := s.done["Starts"]; (said == "" || said == "no agents") != (tc.let == nil) {
				t.Fatalf("the checklist says it starts %q", said)
			}
		})
	}
}

// What `start-here` and `remove` say about a machine's list is what the list then does: the list names an
// agent by its full ID, with its folders; one named by its machine alone, as lists did before agents had
// sessions of their own, is let in only when it is the agent its name made, which keeps its folders; an agent
// taken off by name that the list still lets in is said to be; a personal agent is let in only on its
// person's machines; and a removed agent the list could not drop is said to be still on it.
func TestWhatIsSaidOfAMachinesStartListIsWhatItDoes(t *testing.T) {
	const samID = "agent-sam/pi-0b1c2d3e"
	ops := hireapi.Status{Name: "ops", Agent: opsID, Tools: hireapi.Tools, Machines: []string{hireapi.All}}
	sam := hireapi.Status{Name: "sam", Agent: samID, Permissions: hireapi.Permissions{DelegateCreator: true}, Owner: "Ada", Tools: hireapi.Tools, Machines: []string{"mine"}}
	here, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	app := t.TempDir()
	for _, tc := range []struct {
		name    string
		byName  bool // ops is the agent its name made
		owner   string
		fail    error
		list    []string
		folders map[string][]string
		args    []string
		says    string
		after   []string
		in      []string // the agent's folders afterwards
		letArgs bool     // the agent may give the agents it starts arguments, before and after
		byArgs  bool     // its machine's name may, as lists said before agents had sessions of their own
		hasArgs bool
	}{
		{name: "the folder it is run in", args: []string{"start-here", "ops"}, says: "ops may start and stop agents on laptop, in ", after: []string{opsID}, in: []string{here}},
		{name: "the folders named", args: []string{"start-here", "ops", app}, says: "ops may start and stop agents on laptop, in ", after: []string{opsID}, in: []string{app}},
		{name: "the folders it has are kept", list: []string{opsID}, folders: map[string][]string{opsID: {app}}, args: []string{"start-here", "ops"},
			says: "ops may start and stop agents on laptop, in ", after: []string{opsID}, in: []string{app}},
		{name: "the folders its name had are kept, for the agent its name made", byName: true, list: []string{"agent-ops"}, folders: map[string][]string{"agent-ops": {app}},
			args: []string{"start-here", "ops"}, says: "ops may start and stop agents on laptop, in ", after: []string{"agent-ops", opsID}, in: []string{app}},
		{name: "the arguments its name was let give are kept, for the agent its name made", byName: true, byArgs: true, list: []string{"agent-ops"}, folders: map[string][]string{"agent-ops": {app}},
			args: []string{"start-here", "ops"}, says: "ops may start and stop agents on laptop, in ", after: []string{"agent-ops", opsID}, in: []string{app}, hasArgs: true},
		{name: "arguments its name was let give, taken back", byName: true, byArgs: true, list: []string{"agent-ops"}, folders: map[string][]string{"agent-ops": {app}},
			args: []string{"start-here", "ops", "--no-args"}, says: "ops starts agents on laptop with no arguments of its own", after: []string{"agent-ops", opsID}, in: []string{app}},
		{name: "a list naming its machine alone lets in only the agent its name made", list: []string{"agent-ops"}, folders: map[string][]string{"agent-ops": {app}},
			args: []string{"list"}, says: "no agents on laptop; let it with `cdrop hire start-here ops`", after: []string{"agent-ops"}},
		{name: "anywhere", args: []string{"start-here", "ops", "--anywhere"}, says: "ops may start and stop agents on laptop, in any folder", after: []string{opsID}, in: []string{"/"}},
		{name: "a folder that is not there", args: []string{"start-here", "ops", filepath.Join(app, "missing")}, says: "is not a folder on this machine"},
		{name: "off, and the org is still let in", list: []string{opsID, pool.StartOrg}, folders: map[string][]string{opsID: {app}}, args: []string{"start-here", "ops", "--off"},
			says: "laptop lets anyone in the org start agents on it, which still lets ops in", after: []string{pool.StartOrg}},
		{name: "off", list: []string{"agent-ops", opsID, "agent-ops/pi-99999999", pool.StartMine}, folders: map[string][]string{opsID: {app}}, args: []string{"start-here", "ops", "--off"}, letArgs: true,
			says: "ops no longer starts or stops agents on laptop", after: []string{pool.StartMine}},
		{name: "with arguments", args: []string{"start-here", "ops", app, "--args"}, says: "ops may give the agents it starts on laptop arguments of their own",
			after: []string{opsID}, in: []string{app}, hasArgs: true},
		{name: "arguments taken back, the folders kept", list: []string{opsID}, folders: map[string][]string{opsID: {app}}, letArgs: true, args: []string{"start-here", "ops", "--no-args"},
			says: "ops starts agents on laptop with no arguments of its own", after: []string{opsID}, in: []string{app}},
		{name: "arguments, and off", list: []string{opsID}, folders: map[string][]string{opsID: {app}}, letArgs: true, args: []string{"start-here", "ops", "--off", "--args"},
			says: "use one of --args, --no-args, and --off", after: []string{opsID}, in: []string{app}, hasArgs: true},
		{name: "off, on someone else's machine that lets its owner's", owner: "Bob", list: []string{samID, pool.StartMine}, args: []string{"start-here", "sam", "--off"},
			says: "sam no longer starts or stops agents on laptop", after: []string{pool.StartMine}},
		{name: "off, on its person's machine that lets its owner's", owner: "Ada", list: []string{samID, pool.StartMine}, args: []string{"start-here", "sam", "--off"},
			says: "which still lets sam in", after: []string{pool.StartMine}},
		{name: "a personal agent on someone else's machine", owner: "Bob", args: []string{"start-here", "sam"}, says: "sam was not given laptop"},
		{name: "a personal agent on its person's machine", owner: "Ada", args: []string{"start-here", "sam", app},
			says: "sam may start and stop agents on laptop", after: []string{samID}, in: []string{app}},
		{name: "a removed agent the list keeps", fail: errors.New("launchd said no"), list: []string{opsID}, folders: map[string][]string{opsID: {app}}, args: []string{"remove", "ops"},
			says: "laptop still lets an agent named ops start agents on it: launchd said no", after: []string{opsID}, in: []string{app}},
		{name: "a removed agent", list: []string{"agent-ops", opsID}, folders: map[string][]string{opsID: {app}}, args: []string{"remove", "ops"}, says: "laptop no longer lets ops start agents on it"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ops := ops
			ops.ByName = tc.byName
			srv := newAgentsServer(t, hireapi.List{Agents: []hireapi.Status{ops, sam}})
			srv.owner, srv.folders = tc.owner, maps.Clone(tc.folders)
			if tc.letArgs {
				srv.args = []string{opsID}
			}
			if tc.byArgs {
				srv.args = []string{"agent-ops"}
			}
			srv.keepsList(tc.fail, tc.list...)
			out, err := srv.run(t, &scripted{}, tc.args...)
			if err != nil {
				out += err.Error()
			}
			if !strings.Contains(out, tc.says) {
				t.Fatalf("it said %q, want %q", out, tc.says)
			}
			who := opsID
			if len(tc.args) > 1 && tc.args[1] == "sam" {
				who = samID
			}
			if !slices.Equal(srv.starters, tc.after) || !slices.Equal(srv.folders[who], tc.in) {
				t.Fatalf("the list is %v and its folders %v, want %v and %v", srv.starters, srv.folders[who], tc.after, tc.in)
			}
			if has := slices.Contains(srv.args, who); has != tc.hasArgs {
				t.Fatalf("it may give arguments: %v, want %v", has, tc.hasArgs)
			}
			if tc.byArgs && !tc.hasArgs && slices.Contains(srv.args, "agent-ops") {
				t.Fatal("its machine's name may still give arguments")
			}
		})
	}
}

func TestCreateShowsAndOpensPendingAppInstallLinks(t *testing.T) {
	app := hireapi.StatusApp{
		Kind:       "chat",
		Title:      "TeamChat",
		Name:       "ops",
		InstallURL: "https://chat.example/approve/ops",
	}

	var opened []string
	oldOpen := openBrowser
	openBrowser = func(link string) error {
		opened = append(opened, link)
		return nil
	}
	t.Cleanup(func() { openBrowser = oldOpen })

	// 1. Flag path (`cdrop hire create ops`): prints and opens the link.
	srv := newAgentsServer(t, hireapi.List{ServerModel: true, ServerSandbox: true})
	srv.apps = []hireapi.StatusApp{app}
	out, err := srv.run(t, &scripted{}, "create", "ops")
	if err != nil {
		t.Fatalf("create ops: %v\n%s", err, out)
	}
	if !strings.Contains(out, "Approve ops on TeamChat:") || !strings.Contains(out, app.InstallURL) {
		t.Fatalf("create ops output missing install link:\n%s", out)
	}
	if !slices.Equal(opened, []string{app.InstallURL}) {
		t.Fatalf("opened = %v, want [%s]", opened, app.InstallURL)
	}

	// 2. Flag path with --no-open: prints the link and does not open a browser.
	opened = nil
	out, err = srv.run(t, &scripted{}, "create", "ops", "--no-open")
	if err != nil {
		t.Fatalf("create ops --no-open: %v\n%s", err, out)
	}
	if !strings.Contains(out, "Approve ops on TeamChat:") || !strings.Contains(out, app.InstallURL) {
		t.Fatalf("create ops --no-open output missing install link:\n%s", out)
	}
	if len(opened) != 0 {
		t.Fatalf("--no-open opened browser: %v", opened)
	}

	// 3. Interactive wizard path (`cdrop hire create`): notes and opens the link.
	opened = nil
	srv = newAgentsServer(t, hireapi.List{ServerModel: true, ServerSandbox: true})
	srv.apps = []hireapi.StatusApp{app}
	s := &scripted{answers: map[string][]any{
		"Name It": {"ops"},

		"Which Model?":               {0},
		"Which Agents Can It Reach?": {0},
	}}
	if _, err := srv.run(t, s, "create"); err != nil {
		t.Fatalf("wizard create: %v", err)
	}
	notes := strings.Join(s.notes, "\n")
	if !strings.Contains(notes, "Approve ops on TeamChat") || !strings.Contains(notes, app.InstallURL) {
		t.Fatalf("wizard notes missing install link:\n%s", notes)
	}
	if !slices.Equal(opened, []string{app.InstallURL}) {
		t.Fatalf("wizard opened = %v, want [%s]", opened, app.InstallURL)
	}

	// 4. Interactive wizard path with --no-open: notes the link and does not open a browser.
	opened = nil
	srv = newAgentsServer(t, hireapi.List{ServerModel: true, ServerSandbox: true})
	srv.apps = []hireapi.StatusApp{app}
	s = &scripted{answers: map[string][]any{
		"Name It": {"ops"},

		"Which Model?":               {0},
		"Which Agents Can It Reach?": {0},
	}}
	if _, err := srv.run(t, s, "create", "--no-open"); err != nil {
		t.Fatalf("wizard create --no-open: %v", err)
	}
	notes = strings.Join(s.notes, "\n")
	if !strings.Contains(notes, "Approve ops on TeamChat") || !strings.Contains(notes, app.InstallURL) {
		t.Fatalf("wizard --no-open notes missing install link:\n%s", notes)
	}
	if len(opened) != 0 {
		t.Fatalf("wizard --no-open opened browser: %v", opened)
	}
}

// A sign-in that serves no model is not what a new agent starts on, as the server skips it: the wizard names
// what the server will use.
func TestTheWizardNamesNoSubscriptionThatServesNothing(t *testing.T) {
	bare := hireapi.SavedItem{Kind: "openai_codex", Subscription: true, Name: "ChatGPT"}
	key := hireapi.SavedItem{Kind: "anthropic", Model: "claude-sonnet-5-5"}
	if model, _ := savedFor(hireapi.Credentials{Mine: &[]hireapi.SavedItem{bare, key}}); model != "" {
		t.Fatalf("with a sign-in that serves nothing and a saved key: %q, want no legacy key", model)
	}
	bare.Models, bare.Model = []hireapi.SubModel{{ID: "openai/gpt-6.3-astra", Name: "gpt-6.3-astra"}}, "openai/gpt-6.3-astra"
	if model, _ := savedFor(hireapi.Credentials{Mine: &[]hireapi.SavedItem{bare, key}}); model != "" {
		t.Fatalf("with a sign-in that serves a model: %q, want no automatic subscription", model)
	}
}
