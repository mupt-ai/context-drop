package hires_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http/httptest"
	"sync"
	"testing"

	"contextdrop.dev/context-drop/core"
	"contextdrop.dev/context-drop/e2e/mods/internal/demo"
	"contextdrop.dev/context-drop/modkit"
	"contextdrop.dev/context-drop/mods/hires"
	"contextdrop.dev/context-drop/mods/hires/api"
	"contextdrop.dev/context-drop/mods/hires/worker"
	"contextdrop.dev/context-drop/mods/storage"
	store "contextdrop.dev/context-drop/mods/storage/api"
)

// Synthetic identities exist only inside this in-process relay.
type client struct {
	relay *core.Runtime
	id    string
}

func (c client) Invoke(name string, input json.RawMessage) (json.RawMessage, error) {
	data, err := json.Marshal(core.Request{Name: name, Input: input})
	if err != nil {
		return nil, err
	}
	req := httptest.NewRequest("POST", "/invoke", bytes.NewReader(data))
	req.Header.Set("Authorization", "Bearer "+c.id)
	rec := httptest.NewRecorder()
	c.relay.ServeHTTP(rec, req)
	var res core.Response
	if err := json.Unmarshal(rec.Body.Bytes(), &res); err != nil {
		return nil, err
	}
	if res.Error != nil {
		return nil, res.Error
	}
	return res.Result, nil
}

func start(t *testing.T, db, namespace string) (func(string) client, func()) {
	t.Helper()
	r := core.New(core.Config{
		Authenticate: func(_ context.Context, id string) (core.Identity, error) {
			return core.Identity{ID: id, Namespace: namespace}, nil
		},
		// Let the mod enforce actor and object checks even with broad relay access.
		Authorize: func(context.Context, core.Identity, core.Access) bool { return true },
	})
	host := modkit.NewHost(r, namespace)
	stop := sync.OnceFunc(func() {
		if err := host.Close(); err != nil {
			t.Error(err)
		}
		r.Close()
	})
	t.Cleanup(stop)
	def := hires.Mod()
	schema := storage.Schema{Mod: api.Name, Migrations: hires.Migrations(), Statements: hires.Statements()}
	// Move a live lease into the past without sleeping or changing production SQL.
	schema.Statements["expire"] = `UPDATE hires SET expires_at=clock_timestamp()-interval '1 second'
 WHERE id=($1::jsonb->>'id')::uuid AND lease IS NOT NULL RETURNING to_jsonb(id)`
	def.Methods["expire"] = modkit.Handle("Test fixture", func(ctx modkit.Context, in api.ByID) ([]string, error) {
		return store.Query[string](ctx, "expire", in)
	})
	// Put the current attempt near its hard limit without waiting ten minutes.
	schema.Statements["nearLimit"] = `UPDATE hires SET expires_at=clock_timestamp()+interval '30 seconds',
 lease_limit=clock_timestamp()+interval '1 minute'
 WHERE id=($1::jsonb->>'id')::uuid AND lease IS NOT NULL
 RETURNING jsonb_build_object('expires_at',lease_limit)`
	def.Methods["nearLimit"] = modkit.Handle("Test fixture", func(ctx modkit.Context, in api.ByID) ([]api.Renewal, error) {
		return store.Query[api.Renewal](ctx, "nearLimit", in)
	})
	if err := host.Install(def, storage.Postgres(db, namespace, schema)); err != nil {
		t.Fatal(err)
	}
	return func(id string) client { return client{r, id} }, stop
}

func require[T any](t *testing.T) func(T, error) T {
	return func(value T, err error) T {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
		return value
	}
}

func expectCode(t *testing.T, err error, code string) {
	t.Helper()
	var e *core.Error
	if !errors.As(err, &e) || e.Code != code {
		t.Fatalf("want %s, got %v", code, err)
	}
}

