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

	"contextdrop.dev/context-drop/internal/require"

	"contextdrop.dev/context-drop/api/orgserver"
	"contextdrop.dev/context-drop/api/orgserver/logintest"
	"contextdrop.dev/context-drop/api/orgserver/orgtest"
	"contextdrop.dev/context-drop/extensionapi"
	"contextdrop.dev/context-drop/extensions/slack"
	"contextdrop.dev/context-drop/internal/hires"
	"contextdrop.dev/context-drop/internal/pool"
)

func init() { orgserver.SetReceiptTimings(300*time.Millisecond, 20*time.Millisecond) }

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

func newOrg(t *testing.T, exts ...extensionapi.Extension) *org {
	return &org{Org: orgtest.NewOrg(t, exts...)}
}
func newAccounts(t *testing.T, exts ...extensionapi.Extension) (*org, *logintest.Provider) {
	o, p := orgtest.NewAccounts(t, exts...)
	return &org{Org: o}, p
}
func newAgents(t *testing.T, _ string) *hires.Ext {
	return orgtest.NewAgents(t, "message_slack", "read_slack")
}
func signInAs(t *testing.T, o *org, p *logintest.Provider, who logintest.Person) (*browser, orgserver.User) {
	return orgtest.SignInAs(t, o.Org, p, who)
}
func modSend(o *org, can []string, body string) *httptest.ResponseRecorder {
	return o.Server.ModSendForTest("acme", can, body)
}
func slackRead(ctx context.Context, c pool.Client, req slack.ReadRequest) (slack.ReadResult, error) {
	var out slack.ReadResult
	return out, c.Post(ctx, "slack/read", req, &out)
}
func newFakeSlackServer(t *testing.T, fs *fakeSlack) string {
	t.Helper()
	srv := httptest.NewServer(fs)
	t.Cleanup(srv.Close)
	return srv.URL
}
func poolCode(err error) string {
	var pe *pool.Error
	if errors.As(err, &pe) {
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
	require.NoError(t, err)
	resp.Body.Close()
	return resp.StatusCode
}

func (o *org) installOAuth(t *testing.T, installURL string) {
	t.Helper()
	u, _ := url.Parse(installURL)
	code, _ := get(t, o.Srv.URL+"/v1/slack/oauth?code=c&state="+url.QueryEscape(u.Query().Get("state")))
	require.Equal(t, code, http.StatusOK)
}

func bots(t *testing.T, c pool.Client, req slack.BotsRequest) slack.BotsResult {
	t.Helper()
	var out slack.BotsResult
	require.NoError(t, c.Post(t.Context(), "slack/bots", req, &out))
	return out
}

func approvalOf(t *testing.T, link string) *url.URL {
	t.Helper()
	cl := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	res, err := cl.Get(link)
	require.NoError(t, err)
	res.Body.Close()
	u, err := url.Parse(res.Header.Get("Location"))
	if res.StatusCode != http.StatusFound || err != nil || u.Host != "slack.com" {
		t.Fatalf("install link %d -> %q, want redirect to slack.com", res.StatusCode, res.Header.Get("Location"))
	}
	return u
}

func turnOf(t *testing.T, w *fakeWorker, marker string) workerTurn {
	t.Helper()
	var got workerTurn
	waitFor(t, "message with "+marker, func() bool {
		for _, turn := range w.Given() {
			if strings.Contains(turn.Text, marker) {
				got = turn
				return true
			}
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

func (o *staffed) slackJournalEntry(t *testing.T, hire, ts, what string, match func(slackJournalEntry) bool) (string, slackJournalEntry) {
	t.Helper()
	machine, session, ok := pool.SplitID(hire)
	name, managed := strings.CutPrefix(machine, pool.AgentPrefix)
	require.That(t, ok && managed && session != "", "not a hire session: %q", hire)
	prefix := hires.Name + "-log/" + name + "/" + session + "/scope/"
	var scope string
	var got slackJournalEntry
	waitFor(t, what, func() bool {
		rows, err := o.Server.Store().DB().QueryContext(t.Context(),
			`SELECT name, data FROM extension_log WHERE org = 'acme' AND name LIKE ? ORDER BY name, seq`, prefix+"%")
		require.NoError(t, err)
		defer rows.Close()
		scope = ""
		for active := false; rows.Next(); {
			var log, data string
			var e slackJournalEntry
			require.NoError(t, rows.Scan(&log, &data))
			require.NoError(t, json.Unmarshal([]byte(data), &e))
			if e.Role == "user" {
				if active = slices.Contains(strings.Split(e.Text, "\n"), "ts: "+ts); active {
					require.That(t, scope == "" && log != prefix, "Slack event %s did not have one scoped admission on %s", ts, hire)
					scope = strings.TrimPrefix(log, prefix)
				}
			}
			if active && log == prefix+scope && match(e) {
				got = e
				return true
			}
		}
		require.NoError(t, rows.Err())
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
	ext := &slack.Ext{ClientID: "cid", ClientSecret: "csecret", SigningSecret: "signing", API: newFakeSlackServer(t, fs)}
	ch := newAgents(t, "")
	if len(exts) > 0 {
		ch = exts[0]
	}
	o := newOrg(t, ext, ch)
	if installed {
		require.NoError(t, ext.Connect(slack.Workspace{Org: "acme", TeamID: "T1", TeamName: "Acme", BotUserID: "U0000BOT"}, "xoxb-secret"))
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
	require.NoError(t, o.c.Post(t.Context(), endpoint, req, out))
}

func (o *staffed) sendTo(t *testing.T, agent, text string) {
	t.Helper()
	_, err := o.c.Send(t.Context(), pool.SendRequest{Target: pool.Selector{ID: agent}, Text: text})
	require.NoError(t, err)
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
		var list hires.List
		return o.c.Post(t.Context(), "agents/list", struct{}{}, &list) == nil && len(list.Agents) > 0 &&
			!slices.ContainsFunc(list.Agents, func(a hires.Status) bool { return a.Waiting != 0 })
	})
}

func (o *staffed) setInvited(channels ...string) {
	o.slack.mu.Lock()
	o.slack.invited = channels
	o.slack.mu.Unlock()
}

func (o *staffed) create(t *testing.T, c pool.Client, in hires.Settings) string {
	t.Helper()
	if in.Name == "ops" {
		in.Front, in.People, in.Machines = new(true), hires.PeopleOrg, []string{hires.All}
	}
	if in.Key == "" {
		in.Key = "sk-ant-right"
	}
	var st hires.Status
	require.NoError(t, c.Post(t.Context(), "agents/create", in, &st))
	if machine, _, ok := pool.SplitID(st.Agent); !ok || machine != hires.Machine(in.Name) {
		t.Fatalf("created status %+v", st)
	}
	waitFor(t, "hire online", func() bool {
		return slices.ContainsFunc(o.Server.Agents("acme"), func(a pool.Agent) bool { return a.ID == st.Agent && a.Status != pool.StatusOffline })
	})
	return st.Agent
}

func (o *staffed) ops(t *testing.T) string { return o.create(t, o.c, hires.Settings{Name: "ops"}) }
func (o *staffed) posts() []map[string]any { return o.slack.called("chat.postMessage") }
func (o *staffed) dm(t *testing.T, id, text, ts string) {
	o.slackEvent(t, id, msgEvent("U0000ALX", "D0000ALX", text, ts))
}
func (o *staffed) ownBotNamed(t *testing.T, name, agent string) slack.BotView {
	t.Helper()
	o.post(t, "slack/setup", slack.SetupRequest{Refresh: "xoxe-refresh-1", Name: "Acme Agents"}, nil)
	made := bots(t, o.c, slack.BotsRequest{Op: "create", Name: name, Agent: agent}).Bots[0]
	o.installOAuth(t, made.InstallURL)
	return made
}
func (o *staffed) ownBot(t *testing.T, agent string) string {
	return o.ownBotNamed(t, "Ops", "agent-"+agent).AppID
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
		return c.Post(ctx, "agents/create", hires.Settings{Name: "ops", Front: new(true), People: hires.PeopleOrg, Key: "sk-ant-right"}, nil)
	})
	require.Equal(t, decide(l.Ada, ask, true), http.StatusNoContent)
	require.NoError(t, finished(t, "making ops", done))
	require.NoError(t, desk.Post(ctx, "agents/create", hires.Settings{Name: "bob", Key: "sk-ant-right"}, nil))
	return l, ext, fs, laptop, desk
}
