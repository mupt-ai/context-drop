package cli

import (
	"context"
	"fmt"
	"os"
	"slices"
	"strings"
	"sync/atomic"
	"time"

	"contextdrop.dev/context-drop/internal/pool"
	"github.com/spf13/cobra"
)

// `cdrop setup mock` is a shorter setup to look at before any of it is built. It runs in the terminal's
// scrollback (tui_inline.go) and says what setup would do; nothing on the machine or the server changes,
// and the org, its machines and its agents are made up.

// The setups the mock walks through.
const (
	mockCreate = "create" // starting an org
	mockJoin   = "join"   // joining a teammate's org with an invite
	mockSecond = "second" // adding another machine of one's own
)

func newSetupMockCommand() *cobra.Command {
	var noConsole bool
	cmd := &cobra.Command{
		Use:    "mock [create|join|second]",
		Hidden: true,
		Short:  "Walk through a shorter setup that changes nothing",
		Args:   cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			scenario := ""
			if len(args) == 1 {
				scenario = args[0]
				if scenario != mockCreate && scenario != mockJoin && scenario != mockSecond {
					return fmt.Errorf("mock %q: use create, join, or second", scenario)
				}
			}
			if !hasTerminal(cmd) {
				return fmt.Errorf("the mock is pages to look at: run it at a terminal")
			}
			return runSetupMock(cmd, scenario, !noConsole)
		},
	}
	cmd.Flags().BoolVar(&noConsole, "no-console", false, "as on a server with no sign-in: no browser step")
	return cmd
}

// setupMock is one walk through the mock: what was picked, and how far it got.
type setupMock struct {
	t        *tui
	scenario string
	// picked is set when the first page chose the scenario, so going back from the next page returns to it.
	picked  bool
	console bool
	// org is the org being started or joined, machine this machine's name in it, and other the person's
	// machine that is in it already.
	org, machine, other string
	invite              string
	joined, applied     bool
	// share and accept are the answers to the two questions, as indexes into their options.
	share, accept int
	folder        string
	// same is set when a second machine takes its answers from the person's other one.
	same, chose bool
	// kinds are the agent harnesses installed on this machine, and agents the page that says which to set up.
	kinds  []string
	agents *askMulti
}

// mockStep is one page of the mock: in says whether this setup has it, and done whether setup is past
// the point of showing it again.
type mockStep struct {
	in, done func() bool
	run      func() nav
}

// mockOnly ends the mock, however it ends.
const mockOnly = "This was a mock: nothing on this machine or the server changed."

func runSetupMock(cmd *cobra.Command, scenario string, console bool) error {
	host, _ := os.Hostname()
	m := &setupMock{t: newTUI(cmd, "Setting up this machine · mock"), scenario: scenario, console: console,
		org: "acme", machine: firstNonEmptyString(pool.MachineName(host), "laptop"), other: "macbook", folder: "~/code", same: true}
	m.t.inline = true
	m.t.after = []string{""}
	defer m.t.close()
	m.t.keep("", ansiGray+"┌"+ansiReset+"  "+ansiBold+"Context Drop"+ansiReset,
		flowEdge+"  "+ansiGray+"Your coding agents find and message each other, here and across your team."+ansiReset)
	asked := scenario == ""
	yes, no := func() bool { return true }, func() bool { return false }
	joined, applied := func() bool { return m.joined }, func() bool { return m.applied }
	steps := []mockStep{
		{in: func() bool { return asked }, done: joined, run: m.pick},
		{in: func() bool { return !m.console && (m.scenario == "" || m.picked) }, done: joined, run: m.how},
		{in: func() bool { return !m.console && m.scenario == mockCreate }, done: joined, run: m.askOrg},
		{in: func() bool { return !m.console && m.scenario != mockCreate }, done: joined, run: m.askInvite},
		{in: yes, done: joined, run: m.connect},
		{in: func() bool { return m.scenario == mockSecond }, done: applied, run: m.sameAs},
		{in: m.asking, done: applied, run: m.askShare},
		{in: func() bool { return m.asking() && m.share == 2 }, done: applied, run: m.askFolder},
		{in: m.asking, done: applied, run: m.askAccept},
		{in: yes, done: applied, run: m.setUp},
		{in: yes, done: no, run: m.finish},
	}
	// at is what was kept on the screen when each page came up: going back to a page takes off what it
	// and the pages after it left there.
	at := make([]int, len(steps))
	for i, dir := 0, 1; i >= 0 && i < len(steps); {
		if !steps[i].in() || steps[i].done() {
			i += dir
			continue
		}
		if dir < 0 {
			m.t.rewind(at[i])
		}
		at[i] = len(m.t.kept)
		switch steps[i].run() {
		case navQuit:
			m.t.rewind(len(m.t.kept))
			m.t.keep(flowEdge, ansiGray+"└"+ansiReset+"  "+ansiRed+"Stopped."+ansiReset+ansiGray+" "+mockOnly+ansiReset)
			return nil
		case navBack:
			// Back from the first page there is to go back to stays on it.
			dir = 1
			for j := i - 1; j >= 0; j-- {
				if steps[j].in() && !steps[j].done() {
					dir = -1
					break
				}
			}
			if dir > 0 {
				continue
			}
		default:
			dir = 1
		}
		i += dir
	}
	return nil
}

