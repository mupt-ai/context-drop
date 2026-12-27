package orgserver

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"contextdrop.dev/context-drop/extensionapi"
	"contextdrop.dev/context-drop/internal/hires"
	"contextdrop.dev/context-drop/internal/pool"
)

func TestHireParkedEndpointRequiresEditorAndExactInput(t *testing.T) {
	l := newLab(t, newAgents(t, ""))
	create := func(b *browser, name string, people string) string {
		t.Helper()
		if code := b.call("POST", "agents?org=lab", true, hires.Settings{Name: name, People: people, Key: "sk-ant-right"}, nil); code != http.StatusCreated {
			t.Fatalf("creating %s: HTTP %d", name, code)
		}
		return consoleAgents(t, b)[name].Agent
	}
	ops := create(l.ada, "ops", hires.PeopleOrg)
	personal := create(l.bob, "personal", "")
	const input, linked, scope = "uncertain-input", "linked-input", "synthetic-old-scope"
	const note = "private pending message"
	const at = "2026-12-25T08:00:00Z"
	changeAgentsState(t, l, func(st map[string]any) {
		a := st["agents"].(map[string]any)["ops"].(map[string]any)
		a["pending"] = []map[string]any{
			{"id": input, "text": note, "at": at, "scope": scope, "parked": true},
			{"id": linked, "text": "private offered message", "at": at, "scope": scope, "steer": input},
		}
		a["scopes"] = []string{scope}
	})
	_, session, _ := pool.SplitID(ops)
	journal := "agents-log/ops/" + session + "/scope/" + scope
	saved := extensionapi.Entry{Seq: 1, ID: input, Data: `{"role":"user","text":"private pending message"}`}
	if err := l.server.store.AppendLog(journal, "lab", saved); err != nil {
		t.Fatal(err)
	}

	const orgParked = "agents/ops/parked?org=lab"
	const ownParked = "agents/personal/parked?org=lab"
	post := func(b *browser, path, agent, id string, confirm bool) int {
		t.Helper()
		return b.call("POST", path, true, map[string]any{"agent": agent, "input": id, "confirm": confirm}, nil)
	}
	if code := newBrowser(t, l.srv.URL).call("GET", orgParked, true, nil, nil); code != http.StatusUnauthorized {
		t.Fatalf("guest listed parked inputs: HTTP %d", code)
	}
	for _, tc := range []struct {
		b           *browser
		path, agent string
	}{{l.bob, orgParked, ops}, {l.ada, ownParked, personal}, {l.ada, "agents/ops/parked?org=elsewhere", ops}} {
		if code := tc.b.call("GET", tc.path, true, nil, nil); code != http.StatusForbidden {
			t.Fatalf("unauthorized list at %s: HTTP %d", tc.path, code)
		}
		if code := post(tc.b, tc.path, tc.agent, input, true); code != http.StatusForbidden {
			t.Fatalf("unauthorized archive at %s: HTTP %d", tc.path, code)
		}
	}
	var list struct {
		Agent  string           `json:"agent"`
		Parked []map[string]any `json:"parked"`
	}
	get := func(b *browser, path string) {
		t.Helper()
		list.Parked = nil
		if code := b.call("GET", path, true, nil, &list); code != http.StatusOK {
			t.Fatalf("parked list %s: HTTP %d", path, code)
		}
	}
	get(l.bob, ownParked)
	if list.Agent != personal || len(list.Parked) != 0 {
		t.Fatalf("personal list: %+v", list)
	}
	get(l.ada, orgParked)
	if list.Agent != ops || len(list.Parked) != 1 || len(list.Parked[0]) != 2 || list.Parked[0]["id"] != input || list.Parked[0]["at"] != at {
		t.Fatalf("the list should expose only parked ID and time, not inputs, offers or journal scope: %+v", list)
	}
	if code := post(l.ada, orgParked, ops, input, false); code != http.StatusBadRequest {
		t.Fatalf("archive without confirmation: HTTP %d", code)
	}
	if code := post(l.ada, orgParked, ops+"-old-session", input, true); code != http.StatusBadRequest {
		t.Fatalf("archive with stale hire ID: HTTP %d", code)
	}
	if code := post(l.ada, orgParked, ops, linked, true); code != http.StatusConflict {
		t.Fatalf("archiving a linked offer by itself: HTTP %d", code)
	}
	if code := post(l.ada, orgParked, ops, input, true); code != http.StatusNoContent {
		t.Fatalf("confirmed archive by the editor: HTTP %d", code)
	}
	if code := post(l.ada, orgParked, ops, input, true); code != http.StatusConflict {
		t.Fatalf("archive repeated: HTTP %d", code)
	}
	get(l.ada, orgParked)
	if len(list.Parked) != 0 {
		t.Fatalf("archived input still appears as parked: %+v", list)
	}
	// Decode the persisted archive, not a generic transcript endpoint.
	var persisted struct {
		Agents map[string]struct {
			Pending []json.RawMessage `json:"pending"`
			Archive []struct {
				ID, Scope, Steer, Text string
			} `json:"archived_parked"`
		} `json:"agents"`
	}
	if err := json.Unmarshal([]byte(agentsState(t, l)), &persisted); err != nil {
		t.Fatal(err)
	}
	a := persisted.Agents["ops"]
	if len(a.Pending) != 0 || len(a.Archive) != 2 || a.Archive[0].ID != input || a.Archive[0].Text != note ||
		a.Archive[1].ID != linked || a.Archive[1].Steer != input || a.Archive[1].Scope != scope {
		t.Fatalf("archive did not retain the input and linked offer: %+v", a)
	}
	if got, err := l.server.store.LogEntries(journal, "lab", 0); err != nil || len(got) != 1 || got[0] != saved {
		t.Fatalf("archive altered the parked journal: %+v (%v)", got, err)
	}
}

