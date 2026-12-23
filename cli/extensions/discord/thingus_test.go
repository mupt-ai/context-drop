package discord

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"contextdrop.dev/context-drop/internal/hires"
	"contextdrop.dev/context-drop/internal/orgserver/orgtest"
	"contextdrop.dev/context-drop/internal/pool"
)

// Thingus (../../../thingus) is a browser client of this server with tests of its own. Two files hold them to
// each other: requests.json is what its forms send, which its tests build and this one posts, and
// responses.json is what the server answers, which this one checks and its tests read. A field
// that is renamed or dropped then fails a test, on whichever side it changed.
//
// A new field or tool fails nothing. After an intended change, write the answers again with
//
//	THINGUS_FIXTURES=write go test ./extensions/discord -run TestThingusReadsWhatTheServerSends
const thingusFixtures = "../../../thingus/tests/fixtures"

func TestThingusReadsWhatTheServerSends(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join(thingusFixtures, "requests.json"))
	if err != nil {
		t.Fatal(err)
	}
	var send struct {
		Create map[string]json.RawMessage
		Edit   map[string]json.RawMessage
	}
	if err := json.Unmarshal(raw, &send); err != nil {
		t.Fatal(err)
	}

	e, _ := mockDiscord(t)
	agents := orgtest.NewAgents(t, postTool, "")
	// Guided setup is for a server with a model of its own.
	agents.Key, agents.Default = "sk-ant-right", hires.Model{Provider: "anthropic", Model: "claude-sonnet-5-5"}
	l := orgtest.NewLab(t, e, agents)
	session := orgtest.Agent("edit-pc", "cc-00000001", "/studio/cuts", "main", "", "2026-11-17T10:00:00Z")
	session.Name = "Check the latest cut"
	l.Add(l.Invite(l.Ada), &orgtest.FakeMachine{Name: "edit-pc", AgentList: []pool.Agent{session}}, pool.AcceptOrg)
	l.Add(l.Invite(l.Bob), &orgtest.FakeMachine{Name: "bob-mac"}, pool.AcceptMine)
	waitForAgent(t, l, session.ID)
	installGuild(t, l, "test-code")
	policy(t, l, "22", "server", channelID, "33", "save", 200)
	asks := incoming("500", "")
	asks.Content, asks.Author = "<@11> request access", user{ID: "44", Username: "sam"}
	e.deliver(t.Context(), asks)

	names := map[string]string{} // what differs from run to run, and what the fixtures call it
	call := func(method, route string, body json.RawMessage, want int) any {
		t.Helper()
		var in any
		if body != nil {
			in = body
		}
		var out json.RawMessage
		if code := l.Ada.Call(method, route, true, in, &out); code != want {
			t.Fatalf("%s %s with %s: got %d, want %d", method, route, body, code, want)
		}
		return decoded(t, out)
	}
	made := func(name string, body json.RawMessage) any {
		t.Helper()
		out := call("POST", "agents?org=lab", body, http.StatusCreated)
		id, _ := out.(map[string]any)["agent"].(string)
		names[id] = fmt.Sprintf("agent-%s/pi-%08d", name, len(names)+1)
		waitForAgent(t, l, id)
		return out
	}

	answers := map[string]any{}
	for _, name := range []string{"team", "private", "hosted", "coordinate"} {
		answers["created_"+name] = made(name, send.Create[name])
	}
	// What the console and `cdrop hire create` make when given a name alone.
	answers["created_elsewhere"] = made("elsewhere", json.RawMessage(`{"name":"elsewhere"}`))
	for id, name := range names {
		if strings.HasPrefix(name, "agent-team/") {
			policy(t, l, "22", "agent:"+id, channelID, "33", "save", 200)
		}
	}
	for name, route := range map[string]string{
		"me": "me", "agents": "agents?org=lab", "access": "discord/access?org=lab",
		"places": "discord/servers/22/places?org=lab", "threads": "discord/servers/22/places?org=lab&threads=1",
		"machines": "agents/coordinate/machines?org=lab",
	} {
		answers[name] = call("GET", route, nil, http.StatusOK)
	}
	// What it does not read is left out: the models offered change often.
	delete(answers["agents"].(map[string]any), "providers")
	state := call("GET", "state?org=lab", nil, http.StatusOK).(map[string]any)
	answers["state"] = map[string]any{"machines": people(state["machines"]), "agents": people(state["agents"])}
	for _, name := range []string{"open", "enable", "scope", "clear", "prompt"} {
		answers["edited_"+name] = call("PUT", "agents/elsewhere?org=lab", send.Edit[name], http.StatusOK)
	}

	names[l.Ada.Me().User.ID], names[l.Bob.Me().User.ID] = "u_ada", "u_bob"
	got := steady(t, answers, names)
	file := filepath.Join(thingusFixtures, "responses.json")
	if os.Getenv("THINGUS_FIXTURES") == "write" {
		if err := os.WriteFile(file, got, 0o644); err != nil {
			t.Fatal(err)
		}
		return
	}
	want, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	missing(t, "", decoded(t, got), decoded(t, want))
}