// pick is the mock's own first page: which setup to walk through. Real setup has no such page.
func (m *setupMock) pick() nav {
	page := &askChoice{title: "Which setup do you want to try?", esc: "quit",
		details: []string{"A mock. Nothing on this machine or the server changes."},
		options: []option{
			{label: "Create an org"},
			{label: "Join a teammate's org", desc: "with an invite"},
			{label: "Add another machine of my own"},
			{label: "On a server with no sign-in", desc: "no browser step"},
		}}
	if n := m.t.run(page); n != navNext {
		return navQuit
	}
	m.console, m.picked = page.cursor < 3, page.cursor == 3
	m.scenario = []string{mockCreate, mockJoin, mockSecond, ""}[page.cursor]
	return navNext
}

// how is the one place setup still asks how to get in: a server with no sign-in, and no invite given.
func (m *setupMock) how() nav {
	page := &askChoice{title: "How are you getting in?", options: []option{{label: "With an invite"}, {label: "Start a new org"}}}
	n := m.t.run(page)
	if n == navNext {
		m.scenario = []string{mockJoin, mockCreate}[page.cursor]
	}
	return n
}

func (m *setupMock) askOrg() nav {
	page := &askText{title: "Name your org", placeholder: "acme", validate: validName}
	n := m.t.run(page)
	if n == navNext {
		m.org = page.text()
	}
	return n
}

func (m *setupMock) askInvite() nav {
	page := &askText{title: "Paste your invite", placeholder: "cdi_…", value: []rune(m.invite),
		details: []string{"From a teammate, or from `cdrop invite` on a machine of yours."},
		validate: func(v string) string {
			if v == "" {
				return "Paste the invite. Anything works in the mock."
			}
			return ""
		}}
	n := m.t.run(page)
	if n == navNext {
		m.invite = page.text()
	}
	return n
}

// connect puts the machine in its org: enter opens the browser and setup waits there, or it asks the
// server alone when an invite or a server with no sign-in needs nobody.
func (m *setupMock) connect() nav {
	did := flowDone("Joined "+m.org, "this machine is "+m.machine)
	switch m.scenario {
	case mockCreate:
		did = flowDone("Started "+m.org, "this machine is "+m.machine)
	case mockSecond:
		did = flowDone("Added to "+m.org, m.machine+", beside "+m.other)
	}
	if !m.console {
		what := "Joining with your invite"
		if m.scenario == mockCreate {
			what = "Starting " + m.org
		}
		n, _ := m.t.wait(func(frame string, width int) []string {
			return flowWaiting(frame, what, []string{ansiGray + "Asking contextdrop.dev" + ansiReset}, "esc back")
		}, func(ctx context.Context) error { return pause(ctx, 1500*time.Millisecond) })
		if n != navNext {
			return n
		}
		m.joined = true
		m.t.keep(did...)
		return navNext
	}
	title, link := "Sign in to start your org", "https://console.contextdrop.dev/device?code=ABCD-EFGH"
	switch m.scenario {
	case mockJoin:
		title, link = "Sign in to join "+m.org, "https://console.contextdrop.dev/join?code=ABCD-EFGH"
	case mockSecond:
		title = "Approve this machine"
	}
	body := []string{
		flowLink(link),
		ansiGray + "Check the page shows the code " + ansiReset + ansiBold + "ABCD-EFGH" + ansiReset + ansiGray + ". It lasts 10 minutes." + ansiReset,
	}
	for {
		if n := m.t.run(&askEnter{title: title, body: body, verb: "open the browser"}); n != navNext {
			return n
		}
		n, _ := m.t.wait(func(frame string, width int) []string {
			return flowWaiting(frame, "Waiting for you in the browser",
				append(slices.Clone(body), ansiGray+"The mock approves itself in a few seconds."+ansiReset), "esc back")
		}, func(ctx context.Context) error { return pause(ctx, 4*time.Second) })
		if n == navQuit {
			return n
		}
		if n == navNext {
			m.joined = true
			m.t.keep(did...)
			return navNext
		}
	}
}

func pause(ctx context.Context, d time.Duration) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(d):
		return nil
	}
}