func TestHostedMemory(t *testing.T) {
	db := demo.FreshDatabase(t)
	as, stop := start(t, db, "org")
	owner, guest := as("person:owner"), as("person:guest")
	hire := require[api.Hire](t)
	turn := require[api.Turn](t)
	memory := require[api.Memory](t)
	history := require[[]api.Turn](t)
	input := api.CreateInput{Name: " Editor ", Model: "mock", Instructions: "remember words"}
	h := hire(api.Create(owner, input))
	other := hire(api.Create(owner, input))
	if h.Name != "Editor" || h.Owner != owner.id || h.Agent != "agent:"+h.ID || h.State != "active" || h.ID == other.ID {
		t.Fatal(h, other)
	}
	id := h.ID
	agent := as(h.Agent)
	_, err := api.Create(agent, input)
	expectCode(t, err, "denied")
	_, err = owner.Invoke(api.CreateMethod, json.RawMessage(`{"name":"x","model":"mock","owner":"person:guest"}`))
	expectCode(t, err, "invalid_input")
	_, err = api.Get(guest, id)
	expectCode(t, err, "unavailable")
	hire(api.Delegate(owner, api.DelegateInput{ID: id, Principal: guest.id}))
	page := require[[]api.Hire](t)(api.List(guest, api.ListInput{}))
	if len(page) != 1 || page[0].ID != id {
		t.Fatal(page)
	}
	for _, method := range []func(modkit.Invoker, string) (api.Hire, error){api.Pause, api.Resume, api.Fire} {
		_, err := method(guest, id)
		expectCode(t, err, "unavailable")
	}
	_, err = api.Delegate(guest, api.DelegateInput{ID: id})
	expectCode(t, err, "unavailable")
	_, err = api.ReadMemory(guest, id)
	expectCode(t, err, "unavailable")
	first := turn(api.Send(guest, api.SendInput{ID: id, Text: "blue"}))
	second := turn(api.Send(owner, api.SendInput{ID: id, Text: "green"}))
	if first.Sequence != 1 || first.Sender != guest.id || second.Sequence != 2 {
		t.Fatal(first, second)
	}
	for _, actor := range []client{owner, guest, as(other.Agent)} {
		_, err := api.Claim(actor, id)
		expectCode(t, err, "unavailable")
	}
	run := func(_ context.Context, job worker.Job) (worker.Result, error) {
		if job.Instructions != input.Instructions || job.Model != input.Model || job.Turn.Status != "running" {
			t.Fatal(job)
		}
		return worker.Result{Reply: "saved", Memory: job.Memory.Text + job.Turn.Text}, nil
	}
	done := turn(worker.RunOne(t.Context(), agent, id, run))
	if done.Status != "completed" || done.Sequence != 1 || done.Reply != "saved" {
		t.Fatal(done)
	}
	if got := history(api.History(guest, api.HistoryInput{ID: id})); len(got) != 1 || got[0] != done {
		t.Fatal(got)
	}
	if got := history(api.History(owner, api.HistoryInput{ID: id})); len(got) != 2 || got[0] != done || got[1] != second {
		t.Fatal(got)
	}
	hire(api.Delegate(owner, api.DelegateInput{ID: id}))
	if got := history(api.History(guest, api.HistoryInput{ID: id})); len(got) != 0 {
		t.Fatal(got)
	}
	_, err = api.Send(guest, api.SendInput{ID: id, Text: "revoked"})
	expectCode(t, err, "unavailable")
	stop()

	as, _ = start(t, db, "org")
	owner, agent = as(owner.id), as(h.Agent)
	if got := memory(api.ReadMemory(owner, id)); got != (api.Memory{}) {
		t.Fatal(got)
	}
	if got := turn(worker.RunOne(t.Context(), agent, id, run)); got.Sequence != 2 {
		t.Fatal(got)
	}
	turn(api.Send(owner, api.SendInput{ID: id, Text: "fail"}))
	failure := errors.New("mock failure")
	failed, err := worker.RunOne(t.Context(), agent, id, func(context.Context, worker.Job) (worker.Result, error) {
		return worker.Result{Memory: "discard", Reply: "discard"}, failure
	})
	if !errors.Is(err, failure) || failed.Status != "failed" || failed.Reply != "" {
		t.Fatal(failed, err)
	}
	if got := memory(api.ReadMemory(owner, id)); got != (api.Memory{Revision: 1, Text: "green"}) {
		t.Fatal(got)
	}
	if got := memory(api.ReadMemory(owner, other.ID)); got != (api.Memory{}) {
		t.Fatal(got)
	}
	if got := hire(api.Get(owner, id)); got.Finished != 3 || got.Submitted != 3 {
		t.Fatal(got)
	}
	elsewhere, _ := start(t, db, "other")
	_, err = api.ReadMemory(elsewhere(owner.id), id)
	expectCode(t, err, "unavailable")
}