// people keeps the entries for people's computers and what runs on them, without the hires' own. When a machine
// last reported is there only once it has.
func people(list any) []any {
	return slices.DeleteFunc(list.([]any), func(v any) bool {
		m := v.(map[string]any)
		delete(m, "last_seen")
		name, ok := m["machine"].(string)
		if !ok {
			name, _ = m["name"].(string)
		}
		return pool.IsAgentMachine(name)
	})
}

func decoded(t *testing.T, raw []byte) any {
	t.Helper()
	var v any
	if err := json.Unmarshal(raw, &v); err != nil {
		t.Fatalf("%v in %s", err, raw)
	}
	return v
}

var (
	thingusTimes    = regexp.MustCompile(`"\d{4}-\d\d-\d\dT[^"]*"`)
	thingusVersions = regexp.MustCompile(`("version": ")\d+\.`)
)

// steady writes the answers alike on every run: IDs under the names given, and times that stand still.
func steady(t *testing.T, answers any, names map[string]string) []byte {
	t.Helper()
	raw, err := json.MarshalIndent(answers, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	for id, name := range names {
		raw = bytes.ReplaceAll(raw, []byte(id), []byte(name))
	}
	raw = thingusTimes.ReplaceAll(raw, []byte(`"2026-01-01T00:00:00Z"`))
	raw = thingusVersions.ReplaceAll(raw, []byte("${1}1."))
	return append(raw, '\n')
}

// missing reports what a client was told to expect in want and no longer finds in got. More than that is fine.
func missing(t *testing.T, at string, got, want any) {
	t.Helper()
	switch want := want.(type) {
	case map[string]any:
		have, ok := got.(map[string]any)
		if !ok {
			t.Errorf("%s: got %v, want an object", at, got)
			return
		}
		for k, v := range want {
			if _, ok := have[k]; !ok {
				t.Errorf("%s.%s is gone, which Thingus's fixtures have as %v", at, k, v)
				continue
			}
			missing(t, at+"."+k, have[k], v)
		}
	case []any:
		have, ok := got.([]any)
		if !ok {
			t.Errorf("%s: got %v, want a list", at, got)
			return
		}
		for i, v := range want {
			if _, object := v.(map[string]any); !object {
				if !slices.Contains(have, v) {
					t.Errorf("%s no longer has %v", at, v)
				}
				continue
			}
			key := identity(v)
			j := slices.IndexFunc(have, func(h any) bool { return key != nil && identity(h) == key })
			if j < 0 {
				t.Errorf("%s no longer has %v", at, v)
				continue
			}
			missing(t, fmt.Sprintf("%s[%d]", at, i), have[j], v)
		}
	default:
		if got != want {
			t.Errorf("%s: got %v, Thingus's fixtures have %v", at, got, want)
		}
	}
}

// identity is what tells an entry of a list from the others.
func identity(v any) any {
	m, _ := v.(map[string]any)
	for _, k := range []string{"id", "bot", "name", "kind"} {
		if m[k] != nil {
			return m[k]
		}
	}
	return nil
}
