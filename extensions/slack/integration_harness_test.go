package slack_test

import (
	"context"
	"image/color"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"testing"
	"time"

	"contextdrop.dev/context-drop/core/hireapi"
	"contextdrop.dev/context-drop/core/pool"
	"contextdrop.dev/context-drop/extensions/sdk"
	"contextdrop.dev/context-drop/extensions/slack"
	"contextdrop.dev/context-drop/server/hires"
	"contextdrop.dev/context-drop/server/orgserver"
	"contextdrop.dev/context-drop/server/orgserver/logintest"
	"contextdrop.dev/context-drop/server/orgserver/orgtest"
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
	ada = orgtest.Ada
)

const (
	evConnected    = orgserver.EventConnected
	evDisconnected = orgserver.EventDisconnected
	evChanged      = orgserver.EventChanged
)

// theirApp is an app the org made in Slack itself.
var theirApp = slack.BroughtApp{App: "A0BROUGHT", ClientID: "their-cid", ClientSecret: "their-csecret", SigningSecret: "their-signing"}

// connect connects an org to the fake Slack workspace, whose app signs its events with "signing".
func connect(t *testing.T, o *orgtest.Org, ext *slack.Ext, org string) {
	t.Helper()
	signing, err := o.Server.Store().Seal("signing")
	if err != nil {
		t.Fatal(err)
	}
	if err := ext.Connect(slack.Workspace{Org: org, TeamID: "T1", TeamName: "Acme", BotUserID: "U0000BOT", SigningSealed: signing}, "xoxb-secret"); err != nil {
		t.Fatal(err)
	}
}

// link has a Slack user be the account a person of the org acme has linked, as they do from the console.
func link(t *testing.T, o *org, user, id, name string) {
	t.Helper()
	for _, q := range []string{
		`INSERT INTO users (id, email, name, created_at) VALUES ('` + id + `', '` + id + `@example.com', '` + name + `', '2026-01-01T00:00:00Z')`,
		`INSERT INTO org_members (org, user_id, role, added_at) VALUES ('acme', '` + id + `', 'member', '2026-01-01T00:00:00Z')`,
		`INSERT INTO links (id, org, user_id, channel, address, label, verified, created) VALUES ('link_` + id + `', 'acme', '` + id + `', 'slack', '@` + user + `', '', 1, 1)`,
	} {
		if _, err := o.Server.Store().DB().Exec(q); err != nil {
			t.Fatal(err)
		}
	}
}

// slackCommand is `cdrop slack args...`, which must succeed; it returns the command's steps.
func slackCommand(t *testing.T, c pool.Client, args []string, on ...string) []sdk.CommandStep {
	t.Helper()
	var out sdk.CommandResponse
	if err := c.Post(context.Background(), "extensions/slack/command", map[string]any{"command": args, "args": on}, &out); err != nil {
		t.Fatalf("slack %v %v: %v", args, on, err)
	}
	return out.Steps
}

func newOrg(t *testing.T, exts ...sdk.Extension) *org {
	return &org{Org: orgtest.NewOrg(t, exts...)}
}
func newAccounts(t *testing.T, exts ...sdk.Extension) (*org, *logintest.Provider) {
	o, p := orgtest.NewAccounts(t, exts...)
	return &org{Org: o}, p
}
func newLab(t *testing.T, exts ...sdk.Extension) lab { return orgtest.NewLab(t, exts...) }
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
func picture(t *testing.T, kind string, w, h int, c color.Color) []byte {
	return orgtest.Picture(t, kind, w, h, c)
}
func signInAs(t *testing.T, o *org, p *logintest.Provider, who logintest.Person) (*browser, orgserver.User) {
	return orgtest.SignInAs(t, o.Org, p, who)
}
func logged(t *testing.T, b *browser, orgName, event string) []string {
	return orgtest.Logged(t, b, orgName, event)
}
func integration(t *testing.T, b *browser, orgName, name string) sdk.Summary {
	return orgtest.Integration(t, b, orgName, name)
}
func clickConnect(t *testing.T, b *browser, orgName, name string) (int, *url.URL) {
	return orgtest.ClickConnect(t, b, orgName, name)
}
func providerReturns(t *testing.T, b *browser, callback string, query url.Values) *url.URL {
	return orgtest.ProviderReturns(t, b, callback, query)
}
func consoleAgents(t *testing.T, b *browser) map[string]consoleAgent {
	return orgtest.ConsoleAgents(t, b)
}
func asking(t *testing.T, c pool.Client, run func(pool.Client) error) (pool.Approval, <-chan error) {
	return orgtest.Asking(t, c, run)
}

// approved makes a machine's call that changes who reaches agents, which waits until an owner approves it.
func approved(t *testing.T, owner *browser, c pool.Client, path string, req any) {
	t.Helper()
	approval, done := asking(t, c, func(c pool.Client) error { return c.Post(context.Background(), path, req, nil) })
	if code := decide(owner, approval, true); code != http.StatusNoContent {
		t.Fatalf("approve %+v: %d", req, code)
	}
	if err := <-done; err != nil {
		t.Fatalf("%+v once approved: %v", req, err)
	}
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
	return out, c.Post(ctx, "ext/slack/read", req, &out)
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
	ext := &slack.Ext{API: api.URL}
	ch := newAgents(t, "")
	if len(exts) > 0 {
		ch = exts[0]
	}
	o := newOrg(t, ext, ch)
	if installed {
		connect(t, o.Org, ext, "acme")
	}
	laptop := &fakeMachine{Name: "laptop", AgentList: []pool.Agent{agent("laptop", "cc-00000001", "/work/app", "main", "", "2026-11-17T10:00:00Z")}}
	c := o.Join(laptop)
	waitFor(t, "the laptop's agents", func() bool { return len(o.Server.Agents("acme")) == 1 })
	return &staffed{org: o, slack: fs, ext: ext, laptop: laptop, c: c}
}

func (o *staffed) create(t *testing.T, c pool.Client, in hireapi.Settings) string {
	t.Helper()
	if in.Name == "ops" {
		in.Front = new(true)
		in.People = hireapi.PeopleOrg
		in.Machines = []string{hireapi.All}
	}
	if in.Key == "" {
		in.Key = "sk-ant-right"
	}
	var st hireapi.Status
	if err := c.Post(context.Background(), "agents/create", in, &st); err != nil {
		t.Fatal(err)
	}
	if machine, _, ok := pool.SplitID(st.Agent); !ok || machine != hireapi.Machine(in.Name) {
		t.Fatalf("made, the status is %+v", st)
	}
	waitFor(t, "the hire among the org's agents", func() bool {
		return slices.ContainsFunc(o.Server.Agents("acme"), func(a pool.Agent) bool { return a.ID == st.Agent && a.Status != pool.StatusOffline })
	})
	return st.Agent
}

func (o *staffed) ops(t *testing.T) string { return o.create(t, o.c, hireapi.Settings{Name: "ops"}) }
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
		return c.Post(ctx, "agents/create", hireapi.Settings{Name: "ops", Front: new(true), People: hireapi.PeopleOrg, Key: "sk-ant-right"}, nil)
	})
	if code := decide(l.Ada, ask, true); code != http.StatusNoContent {
		t.Fatalf("Ada approving ops: %d", code)
	}
	if err := finished(t, "making ops", done); err != nil {
		t.Fatal(err)
	}
	if err := desk.Post(ctx, "agents/create", hireapi.Settings{Name: "robbie", Key: "sk-ant-right"}, nil); err != nil {
		t.Fatal(err)
	}
	return l, ext, fs, laptop, desk
}