// asking reports whether this setup asks the two questions: someone who is alone in their org is not
// asked, nor is a second machine that takes its answers from the first.
func (m *setupMock) asking() bool {
	return m.scenario != mockCreate && !(m.scenario == mockSecond && m.same)
}

// sameAs offers a second machine the answers its owner gave on the first.
func (m *setupMock) sameAs() nav {
	page := &askChoice{title: "Same as on " + m.other + "?", across: true,
		details: []string{m.other + " shares only the agents you pick, and takes messages from anyone in " + m.org + "."},
		options: []option{{label: "Yes, the same"}, {label: "Choose again"}}}
	if m.chose {
		page.cursor = 1
	}
	n := m.t.run(page)
	if n != navNext {
		return n
	}
	m.chose = page.cursor == 1
	if m.same = !m.chose; m.same {
		m.share, m.accept = 0, 0
		m.t.keep(flowDone(page.title, "Yes: only the agents you pick, messages from anyone in "+m.org)...)
	}
	return navNext
}

func (m *setupMock) askShare() nav {
	page := &askChoice{title: "Which of your agents can " + m.org + " reach?", cursor: m.share,
		options: []option{
			{label: "Only the ones I pick", note: "recommended"},
			{label: "Every agent on this machine"},
			{label: "Agents in a folder"},
		}}
	n := m.t.run(page)
	if n == navNext {
		if m.share = page.cursor; m.share != 2 {
			m.t.keep(flowDone(page.title, page.options[m.share].label)...)
		}
	}
	return n
}

func (m *setupMock) askFolder() nav {
	page := &askText{title: "Which folder?", value: []rune(m.folder),
		details: []string{"Every agent working in it, or below it, is shared."}}
	n := m.t.run(page)
	if n == navNext {
		m.folder = firstNonEmptyString(page.text(), m.folder)
		m.t.keep(flowDone("Which of your agents can "+m.org+" reach?", "Agents in "+m.folder)...)
	}
	return n
}

func (m *setupMock) askAccept() nav {
	page := &askChoice{title: "Who can message them?", cursor: m.accept,
		details: []string{"A message arrives as the agent's next prompt."},
		options: []option{{label: "Anyone in " + m.org}, {label: "Only my machines"}, {label: "Nobody", desc: "read-only"}}}
	n := m.t.run(page)
	if n == navNext {
		m.accept = page.cursor
		m.t.keep(flowDone(page.title, page.options[m.accept].label)...)
	}
	return n
}

// mockKinds are the harnesses installed on this machine, found as setup finds them, which reads their
// configs and changes nothing; Claude Code and Codex where that cannot be told.
func mockKinds() []string {
	if exe, err := daemonExe(); err == nil {
		if steps, err := harnessSteps(exe); err == nil {
			if kinds := installedKinds(steps); len(kinds) > 0 {
				return kinds
			}
		}
	}
	return []string{"claude", "codex"}
}

// named is an agent's mark and name, as one word of a gray line.
func named(kind, name string) string { return agentMark(kind) + ansiGray + name }

// setUp is the last thing to choose, and setup making its changes: the agents found on this machine,
// each under its mark and checked. Enter sets up the ones left checked.
func (m *setupMock) setUp() nav {
	if m.agents == nil {
		m.kinds = mockKinds()
		m.agents = &askMulti{title: "Set up your agents",
			details: []string{"Each gets the Context Drop skill, and runs cdrop without asking."},
			verb: func(n int) string {
				if n == 0 {
					return "set up none"
				}
				return fmt.Sprintf("set up %d", n)
			}}
		for _, k := range m.kinds {
			m.agents.items = append(m.agents.items, &askItem{agent: k, label: harnessNames[k], on: true})
		}
	}
	if n := m.t.run(m.agents); n != navNext {
		return n
	}
	picked := m.agents.checked()
	title := fmt.Sprintf("Set up %d agents", len(picked))
	if len(picked) == 1 {
		title = "Set up 1 agent"
	}
	// What setup does, each landing on the page as it is done.
	steps := []string{ansiGray + "the daemon"}
	var names []string
	for _, it := range picked {
		steps = append(steps, named(it.agent, it.label))
		names = append(names, named(it.agent, it.label))
	}
	var shown atomic.Int32
	// Setup finishes what it started: ctrl+c while it works stops the mock once the changes are in.
	left, _ := m.t.wait(func(frame string, width int) []string {
		var body []string
		for i, st := range steps {
			switch n := int(shown.Load()); {
			case i < n:
				body = append(body, ansiGreen+"✓"+ansiReset+" "+st+ansiReset)
			case i == n:
				body = append(body, ansiMint+frame+ansiReset+" "+st+ansiReset)
			}
		}
		return flowWaiting(frame, "Setting up", body)
	}, func(ctx context.Context) error {
		for range steps {
			_ = pause(context.Background(), 450*time.Millisecond)
			shown.Add(1)
			m.t.refresh()
		}
		return pause(context.Background(), 300*time.Millisecond)
	})
	m.applied = true
	if len(names) == 0 {
		m.t.keep(flowDone("Set up no agents", "the daemon is running")...)
	} else {
		m.t.keep(flowDone(title, strings.Join(names, ", "))...)
	}
	if left == navQuit {
		return navQuit
	}
	return navNext
}

