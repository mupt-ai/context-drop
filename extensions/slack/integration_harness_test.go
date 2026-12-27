package slack_test

import (
	"context"
	"encoding/json"
	"image/color"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"

	"contextdrop.dev/context-drop/api/orgserver"
	"contextdrop.dev/context-drop/api/orgserver/logintest"
	"contextdrop.dev/context-drop/api/orgserver/orgtest"
	"contextdrop.dev/context-drop/extensionapi"
	"contextdrop.dev/context-drop/extensions/slack"
	"contextdrop.dev/context-drop/internal/hires"
	"contextdrop.dev/context-drop/internal/pool"
)

func init() {
	orgserver.SetReceiptTimings(300*time.Millisecond, 20*time.Millisecond)
}

type org struct{ *orgtest.Org }

type (
	fakeMachine  = orgtest.FakeMachine
	lab          = orgtest.Lab
	browser      = orgtest.Browser
	daemon       = orgtest.Daemon
	fakeWorker   = orgtest.FakeWorker
	workerTurn   = orgtest.WorkerTurn
	workerImage  = orgtest.WorkerImage
	consoleAgent = orgtest.ConsoleAgent
)

var (
	ada     = orgtest.Ada
	bob     = orgtest.Bob
	mallory = orgtest.Mallory
)

const (
	evConnected    = orgserver.EventConnected
	evDisconnected = orgserver.EventDisconnected
	evChanged      = orgserver.EventChanged
)

func newOrg(t *testing.T, exts ...extensionapi.Extension) *org {
	return &org{Org: orgtest.NewOrg(t, exts...)}
}
func newAccounts(t *testing.T, exts ...extensionapi.Extension) (*org, *logintest.Provider) {
	o, p := orgtest.NewAccounts(t, exts...)
	return &org{Org: o}, p
}
func newLab(t *testing.T, exts ...extensionapi.Extension) lab { return orgtest.NewLab(t, exts...) }
func newFakeWorker(t *testing.T) *fakeWorker {
	return orgtest.NewFakeWorker(t, "message_slack", "read_slack")
}
func newAgents(t *testing.T, _ string) *hires.Ext {
	return orgtest.NewAgents(t, "message_slack", "read_slack")
}
func fakeWorkerOf(t *testing.T, ext *hires.Ext) *fakeWorker { return orgtest.FakeWorkerOf(t, ext) }
func waitFor(t *testing.T, what string, cond func() bool)   { orgtest.WaitFor(t, what, cond) }
func agent(machine, session, cwd, role, root, active string) pool.Agent {
	return orgtest.Agent(machine, session, cwd, role, root, active)
}
func get(t *testing.T, rawURL string) (int, string) { return orgtest.Get(t, rawURL) }
func said(t *testing.T, c pool.Client, agent, prefix string) string {
	return orgtest.Said(t, c, agent, prefix)
}

// slackJournalEntry is the fake worker's durable record, not a production read API.
type slackJournalEntry struct {
	Role, Text, Name, Result string
	Images                   []workerImage
}

