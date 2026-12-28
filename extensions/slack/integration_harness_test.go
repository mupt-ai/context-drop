package slack_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"contextdrop.dev/context-drop/core/hireapi"
	"contextdrop.dev/context-drop/core/pool"
	"contextdrop.dev/context-drop/core/requiretest"
	"contextdrop.dev/context-drop/extensions/sdk"
	"contextdrop.dev/context-drop/extensions/slack"
	"contextdrop.dev/context-drop/server/hires"
	"contextdrop.dev/context-drop/server/orgserver"
	"contextdrop.dev/context-drop/server/orgserver/logintest"
	"contextdrop.dev/context-drop/server/orgserver/orgtest"
	"contextdrop.dev/context-drop/server/orgserver/workertest"
)

func init() { orgserver.SetReceiptTimings(300*time.Millisecond, 20*time.Millisecond) }

type org struct{ *orgtest.Org }

type (
	fakeMachine  = orgtest.FakeMachine
	lab          = orgtest.Lab
	browser      = orgtest.Browser
	daemon       = orgtest.Daemon
	fakeWorker   = workertest.FakeWorker
	workerTurn   = workertest.WorkerTurn
	workerImage  = workertest.WorkerImage
	consoleAgent = orgtest.ConsoleAgent
)

const evConnected = orgserver.EventConnected

