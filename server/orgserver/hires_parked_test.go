package orgserver

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"contextdrop.dev/context-drop/core/hireapi"
	"contextdrop.dev/context-drop/core/pool"
	"contextdrop.dev/context-drop/core/requiretest"
	"contextdrop.dev/context-drop/extensions/sdk"
)

// parkedState is what the server keeps of a hire's parked inputs once one is archived.
type parkedState struct {
	Pending         []json.RawMessage                         `json:"pending"`
	Archive         []struct{ ID, Scope, Steer, Text string } `json:"archived_parked"`
	ScopeGeneration map[string]string                         `json:"scope_generation"`
}

func parkedStateOf(t *testing.T, l lab, name string) parkedState {
	t.Helper()
	var saved struct{ Agents map[string]parkedState }
	requiretest.NoError(t, json.Unmarshal([]byte(agentsState(t, l)), &saved))
	return saved.Agents[name]
}

func setPending(t *testing.T, l lab, name string, pending ...map[string]any) {
	t.Helper()
	changeAgentsState(t, l, func(st map[string]any) {
		st["agents"].(map[string]any)[name].(map[string]any)["pending"] = pending
	})
}

// archiveParked asks the console to archive a parked input, and returns the status.
func archiveParked(b *browser, path, agent, input string, confirm bool) int {
	return b.call("POST", path, true, map[string]any{"agent": agent, "input": input, "confirm": confirm}, nil)
}

const orgParked = "agents/ops/parked?org=lab"

func TestHireParkedEndpointRequiresEditorAndExactInput(t *testing.T) {
	l := newLab(t, newAgents(t, ""))
	ops := makeHire(t, l.ada, hireapi.Settings{Name: "ops", People: hireapi.PeopleOrg, Key: "sk-ant-right"}).Agent
	personal := makeHire(t, l.bob, hireapi.Settings{Name: "personal", Key: "sk-ant-right"}).Agent
	const input, linked, scope = "uncertain-input", "linked-input", "synthetic-old-scope"
	const note, at = "private pending message", "2026-12-25T08:00:00Z"
	setPending(t, l, "ops",
		map[string]any{"id": input, "text": note, "at": at, "scope": scope, "parked": true},
		map[string]any{"id": linked, "text": "private offered message", "at": at, "scope": scope, "steer": input})
	_, session, _ := pool.SplitID(ops)
	journal := "agents-log/ops/" + session + "/scope/" + scope
	saved := sdk.Entry{Seq: 1, ID: input, Data: `{"role":"user","text":"private pending message"}`}
	requiretest.NoError(t, l.server.store.AppendLog(journal, "lab", saved))

	const ownParked = "agents/personal/parked?org=lab"
	for _, tc := range []struct {
		b           *browser
		path, agent string
		want        int
	}{
		{newBrowser(t, l.srv.URL), orgParked, ops, http.StatusUnauthorized},
		{l.bob, orgParked, ops, http.StatusForbidden},
		{l.ada, ownParked, personal, http.StatusForbidden},
		{l.ada, "agents/ops/parked?org=elsewhere", ops, http.StatusForbidden},
	} {
		requiretest.Equal(t, tc.b.call("GET", tc.path, true, nil, nil), tc.want)
		requiretest.Equal(t, archiveParked(tc.b, tc.path, tc.agent, input, true), tc.want)
	}
	list := func(b *browser, path, agent string) []map[string]any {
		t.Helper()
		var out struct {
			Agent  string           `json:"agent"`
			Parked []map[string]any `json:"parked"`
		}
		code := b.call("GET", path, true, nil, &out)
		requiretest.That(t, code == http.StatusOK && out.Agent == agent, "parked list %s: HTTP %d %+v", path, code, out)
		return out.Parked
	}
	requiretest.Equal(t, len(list(l.bob, ownParked, personal)), 0)
	if got := list(l.ada, orgParked, ops); len(got) != 1 || len(got[0]) != 2 || got[0]["id"] != input || got[0]["at"] != at {
		t.Fatalf("the list should expose only parked ID and time, not inputs, offers or journal scope: %+v", got)
	}
	for _, tc := range []struct {
		what, agent, input string
		confirm            bool
		want               int
	}{
		{"without confirmation", ops, input, false, http.StatusBadRequest},
		{"with a stale hire ID", ops + "-old-session", input, true, http.StatusBadRequest},
		{"of a linked offer by itself", ops, linked, true, http.StatusConflict},
		{"by the editor", ops, input, true, http.StatusNoContent},
		{"repeated", ops, input, true, http.StatusConflict},
	} {
		requiretest.Equal(t, archiveParked(l.ada, orgParked, tc.agent, tc.input, tc.confirm), tc.want)
	}
	requiretest.Equal(t, len(list(l.ada, orgParked, ops)), 0)
	a := parkedStateOf(t, l, "ops")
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
			<-release
		}
		worker.ServeHTTP(w, r)
	}))
	t.Cleanup(gated.Close)
	ext.Worker = gated.URL
	l := newLab(t, ext)
	defer unblock()
	id := makeHire(t, l.ada, hireapi.Settings{Name: "ops", People: hireapi.PeopleOrg, Key: "sk-ant-right"}).Agent
	const old, scope = "stalled-input", "synthetic-parked-scope"
	setPending(t, l, "ops", map[string]any{"id": old, "scope": scope, "parked": true})
	hold.Store(true)
	edited := make(chan int, 1)
	go func() {
		edited <- l.ada.call("PUT", "agents/ops?org=lab", true, hireapi.Settings{Key: "sk-ant-next"}, nil)
	}()
	select {
	case <-started:
	case code := <-edited:
		t.Fatalf("edit did not wait for synthetic key validation: HTTP %d", code)
	case <-time.After(5 * time.Second):
		t.Fatal("edit never reached synthetic key validation")
	}
	requiretest.Equal(t, archiveParked(l.ada, orgParked, id, old, true), http.StatusNoContent)
	unblock()
	requiretest.Equal(t, <-edited, http.StatusOK)
	if a := parkedStateOf(t, l, "ops"); len(a.Archive) != 1 || a.Archive[0].ID != old || a.ScopeGeneration[scope] != old {
		t.Fatalf("settings edit erased the parked archive or rotation: %+v", a)
	}
}
