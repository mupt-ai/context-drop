package slack

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/spf13/cobra"

	"contextdrop.dev/context-drop/internal/extensions"
	"contextdrop.dev/context-drop/internal/pool"
)

// slackServer answers the Slack routes a command calls, and keeps what each was sent, as "route body".
type slackServer struct {
	mu     sync.Mutex
	status Status
	asked  []string
	url    string
	// pages answers what a command asks at a terminal, nil where there is none.
	pages extensions.Wizard
}

func newSlackServer(t *testing.T, st Status) *slackServer {
	s := &slackServer{status: st}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.mu.Lock()
		defer s.mu.Unlock()
		route := strings.TrimPrefix(r.URL.Path, "/v1/acme/slack/")
		if route == "status" {
			_ = json.NewEncoder(w).Encode(s.status)
			return
		}
		var body bytes.Buffer
		_, _ = body.ReadFrom(r.Body)
		s.asked = append(s.asked, route+" "+strings.TrimSpace(body.String()))
		switch route {
		case "install":
			// Approved as soon as it is asked.
			s.status.Installed, s.status.InstalledAppID, s.status.Team, s.status.InstalledAt = true, s.status.AppID, "Acme", time.Now()
			_ = json.NewEncoder(w).Encode(map[string]string{"url": "https://slack.example/install"})
		case "setup":
			// The org keeps the app it has, and the server has its token from here on.
			s.status.BotsReady = true
			_ = json.NewEncoder(w).Encode(SetupResult{AppID: s.status.AppID, Name: s.status.AppName, Kept: s.status.AppID != ""})
		case "bots":
			_ = json.NewEncoder(w).Encode(BotsResult{Bots: []BotView{{AppID: "A9", Name: "ops", Installed: true}}})
		case "members":
			_ = json.NewEncoder(w).Encode(Member{UserID: "U1", Name: "Ada"})
		default:
			_ = json.NewEncoder(w).Encode(struct{}{})
		}
	}))
	t.Cleanup(srv.Close)
	s.url = srv.URL
	return s
}

func (s *slackServer) run(t *testing.T, args ...string) (string, error) {
	t.Helper()
	env := extensions.CLI{Org: func() (pool.Membership, error) {
		return pool.Membership{Server: s.url, Org: "acme", Machine: "laptop", Credential: "c"}, nil
	}}
	if s.pages != nil {
		env.Wizard = func(*cobra.Command, string) extensions.Wizard { return s.pages }
	}
	cmd := Command(env)
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&out)
	cmd.SetArgs(args)
	err := cmd.Execute()
	return out.String(), err
}

// `cdrop slack` shows a few commands, each a thing a person does. The names they replaced are left out of
// the help and do what they did, and a persistent agent's bot takes its name without being told it twice.
func TestSlackShowsFewCommandsAndItsOldNamesStillRun(t *testing.T) {
	var shown []string
	for _, c := range Command(extensions.CLI{}).Commands() {
		if !c.Hidden {
			shown = append(shown, c.Name())
		}
	}
	slices.Sort(shown)
	if want := []string{"access", "connect", "disconnect", "mode", "read", "setup", "status"}; !slices.Equal(shown, want) {
		t.Fatalf("`cdrop slack` shows %v, want %v", shown, want)
	}
	for _, tc := range []struct {
		args []string
		asks string
	}{
		{[]string{"access", "restricted"}, `restrict {"restricted":true}`},
		{[]string{"restrict"}, `restrict {"restricted":true}`},
		{[]string{"access", "open"}, `restrict {"restricted":false}`},
		{[]string{"unrestrict"}, `restrict {"restricted":false}`},
		{[]string{"access", "allow", "@ada"}, `members {"op":"add","user":"@ada"}`},
		{[]string{"allow", "@ada"}, `members {"op":"add","user":"@ada"}`},
		{[]string{"access", "remove", "@ada"}, `members {"op":"remove","user":"@ada"}`},
		{[]string{"disallow", "@ada"}, `members {"op":"remove","user":"@ada"}`},
		{[]string{"disconnect"}, `uninstall {"app":false}`},
		{[]string{"uninstall"}, `uninstall {"app":false}`},
		{[]string{"bots", "create", "--persistent", "ops", "--no-open"}, `bots {"op":"create","name":"ops","persistent":"ops"}`},
		{[]string{"bots", "create", "Operations", "--persistent", "ops", "--no-open"}, `bots {"op":"create","name":"Operations","persistent":"ops"}`},
	} {
		t.Run(strings.Join(tc.args, " "), func(t *testing.T) {
			srv := newSlackServer(t, Status{Configured: true, Installed: true})
			if out, err := srv.run(t, tc.args...); err != nil || !slices.Equal(srv.asked, []string{tc.asks}) {
				t.Fatalf("%v: asked the server for %q, want %q\n%s", err, srv.asked, tc.asks, out)
			}
		})
	}
}

// Run again on an org whose app was made and never approved, `slack setup` installs it: it asks for no
// token, which the server has, and waits for the approval.
func TestSetupRunAgainInstallsAnAppThatWasNeverApproved(t *testing.T) {
	defer func(e time.Duration) { connectEvery = e }(connectEvery)
	connectEvery = time.Millisecond
	srv := newSlackServer(t, Status{Configured: true, AppID: "A1", AppName: "Acme Agents", BotsReady: true})
	out, err := srv.run(t, "setup", "--no-open")
	if err != nil || !slices.Equal(srv.asked, []string{"install {}"}) {
		t.Fatalf("%v: asked the server for %q, want only the install\n%s", err, srv.asked, out)
	}
	for _, want := range []string{"https://slack.example/install", `the Slack workspace Acme as "Acme Agents"`} {
		if !strings.Contains(out, want) {
			t.Errorf("output lacks %q:\n%s", want, out)
		}
	}
}

// An org that keeps its app and gives the server a fresh token on setup's pages has the app installed
// there too, when the workspace never approved it: the pages do not end with a command left to run.
func TestSetupsPagesInstallAKeptAppThatWasNeverApproved(t *testing.T) {
	defer func(e time.Duration) { connectEvery = e }(connectEvery)
	connectEvery = time.Millisecond
	srv := newSlackServer(t, Status{Configured: true, AppID: "A1", AppName: "Acme Agents"})
	p := &pages{t: t, answers: map[string]string{"Slack Configuration Token": "xoxe-1-refresh"}}
	srv.pages = p
	if out, err := srv.run(t, "setup", "--no-open"); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	if len(srv.asked) != 2 || !strings.HasPrefix(srv.asked[0], "setup ") || !strings.Contains(srv.asked[0], "xoxe-1-refresh") || srv.asked[1] != "install {}" {
		t.Fatalf("asked the server for %q, want the token and then the install", srv.asked)
	}
	if !slices.ContainsFunc(p.said, func(l string) bool { return strings.Contains(l, "https://slack.example/install") }) ||
		!slices.ContainsFunc(p.notes, func(n string) bool { return strings.Contains(n, "on the Slack workspace Acme now") }) {
		t.Fatalf("said %q and noted %q, want the approval and where the org is now", p.said, p.notes)
	}
}
