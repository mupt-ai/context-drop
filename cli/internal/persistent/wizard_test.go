package persistent

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/spf13/cobra"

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
	closed  bool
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
func (s *script) Note(string)             {}
func (s *script) Close()                  { s.closed = true }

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
			_ = json.NewEncoder(w).Encode([]pool.MachineInfo{{Name: "laptop"}, {Name: "ci-runner"}, {Name: "devbox"}})
		case "/v1/acme/agents/create", "/v1/acme/agents/edit":
			var in Settings
			_ = json.NewDecoder(r.Body).Decode(&in)
			a.sent = append(a.sent, in)
			if len(a.refuse) > 0 {
				e := a.refuse[0]
				a.refuse = a.refuse[1:]
				extensions.WriteError(w, http.StatusBadGateway, e.Code, e.Message)
				return
			}
			m := in.Model
			if m.Model == "" {
				m.Model = "server-model"
			}
			st := Status{Name: in.Name, Agent: AgentID("acme", in.Name), Personal: in.Personal, Model: m, Machines: in.Machines, By: a.by, At: time.Now()}
			if strings.HasSuffix(r.URL.Path, "/create") {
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

// run runs `cdrop agent ARGS` for a person at a terminal who answers as the script says.
func (a *agentsServer) run(t *testing.T, s *script, args ...string) (string, error) {
	t.Helper()
	s.t = t
	env := extensions.CLI{
		Org: func() (pool.Membership, error) {
			return pool.Membership{Server: a.url, Org: "acme", Machine: "laptop", Credential: "c"}, nil
		},
		Wizard: func(*cobra.Command, string) extensions.Wizard { return s },
	}
	cmd := Command(env)
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&out)
	cmd.SetArgs(append(args, "--no-bot"))
	if args[0] != "create" {
		cmd.SetArgs(args)
	}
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
		"Give It a Computer?":        {"No"},
	}}
	out, err := srv.run(t, s, "create")
	if err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	if len(srv.sent) != 1 {
		t.Fatalf("sent %d creates, want 1", len(srv.sent))
	}
	got := srv.sent[0]
	no := false
	want := Settings{Name: "ops", Key: "sk-ant-secret", Model: Model{Provider: "anthropic", Model: "claude-opus-5-5"},
		Machines: []string{"laptop", "devbox"}, Sandbox: &no}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("made %+v (computer %v), want %+v", got, *got.Sandbox, want)
	}
	if !strings.Contains(out, "Made the org's persistent agent ops") || !s.closed {
		t.Fatalf("closed %v, said:\n%s", s.closed, out)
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
		"Give It a Computer?":        {"Yes"},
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
	if first.Model.Model != "gpt-6.2-sol" || first.Key != "sk-wrong" || !first.Personal || !reflect.DeepEqual(first.Machines, []string{"mine"}) {
		t.Fatalf("first %+v", first)
	}
	// The first model's answers are taken out of the checklist, which would name a key that was not used.
	if want := []string{"That Model Did Not Work", "Which Model?", "Which OpenAI Model?", "OpenAI API Key"}; !reflect.DeepEqual(s.forgot, want) {
		t.Fatalf("forgot %v, want %v", s.forgot, want)
	}
	// The server's own model: no key and no model named. What was answered before is kept.
	if second.Key != "" || second.Model != (Model{}) || !second.Personal || second.Sandbox == nil || !*second.Sandbox {
		t.Fatalf("second %+v", second)
	}
}

// onServerModel answers the pages for the org's agent on the server's own model.
func onServerModel() map[string][]any {
	return map[string][]any{
		"Name It":                    {"ops"},
		"Who Is It For?":             {"The org"},
		"Which Model?":               {"This server's model"},
		"Which Agents Can It Reach?": {"Every machine"},
		"Give It a Computer?":        {"Yes"},
	}
}

// Someone who leaves while the server makes the agent is told of the agent it made, not that nothing
// changed.
func TestLeavingWhileItIsMadeStillSaysItWasMade(t *testing.T) {
	srv := newAgentsServer(t, List{ServerModel: true, ServerSandbox: true})
	s := &script{leaves: "Making ops", answers: onServerModel()}
	out, err := srv.run(t, s, "create")
	if err != nil || !strings.Contains(out, "Made the org's persistent agent ops") {
		t.Fatalf("%v\n%s", err, out)
	}
	// One another machine made under the name meanwhile is not this command's.
	srv.list.Agents, srv.by = nil, "someone-elses"
	s = &script{leaves: "Making ops", answers: onServerModel()}
	if out, err := srv.run(t, s, "create"); err == nil || strings.Contains(out, "Made the org's") {
		t.Fatalf("another machine's agent was reported as made here: %v\n%s", err, out)
	}
	// Where it was not made, they are told to look, not that nothing happened.
	srv.list.Agents, srv.by = nil, "laptop"
	srv.refuse = []*pool.Error{{Code: "failed", Message: "the database is down"}}
	s = &script{leaves: "Making ops", answers: onServerModel()}
	if _, err := srv.run(t, s, "create"); err == nil || !strings.Contains(err.Error(), "cdrop agent list") {
		t.Fatalf("left with nothing made: %v, want a pointer to `cdrop agent list`", err)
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

// With a name, `agent create` asks only for a model, and only where the server has none.
func TestCreateWithANameAsksOnlyForAModelTheServerLacks(t *testing.T) {
	srv := newAgentsServer(t, List{})
	srv.refuse = []*pool.Error{{Code: "key_required", Message: "this server has no model of its own"}}
	s := &script{answers: map[string][]any{
		"Which Model?":        {"Google"},
		"Which Google Model?": {"Gemini 4 Neon"},
		"Google API Key":      {"AIza-key"},
	}}
	out, err := srv.run(t, s, "create", "ops")
	if err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	if len(srv.sent) != 2 || srv.sent[1].Model != (Model{Provider: "google", Model: "gemini-4-neon"}) || srv.sent[1].Key != "AIza-key" {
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

// The models offered are Dari's catalog (models.json): each provider the worker runs is there with its
// current models, and the first offered is the one the server uses when none is named.
func TestTheModelsOfferedAreTheCatalogsWithTheUsualOneFirst(t *testing.T) {
	want := map[string][]string{
		"anthropic":  {"claude-sonnet-5-5", "claude-opus-5-5", "claude-fable-5-2", "claude-haiku-5-5"},
		"openai":     {"gpt-6.2-sol", "gpt-6.2-astra", "gpt-6.1-terra", "gpt-6-luna"},
		"google":     {"gemini-flash-latest", "gemini-4-argon", "gemini-4-carbon", "gemini-4-neon", "gemini-4-hydrogen"},
		"xai":        {"grok-4.7"},
		"meta":       {"muse-spark-1.3", "muse-wonder-1.0", "muse-ember-1.0"},
		"openrouter": nil,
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
