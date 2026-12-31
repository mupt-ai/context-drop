package server_test

import (
	"context"
	"contextdrop.dev/context-drop/e2e/internal/harness"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"contextdrop.dev/context-drop/extensions/slack"
	"contextdrop.dev/context-drop/modkit"
	agents "contextdrop.dev/context-drop/mods/agents/api"
	hires "contextdrop.dev/context-drop/mods/hires/api"
	perms "contextdrop.dev/context-drop/mods/permissions/api"
	"contextdrop.dev/context-drop/mods/storage"
	"contextdrop.dev/context-drop/sdk"
	"github.com/jackc/pgx/v5"
)

type ownerRPC func(string, any, any)

func fixtureHire(t *testing.T, origin string, call ownerRPC, name string) (hires.Hire, modkit.Invoker, string) {
	t.Helper()
	var h hires.Hire
	call("hires.create", hires.CreateInput{Name: name, Model: "offline"}, &h)
	var key string
	call("hires.workerKey", hires.ByID{ID: h.ID}, &key)
	c, err := sdk.New(origin, key)
	if err != nil {
		t.Fatal(err)
	}
	return h, c.Invoker(t.Context()), key
}
func grantMethods(call ownerRPC, h hires.Hire, role string, methods ...string) perms.Assignment {
	r := perms.Role{Name: role}
	for _, m := range methods {
		r.Scopes = append(r.Scopes, perms.Scope{Action: "invoke", Name: m})
	}
	call("permissions.define", r, new(perms.Role))
	var grant perms.Assignment
	call("permissions.grant", perms.GrantInput{Principal: h.Agent, Role: role}, &grant)
	return grant
}