func TestOwnerSettings(t *testing.T) {
	as, _ := start(t, demo.FreshDatabase(t), "org")
	owner, guest := as("person:owner"), as("person:guest")
	hire := require[api.Hire](t)
	settings := require[api.Settings](t)
	h := hire(api.Create(owner, api.CreateInput{Name: "Editor", Model: "first", Instructions: "Draft"}))
	agent := as(h.Agent)
	hire(api.Delegate(owner, api.DelegateInput{ID: h.ID, Principal: guest.id}))
	before := settings(api.ReadSettings(owner, h.ID))
	if before.Name != h.Name || before.Model != h.Model || before.Instructions != "Draft" || before.ID != h.ID {
		t.Fatal(before)
	}
	edit := before
	edit.Name, edit.Model, edit.Instructions = " Reviewer ", " second ", " Review\n"
	for _, other := range []client{guest, agent} {
		_, err := api.ReadSettings(other, h.ID)
		expectCode(t, err, "unavailable")
		_, err = api.Update(other, edit)
		expectCode(t, err, "unavailable")
	}
	invalid := edit
	invalid.Model = " "
	_, err := api.Update(owner, invalid)
	expectCode(t, err, "invalid_input")
	turn := require[api.Turn](t)(api.Send(owner, api.SendInput{ID: h.ID, Text: "check"}))
	work := require[api.Work](t)
	first := work(api.Claim(agent, h.ID))
	_, err = api.Update(owner, edit)
	expectCode(t, err, "unavailable")
	require[api.Renewal](t)(api.Renew(agent, api.RenewInput{ID: h.ID, Lease: first.Lease}))
	require[[]string](t)(modkit.Invoke[[]string](owner, "hires.expire", api.ByID{ID: h.ID}))
	updated := hire(api.Update(owner, edit))
	if updated.Name != "Reviewer" || updated.Model != "second" || updated.Agent != h.Agent || updated.Delegate != guest.id {
		t.Fatal(updated)
	}
	_, err = api.Update(owner, before)
	expectCode(t, err, "unavailable")
	retry := work(api.Claim(agent, h.ID))
	if retry.Model != updated.Model || retry.Instructions != edit.Instructions || retry.Turn.Sequence != turn.Sequence {
		t.Fatal(retry)
	}
	hire(api.Pause(owner, h.ID))
	current := settings(api.ReadSettings(owner, h.ID))
	current.Instructions = ""
	if cleared := hire(api.Update(owner, current)); cleared.State != "paused" {
		t.Fatal(cleared)
	}
	final := settings(api.ReadSettings(owner, h.ID))
	if final.Instructions != "" {
		t.Fatal(final)
	}
	hire(api.Fire(owner, h.ID))
	_, err = api.Update(owner, final)
	expectCode(t, err, "unavailable")
}