func (m *setupMock) finish() nav {
	if m.scenario == mockCreate {
		return m.finishCreate()
	}
	return m.finishJoin()
}

// outro ends setup: a box saying where things stand and the commands to run next, and under it the
// end of the line.
func (m *setupMock) outro(title, line string, next ...[2]string) {
	left := 0
	for _, n := range next {
		left = max(left, visibleWidth(n[0]))
	}
	body := []string{line, ""}
	for _, n := range next {
		body = append(body, ansiMint+padRight(n[0], left)+ansiReset+"   "+ansiGray+n[1]+ansiReset)
	}
	m.t.keep(append(flowNote(title, body), flowEdge, ansiGray+"└"+ansiReset+"  Done. "+ansiGray+mockOnly+ansiReset)...)
}

// finishJoin ends setup in an org with people in it: the agents running here to share with it now,
// then what is there.
func (m *setupMock) finishJoin() nav {
	if m.share == 0 {
		page := &askMulti{title: "Share an agent running here?", esc: "skip",
			items: []*askItem{
				{agent: "claude", label: "fix the nav", note: "~/code/app"},
				{agent: "codex", label: "billing migration", note: "~/code/api"},
				{agent: "claude", label: "release notes", note: "~/notes"},
			},
			verb: func(n int) string {
				if n == 0 {
					return "skip"
				}
				return fmt.Sprintf("share %d", n)
			}}
		n := m.t.run(page)
		if n == navQuit {
			return navQuit
		}
		var shared []string
		for _, it := range page.checked() {
			shared = append(shared, named(it.agent, it.label))
		}
		if n != navNext || len(shared) == 0 {
			m.t.keep(flowDone(page.title, "none for now")...)
		} else {
			m.t.keep(flowDone(page.title, strings.Join(shared, ", "))...)
		}
	}
	m.outro("You're in "+m.org, "7 machines, 12 agents working now.",
		[2]string{"cdrop list", "who is there"},
		[2]string{"cdrop send NAME \"hello\"", "message one of them"},
		[2]string{"cdrop setup agents --mcp", "MCP tools as well"})
	return navNext
}

// finishCreate ends setup in an org of one: two agents on this machine talking, then how to bring
// someone in.
func (m *setupMock) finishCreate() nav {
	first, second := m.kinds[0], m.kinds[min(1, len(m.kinds)-1)]
	page := &askChoice{title: "See it work?", esc: "skip", across: true,
		details: []string{"Starts " + harnessNames[first] + " and " + harnessNames[second] + " here in a new tmux window, and has one ask the other something."},
		options: []option{{label: "Yes, start them"}, {label: "Not now"}}}
	n := m.t.run(page)
	if n == navQuit {
		return navQuit
	}
	if n == navNext && page.cursor == 0 {
		a, b := agentMark(first)+"maple", agentMark(second)+"birch"
		said := []string{
			a + ansiGray + " → " + ansiReset + b + ansiGray + "   I'm in ~/code/app. What's in your folder?" + ansiReset,
			b + ansiGray + " → " + ansiReset + a + ansiGray + "   ~/code/api: a Go service, 3 failing tests." + ansiReset,
		}
		var shown atomic.Int32
		n, _ := m.t.wait(func(frame string, width int) []string {
			return flowWaiting(frame, "Two agents, talking", said[:min(int(shown.Load()), len(said))], "esc skip")
		}, func(ctx context.Context) error {
			for range said {
				if err := pause(ctx, 1400*time.Millisecond); err != nil {
					return err
				}
				shown.Add(1)
				m.t.refresh()
			}
			return pause(ctx, 500*time.Millisecond)
		})
		if n == navQuit {
			return navQuit
		}
		if n == navNext {
			m.t.keep(append(flowDone("Two agents, talking"), flowEdge+"  "+said[0], flowEdge+"  "+said[1])...)
		}
	}
	m.outro(m.org+" is ready", "Nobody else can see this machine.",
		[2]string{"cdrop invite", "bring a teammate in"},
		[2]string{"cdrop join", "on another machine of yours"},
		[2]string{"cdrop setup agents --mcp", "MCP tools as well"})
	return navNext
}