func testFeed(t *testing.T, db, origin string, call ownerRPC, post func(string), install, reinstall func()) {
	h, c, key := fixtureHire(t, origin, call, "digest")
	id := hires.ByID{ID: h.ID}
	sub := hires.SubscribeInput{ID: h.ID, Provider: "slack", Target: "T/C", Kind: "message"}
	var state hires.Subscription
	call("hires.subscribe", sub, &state)
	if state.Cursor < 1 || state.Generation == "" {
		t.Fatal(state)
	}
	before := state
	idle := func() {
		t.Helper()
		if work, err := hires.Claim(c, h.ID); err == nil {
			t.Fatalf("unexpected event %v", work.Turn)
		}
	}
	send := func(id, ch string) {
		post(fmt.Sprintf(`{"team_id":"T","event_id":%q,"type":"event_callback","event":{"type":"message","text":%q,"user":"U","channel":%q,"ts":"112"}}`, id, id, ch))
	}
	send("other", "D")
	send("digest-1", "C")
	idle()
	grant := grantMethods(call, h, "digest_feed", "slack.feed")
	call("hires.pause", id, new(hires.Hire))
	idle()
	call("hires.resume", id, new(hires.Hire))
	if _, err := c.Invoke("slack.feed", json.RawMessage(`{"account":"T","kind":"message","target":"C"}`)); err == nil {
		t.Fatal("unscoped feed")
	}
	call("hires.send", hires.SendInput{ID: h.ID, Text: "priority"}, new(hires.Turn))
	ordinary, err := hires.Claim(c, h.ID)
	if err != nil || ordinary.Turn.Text != "priority" {
		t.Fatal(err, ordinary.Turn)
	}
	if _, err := hires.Finish(c, hires.FinishInput{ID: h.ID, Lease: ordinary.Lease, Reply: "ok", Memory: "private"}); err != nil {
		t.Fatal(err)
	}
	call("hires.setTools", hires.SetToolsInput{ID: h.ID, Tools: []hires.Grant{{Sender: h.Owner, Method: "messages.send", Target: h.Owner}}}, new([]hires.Grant))
	results := make(chan hires.Work, 2)
	for range 2 {
		go func() { w, _ := hires.Claim(c, h.ID); results <- w }()
	}
	a, b := <-results, <-results
	if a.Lease == "" {
		a, b = b, a
	}
	if a.Lease == "" || b.Lease != "" || !strings.HasPrefix(a.Turn.Sender, "event:") || !strings.Contains(a.Turn.Text, "digest-1") || a.Memory.Text != "" || len(a.Tools) > 0 {
		t.Fatal(a.Turn, b.Turn)
	}
	if _, err := hires.Tool(c, hires.ToolInput{ID: h.ID, Lease: a.Lease, Method: "messages.send", Target: h.Owner, Text: "untrusted"}); err == nil {
		t.Fatal("event inherited owner authority")
	}
	if _, err := hires.Finish(c, hires.FinishInput{ID: h.ID, Lease: a.Lease, Reply: "summary", Memory: "untrusted"}); err != nil {
		t.Fatal(err)
	}
	var mem hires.Memory
	call("hires.readMemory", id, &mem)
	if mem.Text != "private" {
		t.Fatal(mem)
	}
	send("digest-1", "C")
	idle()
	call("hires.subscription", id, &state)
	if state.Cursor <= before.Cursor {
		t.Fatal(state)
	}
	call("permissions.revoke", perms.ByID{ID: grant.ID}, new(bool))
	send("after-revoke", "C")
	idle()
	call("hires.subscription", id, &state)
	if state.Status != "unavailable" {
		t.Fatal("missing feed grant not surfaced", state)
	}
	call("hires.unsubscribe", id, new(bool))
	call("permissions.grant", perms.GrantInput{Principal: h.Agent, Role: "digest_feed"}, new(perms.Assignment))
	idle()
	call("hires.subscribe", sub, &state)
	if state.Revision == before.Revision {
		t.Fatal("subscription generation reused")
	}
	idle()

	install()
	send("after-oauth", "C")
	idle()
	call("hires.subscription", id, &state)
	if state.Status != "unavailable" {
		t.Fatal("replacement not surfaced", state)
	}
	call("hires.subscribe", sub, &state)
	if state.Generation == before.Generation {
		t.Fatal("OAuth replacement preserved old consent")
	}
	// An already allocated ID may still be invisible at subscription time.
	// A second webhook verified before OAuth must not enter the new inbox.
	ctx := t.Context()
	conn, err := pgx.Connect(ctx, db)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close(context.Background())
	if _, err := conn.Exec(ctx, "SET search_path TO "+storage.SchemaName("org", "slack")); err != nil {
		t.Fatal(err)
	}
	tx, err := conn.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx)
	var delayed int64
	if err := tx.QueryRow(ctx, `INSERT INTO inbox(digest,generation,payload)
 SELECT 'late',generation,'{"Account":"T","Provider":"slack","Kind":"message","Target":"C","Text":"old"}' FROM installation RETURNING id`).Scan(&delayed); err != nil {
		t.Fatal(err)
	}
	install()
	call("hires.subscribe", sub, &state)
	if state.Cursor < delayed {
		t.Fatal("uncommitted ID outside consent boundary")
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	idle()
	var accepted bool
	if err := conn.QueryRow(ctx, slack.Statements()["receive"], map[string]any{"generation": before.Generation, "digest": "prior", "payload": map[string]string{"Text": "old"}}).Scan(&accepted); err != pgx.ErrNoRows {
		t.Fatal("stale intake", err)
	}
	before = state
	reinstall()
	send("different-installation", "C")
	idle()
	call("hires.subscribe", sub, &state)
	if state.Generation == before.Generation {
		t.Fatal("reused disconnected installation")
	}
	bin := harness.Build(t, "../../cmd/cdrop-hire-worker")
	model := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		if !strings.Contains(string(raw), "wake-worker") || strings.Contains(string(raw), "private") || strings.Contains(string(raw), "messages.send") {
			t.Error("incorrect trigger context")
		}
		fmt.Fprint(w, `{"choices":[{"finish_reason":"stop","message":{"content":"{\"reply\":\"background summary\",\"memory\":\"discard\"}"}}]}`)
	}))
	defer model.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, filepath.Join(bin, "cdrop-hire-worker"))
	cmd.Env = []string{"SERVER_URL=" + origin, "HIRE_ID=" + h.ID, "HIRE_WORKER_KEY=" + key, "HIRE_MODEL=offline", "HIRE_MODEL_URL=" + model.URL}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { cancel(); cmd.Wait() }()
	send("wake-worker", "C")
	for {
		var turns []hires.Turn
		call("hires.history", hires.HistoryInput{ID: h.ID, After: a.Turn.Sequence}, &turns)
		if len(turns) == 1 && turns[0].Reply == "background summary" {
			break
		}
		select {
		case <-ctx.Done():
			t.Fatal("worker never completed event", turns)
		case <-time.After(time.Millisecond * 40):
		}
	}
	call("hires.fire", id, new(hires.Hire))
}