func TestLeaseLifecycle(t *testing.T) {
	as, _ := start(t, demo.FreshDatabase(t), "org")
	owner := as("person:owner")
	hire := require[api.Hire](t)
	turn := require[api.Turn](t)
	claim := require[api.Work](t)
	history := require[[]api.Turn](t)
	h := hire(api.Create(owner, api.CreateInput{Name: "Writer", Model: "mock"}))
	id, agent := h.ID, as(h.Agent)
	for i := range 9 {
		if got := turn(api.Send(owner, api.SendInput{ID: id, Text: "next"})); got.Sequence != int64(i+1) {
			t.Fatal(got)
		}
	}
	type attempt struct {
		work api.Work
		err  error
	}
	results := make(chan attempt, 2)
	for range 2 {
		go func() {
			work, err := api.Claim(agent, id)
			results <- attempt{work, err}
		}()
	}
	a, b := <-results, <-results
	if a.err != nil {
		a, b = b, a
	}
	first := claim(a.work, a.err)
	expectCode(t, b.err, "unavailable")
	if first.Turn.Sequence != 1 || first.Lease == "" || first.ExpiresAt.IsZero() {
		t.Fatal(first)
	}
	page := history(api.History(owner, api.HistoryInput{ID: id}))
	if len(page) != 8 || page[0].Status != "running" || page[1].Status != "queued" {
		t.Fatal(page)
	}
	if tail := history(api.History(owner, api.HistoryInput{ID: id, After: 8})); len(tail) != 1 || tail[0].Sequence != 9 {
		t.Fatal(tail)
	}
	renewed := require[api.Renewal](t)(api.Renew(agent, api.RenewInput{ID: id, Lease: first.Lease}))
	if !renewed.ExpiresAt.After(first.ExpiresAt) {
		t.Fatal("lease did not advance", renewed)
	}
	rejectStale := func(c client, work api.Work) {
		t.Helper()
		_, err := api.Renew(c, api.RenewInput{ID: id, Lease: work.Lease})
		expectCode(t, err, "unavailable")
		_, err = api.Finish(c, api.FinishInput{ID: id, Lease: work.Lease, Reply: "late", Memory: "bad"})
		expectCode(t, err, "unavailable")
	}
	rejectStale(owner, first)
	expired := require[[]string](t)(modkit.Invoke[[]string](owner, "hires.expire", api.ByID{ID: id}))
	if len(expired) != 1 || expired[0] != id {
		t.Fatal(expired)
	}
	rejectStale(agent, first)
	retry := claim(api.Claim(agent, id))
	if retry.Lease == first.Lease || retry.Turn != first.Turn {
		t.Fatal(retry)
	}
	rejectStale(agent, first)
	hire(api.Pause(owner, id))
	_, err := api.Send(owner, api.SendInput{ID: id, Text: "paused"})
	expectCode(t, err, "unavailable")
	_, err = api.Claim(agent, id)
	expectCode(t, err, "unavailable")
	hire(api.Resume(owner, id))
	rejectStale(agent, retry)
	current := claim(api.Claim(agent, id))
	if current.Turn != first.Turn || current.Lease == retry.Lease {
		t.Fatal(current)
	}
	limits := require[[]api.Renewal](t)(modkit.Invoke[[]api.Renewal](owner, "hires.nearLimit", api.ByID{ID: id}))
	renew := api.RenewInput{ID: id, Lease: current.Lease}
	capped := require[api.Renewal](t)(api.Renew(agent, renew))
	if len(limits) != 1 || !capped.ExpiresAt.Equal(limits[0].ExpiresAt) {
		t.Fatal(capped, limits)
	}
	_, err = api.Renew(agent, renew)
	expectCode(t, err, "unavailable")
	// A capped lease still permits a finish until its expiry.
	turn(api.Finish(agent, api.FinishInput{ID: id, Lease: current.Lease, Reply: "ok", Memory: "only once"}))
	rejectStale(agent, current)
	next := claim(api.Claim(agent, id))
	if next.Turn.Sequence != 2 || next.Memory != (api.Memory{Revision: 1, Text: "only once"}) {
		t.Fatal(next)
	}
	hire(api.Delegate(owner, api.DelegateInput{ID: id, Principal: "person:guest"}))
	fired := hire(api.Fire(owner, id))
	if fired.State != "fired" || fired.Delegate != "" || fired.Finished != 1 {
		t.Fatal(fired)
	}
	rejectStale(agent, next)
	_, err = api.Resume(owner, id)
	expectCode(t, err, "unavailable")
	_, err = api.Get(as("person:guest"), id)
	expectCode(t, err, "unavailable")
	_, err = api.Claim(agent, id)
	expectCode(t, err, "unavailable")
	page = history(api.History(owner, api.HistoryInput{ID: id}))
	if len(page) != 8 || page[0].Status != "completed" || page[1].Status != "cancelled" || page[7].Status != "cancelled" {
		t.Fatal(page)
	}
}

