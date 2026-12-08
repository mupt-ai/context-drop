package slack

import (
	"bytes"
	"context"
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

// pages is a person at setup's pages: what they type on each, by its title.
type pages struct {
	t       *testing.T
	answers map[string]string
	asked   []string
	done    map[string]string
	notes   []string
	said    []string
	closed  bool
}

func (p *pages) answer(title string, validate func(string) error) (string, error) {
	p.t.Helper()
	p.asked = append(p.asked, title)
	v, ok := p.answers[title]
	if !ok {
		p.t.Fatalf("setup asked %q, which nobody answers here (asked: %v)", title, p.asked)
	}
	if validate != nil {
		if err := validate(v); err != nil {
			p.t.Fatalf("%q refused %q: %v", title, v, err)
		}
	}
	return v, nil
}

func (p *pages) Choose(title, _ string, _ []string, _ int) (int, error) {
	p.t.Fatalf("setup asked to choose %q", title)
	return 0, nil
}
func (p *pages) Ask(title, _, _ string, validate func(string) error) (string, error) {
	return p.answer(title, validate)
}
func (p *pages) Secret(title, _ string, validate func(string) error) (string, error) {
	return p.answer(title, validate)
}
func (p *pages) Pick(string, string, []string, []bool) ([]bool, error) { return nil, nil }
func (p *pages) Work(_ string, work func(context.Context, func(...string)) error) error {
	return work(context.Background(), func(lines ...string) { p.said = append(p.said, lines...) })
}
func (p *pages) Forget(...string) {}
func (p *pages) Done(label, value string) {
	if p.done == nil {
		p.done = map[string]string{}
	}
	p.done[label] = value
}
func (p *pages) Note(text string) { p.notes = append(p.notes, text) }
func (p *pages) Close()           { p.closed = true }

// At a terminal with the token left to ask for, `slack setup` asks on pages: a name for the org's app,
// starting from one that names the org, and the configuration token. It makes the app, opens its approval,
// and waits for it. Flags that say everything ask nothing.
func TestSetupAsksOnPagesAtATerminal(t *testing.T) {
	var mu sync.Mutex
	var setup map[string]string
	statusCalls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		switch r.URL.Path {
		case "/v1/acme/slack/setup":
			_ = json.NewDecoder(r.Body).Decode(&setup)
			_ = json.NewEncoder(w).Encode(SetupResult{AppID: "A1", Name: setup["name"], InstallURL: "https://slack.example/approve",
				SettingsURL: "https://api.slack.com/apps/A1/general"})
		case "/v1/acme/slack/status":
			statusCalls++
			st := Status{}
			if setup != nil && statusCalls > 2 {
				st = Status{Configured: true, AppID: "A1", AppName: setup["name"], InstalledAppID: "A1", Installed: true, Team: "Acme", InstalledAt: time.Now()}
			}
			_ = json.NewEncoder(w).Encode(st)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	defer func(e time.Duration) { connectEvery = e }(connectEvery)
	connectEvery = time.Millisecond
	var opened []string
	defer func(o func(string) error) { openLink = o }(openLink)
	openLink = func(link string) error { opened = append(opened, link); return nil }

	p := &pages{t: t, answers: map[string]string{"Name the Org's Slack App": "Acme Agents", "Slack Configuration Token": "xoxe-1-refresh"}}
	wizards := 0
	env := extensions.CLI{
		Org: func() (pool.Membership, error) {
			return pool.Membership{Server: srv.URL, Org: "acme", Machine: "laptop", Credential: "c"}, nil
		},
		Wizard: func(*cobra.Command, string) extensions.Wizard { wizards++; return p },
	}
	run := func(args ...string) string {
		cmd := setupCommand(env)
		var out bytes.Buffer
		cmd.SetOut(&out)
		cmd.SetErr(&out)
		cmd.SetArgs(args)
		if err := cmd.Execute(); err != nil {
			t.Fatalf("%v: %v\n%s", args, err, out.String())
		}
		return out.String()
	}
	run()
	if setup["refresh_token"] != "xoxe-1-refresh" || setup["name"] != "Acme Agents" {
		t.Fatalf("setup sent %v", setup)
	}
	if !slices.Equal(opened, []string{configTokensPage, "https://slack.example/approve"}) {
		t.Fatalf("opened %v, want the token's page and then the approval", opened)
	}
	if p.done["App"] != "Acme Agents" || !p.closed {
		t.Fatalf("checklist %v, closed %v", p.done, p.closed)
	}
	if !slices.ContainsFunc(p.notes, func(n string) bool { return strings.Contains(n, "workspace Acme as \"Acme Agents\"") }) {
		t.Fatalf("notes %v, want the workspace it is on", p.notes)
	}
	// The name it starts from names the org, so it is told from any other app in the workspace.
	if got := SuggestedAppName("acme"); got != "Acme Agents" {
		t.Fatalf("suggested %q", got)
	}

	// With the token given, nothing is asked, and it prints what it did.
	wizards, setup, statusCalls = 0, nil, 0
	out := run("--refresh", "xoxe-1-refresh", "--name", "Acme Agents", "--no-open")
	if wizards != 0 || !strings.Contains(out, "workspace Acme") {
		t.Fatalf("with flags it opened %d wizards and printed:\n%s", wizards, out)
	}
}