// slackJournal returns only the records for this event on this hire, up to the
// next user message in the same private journal. A missing event returns no scope.
func (o *staffed) slackJournal(t *testing.T, hire, ts string) (scope string, entries []slackJournalEntry) {
	t.Helper()
	machine, session, ok := pool.SplitID(hire)
	name, managed := strings.CutPrefix(machine, pool.AgentPrefix)
	if !ok || !managed || session == "" {
		t.Fatalf("not a hire session: %q", hire)
	}
	prefix := hires.Name + "-log/" + name + "/" + session + "/scope/"
	rows, err := o.Server.Store().DB().QueryContext(t.Context(), `
		SELECT name, data FROM extension_log
		WHERE org = ? AND substr(name, 1, ?) = ? ORDER BY name, seq`, "acme", len(prefix), prefix)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	active := false
	for rows.Next() {
		var log, data string
		if err := rows.Scan(&log, &data); err != nil {
			t.Fatal(err)
		}
		var e slackJournalEntry
		if err := json.Unmarshal([]byte(data), &e); err != nil {
			t.Fatal(err)
		}
		if e.Role == "user" {
			active = slices.Contains(strings.Split(e.Text, "\n"), "ts: "+ts)
			if active {
				if scope != "" || log == prefix {
					t.Fatalf("Slack event %s did not have exactly one scoped admission on %s", ts, hire)
				}
				scope = strings.TrimPrefix(log, prefix)
			}
		}
		if active && log == prefix+scope {
			entries = append(entries, e)
		}
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return scope, entries
}

func (o *staffed) slackJournalEntry(t *testing.T, hire, ts, what string, match func(slackJournalEntry) bool) (string, slackJournalEntry) {
	t.Helper()
	var scope string
	var got slackJournalEntry
	waitFor(t, what, func() bool {
		var entries []slackJournalEntry
		scope, entries = o.slackJournal(t, hire, ts)
		for _, e := range entries {
			if match(e) {
				got = e
				return true
			}
		}
		return false
	})
	return scope, got
}

func (o *staffed) slackTool(t *testing.T, hire, ts, tool string) (string, string) {
	t.Helper()
	scope, got := o.slackJournalEntry(t, hire, ts, tool+" result for "+ts, func(e slackJournalEntry) bool {
		return e.Role == "tool" && e.Name == tool
	})
	return scope, got.Result
}

func picture(t *testing.T, kind string, w, h int, c color.Color) []byte {
	return orgtest.Picture(t, kind, w, h, c)
}
func signInAs(t *testing.T, o *org, p *logintest.Provider, who logintest.Person) (*browser, orgserver.User) {
	return orgtest.SignInAs(t, o.Org, p, who)
}
func logged(t *testing.T, b *browser, orgName, event string) []string {
	return orgtest.Logged(t, b, orgName, event)
}
func integration(t *testing.T, b *browser, orgName, name string) extensionapi.Summary {
	return orgtest.Integration(t, b, orgName, name)
}
func clickConnect(t *testing.T, b *browser, orgName, name string) (int, *url.URL) {
	return orgtest.ClickConnect(t, b, orgName, name)
}
func providerReturns(t *testing.T, b *browser, callback string, query url.Values) *url.URL {
	return orgtest.ProviderReturns(t, b, callback, query)
}
func upload(t *testing.T, b *browser, route, contentType string, body []byte) (int, map[string]any) {
	return orgtest.Upload(t, b, route, contentType, body)
}
func consoleAgents(t *testing.T, b *browser) map[string]consoleAgent {
	return orgtest.ConsoleAgents(t, b)
}
func asking(t *testing.T, c pool.Client, run func(pool.Client) error) (pool.Approval, <-chan error) {
	return orgtest.Asking(t, c, run)
}
func decide(b *browser, a pool.Approval, approve bool) int { return orgtest.Decide(b, a, approve) }
func finished(t *testing.T, what string, done <-chan error) error {
	return orgtest.Finished(t, what, done)
}
func modSend(o *org, can []string, body string) *httptest.ResponseRecorder {
	return o.Server.ModSendForTest("acme", can, body)
}
func slackRead(ctx context.Context, c pool.Client, req slack.ReadRequest) (slack.ReadResult, error) {
	var out slack.ReadResult
	return out, c.Post(ctx, "slack/read", req, &out)
}

type staffed struct {
	*org
	slack  *fakeSlack
	ext    *slack.Ext
	laptop *fakeMachine
	c      pool.Client
}

func staffedOrg(t *testing.T, exts ...*hires.Ext) *staffed {
	t.Helper()
	return newStaffed(t, true, exts...)
}

func newStaffed(t *testing.T, installed bool, exts ...*hires.Ext) *staffed {
	t.Helper()
	fs := &fakeSlack{}
	api := httptest.NewServer(fs)
	t.Cleanup(api.Close)
	ext := &slack.Ext{ClientID: "cid", ClientSecret: "csecret", SigningSecret: "signing", API: api.URL}
	ch := newAgents(t, "")
	if len(exts) > 0 {
		ch = exts[0]
	}
	o := newOrg(t, ext, ch)
	if installed {
		if err := ext.Connect(slack.Workspace{Org: "acme", TeamID: "T1", TeamName: "Acme", BotUserID: "U0000BOT"}, "xoxb-secret"); err != nil {
			t.Fatal(err)
		}
	}
	laptop := &fakeMachine{Name: "laptop", AgentList: []pool.Agent{agent("laptop", "cc-00000001", "/work/app", "main", "", "2026-11-17T10:00:00Z")}}
	c := o.Join(laptop)
	waitFor(t, "the laptop's agents", func() bool { return len(o.Server.Agents("acme")) == 1 })
	return &staffed{org: o, slack: fs, ext: ext, laptop: laptop, c: c}
}

func (o *staffed) create(t *testing.T, c pool.Client, in hires.Settings) string {
	t.Helper()
	if in.Name == "ops" {
		in.Front = new(true)
		in.People = hires.PeopleOrg
		in.Machines = []string{hires.All}
	}
	if in.Key == "" {
		in.Key = "sk-ant-right"
	}
	var st hires.Status
	if err := c.Post(context.Background(), "agents/create", in, &st); err != nil {
		t.Fatal(err)
	}
	if machine, _, ok := pool.SplitID(st.Agent); !ok || machine != hires.Machine(in.Name) {
		t.Fatalf("made, the status is %+v", st)
	}
	waitFor(t, "the hire among the org's agents", func() bool {
		return slices.ContainsFunc(o.Server.Agents("acme"), func(a pool.Agent) bool { return a.ID == st.Agent && a.Status != pool.StatusOffline })
	})
	return st.Agent
}

func (o *staffed) ops(t *testing.T) string { return o.create(t, o.c, hires.Settings{Name: "ops"}) }
func (o *staffed) posts() []map[string]any { return o.slack.called("chat.postMessage") }
func (o *staffed) dm(t *testing.T, id, text, ts string) {
	t.Helper()
	o.org.slackEvent(t, id, map[string]any{"type": "message", "user": "U0000ALX", "text": text, "channel": "D0000ALX", "channel_type": "im", "ts": ts})
}

func staffedLab(t *testing.T) (l lab, ext *slack.Ext, fs *fakeSlack, laptop, desk daemon) {
	t.Helper()
	fs = &fakeSlack{}
	api := httptest.NewServer(fs)
	t.Cleanup(api.Close)
	ext = &slack.Ext{API: api.URL}
	l = newLab(t, ext, newAgents(t, ""))
	ctx := context.Background()
	laptop = l.Add(l.Invite(l.Ada), &fakeMachine{Name: "laptop"}, pool.AcceptOrg)
	desk = l.Add(l.Invite(l.Bob), &fakeMachine{Name: "desk"}, pool.AcceptOrg)
	ask, done := asking(t, laptop.Client, func(c pool.Client) error {
		return c.Post(ctx, "agents/create", hires.Settings{Name: "ops", Front: new(true), People: hires.PeopleOrg, Key: "sk-ant-right"}, nil)
	})
	if code := decide(l.Ada, ask, true); code != http.StatusNoContent {
		t.Fatalf("Ada approving ops: %d", code)
	}
	if err := finished(t, "making ops", done); err != nil {
		t.Fatal(err)
	}
	if err := desk.Post(ctx, "agents/create", hires.Settings{Name: "bob", Key: "sk-ant-right"}, nil); err != nil {
		t.Fatal(err)
	}
	return l, ext, fs, laptop, desk
}

func mustMarshal(v any) []byte {
	b, _ := json.Marshal(v)
	return b
}