func TestAbandonedAttemptsUnblockQueue(t *testing.T) {
	as, _ := start(t, demo.FreshDatabase(t), "org")
	owner := as("person:owner")
	h := require[api.Hire](t)(api.Create(owner, api.CreateInput{Name: "Writer", Model: "mock"}))
	agent := as(h.Agent)
	for range 2 {
		require[api.Turn](t)(api.Send(owner, api.SendInput{ID: h.ID, Text: "next"}))
	}
	for range 3 {
		w := require[api.Work](t)(api.Claim(agent, h.ID))
		if w.Turn.Sequence != 1 {
			t.Fatal(w)
		}
		require[[]string](t)(modkit.Invoke[[]string](owner, "hires.expire", api.ByID{ID: h.ID}))
	}
	_, err := api.Claim(agent, h.ID)
	expectCode(t, err, "unavailable")
	next := require[api.Work](t)(api.Claim(agent, h.ID))
	if next.Turn.Sequence != 2 || next.Memory != (api.Memory{}) {
		t.Fatal(next)
	}
	history := require[[]api.Turn](t)(api.History(owner, api.HistoryInput{ID: h.ID}))
	if len(history) != 2 || history[0].Status != "failed" || history[1].Status != "running" {
		t.Fatal(history)
	}
}

func TestLeasedToolsAndSteering(t *testing.T) {
	as, _ := start(t, demo.FreshDatabase(t), "org")
	owner, guest := as("person:owner"), as("person:guest")
	create := func(name string) api.Hire {
		return require[api.Hire](t)(api.Create(owner, api.CreateInput{Name: name, Model: "fake"}))
	}
	parent, child := create("parent"), create("child")
	worker := as(parent.Agent)
	grant := api.SetToolsInput{ID: parent.ID, Tools: []api.Grant{{Sender: guest.id, Method: api.SendMethod, Target: child.ID}}}
	delegate := func(id, p string) { require[api.Hire](t)(api.Delegate(owner, api.DelegateInput{ID: id, Principal: p})) }
	delegate(parent.ID, guest.id)
	delegate(child.ID, parent.Agent)
	set := require[[]api.Grant](t)
	claim := require[api.Work](t)
	turn := require[api.Turn](t)
	_, err := api.SetTools(guest, grant)
	expectCode(t, err, "unavailable")
	turn(api.Send(guest, api.SendInput{ID: parent.ID, Text: "prior"}))
	set(api.SetTools(owner, grant))
	old := claim(api.Claim(worker, parent.ID))
	if len(old.Tools) != 0 {
		t.Fatal("retroactive grant")
	}
	req := api.ToolInput{ID: parent.ID, Lease: old.Lease, Target: child.ID, Method: api.SendMethod, Text: "draft"}
	denied := func() {
		t.Helper()
		if _, err := api.Tool(worker, req); err == nil {
			t.Fatal("unexpected tool authorization")
		}
	}
	denied()
	turn(api.Finish(worker, api.FinishInput{ID: parent.ID, Lease: old.Lease, Reply: "hello", Memory: "guest note"}))
	turn(api.Send(guest, api.SendInput{ID: parent.ID, Text: "delegate"}))
	current := claim(api.Claim(worker, parent.ID))
	if len(current.Tools) != 1 || current.Memory.Text != "guest note" {
		t.Fatal(current)
	}
	steer := api.SteerInput{ID: parent.ID, Sequence: 2, Text: "corrected"}
	_, err = api.Steer(owner, steer)
	expectCode(t, err, "unavailable")
	turn(api.Steer(guest, steer))
	req.Lease = current.Lease
	denied()
	_, err = api.Finish(worker, api.FinishInput{ID: parent.ID, Lease: current.Lease, Reply: "stale", Memory: "stale"})
	expectCode(t, err, "unavailable")
	current = claim(api.Claim(worker, parent.ID))
	if current.Turn.Guidance != "corrected" {
		t.Fatal(current)
	}
	req.Lease = current.Lease
	req.Target = parent.ID
	denied()
	req.Target = child.ID
	req.Method = "messages.send"
	denied()
	req.Method = api.SendMethod
	if got := require[api.Observation](t)(api.Tool(worker, req)); got.Status != "waiting" {
		t.Fatal(got)
	}
	denied()
	_, err = api.Steer(guest, steer)
	expectCode(t, err, "unavailable")
	if got := require[api.Hire](t)(api.Get(owner, child.ID)); got.Submitted != 1 {
		t.Fatal(got)
	}
	req.Poll = true
	req.Text = ""
	set(api.SetTools(owner, api.SetToolsInput{ID: parent.ID, Tools: []api.Grant{}}))
	denied()
	delegate(parent.ID, "")
	delegate(parent.ID, guest.id)
	_, err = api.GetActivity(guest, api.ActivityInput{ID: parent.ID, Sequence: 2})
	expectCode(t, err, "unavailable")
	turn(api.Finish(worker, api.FinishInput{ID: parent.ID, Lease: current.Lease, Reply: "prior", Memory: "prior"}))
	turn(api.Send(guest, api.SendInput{ID: parent.ID, Text: "new scope"}))
	if w := claim(api.Claim(worker, parent.ID)); w.Memory.Text != "" || len(w.Tools) != 0 {
		t.Fatal(w)
	}
}

