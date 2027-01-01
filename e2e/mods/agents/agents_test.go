package agents_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"contextdrop.dev/context-drop/core"
	"contextdrop.dev/context-drop/e2e/mods/internal/demo"
	"contextdrop.dev/context-drop/modkit"
	"contextdrop.dev/context-drop/mods/agents"
	"contextdrop.dev/context-drop/mods/agents/api"
	"contextdrop.dev/context-drop/mods/harnesses"
	harness "contextdrop.dev/context-drop/mods/harnesses/api"
	"contextdrop.dev/context-drop/mods/storage"
)

// Exercise the HTTP handler and schemas in memory. Only Postgres needs a service.
type client struct {
	relay *core.Runtime
	id    string
}

func (c client) Invoke(name string, in json.RawMessage) (json.RawMessage, error) {
	b, err := json.Marshal(core.Request{Name: name, Input: in})
	if err != nil {
		return nil, err
	}
	req := httptest.NewRequest("POST", "/invoke", bytes.NewReader(b))
	req.Header.Set("Authorization", "Bearer "+c.id)
	w := httptest.NewRecorder()
	c.relay.ServeHTTP(w, req)
	var out core.Response
	if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
		return nil, err
	}
	if out.Error != nil {
		return nil, out.Error
	}
	return out.Result, nil
}