var (
	ada             = orgtest.Ada
	newLab          = orgtest.NewLab
	fakeWorkerOf    = orgtest.FakeWorkerOf
	waitFor         = orgtest.WaitFor
	agent           = orgtest.Agent
	get             = orgtest.Get
	said            = orgtest.Said
	picture         = orgtest.Picture
	logged          = orgtest.Logged
	integration     = orgtest.Integration
	clickConnect    = orgtest.ClickConnect
	providerReturns = orgtest.ProviderReturns
	consoleAgents   = orgtest.ConsoleAgents
	asking          = orgtest.Asking
	decide          = orgtest.Decide
	finished        = orgtest.Finished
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
func newAgents(t *testing.T, _ string) *hires.Ext {
	return orgtest.NewAgents(t, "message_slack", "read_slack")
}
func signInAs(t *testing.T, o *org, p *logintest.Provider, who logintest.Person) (*browser, orgserver.User) {
	return orgtest.SignInAs(t, o.Org, p, who)
}

// approved makes a machine's call that changes who reaches agents, which waits until an owner approves it.
func approved(t *testing.T, owner *browser, c pool.Client, path string, req any) {
	t.Helper()
	approval, done := asking(t, c, func(c pool.Client) error { return c.Post(t.Context(), path, req, nil) })
	requiretest.Equal(t, decide(owner, approval, true), http.StatusNoContent)
	requiretest.NoError(t, <-done)
}

func modSend(o *org, can []string, body string) *httptest.ResponseRecorder {
	return o.Server.ModSendForTest("acme", can, body)
}
func slackRead(ctx context.Context, c pool.Client, req slack.ReadRequest) (slack.ReadResult, error) {
	var out slack.ReadResult
	return out, c.Post(ctx, "ext/slack/read", req, &out)
}
func newFakeSlackServer(t *testing.T, fs *fakeSlack) string {
	srv := httptest.NewServer(fs)
	t.Cleanup(srv.Close)
	return srv.URL
}
func poolCode(err error) string {
	if pe, ok := errors.AsType[*pool.Error](err); ok {
		return pe.Code
	}
	return ""
}
func slackTS(n int) string { return fmt.Sprintf("%d.%06d", time.Now().Unix(), n) }

func msgEvent(user, channel, text, ts string) map[string]any {
	kind := "channel"
	if strings.HasPrefix(channel, "D") {
		kind = "im"
	}
	return map[string]any{"type": "message", "user": user, "text": text, "channel": channel, "channel_type": kind, "ts": ts}
}

func threadEvent(user, channel, thread, text, ts string) map[string]any {
	ev := msgEvent(user, channel, text, ts)
	ev["thread_ts"] = thread
	return ev
}

func (o *org) botEvent(t *testing.T, app, secret, id string, ev map[string]any) int {
	t.Helper()
	return o.botEventFrom(t, app, secret, map[string]any{"type": "event_callback", "team_id": "T1", "api_app_id": app, "event_id": id, "event": ev})
}

func (o *org) botEventFrom(t *testing.T, app, secret string, env map[string]any) int {
	t.Helper()
	body, _ := json.Marshal(env)
	req, _ := http.NewRequest("POST", o.Srv.URL+"/v1/slack/bots/events/"+app, bytes.NewReader(body))
	for k, v := range slack.Sign(secret, body, time.Now()) {
		req.Header[k] = v
	}
	resp, err := http.DefaultClient.Do(req)
	requiretest.NoError(t, err)
	resp.Body.Close()
	return resp.StatusCode
}

func (o *org) installOAuth(t *testing.T, installURL string) {
	t.Helper()
	u, _ := url.Parse(installURL)
	code, _ := get(t, o.Srv.URL+"/v1/slack/oauth?code=c&state="+url.QueryEscape(u.Query().Get("state")))
	requiretest.Equal(t, code, http.StatusOK)
}

func bots(t *testing.T, c pool.Client, req slack.BotsRequest) slack.BotsResult {
	t.Helper()
	var out slack.BotsResult
	requiretest.NoError(t, c.Post(t.Context(), "slack/bots", req, &out))
	return out
}

func approvalOf(t *testing.T, link string) *url.URL {
	t.Helper()
	cl := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	res, err := cl.Get(link)
	requiretest.NoError(t, err)
	res.Body.Close()
	u, err := url.Parse(res.Header.Get("Location"))
	if res.StatusCode != http.StatusFound || err != nil || u.Host != "slack.com" {
		t.Fatalf("install link %d -> %q", res.StatusCode, res.Header.Get("Location"))
	}
	return u
}

func turnOf(t *testing.T, w *fakeWorker, marker string) (got workerTurn) {
	t.Helper()
	waitFor(t, "message with "+marker, func() bool {
		if i := slices.IndexFunc(w.Given(), func(turn workerTurn) bool { return strings.Contains(turn.Text, marker) }); i >= 0 {
			got = w.Given()[i]
			return true
		}
		return false
	})
	return got
}

// slackJournalEntry is the fake worker's durable record, not a production read API.
type slackJournalEntry struct {
	Role, Text, Name, Result string
	Images                   []workerImage
}

func (o *staffed) slackJournalEntry(t *testing.T, hire, ts, what string, match func(slackJournalEntry) bool) (scope string, got slackJournalEntry) {
	t.Helper()
	machine, session, ok := pool.SplitID(hire)
	name, managed := strings.CutPrefix(machine, pool.AgentPrefix)
	requiretest.That(t, ok && managed && session != "", "not a hire session: %q", hire)
	prefix := hires.Name + "-log/" + name + "/" + session + "/scope/"
	waitFor(t, what, func() bool {
		rows, err := o.Server.Store().DB().QueryContext(t.Context(),
			`SELECT name, data FROM extension_log WHERE org = 'acme' AND name LIKE ? ORDER BY name, seq`, prefix+"%")
		requiretest.NoError(t, err)
		defer rows.Close()
		scope = ""
		for active := false; rows.Next(); {
			var log, data string
			var e slackJournalEntry
			requiretest.NoError(t, rows.Scan(&log, &data))
			requiretest.NoError(t, json.Unmarshal([]byte(data), &e))
			if e.Role == "user" {
				if active = slices.Contains(strings.Split(e.Text, "\n"), "ts: "+ts); active {
					requiretest.That(t, scope == "" && log != prefix, "Slack event %s did not have one scoped admission on %s", ts, hire)
					scope = strings.TrimPrefix(log, prefix)
				}
			}
			if active && log == prefix+scope && match(e) {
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
	scope, got := o.slackJournalEntry(t, hire, ts, tool+" for "+ts, func(e slackJournalEntry) bool { return e.Role == "tool" && e.Name == tool })
	return scope, got.Result
}

type staffed struct {
	*org
	slack  *fakeSlack
	ext    *slack.Ext
	laptop *fakeMachine
	c      pool.Client
}

func staffedOrg(t *testing.T, exts ...*hires.Ext) *staffed { return newStaffed(t, true, exts...) }

func newStaffed(t *testing.T, installed bool, exts ...*hires.Ext) *staffed {
	t.Helper()
	fs := &fakeSlack{}
	ext := &slack.Ext{API: newFakeSlackServer(t, fs)}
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
	waitFor(t, "laptop's agents", func() bool { return len(o.Server.Agents("acme")) == 1 })
	return &staffed{org: o, slack: fs, ext: ext, laptop: laptop, c: c}
}

func stallingStaff(t *testing.T, installed bool) (*staffed, *fakeWorker, func()) {
	t.Helper()
	ext := newAgents(t, "")
	w := fakeWorkerOf(t, ext)
	w.Stall, w.Stalled, w.Resume = true, make(chan struct{}), make(chan struct{})
	var once sync.Once
	resume := func() { once.Do(func() { close(w.Resume) }) }
	t.Cleanup(resume)
	return newStaffed(t, installed, ext), w, resume
}

func (o *staffed) post(t *testing.T, endpoint string, req, out any) {
	t.Helper()
	requiretest.NoError(t, o.c.Post(t.Context(), endpoint, req, out))
}

func (o *staffed) sendTo(t *testing.T, agent, text string) {
	t.Helper()
	_, err := o.c.Send(t.Context(), pool.SendRequest{Target: pool.Selector{ID: agent}, Text: text})
	requiretest.NoError(t, err)
}

func (o *staffed) busy(t *testing.T, w *fakeWorker, agent string) {
	t.Helper()
	o.sendTo(t, agent, "stall once")
	select {
	case <-w.Stalled:
	case <-time.After(10 * time.Second):
		t.Fatal("agent never stalled")
	}
}

func (o *staffed) waitSettled(t *testing.T) {
	t.Helper()
	waitFor(t, "hire turns to settle", func() bool {
		var list hireapi.List
		return o.c.Post(t.Context(), "agents/list", struct{}{}, &list) == nil && len(list.Agents) > 0 &&
			!slices.ContainsFunc(list.Agents, func(a hireapi.Status) bool { return a.Waiting != 0 })
	})
}

func (o *staffed) setInvited(channels ...string) {
	o.slack.mu.Lock()
	o.slack.invited = channels
	o.slack.mu.Unlock()
}

func (o *staffed) create(t *testing.T, c pool.Client, in hireapi.Settings) string {
	t.Helper()
	if in.Name == "ops" {
		in.Front, in.People, in.Machines = new(true), hireapi.PeopleOrg, []string{hireapi.All}
	}
	if in.Key == "" {
		in.Key = "sk-ant-right"
	}
	var st hireapi.Status
	requiretest.NoError(t, c.Post(t.Context(), "agents/create", in, &st))
	if machine, _, ok := pool.SplitID(st.Agent); !ok || machine != hireapi.Machine(in.Name) {
		t.Fatalf("created status %+v", st)
	}
	waitFor(t, "hire online", func() bool {
		return slices.ContainsFunc(o.Server.Agents("acme"), func(a pool.Agent) bool { return a.ID == st.Agent && a.Status != pool.StatusOffline })
	})
	return st.Agent
}

func (o *staffed) ops(t *testing.T) string { return o.create(t, o.c, hireapi.Settings{Name: "ops"}) }
func (o *staffed) posts() []map[string]any { return o.slack.called("chat.postMessage") }
func (o *staffed) dm(t *testing.T, id, text, ts string) {
	o.slackEvent(t, id, msgEvent("U0000ALX", "D0000ALX", text, ts))
}
func (o *staffed) ownBot(t *testing.T, agent string) string {
	return o.ownBotNamed(t, "Ops", "agent-"+agent).AppID
}
func (o *staffed) ownBotNamed(t *testing.T, name, agent string) slack.BotView {
	t.Helper()
	o.post(t, "slack/setup", slack.SetupRequest{Refresh: "xoxe-refresh-1", Name: "Acme Agents"}, nil)
	made := bots(t, o.c, slack.BotsRequest{Op: "create", Name: name, Agent: agent}).Bots[0]
	o.installOAuth(t, made.InstallURL)
	return made
}

func staffedLab(t *testing.T) (l lab, ext *slack.Ext, fs *fakeSlack, laptop, desk daemon) {
	t.Helper()
	fs = &fakeSlack{}
	ext = &slack.Ext{API: newFakeSlackServer(t, fs)}
	l = newLab(t, ext, newAgents(t, ""))
	ctx := t.Context()
	laptop = l.Add(l.Invite(l.Ada), &fakeMachine{Name: "laptop"}, pool.AcceptOrg)
	desk = l.Add(l.Invite(l.Bob), &fakeMachine{Name: "desk"}, pool.AcceptOrg)
	ask, done := asking(t, laptop.Client, func(c pool.Client) error {
		return c.Post(ctx, "agents/create", hireapi.Settings{Name: "ops", Front: new(true), People: hireapi.PeopleOrg, Key: "sk-ant-right"}, nil)
	})
	requiretest.Equal(t, decide(l.Ada, ask, true), http.StatusNoContent)
	requiretest.NoError(t, finished(t, "making ops", done))
	requiretest.NoError(t, desk.Post(ctx, "agents/create", hireapi.Settings{Name: "robbie", Key: "sk-ant-right"}, nil))
	return l, ext, fs, laptop, desk
}