func testHireMachine(t *testing.T, origin string, call ownerRPC, request func(string, string, string, string, int) *http.Response) {
	post := func(path, body string, out any) {
		r := request("POST", path, body, origin, 200)
		if err := json.NewDecoder(r.Body).Decode(out); err != nil {
			t.Fatal(err)
		}
	}
	var start struct{ Code, Poll string }
	post("/auth/device/start", `{"machine":"offline"}`, &start)
	request("POST", "/auth/device/approve", fmt.Sprintf(`{"code":%q}`, start.Code), origin, 200)
	var device struct {
		Credential string
		MachineID  string `json:"machine_id"`
	}
	post("/auth/device/poll", fmt.Sprintf(`{"poll":%q}`, start.Poll), &device)
	machine := "machine:" + device.MachineID
	client, err := sdk.New(origin, device.Credential)
	if err != nil {
		t.Fatal(err)
	}
	m := client.Invoker(t.Context())
	if _, err := m.Invoke("machines.register", json.RawMessage(`{"name":"offline"}`)); err != nil {
		t.Fatal(err)
	}
	h, c, _ := fixtureHire(t, origin, call, "dispatcher")
	target := machine + "/codex"
	set := func(method, target string) {
		call("hires.setTools", hires.SetToolsInput{ID: h.ID, Tools: []hires.Grant{{Sender: h.Owner, Method: method, Target: target}}}, new([]hires.Grant))
	}
	run := func(method, target, text string, ok bool) agents.Snapshot {
		t.Helper()
		call("hires.send", hires.SendInput{ID: h.ID, Text: "request"}, new(hires.Turn))
		w, err := hires.Claim(c, h.ID)
		if err != nil {
			t.Fatal(err)
		}
		out, err := hires.Tool(c, hires.ToolInput{ID: h.ID, Lease: w.Lease, Method: method, Target: target, Text: text})
		if (err == nil) != ok {
			t.Fatalf("%s %s: %v", method, target, err)
		}
		var s agents.Snapshot
		if ok && json.Unmarshal([]byte(out.Text), &s) != nil {
			t.Fatal(out)
		}
		if ok {
			var activity hires.Activity
			call("hires.activity", hires.ActivityInput{ID: h.ID, Sequence: w.Turn.Sequence}, &activity)
			if len(activity.Steps) != 1 || activity.Steps[0].Receipt != s.Agent.ID {
				t.Fatal("missing exact agent receipt", activity)
			}
		}
		if _, err := hires.Finish(c, hires.FinishInput{ID: h.ID, Lease: w.Lease, Failed: true}); err != nil {
			t.Fatal(err)
		}
		return s
	}
	set(agents.HireStart, target)
	run(agents.HireStart, target, "test", false)
	grantMethods(call, h, "offline_tools", agents.HireStart, agents.HireRead, agents.HireStop)
	run(agents.HireStart, machine+"/pi", "test", false)
	if _, err := c.Invoke(agents.HireStart, json.RawMessage(`{}`)); err == nil {
		t.Fatal("direct machine access")
	}
	const prompt = "--help $HOME"
	queued := run(agents.HireStart, target, prompt, true)
	result, err := agents.Poll(m)
	if err != nil || result.Work == nil {
		t.Fatal(err)
	}
	work := result.Work
	if work.Agent.ID != queued.Agent.ID || work.Launch.Prompt != prompt || len(work.Launch.Args) > 0 || work.Launch.Dir != "" || work.Launch.Kind != "codex" {
		t.Fatal(work.Agent)
	}
	if _, err := agents.Report(m, agents.ReportInput{ID: work.Agent.ID, State: "running", Output: "fixture output"}); err != nil {
		t.Fatal(err)
	}
	agent := machine + "/" + work.Agent.ID
	set(agents.HireRead, agent)
	if got := run(agents.HireRead, agent, "", true); got.Output != "fixture output" {
		t.Fatal(got)
	}
	run(agents.HireStop, agent, "", false)
	set(agents.HireStop, agent)
	if got := run(agents.HireStop, agent, "", true); got.Agent.State != "stopping" {
		t.Fatal(got)
	}
	if _, err := agents.Report(m, agents.ReportInput{ID: work.Agent.ID, State: "stopped"}); err != nil {
		t.Fatal(err)
	}
	call("auth.revoke", map[string]string{"id": device.MachineID}, new(bool))
	set(agents.HireStart, target)
	run(agents.HireStart, target, "test", false)
	call("hires.fire", hires.ByID{ID: h.ID}, new(hires.Hire))
}