func TestLifecycle(t *testing.T) {
	db := demo.FreshDatabase(t)
	const ns = "org"
	relay := core.New(core.Config{
		Authenticate: func(_ context.Context, id string) (core.Identity, error) {
			return core.Identity{Namespace: ns, ID: id}, nil
		},
		Authorize: func(_ context.Context, _ core.Identity, a core.Access) bool {
			return a.Action == "invoke" && (a.Owner.ID == "agents" || a.Owner.ID == "harnesses" || a.Name == "storage.query" && len(a.Via) == 1 && a.Via[0].ID == "agents")
		},
	})
	defer relay.Close()
	host := modkit.NewHost(relay, ns)
	defer host.Close()
	var issued, revoked atomic.Int32
	var outage, machineRevoked atomic.Bool
	var requests atomic.Int32
	var redirect atomic.Bool
	transcript := "first-turn" + strings.Repeat("€", (api.MaxTranscript-14)/3) + "end!"
	recent := strings.Repeat("x", (16<<10)-7) + "latest"
	askServer(t, func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		if redirect.Load() {
			http.Redirect(w, r, "/other", http.StatusTemporaryRedirect)
			return
		}
		if r.Method != "POST" || r.URL.Path != "/chat/completions" || r.Header.Get("Authorization") != "Bearer test-provider-key" {
			t.Error("wrong provider request")
		}
		data, err := io.ReadAll(r.Body)
		for _, private := range []string{"private", "agent:", "cli-test", "Review"} {
			if bytes.Contains(data, []byte(private)) {
				t.Error("unexpected provider context", private)
			}
		}
		var req struct {
			Model    string
			Store    *bool
			Messages []struct{ Role, Content string }
			Tools    json.RawMessage
		}
		if err != nil || json.Unmarshal(data, &req) != nil || req.Model != "test-model" || req.Store == nil || *req.Store || req.Tools != nil || len(req.Messages) != 2 || req.Messages[0].Role != "system" || req.Messages[1].Role != "user" {
			t.Error("expected stateless chat request without tools")
			return
		}
		var input struct {
			Question   string
			Output     string `json:"output_snapshot"`
			Truncated  bool
			Transcript string
		}
		if json.Unmarshal([]byte(req.Messages[1].Content), &input) != nil {
			t.Error("invalid provider payload")
			return
		}
		if input.Question == "full history?" {
			if input.Transcript != transcript || input.Output != "" || input.Truncated {
				t.Error("missing, clipped or mixed transcript")
			}
		} else if input.Question != "what changed?" || input.Output != recent || !input.Truncated || input.Transcript != "" {
			t.Error("incorrect question or UTF-8 snapshot tail")
		}
		io.WriteString(w, `{"choices":[{"message":{"content":"answer"}}],"metadata":"private"}`)
	})
	provider, err := agents.AskEnvironment(os.Getenv)
	if err != nil {
		t.Fatal(err)
	}
	cfg := agents.Config{Ask: provider,
		MachineOwner: func(_ modkit.Context, id string) (string, error) {
			if (id == "m" && !machineRevoked.Load()) || id == "other" {
				return "p", nil
			}
			return "", errors.New("revoked")
		},
		Issue: func(_ context.Context, person, id string, ttl time.Duration) (string, string, error) {
			if person != "p" || id == "" || strings.Contains(id, ":") || ttl != 24*time.Hour {
				return "", "", errors.New("wrong scope")
			}
			issued.Add(1)
			return "fake-" + id, "credential-" + id, nil
		},
		Revoke: func(_ context.Context, id string) error {
			if outage.Load() || !strings.HasPrefix(id, "credential-") {
				return errors.New("offline")
			}
			revoked.Add(1)
			return nil
		},
	}
	machines := modkit.Definition{Name: "machines", Version: "1.0.0", Methods: map[string]modkit.Method{
		"get": modkit.Handle("stub", func(modkit.Context, struct{}) (struct{}, error) { return struct{}{}, nil }),
	}}
	store := storage.Postgres(db, ns, storage.Schema{Mod: api.Name, Migrations: agents.Migrations(), Statements: agents.Statements()})
	if err := host.Install(store, machines, agents.Mod(cfg), harnesses.Mod()); err != nil {
		t.Fatal(err)
	}
	owner, other, machine, second := client{relay, "person:p"}, client{relay, "person:q"}, client{relay, "machine:m"}, client{relay, "machine:other"}
	reject := func(err error, code string) {
		t.Helper()
		var e *core.Error
		if !errors.As(err, &e) || e.Code != code {
			t.Fatalf("expected %s, got %v", code, err)
		}
	}
	if catalog, err := harness.List(owner); err != nil || len(catalog) != 5 {
		t.Fatal(catalog, err)
	}
	launch := api.Launch{Kind: "codex", Args: []string{"--flag", "two words", ""}, Prompt: "private prompt"}
	input := api.StartInput{MachineID: machine.id, Launch: launch}
	_, err = api.Start(other, input)
	reject(err, "denied")
	_, err = api.Register(owner, launch)
	reject(err, "denied")
	_, err = api.Poll(client{relay, "machine:revoked"})
	reject(err, "denied")
	queued, err := api.Start(owner, input)
	if err != nil || queued.State != "queued" || queued.PersonID != owner.id || issued.Load() != 0 {
		t.Fatal(queued, err)
	}
	if res, err := api.Poll(second); err != nil || res.Work != nil {
		t.Fatal("foreign claim", err)
	}
	if a, err := api.Stop(owner, queued.ID); err != nil || a.State != "stopped" {
		t.Fatal(a, err)
	}
	if res, err := api.Poll(machine); err != nil || res.Work != nil {
		t.Fatal("cancelled claim", err)
	}
	a, err := api.Start(owner, input)
	if err != nil {
		t.Fatal(err)
	}
	res, err := api.Poll(machine)
	if err != nil || res.Work == nil {
		t.Fatal("missing work", err)
	}
	work := res.Work
	if work.Agent.ID != a.ID || work.Agent.State != "running" || work.Token != "fake-"+strings.TrimPrefix(a.ID, "agent:") || !slices.Equal(work.Launch.Args, launch.Args) || work.Launch.Prompt != launch.Prompt {
		t.Fatal("incorrect work")
	}
	if next, err := api.Poll(machine); err != nil || next.Work != nil || issued.Load() != 1 {
		t.Fatal("duplicate claim", err)
	}
	if rows, err := api.List(other, api.ListInput{MachineID: machine.id}); err != nil || len(rows) != 2 {
		t.Fatal(rows, err)
	}
	report := api.ReportInput{ID: a.ID, State: "running", Output: "old-private€" + recent}
	_, err = api.Report(second, report)
	reject(err, "not_found")
	if _, err = api.Report(machine, report); err != nil {
		t.Fatal(err)
	}
	b, err := other.Invoke(api.GetMethod, []byte(`{"id":"`+a.ID+`"}`))
	if err != nil || !bytes.Contains(b, []byte(a.ID)) || bytes.Contains(b, []byte("private")) || bytes.Contains(b, []byte("credential")) || bytes.Contains(b, []byte("fake-")) {
		t.Fatal("bad public record", err)
	}
	if s, err := api.Read(owner, a.ID); err != nil || s.Output != report.Output {
		t.Fatal(s, err)
	}
	q := api.AskInput{Target: a.ID, Question: "what changed?"}
	if _, err := api.Ask(owner, q); err == nil {
		t.Fatal("missing consent")
	}
	q.SendContext = true
	if _, err := api.Ask(other, q); err == nil || requests.Load() != 0 {
		t.Fatal("unauthorized disclosure")
	}
	q.Target = strings.TrimPrefix(a.ID, "agent:")
	if got, err := api.Ask(owner, q); err != nil || got.Answer != "answer" || !got.Truncated || got.Source != "output_snapshot" || requests.Load() != 1 {
		t.Fatal(got, err)
	}
	if _, err := api.Ask(second, q); err == nil || requests.Load() != 1 {
		t.Fatal("unrelated machine accessed output")
	}
	if _, err := api.Ask(machine, q); err != nil || requests.Load() != 2 {
		t.Fatal("enrolled machine ask", err)
	}
	managedCopy := report
	managedCopy.Transcript, managedCopy.TranscriptComplete = "not eligible", true
	_, err = api.Report(machine, managedCopy)
	reject(err, "not_found")
	redirect.Store(true)
	if _, err := api.Ask(owner, q); err == nil || requests.Load() != 3 {
		t.Fatal("provider redirect not rejected")
	}
	_, err = api.Read(other, a.ID)
	reject(err, "not_found")
	_, err = api.Stop(other, a.ID)
	reject(err, "not_found")
	outage.Store(true)
	_, err = api.Stop(owner, a.ID)
	reject(err, "unavailable")
	if s, err := api.Report(machine, report); err != nil || s.State != "stopping" {
		t.Fatal(s, err)
	}
	report.State = "stopped"
	_, err = api.Report(machine, report)
	reject(err, "unavailable")
	outage.Store(false)
	if s, err := api.Report(machine, report); err != nil || s.State != "stopped" || revoked.Load() != 1 {
		t.Fatal(s, err)
	}
	report.State = "running"
	_, err = api.Report(machine, report)
	reject(err, "not_found")
	local, err := api.Register(machine, launch)
	if err != nil || local.Agent.MachineID != machine.id || local.Token == "" {
		t.Fatal("registration failed", err)
	}
	redirect.Store(false)
	// An opted-in local registration can supply a complete isolated copy.
	{
		id := local.Agent.ID
		copyReport := api.ReportInput{ID: id, State: "running", Output: report.Output, Transcript: transcript, TranscriptComplete: true}
		_, err := api.Report(second, copyReport)
		reject(err, "not_found")
		for _, bad := range []api.ReportInput{
			{ID: id, State: "running", Transcript: "partial"},
			{ID: id, State: "running", TranscriptComplete: true},
			{ID: id, State: "running", Transcript: transcript + "!", TranscriptComplete: true},
		} {
			_, err := api.Report(machine, bad)
			reject(err, "invalid_input")
		}
		data, err := json.Marshal(copyReport)
		if err != nil {
			t.Fatal(err)
		}
		// Inspect raw wire replies; typed clients would silently drop extra fields.
		byID := []byte(`{"id":"` + id + `"}`)
		for _, call := range []struct {
			as     client
			method string
			input  []byte
		}{
			{machine, api.ReportMethod, data},
			{other, api.GetMethod, byID},
			{other, api.ListMethod, []byte("{}")},
			{owner, api.ReadMethod, byID},
			{client{relay, id}, api.ReadMethod, byID},
		} {
			raw, err := call.as.Invoke(call.method, call.input)
			if err != nil || !bytes.Contains(raw, []byte(id)) || bytes.Contains(raw, []byte("first-turn")) || bytes.Contains(raw, []byte("transcript")) {
				t.Fatalf("unexpected %s disclosure or failure: %v", call.method, err)
			}
		}
		full := api.AskInput{Target: id, Question: "full history?", Context: "transcript", SendContext: true, SendTranscript: true}
		blocked := func(as client, q api.AskInput, code string) {
			t.Helper()
			before := requests.Load()
			_, err := api.Ask(as, q)
			reject(err, code)
			if requests.Load() != before {
				t.Fatal("contacted provider for rejected transcript request")
			}
		}
		noConsent := full
		noConsent.SendTranscript = false
		blocked(owner, noConsent, "invalid_input")
		noConsent = full
		noConsent.SendContext = false
		blocked(owner, noConsent, "invalid_input")
		ambiguous := full
		ambiguous.Context = ""
		blocked(owner, ambiguous, "invalid_input")
		blocked(other, full, "not_found")
		blocked(second, full, "not_found")
		blocked(client{relay, id}, full, "denied")
		machineRevoked.Store(true)
		blocked(owner, full, "denied")
		machineRevoked.Store(false)
		if got, err := api.Ask(owner, api.AskInput{Target: id, Question: "what changed?", SendContext: true}); err != nil || got.Source != "output_snapshot" {
			t.Fatal("default must remain snapshot", err)
		}
		for _, as := range []client{owner, machine} {
			if got, err := api.Ask(as, full); err != nil || got.Source != "transcript" || got.Truncated || got.Answer != "answer" {
				t.Fatal("complete transcript unavailable", err)
			}
		}
		if _, err := api.Report(machine, api.ReportInput{ID: id, State: "running", Output: "still available"}); err != nil {
			t.Fatal(err)
		}
		blocked(owner, full, "not_found")
	}
	// Discard a successful poll reply before starting the child. An
	// authoritative worker inventory must recover it without relaunching.
	lost, err := api.Start(owner, input)
	if err != nil {
		t.Fatal(err)
	}
	if result, err := api.PollWorker(machine, nil); err != nil || result.Work == nil || result.Work.Agent.ID != lost.ID {
		t.Fatal("missing claim", err)
	}
	if _, err := api.PollWorker(second, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := api.PollWorker(machine, []string{lost.ID}); err != nil {
		t.Fatal(err)
	}
	if a, err := api.Get(owner, lost.ID); err != nil || a.State != "running" {
		t.Fatal(a, err)
	}
	outage.Store(true)
	_, err = api.PollWorker(machine, nil)
	reject(err, "unavailable")
	outage.Store(false)
	if result, err := api.PollWorker(machine, nil); err != nil || result.Work != nil || revoked.Load() != 2 {
		t.Fatal("lost claim recovery", err)
	}
	if a, err := api.Get(owner, lost.ID); err != nil || a.State != "failed" {
		t.Fatal(a, err)
	}
	if a, err := api.Get(owner, local.Agent.ID); err != nil || a.State != "running" {
		t.Fatal(a, err)
	}
	self := client{relay, local.Agent.ID}
	_, err = api.Start(self, input)
	reject(err, "denied")
	if s, err := api.Stop(self, self.id); err != nil || s.State != "stopping" || revoked.Load() != 3 {
		t.Fatal(s, err)
	}
}
