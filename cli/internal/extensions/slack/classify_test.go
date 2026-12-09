package slack

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"contextdrop.dev/context-drop/internal/extensions"
	"contextdrop.dev/context-drop/internal/llm"
)

func TestOnlyASureQuestionIsAsked(t *testing.T) {
	for _, tc := range []struct {
		p   float64
		ask bool
	}{{0.95, true}, {0.7, true}, {0.6, false}, {0.1, false}} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			fmt.Fprintf(w, `{"answers":[{"type":"predicate","name":"q","probability":%v}]}`, tc.p)
		}))
		m := llm.New("k", "")
		m.Base = srv.URL
		ask, err := NewClassifier(m)(context.Background(), "msg")
		srv.Close()
		if err != nil || ask != tc.ask {
			t.Errorf("probability %v: ask %v, %v; want %v", tc.p, ask, err, tc.ask)
		}
	}
	if NewClassifier(nil) != nil {
		t.Error("a classifier without a model")
	}
}

// Whether an agent hears a message nobody tagged takes one call to the model, which answers six small
// questions about it: does it ask something, is it for someone else, does it retell someone, is it only
// social, is it in the agent's area, could the agent help. The questions name the agent, by its bot's name
// too, and carry what it was told to do.
func TestTheModelIsAskedSixQuestionsAboutAMessageInOneCall(t *testing.T) {
	calls := 0
	var got struct {
		Input     string `json:"input"`
		Questions []struct {
			Name, Instructions string
		} `json:"questions"`
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		_ = json.NewDecoder(r.Body).Decode(&got)
		_, _ = w.Write([]byte(`{"answers":[{"type":"predicate","name":"ask","probability":1},{"type":"predicate","name":"other","probability":0},` +
			`{"type":"predicate","name":"quote","probability":0.03},{"type":"predicate","name":"social","probability":0.02},` +
			`{"type":"predicate","name":"domain","probability":0.06},{"type":"predicate","name":"help","probability":0.97}]}`))
	}))
	defer srv.Close()
	m := llm.New("k", "")
	m.Base = srv.URL
	l := extensions.Listener{Agent: "agent-ops/pi-00000000", Name: "ops", Handle: "Deploy Watcher", Prompt: "You keep the deploys of Acme's API green."}
	hear, why, err := NewRelevance(m)(context.Background(), l, "can you see this")
	if err != nil || !hear || why != "" || calls != 1 {
		t.Fatalf("hear %v, why %q, %v, in %d calls; want heard in one", hear, why, err, calls)
	}
	asked := map[string]string{}
	for _, q := range got.Questions {
		asked[q.Name] = q.Instructions
	}
	if got.Input != "can you see this" || len(asked) != 6 {
		t.Fatalf("asked %+v, want the message as written and six questions", got)
	}
	if !strings.Contains(asked["other"], `other than "ops" (also called "Deploy Watcher")`) {
		t.Fatalf("other is %q, want both the agent's names", asked["other"])
	}
	for _, q := range []string{"domain", "help"} {
		if !strings.Contains(asked[q], "You keep the deploys of Acme's API green.") {
			t.Fatalf("%s is %q, want what the agent was told to do", q, asked[q])
		}
	}
	if strings.Contains(relevanceQuestions(extensions.Listener{Name: "ops", Prompt: "x"})[1].Instructions, "also called") {
		t.Fatal("an agent with no other name is given one")
	}
	if NewRelevance(nil) != nil {
		t.Error("relevance without a model")
	}
}

// What the model says decides: a question or request an agent with this job could help with is heard, and
// so is a report in its area that asks nothing, unless the message is for someone else, retells someone,
// or is only social. Each "no" says why, for the counts.
func TestWhatTheModelSaysDecidesWhetherAnAgentHears(t *testing.T) {
	p := func(ask, other, quote, social, domain, help float64) map[string]float64 {
		return map[string]float64{"ask": ask, "other": other, "quote": quote, "social": social, "domain": domain, "help": help}
	}
	for _, tc := range []struct {
		msg  string
		p    map[string]float64
		hear bool
		why  string
	}{
		{"can you see this", p(1, 0.01, 0, 0, 0.06, 0.97), true, ""},
		{"is the server down? getting 502s", p(1, 0, 0, 0, 0.71, 0.82), true, ""},
		{"Slack messages to agents stopped being delivered", p(0.1, 0, 0, 0, 0.93, 0.85), true, ""},
		{"what changed in the last release", p(1, 0, 0.03, 0, 0.39, 0.49), true, ""},
		{"bob can you see this", p(1, 0.97, 0, 0, 0.02, 0.96), false, "addressed_elsewhere"},
		{"maya, can you check the deploy?", p(1, 0.93, 0, 0, 0.94, 0.96), false, "addressed_elsewhere"},
		{"bob said \"can you see this\"", p(1, 0, 1, 0.01, 0, 0.94), false, "retells_someone"},
		{"lunch anyone?", p(1, 0, 0, 1, 0.01, 0.46), false, "social"},
		{"context-drop is pretty neat", p(0, 0, 0, 0.3, 0.45, 0.92), false, "asks_nothing"},
		{"can someone sign for the package", p(1, 0, 0, 0, 0.35, 0), false, "outside_its_job"},
	} {
		if hear, why := heardFrom(tc.p); hear != tc.hear || why != tc.why {
			t.Errorf("%q: hear %v, why %q; want %v, %q", tc.msg, hear, why, tc.hear, tc.why)
		}
	}
}

// A refusal of any one question, or an answer missing, is a failure, not a "no".
func TestAMessageTheModelWillNotJudgeIsAFailure(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"answers":[{"type":"refusal","name":"ask"}]}`))
	}))
	defer srv.Close()
	m := llm.New("k", "")
	m.Base = srv.URL
	if _, _, err := NewRelevance(m)(context.Background(), extensions.Listener{Name: "ops", Prompt: "x"}, "msg"); err == nil {
		t.Fatal("a refusal read as an answer")
	}
}

func TestAMessageThatIsOnlyAQuoteSaysNothingItself(t *testing.T) {
	for text, want := range map[string]bool{
		"&gt; can you see this":                   true,
		"&gt; one\n&gt; two\n":                    true,
		"&gt; did the migration finish?\nit did?": false,
		"can you see this":                        false,
		"a &gt; b":                                false,
		"":                                        false,
	} {
		if got := quotedOnly(text); got != want {
			t.Errorf("quotedOnly(%q) = %v, want %v", text, got, want)
		}
	}
}
