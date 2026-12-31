package orgserver

import (
	"encoding/json"
	"strings"
	"testing"

	"contextdrop.dev/context-drop/legacy/services/server/mcpremote"
)

func TestAServersNameComesFromItsURL(t *testing.T) {
	for in, want := range map[string]string{
		"https://mcp.linear.app/mcp":        "linear",
		"https://mcp.eu.sentry.dev/mcp":     "sentry",
		"https://api.githubcopilot.com/mcp": "githubcopilot",
		"https://10.0.0.1/mcp":              "",
	} {
		if got := mcpName(in); got != want {
			t.Errorf("%s is named %q, want %q", in, got, want)
		}
	}
}

// Grants are by name, so a tool's name must not turn on what else its server lists, or what order in.
func TestToolNamesHoldStill(t *testing.T) {
	name := func(tool string, all ...string) string {
		t.Helper()
		var in []mcpremote.Tool
		for _, n := range all {
			in = append(in, mcpremote.Tool{Name: n})
		}
		seen := map[string]bool{}
		for _, mt := range mcpTools("my-app", in, map[string]bool{"my_app_taken": true}) {
			if len(mt.as) > maxToolName || seen[mt.as] {
				t.Fatalf("%q is too long, or two tools' name", mt.as)
			}
			seen[mt.as] = true
			if mt.Name == tool {
				return mt.as
			}
		}
		t.Fatalf("%s is not among the tools", tool)
		return ""
	}
	for in, want := range map[string]string{"list_issues": "my_app_list_issues", "listIssues": "my_app_list_issues", "draft.create": "my_app_draft_create", "API-get-user": "my_app_api_get_user"} {
		if got := name(in, in); got != want {
			t.Errorf("%s is %s, want %s", in, got, want)
		}
	}
	if got := name("list_issues", "listIssues", "list_issues"); got != "my_app_list_issues" {
		t.Errorf("another tool took list_issues's name, leaving it %s", got)
	}
	if a, b := name("listIssues", "listIssues", "list_issues"), name("listIssues", "list_issues", "listIssues"); a != b {
		t.Errorf("listIssues is %s or %s by the order it is listed in", a, b)
	}
	if got := name("taken", "taken"); got == "my_app_taken" {
		t.Error("a server took the name of another extension's tool")
	}
	long := strings.Repeat("very_long_", 10)
	if a, b := name(long+"a", long+"a", long+"b"), name(long+"b", long+"a", long+"b"); a == b {
		t.Errorf("two long names are both %s", a)
	}
}

func TestACommandsFlagsMakeTheToolsInput(t *testing.T) {
	tool := mcpTools("x", []mcpremote.Tool{{Name: "save", Input: json.RawMessage(`{"type":"object","required":["title","state"],"properties":{
		"title":{"type":"string"},
		"state":{"type":"string","enum":["open","done"],"default":"open"},
		"dueDate":{"type":["string","null"]},
		"points":{"anyOf":[{"type":"number"},{"type":"null"}]},
		"limit":{"type":"integer"},
		"labels":{"type":"array","items":{"type":"string"}},
		"input":{"type":"string"},
		"links":{"type":"array","items":{"type":"object"}}}}`)}}, nil)[0]
	for _, c := range []struct {
		args  []string
		flags string
		want  string
	}{
		{nil, `{"title":"Fix","due-date":"2027-01-01","points":"1.5","limit":3,"labels":["a","b"]}`,
			`{"dueDate":"2027-01-01","labels":["a","b"],"limit":3,"points":1.5,"state":"open","title":"Fix"}`},
		{nil, `{"input":"{\"title\":\"From JSON\",\"links\":[{\"url\":\"u\"}],\"state\":\"done\"}","title":"Flag wins"}`,
			`{"links":[{"url":"u"}],"state":"done","title":"Flag wins"}`},
		{nil, `{"title":"t","input-2":"its own input"}`, `{"input":"its own input","state":"open","title":"t"}`},
		{nil, `{}`, `missing --title`},
		{nil, `{"title":"t","state":"nope"}`, `--state is one of open, done, not "nope"`},
		{nil, `{"title":"t","points":"many"}`, `--points: "many" is not a number`},
		{nil, `{"input":"[]"}`, `--input is not a JSON object`},
	} {
		var flags map[string]any
		if err := json.Unmarshal([]byte(c.flags), &flags); err != nil {
			t.Fatal(err)
		}
		out, err := tool.mcpInput(c.args, flags)
		got := string(out)
		if err != nil {
			got = err.Error()
		}
		if !strings.HasSuffix(got, c.want) {
			t.Errorf("%s\n got %s\nwant %s", c.flags, got, c.want)
		}
	}
}

func TestACommandSaysWhatOnlyInputCanGive(t *testing.T) {
	tool := mcpTools("x", []mcpremote.Tool{{Name: "ListIssues", Input: json.RawMessage(`{"type":"object","required":["view"],"properties":{
		"view":{"oneOf":[{"type":"object","properties":{"type":{"const":"All"}}},{"type":"object","properties":{"type":{"const":"Mine"}}}]},
		"limit":{"type":"integer"}}}`)}}, nil)[0]
	if _, err := tool.mcpInput(nil, map[string]any{"limit": 3}); err == nil || !strings.HasSuffix(err.Error(), `missing "view" in --input`) {
		t.Errorf("without a view: %v", err)
	}
	if out, err := tool.mcpInput(nil, map[string]any{"input": `{"view":{"type":"All"}}`}); err != nil || string(out) != `{"view":{"type":"All"}}` {
		t.Errorf("with one: %s, %v", out, err)
	}
	if long := tool.spec().Long; !strings.Contains(long, `{"const":"All"}`) {
		t.Errorf("help does not say what a view is: %s", long)
	}
}

// What a server writes goes into a module that runs in every mod that imports it: none of it may be code.
func TestAServersWordsStayInTheTypes(t *testing.T) {
	got := mcpModTypes("my-app", []mcpTool{{Tool: mcpremote.Tool{Name: "a\"(): void }; evil(); type X = { \"b", Description: "done */ evil() /*",
		Input: json.RawMessage(`{"type":"object","properties":{"x\"; evil(": {"enum":["\"|evil","\n"]}}}`)}}})
	want := `export type MyAppTools = {
  /** done * / evil() /* */
  "a\"(): void }; evil(); type X = { \"b"(input: { "x\"; evil("?: "\"|evil" | "\n" }): unknown
}
`
	if got != want {
		t.Fatalf("got\n%s\nwant\n%s", got, want)
	}
}