func TestToolInterruptionDoesNotRepeatSend(t *testing.T) {
	as, _ := start(t, demo.FreshDatabase(t), "org")
	owner := as("person:owner")
	create := func(name string) api.Hire {
		return require[api.Hire](t)(api.Create(owner, api.CreateInput{Name: name, Model: "fake"}))
	}
	a, b := create("a"), create("b")
	agent := as(a.Agent)
	require[api.Hire](t)(api.Delegate(owner, api.DelegateInput{ID: b.ID, Principal: a.Agent}))
	require[[]api.Grant](t)(api.SetTools(owner, api.SetToolsInput{ID: a.ID, Tools: []api.Grant{{Sender: owner.id, Method: api.SendMethod, Target: b.ID}}}))
	for range 2 {
		require[api.Turn](t)(api.Send(owner, api.SendInput{ID: a.ID, Text: "ask"}))
	}
	w := require[api.Work](t)(api.Claim(agent, a.ID))
	req := api.ToolInput{ID: a.ID, Lease: w.Lease, Method: api.SendMethod, Target: b.ID, Text: "once"}
	require[api.Observation](t)(api.Tool(agent, req))
	require[[]string](t)(modkit.Invoke[[]string](owner, "hires.expire", api.ByID{ID: a.ID}))
	_, err := api.Claim(agent, a.ID)
	expectCode(t, err, "unavailable")
	if next := require[api.Work](t)(api.Claim(agent, a.ID)); next.Turn.Sequence != 2 {
		t.Fatal(next)
	}
	if b := require[api.Hire](t)(api.Get(owner, b.ID)); b.Submitted != 1 {
		t.Fatal(b)
	}
	if a := require[api.Activity](t)(api.GetActivity(owner, api.ActivityInput{ID: a.ID, Sequence: 1})); a.Turn.Status != "failed" || len(a.Steps) != 1 || a.Steps[0].Status != "waiting" {
		t.Fatal(a)
	}
}