// A console edit builds its draft before validating a new model key. An
// archive committed during that validation must survive the edit's write.
func TestHireParkedArchiveSurvivesInFlightSettingsEdit(t *testing.T) {
	ext := newAgents(t, "")
	worker := fakeWorkerOf(t, ext)
	started, release := make(chan struct{}), make(chan struct{})
	unblock := sync.OnceFunc(func() { close(release) })
	var hold atomic.Bool
	gated := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/check" && hold.Swap(false) {
			close(started)
			select {
			case <-release:
			case <-r.Context().Done():
				return
			}
		}
		worker.ServeHTTP(w, r)
	}))
	t.Cleanup(gated.Close)
	ext.Worker = gated.URL
	l := newLab(t, ext)
	defer unblock()
	if code := l.ada.call("POST", "agents?org=lab", true, hires.Settings{Name: "ops", People: hires.PeopleOrg, Key: "sk-ant-right"}, nil); code != http.StatusCreated {
		t.Fatalf("create: HTTP %d", code)
	}
	id := consoleAgents(t, l.ada)["ops"].Agent
	const old, scope = "stalled-input", "synthetic-parked-scope"
	changeAgentsState(t, l, func(st map[string]any) {
		a := st["agents"].(map[string]any)["ops"].(map[string]any)
		a["pending"] = []map[string]any{{"id": old, "scope": scope, "parked": true}}
	})
	hold.Store(true)
	edited := make(chan int, 1)
	go func() {
		edited <- l.ada.call("PUT", "agents/ops?org=lab", true, hires.Settings{Key: "sk-ant-next"}, nil)
	}()
	select {
	case <-started:
	case code := <-edited:
		t.Fatalf("edit did not wait for synthetic key validation: HTTP %d", code)
	case <-time.After(5 * time.Second):
		t.Fatal("edit never reached synthetic key validation")
	}
	if code := l.ada.call("POST", "agents/ops/parked?org=lab", true, map[string]any{"agent": id, "input": old, "confirm": true}, nil); code != http.StatusNoContent {
		t.Fatalf("archive during edit: HTTP %d", code)
	}
	unblock()
	select {
	case code := <-edited:
		if code != http.StatusOK {
			t.Fatalf("edit: HTTP %d", code)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("edit did not finish after releasing validation")
	}
	var persisted struct {
		Agents map[string]struct {
			Archive         []struct{ ID string } `json:"archived_parked"`
			ScopeGeneration map[string]string     `json:"scope_generation"`
		} `json:"agents"`
	}
	if err := json.Unmarshal([]byte(agentsState(t, l)), &persisted); err != nil {
		t.Fatal(err)
	}
	a := persisted.Agents["ops"]
	if len(a.Archive) != 1 || a.Archive[0].ID != old || a.ScopeGeneration[scope] != old {
		t.Fatalf("settings edit erased the parked archive or rotation: %+v", a)
	}
}
