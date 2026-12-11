package persistent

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

	"contextdrop.dev/context-drop/extension"
	"contextdrop.dev/context-drop/internal/extensions"
	"contextdrop.dev/context-drop/internal/pool"
)

// script is a person at the wizard: for each page's title, what they answer, in the order the page comes
// up. An int picks an option, a string is typed, and []string are the items checked.
type script struct {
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

func (s *script) next(title string) any {
	s.t.Helper()
	s.asked = append(s.asked, title)
	q := s.answers[title]
	if len(q) == 0 {
		s.t.Fatalf("the wizard asked %q, which the script has no answer for (asked so far: %v)", title, s.asked)
	}
	s.answers[title] = q[1:]
	return q[0]
}

func (s *script) Choose(title, _ string, options []string, _ int) (int, error) {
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

func (s *script) Ask(title, _, _ string, validate func(string) error) (string, error) {
	v := s.next(title).(string)
	if validate != nil {
		if err := validate(v); err != nil {
			s.t.Fatalf("%q refused %q: %v", title, v, err)
		}
	}
	return v, nil
}

func (s *script) Secret(title, desc string, validate func(string) error) (string, error) {
	return s.Ask(title, desc, "", validate)
}

func (s *script) Pick(title, _ string, items []string, _ []bool) ([]bool, error) {
	want := s.next(title).([]string)
	on := make([]bool, len(items))
	for i, it := range items {
		for _, w := range want {
			on[i] = on[i] || it == w
		}
	}
	return on, nil
}

func (s *script) Work(title string, work func(context.Context, func(...string)) error) error {
	err := work(context.Background(), func(lines ...string) { s.said = append(s.said, lines...) })
	if title == s.leaves {
		return extensions.ErrAborted
	}
	return err
}

func (s *script) Forget(titles ...string) { s.forgot = append(s.forgot, titles...) }
func (s *script) Done(label, value string) {
	if s.done == nil {
		s.done = map[string]string{}
	}
	s.done[label] = value
}
func (s *script) Note(text string) { s.notes = append(s.notes, text) }
func (s *script) Close()           { s.closed = true }

// agentsServer is an org server as the agent commands see it: it lists what it was told to, and keeps what it
// was sent. refuse answers the next creates and edits with errors, in order.
type agentsServer struct {
	mu     sync.Mutex
	list   List
	sent   []Settings
	refuse []*pool.Error
	url    string
	// by is the machine the server records as having made an agent.
	by string
	// slack is the org's Slack as the server says it, nil for a server without Slack; slackCalls are what
	// was asked of it.
	slack      *slackStatus
	slackCalls []string
	// tokenLost says Slack has revoked the configuration token the server holds, which the next bot finds out.
	tokenLost bool
	// botStuck leaves the agent's bot never approved in Slack.
	botStuck bool
	// bot is the Slack bot an agent has, as the server lists it, nil for none; what is asked of it is
	// among slackCalls. botKept has Slack refuse to delete it.
	bot      *bot
	botKept  bool
	moreBots []bot // others the same agent has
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

// TestMain keeps the wizard's links out of a real browser, and its waits short.
func TestMain(m *testing.M) {
	openLink = func(link string) error {
		opened.Lock()
		defer opened.Unlock()
		opened.links = append(opened.links, link)
		return nil
	}
	slackEvery = time.Millisecond
	os.Exit(m.Run())
}

// opened are the links the wizard opened in the browser.
var opened struct {
	sync.Mutex
	links []string
}

func openedSince(n int) []string {
	opened.Lock()
	defer opened.Unlock()
	return slices.Clone(opened.links[n:])
}

func newAgentsServer(t *testing.T, list List) *agentsServer {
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
		case "/v1/acme/agents/create", "/v1/acme/agents/edit":
			var in Settings
			_ = json.NewDecoder(r.Body).Decode(&in)
			a.sent = append(a.sent, in)
			// As the server does: a computer first, then anything the test has it refuse.
			if strings.HasSuffix(r.URL.Path, "/create") && !a.list.ServerSandbox && in.E2BKey == "" {
				extension.WriteError(w, http.StatusBadRequest, "e2b_required", "this server has no E2B account")
				return
			}
			if in.E2BKey == "e2b_wrong" {
				extension.WriteError(w, http.StatusBadRequest, "e2b_required", "E2B did not take that key: 401: Invalid API key")
				return
			}
			if len(a.refuse) > 0 {
				e := a.refuse[0]
				a.refuse = a.refuse[1:]
				if e != nil {
					extension.WriteError(w, http.StatusBadGateway, e.Code, e.Message)
					return
				}
			}
			m := in.Model
			if m.Model == "" {
				m.Model = "server-model"
			}
			st := Status{Name: in.Name, Agent: Machine(in.Name) + "/pi-0a1b2c3d", Personal: in.Personal, Model: m, Machines: in.Machines, By: a.by, At: time.Now()}
			if strings.HasSuffix(r.URL.Path, "/create") {
				a.list.Agents = append(a.list.Agents, st)
			}
			_ = json.NewEncoder(w).Encode(st)
		case "/v1/acme/slack/status":
			if a.slack == nil {
				http.NotFound(w, r)
				return
			}
			_ = json.NewEncoder(w).Encode(a.slack)
		case "/v1/acme/slack/install":
			a.slackCalls = append(a.slackCalls, "install")
			a.slack.Installed = true // approved as soon as it is asked
			_ = json.NewEncoder(w).Encode(map[string]string{"url": "https://slack.example/install"})
		case "/v1/acme/slack/setup":
			var in map[string]string
			_ = json.NewDecoder(r.Body).Decode(&in)
			a.slackCalls = append(a.slackCalls, "setup "+in["refresh_token"])
			kept := a.slack.AppID != ""
			a.slack.BotsReady, a.slack.Installed, a.slack.InstalledAppID = true, true, "A0ORG"
			_ = json.NewEncoder(w).Encode(map[string]any{"app_id": "A0ORG", "install_url": "https://slack.example/org-app", "kept": kept})
		case "/v1/acme/slack/bots":
			var in map[string]string
			_ = json.NewDecoder(r.Body).Decode(&in)
			if !a.slack.BotsReady {
				extension.WriteError(w, http.StatusBadRequest, "bad_request", "no configuration token")
				return
			}
			if a.tokenLost {
				// Slack no longer takes the token: the server forgets it, and says so.
				a.tokenLost, a.slack.BotsReady = false, false
				extension.WriteError(w, http.StatusBadGateway, "slack_token", "Slack no longer takes the configuration token")
				return
			}
			if in["op"] == "create" {
				a.slackCalls = append(a.slackCalls, "bot "+in["name"]+" for "+in["persistent"])
				_ = json.NewEncoder(w).Encode(map[string]any{"bots": []bot{{AppID: "A0BOT", Name: in["name"], InstallURL: "https://slack.example/bot"}}})
				return
			}
			if a.bot != nil {
				if in["op"] != "list" {
					a.slackCalls = append(a.slackCalls, strings.TrimSpace("bot "+in["op"]+" "+in["name"]+" "+in["new_name"]))
				}
				if in["op"] == "delete" && a.botKept {
					extension.WriteError(w, http.StatusBadGateway, "slack", "slack apps.manifest.delete: ratelimited")
					return
				}
				_ = json.NewEncoder(w).Encode(map[string]any{"bots": append([]bot{*a.bot}, a.moreBots...)})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"bots": []bot{{AppID: "A0BOT", Name: "ops", Installed: !a.botStuck}}})
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	a.url = srv.URL
	return a
}

// run runs `cdrop agent ARGS` for a person at a terminal who answers as the script says.
func (a *agentsServer) run(t *testing.T, s *script, args ...string) (string, error) {
	t.Helper()
	s.t = t
	env := extensions.CLI{
		Org: func() (pool.Membership, error) {
			return pool.Membership{Server: a.url, Org: "acme", Machine: "laptop", Credential: "c"}, nil
		},
		Wizard:       func(*cobra.Command, string) extensions.Wizard { return s },
		LetStart:     a.letStart,
		Starters:     func() ([]string, bool) { return a.starters, a.letStart != nil },
		StartFolders: func(who string) ([]string, []string) { return a.folders[who], a.shared },
		SetStartFolders: func(who string, dirs []string) error {
			if a.folders == nil {
				a.folders = map[string][]string{}
			}
			a.folders[who] = dirs
			return nil
		},
		StartArgs: func(who string) bool { return slices.Contains(a.args, who) },
		SetStartArgs: func(who string, on bool) error {
			a.args = slices.DeleteFunc(a.args, func(w string) bool { return w == who })
			if on {
				a.args = append(a.args, who)
			}
			return nil
		},
	}
	cmd := Command(env)
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&out)
	cmd.SetArgs(args)
	err := cmd.Execute()
	return out.String(), err
}

// With no name, `agent create` asks for everything, each a list to pick from, and makes what was picked.
func TestCreateWithNoNameAsksForEverythingAndMakesIt(t *testing.T) {
	srv := newAgentsServer(t, List{})
	s := &script{answers: map[string][]any{
		"Name It":                    {"ops"},
		"Who Is It For?":             {"The org"},
		"Which Model?":               {"Anthropic"},
		"Which Anthropic Model?":     {"Claude Opus 5.5"},
		"Anthropic API Key":          {"sk-ant-secret"},
		"Which Agents Can It Reach?": {"Let me choose"},
		"Which Machines?":            {[]string{}, []string{"laptop", "devbox"}}, // none at first: asked again
		"E2B API Key":                {"e2b_org_key"},
	}}
	out, err := srv.run(t, s, "create", "--no-bot")
	if err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	if len(srv.sent) != 1 {
		t.Fatalf("sent %d creates, want 1", len(srv.sent))
	}
	got := srv.sent[0]
	// Every agent has a computer: with no E2B account on the server, the key for it is asked for, not whether.
	want := Settings{Name: "ops", Key: "sk-ant-secret", Model: Model{Provider: "anthropic", Model: "claude-opus-5-5"},
		Machines: []string{"laptop", "devbox"}, E2BKey: "e2b_org_key"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("made %+v, want %+v", got, want)
	}
	if !s.running("ops") || !s.closed {
		t.Fatalf("closed %v, notes %v, said:\n%s", s.closed, s.notes, out)
	}
	// The checklist says what each run of pages came to, in a few words, and never a key.
	if want := map[string]string{"Name": "ops", "For": "the org", "Model": "Claude Opus 5.5 (Anthropic)", "Reaches": "laptop, devbox",
		"Computer": "an E2B sandbox, in your E2B account"}; !reflect.DeepEqual(s.done, want) {
		t.Fatalf("the checklist says %v, want %v", s.done, want)
	}
	for _, page := range []string{"Name It", "Who Is It For?", "Which Model?", "Which Anthropic Model?", "Anthropic API Key", "Which Machines?", "E2B API Key"} {
		if !slices.Contains(s.forgot, page) {
			t.Errorf("the page %q is left in the checklist", page)
		}
	}
	// Only a personal agent has machines of its own, so the org's is not offered them.
	if o := s.options["Which Agents Can It Reach?"]; !reflect.DeepEqual(o, []string{"Every machine in the org", "Let me choose"}) {
		t.Fatalf("offered %v for the org's agent", o)
	}
	// A server with no model of its own offers none, and every provider's models are there to pick.
	if o := s.options["Which Model?"]; len(o) != len(providerChoices)+1 || strings.Contains(o[0], "server") {
		t.Fatalf("offered %v", o)
	}
}

// A model the server could not reach is said on the page, and another is picked without starting over.
func TestAModelThatDoesNotAnswerIsPickedAgain(t *testing.T) {
	srv := newAgentsServer(t, List{ServerModel: true, ServerSandbox: true})
	srv.refuse = []*pool.Error{{Code: "model", Message: `openai did not answer as gpt-6.2-sol: model_error: 401 {"error":{"message":"Incorrect API key provided","type":"invalid_request_error"}}`}}
	s := &script{answers: map[string][]any{
		"Name It":                    {"ops"},
		"Who Is It For?":             {"Just me"},
		"Which Model?":               {"OpenAI", "This server's model"},
		"Which OpenAI Model?":        {"GPT-6.2 Sol"},
		"OpenAI API Key":             {"sk-wrong"},
		"Which Agents Can It Reach?": {"Only my machines"},
		"That Model Did Not Work":    {"Choose another"},
	}}
	out, err := srv.run(t, s, "create", "--no-bot")
	if err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	if len(srv.sent) != 2 {
		t.Fatalf("sent %d creates, want the refused one and another", len(srv.sent))
	}
	first, second := srv.sent[0], srv.sent[1]
	if first.Model.Model != "gpt-6.2-sol" || first.Key != "sk-wrong" || !first.Personal || !reflect.DeepEqual(first.Machines, []string{"mine"}) {
		t.Fatalf("first %+v", first)
	}
	// The checklist names the model that was settled on, not the one that was refused.
	if s.done["Model"] != "this server's" || !slices.Contains(s.forgot, "That Model Did Not Work") {
		t.Fatalf("the checklist says %v, having forgotten %v", s.done, s.forgot)
	}
	// The server's own model: no key and no model named. What was answered before is kept.
	if second.Key != "" || second.Model != (Model{}) || !second.Personal || second.E2BKey != "" {
		t.Fatalf("second %+v", second)
	}
}

// running reports whether the wizard's notes say the agent is made and running.
func (s *script) running(name string) bool {
	return slices.ContainsFunc(s.notes, func(n string) bool { return strings.Contains(n, name+" is running as agent-"+name+"/") })
}

// onServerModel answers the pages for the org's agent on the server's own model.
func onServerModel() map[string][]any {
	return map[string][]any{
		"Name It":                    {"ops"},
		"Who Is It For?":             {"The org"},
		"Which Model?":               {"This server's model"},
		"Which Agents Can It Reach?": {"Every machine"},
	}
}

// Someone who leaves while the server makes the agent is told of the agent it made, not that nothing
// changed.
func TestLeavingWhileItIsMadeStillSaysItWasMade(t *testing.T) {
	srv := newAgentsServer(t, List{ServerModel: true, ServerSandbox: true})
	s := &script{leaves: "Making ops", answers: onServerModel()}
	out, err := srv.run(t, s, "create", "--no-bot")
	if err != nil || !s.running("ops") {
		t.Fatalf("%v, notes %v\n%s", err, s.notes, out)
	}
	// One another machine made under the name meanwhile is not this command's.
	srv.list.Agents, srv.by = nil, "someone-elses"
	s = &script{leaves: "Making ops", answers: onServerModel()}
	if out, err := srv.run(t, s, "create", "--no-bot"); err == nil || s.running("ops") {
		t.Fatalf("another machine's agent was reported as made here: %v\n%s", err, out)
	}
	// Where it was not made, they are told to look, not that nothing happened.
	srv.list.Agents, srv.by = nil, "laptop"
	srv.refuse = []*pool.Error{{Code: "failed", Message: "the database is down"}}
	s = &script{leaves: "Making ops", answers: onServerModel()}
	if _, err := srv.run(t, s, "create", "--no-bot"); err == nil || !strings.Contains(err.Error(), "cdrop agent list") {
		t.Fatalf("left with nothing made: %v, want a pointer to `cdrop agent list`", err)
	}
}

// The wizard ends by asking how people reach the agent on Slack, and does all of what is picked. A bot
// of its own, in an org on the shared app, takes the one token Slack wants: then the org's app and the
// bot are made, and each approval is opened and waited for.
func TestTheWizardSetsUpTheAgentsOwnSlackBot(t *testing.T) {
	srv := newAgentsServer(t, List{ServerModel: true, ServerSandbox: true})
	srv.slack = &slackStatus{Configured: true, Installed: true} // on the shared app
	before := len(openedSince(0))
	answers := onServerModel()
	answers["How Do People Reach It on Slack?"] = []any{"Its own bot, @ops"}
	answers["Name the Org's Slack App"] = []any{"Acme Agents"}
	answers["Slack Configuration Token"] = []any{"xoxe-refresh"}
	s := &script{answers: answers}
	out, err := srv.run(t, s, "create")
	if err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	if want := []string{"setup xoxe-refresh", "bot ops for ops"}; !reflect.DeepEqual(srv.slackCalls, want) {
		t.Fatalf("asked Slack for %v, want %v", srv.slackCalls, want)
	}
	// The page to make the token on, then each approval.
	if got, want := openedSince(before), []string{slackTokens, "https://slack.example/org-app", "https://slack.example/bot"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("opened %v, want %v", got, want)
	}
	if o := s.options["How Do People Reach It on Slack?"]; !reflect.DeepEqual(o, []string{
		"As the org's app, which is connected", "Its own bot, @ops  (takes a token from Slack, once for the org)", "Not on Slack for now"}) {
		t.Fatalf("offered %v", o)
	}
	if !slices.ContainsFunc(s.notes, func(n string) bool { return strings.Contains(n, "@mention or DM @ops") }) {
		t.Fatalf("notes %v, want how people reach it", s.notes)
	}
}

// An org not on Slack yet connects with one click from the wizard; Slack going wrong leaves the agent
// made, with how to finish.
func TestTheWizardConnectsSlackAndAFailureLeavesTheAgentMade(t *testing.T) {
	srv := newAgentsServer(t, List{ServerModel: true, ServerSandbox: true})
	srv.slack = &slackStatus{Configured: true}
	answers := onServerModel()
	answers["How Do People Reach It on Slack?"] = []any{"As the org's app: connect Slack"}
	s := &script{answers: answers}
	if out, err := srv.run(t, s, "create"); err != nil || !reflect.DeepEqual(srv.slackCalls, []string{"install"}) {
		t.Fatalf("%v, asked Slack for %v\n%s", err, srv.slackCalls, out)
	}

	// A token Slack will not take: the agent is made all the same, and the person is told how to finish.
	srv = newAgentsServer(t, List{ServerModel: true, ServerSandbox: true})
	srv.slack = &slackStatus{} // no shared app, nothing set up
	answers = onServerModel()
	answers["How Do People Reach It on Slack?"] = []any{"Its own bot, @ops"}
	answers["Name the Org's Slack App"] = []any{"Acme Agents"}
	answers["Slack Configuration Token"] = []any{"xoxe-refresh"}
	s = &script{answers: answers, leaves: "Making the Org's Slack App"}
	out, err := srv.run(t, s, "create")
	if err != nil || !s.running("ops") {
		t.Fatalf("%v, notes %v\n%s", err, s.notes, out)
	}
	if !slices.ContainsFunc(s.notes, func(n string) bool {
		return strings.Contains(n, "Slack is not finished") && strings.Contains(n, "cdrop agent slack ops")
	}) {
		t.Fatalf("notes %v, want how to finish Slack", s.notes)
	}
}

// The server may hold a configuration token Slack has since revoked, which it finds out only when it makes
// the bot. The wizard then asks for a new token, and nothing else, since the org keeps its app, and makes
// the bot with it.
func TestTheWizardAsksForANewTokenWhenSlackRevokedTheServers(t *testing.T) {
	srv := newAgentsServer(t, List{ServerModel: true, ServerSandbox: true})
	srv.slack = &slackStatus{Configured: true, Installed: true, InstalledAppID: "A0ORG", AppID: "A0ORG", BotsReady: true}
	srv.tokenLost = true
	answers := onServerModel()
	answers["How Do People Reach It on Slack?"] = []any{"Its own bot, @ops"}
	answers["Slack Configuration Token"] = []any{"xoxe-new"}
	s := &script{answers: answers}
	out, err := srv.run(t, s, "create")
	if err != nil || !reflect.DeepEqual(srv.slackCalls, []string{"setup xoxe-new", "bot ops for ops"}) {
		t.Fatalf("%v, asked Slack for %v\n%s", err, srv.slackCalls, out)
	}
	if slices.ContainsFunc(s.notes, func(n string) bool { return strings.Contains(n, "Slack is not finished") }) {
		t.Fatalf("notes %v, want Slack finished", s.notes)
	}
}

// A bot that was made and never approved is finished by installing it, not by making it again, which is
// refused; and the approval that was open is kept. Leaving the Slack page says how to do it later.
func TestSlackLeftUnfinishedSaysWhatIsLeft(t *testing.T) {
	defer func(d time.Duration) { slackWait = d }(slackWait)
	slackWait = 20 * time.Millisecond
	srv := newAgentsServer(t, List{ServerModel: true, ServerSandbox: true})
	srv.slack = &slackStatus{Configured: true, Installed: true, BotsReady: true}
	srv.botStuck = true
	answers := onServerModel()
	answers["How Do People Reach It on Slack?"] = []any{"Its own bot, @ops"}
	s := &script{answers: answers}
	if out, err := srv.run(t, s, "create"); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	if !slices.ContainsFunc(s.notes, func(n string) bool {
		return strings.Contains(n, "  cdrop agent slack ops") && strings.Contains(n, "https://slack.example/bot") && !strings.Contains(n, "cdrop slack setup")
	}) {
		t.Fatalf("notes %v, want installing the bot that was made, and its link", s.notes)
	}

	srv = newAgentsServer(t, List{ServerModel: true, ServerSandbox: true})
	srv.slack = &slackStatus{Configured: true}
	answers = onServerModel()
	answers["How Do People Reach It on Slack?"] = []any{extensions.ErrAborted}
	s = &script{answers: answers}
	out, err := srv.run(t, s, "create")
	if err != nil || !s.running("ops") {
		t.Fatalf("%v, notes %v\n%s", err, s.notes, out)
	}
	// Not on Slack yet: setup connects the org, and then the agent gets its bot.
	if !slices.ContainsFunc(s.notes, func(n string) bool {
		return strings.Contains(n, "  cdrop slack setup\n  cdrop agent slack ops")
	}) {
		t.Fatalf("notes %v, want how to put it on Slack later", s.notes)
	}
}

// Changing the E2B key of an agent that has a computer says that the computer does not move, and asks
// before throwing it away.
func TestChangingTheE2BKeyAsksBeforeThrowingTheComputerAway(t *testing.T) {
	srv := newAgentsServer(t, List{ServerSandbox: true, Agents: []Status{{Name: "ops", Sandbox: true, Model: Model{Provider: "anthropic", Model: "claude-sonnet-5-5"}}}})
	s := &script{answers: map[string][]any{
		"Change What About ops?": {"The E2B key"},
		"Move Its Computer?":     {"Keep the computer"},
	}}
	if out, err := srv.run(t, s, "edit", "ops"); err != nil || len(srv.sent) != 0 {
		t.Fatalf("keeping its computer sent %v: %v\n%s", srv.sent, err, out)
	}
	s = &script{answers: map[string][]any{
		"Change What About ops?": {"The E2B key"},
		"Move Its Computer?":     {"Throw it away"},
		"E2B API Key":            {"e2b_other"},
	}}
	if out, err := srv.run(t, s, "edit", "ops"); err != nil || len(srv.sent) != 1 || srv.sent[0].E2BKey != "e2b_other" {
		t.Fatalf("sent %+v: %v\n%s", srv.sent, err, out)
	}
}

// `agent edit NAME` with no flags asks what to change. Another model from the same provider runs on the
// key the agent already has.
func TestEditWithNoFlagsChangesTheModelAndKeepsTheKey(t *testing.T) {
	srv := newAgentsServer(t, List{Agents: []Status{{Name: "ops", Model: Model{Provider: "anthropic", Model: "claude-sonnet-5-5"}, OwnKey: true}}})
	s := &script{answers: map[string][]any{
		"Change What About ops?": {"Its model"},
		"Which Model?":           {"Anthropic"},
		"Which Anthropic Model?": {"Claude Haiku 5.5"},
		"Which Key?":             {"The key it has"},
	}}
	out, err := srv.run(t, s, "edit", "ops")
	if err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	want := Settings{Name: "ops", Model: Model{Provider: "anthropic", Model: "claude-haiku-5-5"}}
	if len(srv.sent) != 1 || !reflect.DeepEqual(srv.sent[0], want) {
		t.Fatalf("sent %+v, want %+v", srv.sent, want)
	}
	if o := s.options["Which Model?"]; !strings.HasPrefix(o[0], "Keep claude-sonnet-5-5") {
		t.Fatalf("offered %v, want keeping the model it has first", o)
	}

	// Flags say all of it: nothing is asked.
	s = &script{answers: map[string][]any{}}
	if out, err := srv.run(t, s, "edit", "ops", "--machines", "laptop"); err != nil || len(s.asked) != 0 {
		t.Fatalf("with flags it asked %v: %v\n%s", s.asked, err, out)
	}
}

// An E2B key that E2B will not take is said on the page, and another is asked for.
func TestAnE2BKeyThatIsRefusedIsAskedForAgain(t *testing.T) {
	srv := newAgentsServer(t, List{ServerModel: true})
	answers := onServerModel()
	answers["E2B API Key"] = []any{"e2b_wrong", "e2b_right"}
	answers["That E2B Key Did Not Work"] = []any{"Try another"}
	s := &script{answers: answers}
	out, err := srv.run(t, s, "create", "--no-bot")
	if err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	if len(srv.sent) != 2 || srv.sent[0].E2BKey != "e2b_wrong" || srv.sent[1].E2BKey != "e2b_right" {
		t.Fatalf("sent %+v", srv.sent)
	}
}

// With a name, `agent create` asks only for a model, and only where the server has none.
func TestCreateWithANameAsksOnlyForAModelTheServerLacks(t *testing.T) {
	srv := newAgentsServer(t, List{})
	srv.refuse = []*pool.Error{{Code: "key_required", Message: "this server has no model of its own"}}
	s := &script{answers: map[string][]any{
		"E2B API Key":         {"e2b_org_key"},
		"Which Model?":        {"Google"},
		"Which Google Model?": {"Gemini 4 Neon"},
		"Google API Key":      {"AIza-key"},
	}}
	out, err := srv.run(t, s, "create", "ops", "--no-bot")
	if err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	// It is refused for want of a computer's key, then of a model, and is asked for each in turn.
	last := srv.sent[len(srv.sent)-1]
	if last.Model != (Model{Provider: "google", Model: "gemini-4-neon"}) || last.Key != "AIza-key" || last.E2BKey != "e2b_org_key" {
		t.Fatalf("sent %+v", srv.sent)
	}
}

// A provider's refusal reads as its sentence, not the JSON it came in.
func TestAProvidersRefusalReadsAsASentence(t *testing.T) {
	got := why(&pool.Error{Code: "model", Message: `anthropic did not answer as claude-opus-5-5: model_error: 401 {"type":"error","error":{"type":"authentication_error","message":"invalid x-api-key"},"request_id":"req_1"}`})
	if want := "anthropic did not answer as claude-opus-5-5: model_error: 401: invalid x-api-key"; got != want {
		t.Fatalf("%q, want %q", got, want)
	}
	if got := why(&pool.Error{Code: "model", Message: "openai did not answer as gpt-6.2-sol: the model did not answer within 90 seconds"}); !strings.HasSuffix(got, "within 90 seconds") {
		t.Fatalf("a plain error was changed: %q", got)
	}
}

// The models offered come from models.json: each provider the worker runs is there with its
// current models, and the first offered is the one the server uses when none is named.
func TestTheModelsOfferedAreTheCatalogsWithTheUsualOneFirst(t *testing.T) {
	want := map[string][]string{
		"anthropic":  {"claude-sonnet-5-5", "claude-opus-5-5", "claude-fable-5-2", "claude-haiku-5-5"},
		"openai":     {"gpt-6.2-sol", "gpt-6.2-astra", "gpt-6.1-terra", "gpt-6-luna"},
		"google":     {"gemini-flash-latest", "gemini-4-argon", "gemini-4-carbon", "gemini-4-neon", "gemini-4-hydrogen"},
		"xai":        {"grok-4.7"},
		"meta":       {"muse-spark-1.3", "muse-wonder-1.0", "muse-ember-1.0"},
		"openrouter": nil,
		"dari":       {"dari/routing"},
	}
	if len(providerChoices) != len(want) {
		t.Fatalf("%d providers offered, want %d", len(providerChoices), len(want))
	}
	for _, p := range providerChoices {
		var ids []string
		for _, m := range p.models {
			ids = append(ids, m.id)
		}
		if !reflect.DeepEqual(ids, want[p.id]) {
			t.Errorf("%s offers %v, want %v", p.id, ids, want[p.id])
		}
		def, ok := defaultModels[p.id]
		if !ok {
			t.Errorf("%s is offered, and the server knows no such provider", p.id)
		}
		if len(p.models) > 0 && p.models[0].id != def {
			t.Errorf("%s offers %s first, and the server's usual one is %s", p.id, p.models[0].id, def)
		}
	}
	// A model reads with its price.
	if got := providerChoices[1].models[0].name; got != "GPT-6.2 Sol  ($2 in, $10 out per million tokens)" {
		t.Errorf("OpenAI's first reads %q", got)
	}
}

// The name offered for the org's Slack app is one Slack takes, and a longer one is refused on the page
// that asks for it, before the token, which Slack takes only once, is pasted.
func TestTheOrgsSlackAppNameFitsSlack(t *testing.T) {
	long := strings.Repeat("a", 40)
	if appNamed(appName) != nil {
		t.Fatalf("the name offered, %q, is one Slack refuses", appName)
	}
	if appNamed(long) == nil || appNamed(" ") == nil || appNamed("Acme Agents") != nil {
		t.Fatal("want a name of 1 to 35 characters")
	}
}

// opsID is the full ID of the persistent agent ops the stand-in server makes.
const opsID = "agent-ops/pi-0a1b2c3d"

// `agent create` asks whether the agent may start agents on the machine it is made from, and in which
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
			srv := newAgentsServer(t, List{ServerModel: true, ServerSandbox: true})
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
			answers := map[string][]any{"Name It": {"ops"}, "Who Is It For?": {"The org"}, "Which Model?": {"This server's model"}, "Which Agents Can It Reach?": {tc.machines}}
			if tc.machines == "devbox" {
				answers["Which Agents Can It Reach?"], answers["Which Machines?"] = []any{"Let me choose"}, []any{[]string{"devbox"}}
			}
			maps.Copy(answers, tc.answers)
			s := &script{answers: answers}
			if out, err := srv.run(t, s, append([]string{"create", "--no-bot"}, tc.args...)...); err != nil {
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
	ops := Status{Name: "ops", Agent: opsID, Tools: Tools, Machines: []string{All}}
	sam := Status{Name: "sam", Agent: samID, Personal: true, Owner: "Ada", Tools: Tools, Machines: []string{"mine"}}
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
			args: []string{"list"}, says: "no agents on laptop; let it with `cdrop agent start-here ops`", after: []string{"agent-ops"}},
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
			srv := newAgentsServer(t, List{Agents: []Status{ops, sam}})
			srv.owner, srv.folders = tc.owner, maps.Clone(tc.folders)
			if tc.letArgs {
				srv.args = []string{opsID}
			}
			if tc.byArgs {
				srv.args = []string{"agent-ops"}
			}
			srv.keepsList(tc.fail, tc.list...)
			out, err := srv.run(t, &script{}, tc.args...)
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

// `agent slack NAME` is a persistent agent's Slack bot from the one command: it makes the bot, named for
// the agent unless told otherwise, finishes one that was made and never approved, and renames or removes
// the one it has. Nobody says the agent's name twice.
func TestAgentSlackGivesFinishesRenamesAndRemovesAnAgentsBot(t *testing.T) {
	ops := Status{Name: "ops", Agent: "agent-ops/pi-0a1b2c3d", Tools: Tools, Machines: []string{All}}
	its := func(installed bool) *bot {
		return &bot{AppID: "A0BOT", Name: "ops", Agent: "agent-ops/pi-0a1b2c3d", Installed: installed, InstallURL: "https://slack.example/bot"}
	}
	for _, tc := range []struct {
		name  string
		bot   *bot
		kept  bool // Slack refuses to delete the bot
		more  bool // the agent has a second bot, Ops2
		args  []string
		calls []string
		says  string
	}{
		{name: "no bot yet", args: []string{"slack", "ops"}, calls: []string{"bot ops for ops"}, says: "https://slack.example/bot"},
		{name: "with another name in Slack", args: []string{"slack", "ops", "--as", "Operations"}, calls: []string{"bot Operations for ops"}, says: "Approve @Operations"},
		{name: "made and never approved", bot: its(false), args: []string{"slack", "ops"}, calls: []string{"bot install ops"}, says: "https://slack.example/bot"},
		{name: "already on Slack", bot: its(true), args: []string{"slack", "ops"}, says: "ops is on Slack as @ops"},
		{name: "on Slack, made before bots could open files", bot: &bot{AppID: "A0BOT", Name: "ops", Agent: "agent-ops/pi-0a1b2c3d", Installed: true, Outdated: true, InstallURL: "https://slack.example/bot"},
			args: []string{"slack", "ops"}, calls: []string{"bot install ops"}, says: "Approve @ops again in Slack, so it can open the images people send ops"},
		{name: "renamed", bot: its(true), args: []string{"slack", "ops", "--rename", "Ops2"}, calls: []string{"bot rename ops Ops2"}, says: "now @Ops2"},
		{name: "removed", bot: its(true), args: []string{"slack", "ops", "--remove"}, calls: []string{"bot delete ops"}, says: "Deleted ops's Slack bot @ops"},
		{name: "not removed", bot: its(true), kept: true, args: []string{"slack", "ops", "--remove"}, calls: []string{"bot delete ops"}, says: "ops still has its Slack bot @ops"},
		{name: "another name for a bot it has", bot: its(true), args: []string{"slack", "ops", "--as", "Operations"}, says: "--rename"},
		{name: "archived", bot: &bot{AppID: "A0BOT", Name: "ops", Agent: "agent-ops/pi-0a1b2c3d", Installed: true, Archived: true}, args: []string{"slack", "ops"},
			calls: []string{"bot restart ops"}, says: "delivers to ops again"},
		{name: "removed, with a second bot", bot: its(true), more: true, args: []string{"slack", "ops", "--remove"}, calls: []string{"bot delete ops", "bot delete Ops2"},
			says: "Deleted ops's Slack bot @Ops2"},
		{name: "two bots", bot: its(true), more: true, args: []string{"slack", "ops", "--rename", "Ops3"}, says: "ops has 2 Slack bots (@ops, @Ops2)"},
		{name: "nothing to remove", args: []string{"slack", "ops", "--remove"}, says: "ops has no Slack bot"},
		{name: "no such agent", args: []string{"slack", "sam"}, says: "no persistent agent named sam"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := newAgentsServer(t, List{Agents: []Status{ops}})
			srv.slack, srv.bot, srv.botStuck, srv.botKept = &slackStatus{Configured: true, Installed: true, BotsReady: true, AppID: "A0ORG"}, tc.bot, true, tc.kept
			if tc.more {
				srv.moreBots = []bot{{AppID: "A0BOT2", Name: "Ops2", Agent: "agent-ops/pi-0a1b2c3d", Installed: true}}
			}
			out, err := srv.run(t, &script{}, append(tc.args, "--no-open")...)
			if err != nil {
				out += err.Error()
			}
			if failed := slices.Contains([]string{"not removed", "another name for a bot it has", "no such agent", "two bots"}, tc.name); failed != (err != nil) {
				t.Fatalf("it ended with %v", err)
			}
			if !strings.Contains(out, tc.says) || !slices.Equal(srv.slackCalls, tc.calls) {
				t.Fatalf("it said %q and asked Slack for %v, want %q and %v", out, srv.slackCalls, tc.says, tc.calls)
			}
		})
	}
}
