package chief

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"unicode/utf8"
)

var convoMsgs = []msg{
	{Role: "user", Text: "who is on the login bug?"},
	{Role: "assistant", Calls: []call{{ID: "a", Name: "list_agents", Args: json.RawMessage(`{}`)}, {ID: "b", Name: "read_agent", Args: json.RawMessage(`{"id":"x"}`)}}},
	{Role: "tool", Call: "a", Name: "list_agents", Text: "one agent"},
	{Role: "tool", Call: "b", Name: "read_agent", Text: "it is fixing tests", Failed: true},
}

func TestAnthropicGetsOneUserMessageOfAllTheResultsOfACall(t *testing.T) {
	body := anthropicBody("m", "sys", convoMsgs, toolsFor([]string{"list_agents"}))
	raw, _ := json.Marshal(body)
	var got struct {
		Messages []struct {
			Role    string
			Content json.RawMessage
		}
	}
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatal(err)
	}
	var results []struct {
		ToolUseID string `json:"tool_use_id"`
	}
	if len(got.Messages) != 3 || got.Messages[2].Role != "user" || json.Unmarshal(got.Messages[2].Content, &results) != nil || len(results) != 2 || results[1].ToolUseID != "b" {
		t.Fatalf("the request's messages are %s, want the two results in one user message", raw)
	}
}

func TestAnOpenAICompatibleProviderGetsOneToolMessageForEachResult(t *testing.T) {
	raw, _ := json.Marshal(openAIBody("m", "sys", convoMsgs, nil))
	var got struct{ Messages []map[string]any }
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatal(err)
	}
	if len(got.Messages) != 5 || got.Messages[0]["role"] != "system" || got.Messages[2]["tool_calls"] == nil || got.Messages[4]["tool_call_id"] != "b" {
		t.Fatalf("the request's messages are %s", raw)
	}
}

func TestEachProviderIsAskedAtItsOwnAddress(t *testing.T) {
	for _, c := range []struct {
		m    Model
		want string
	}{
		{Model{Provider: "openai"}, "https://api.openai.com/v1/chat/completions"},
		{Model{Provider: "google"}, "https://generativelanguage.googleapis.com/v1beta/openai/chat/completions"},
		{Model{Provider: "openrouter"}, "https://openrouter.ai/api/v1/chat/completions"},
		{Model{Provider: custom, BaseURL: "https://llm.example/v1"}, "https://llm.example/v1/chat/completions"},
	} {
		if got := completionsURL(c.m); got != c.want {
			t.Errorf("%s is asked at %s, want %s", c.m.Provider, got, c.want)
		}
	}
}

func TestAnswersWithToolCallsAreRead(t *testing.T) {
	a, err := parseAnthropic([]byte(`{"content":[{"type":"text","text":"on it"},{"type":"tool_use","id":"t1","name":"list_agents","input":{"machine":"laptop"}}]}`))
	if err != nil || a.Text != "on it" || len(a.Calls) != 1 || a.Calls[0].ID != "t1" || string(a.Calls[0].Args) != `{"machine":"laptop"}` {
		t.Fatalf("anthropic: %+v, %v", a, err)
	}
	o, err := parseOpenAI([]byte(`{"choices":[{"message":{"content":"","tool_calls":[{"id":"c1","function":{"name":"bash","arguments":"{\"command\":\"ls\"}"}}]}}]}`))
	if err != nil || len(o.Calls) != 1 || o.Calls[0].Name != "bash" || string(o.Calls[0].Args) != `{"command":"ls"}` {
		t.Fatalf("openai: %+v, %v", o, err)
	}
}

func TestAModelThatFailsForGoodIsNotAskedAgain(t *testing.T) {
	asked := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		asked++
		w.WriteHeader(401)
		_, _ = io.WriteString(w, "bad key")
	}))
	defer srv.Close()
	e := &Ext{}
	_, err := e.chat(context.Background(), Model{Provider: custom, Model: "m", BaseURL: srv.URL}, "k", "sys", []msg{{Role: "user", Text: "hi"}}, nil)
	if err == nil || !strings.Contains(err.Error(), "401") || asked != 1 {
		t.Fatalf("asked %d times, error %v, want one ask refused with 401", asked, err)
	}
}

func TestTheModelIsShownTheNewestTurnsThatFitAndNeverAResultWithoutItsCall(t *testing.T) {
	big := strings.Repeat("x", windowBytes/2)
	msgs := []msg{
		{Role: "user", Text: "old"}, {Role: "assistant", Text: big},
		{Role: "user", Text: "newer"}, {Role: "assistant", Calls: []call{{ID: "a", Name: "bash"}}}, {Role: "tool", Call: "a", Text: big},
		{Role: "user", Text: "newest"},
	}
	view, cut, _ := window(msgs)
	if cut == 0 || view[0].Role != "user" || view[len(view)-1].Text != "newest" {
		t.Fatalf("the window starts at %d with a %s message, want a message to the chief after the oldest turn", cut, view[0].Role)
	}
}

func TestATurnCutOffAfterACallIsClosedWithItsResultAndANote(t *testing.T) {
	cut := []msg{{Role: "user", Text: "hi"}, {Role: "assistant", Calls: []call{{ID: "a", Name: "bash"}, {ID: "b", Name: "list_agents"}}}, {Role: "tool", Call: "a", Text: "done"}}
	got := closing(cut, "it ran too long")
	if len(got) != 2 || got[0].Role != "tool" || got[0].Call != "b" || !got[0].Failed || got[1].Role != "assistant" {
		t.Fatalf("closing a turn cut off after calls gave %+v, want the result b lacks and a note", got)
	}
	if got := closing([]msg{{Role: "user", Text: "hi"}, {Role: "assistant", Text: "answer"}}, "x"); len(got) != 0 {
		t.Fatalf("a turn that was answered was closed with %+v", got)
	}
}

func TestALongResultKeepsItsStartAndItsEndWholeCharacters(t *testing.T) {
	long := strings.Repeat("é", maxResult) + "THE CURSOR"
	got := shorten(long)
	if len(got) >= len(long) || !strings.HasSuffix(got, "THE CURSOR") || !utf8.ValidString(got) {
		t.Fatalf("a result of %d bytes became %d, valid %v, want its end kept and whole characters", len(long), len(got), utf8.ValidString(got))
	}
	if short := "small"; shorten(short) != short {
		t.Fatal("a short result was changed")
	}
}
