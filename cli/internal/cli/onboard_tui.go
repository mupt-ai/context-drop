package cli

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"contextdrop.dev/context-drop/internal/agents"
	"contextdrop.dev/context-drop/internal/pool"
	"github.com/spf13/cobra"
)

// errSetupLeft is setup left before it changed anything.
var errSetupLeft = errors.New("setup cancelled; nothing was changed")

// setupPages is setup at a terminal: a page for each thing the plan was not told. esc goes back a page.
// Joining the org happens when its page says so; everything else on the machine waits for the last
// page, so leaving before it leaves the machine as it was.
type setupPages struct {
	cmd *cobra.Command
	p   *setupPlan
	t   *tui
	// problem is why joining failed, shown on the page setup went back to: backTo, the page that asked
	// for what was wrong, or the page before when that is "".
	problem, backTo string
	// applied is set once the plan's changes are made: there is no going back past that.
	applied bool
	// The pages that keep what was checked when setup comes back to them.
	folders, harness *checkPage
	// sessions are the agents running here now; found once, when a page first needs them.
	sessions []agents.Session
	idx      agents.Index
	found    bool
	// later is what a person put off on the last page, left on the screen after setup.
	later []string
}

// pageStep is one page of setup, shown when active. first is set for the page esc leaves setup from.
type pageStep struct {
	name   string
	active func() bool
	run    func(first bool) (nav, error)
}

func runSetupPages(cmd *cobra.Command, p *setupPlan) error {
	subtitle := "Setting up this machine"
	if p.flags.agentsOnly {
		subtitle = "Setting up your agents"
	}
	s := &setupPages{cmd: cmd, p: p, t: newTUI(cmd, subtitle)}
	defer s.t.close()
	steps := s.steps()
	for i, dir := 0, 1; i < len(steps); {
		if i < 0 {
			return s.left()
		}
		if !steps[i].active() {
			i += dir
			continue
		}
		first := !slices.ContainsFunc(steps[:i], func(st pageStep) bool { return st.active() })
		n, err := steps[i].run(first)
		if err != nil {
			return err
		}
		switch n {
		case navQuit:
			return s.left()
		case navBack:
			dir = -1
		default:
			dir = 1
		}
		i += dir
		// Back to the page that asked for what went wrong, when it is one of the pages shown.
		if to := slices.IndexFunc(steps, func(st pageStep) bool { return st.name == s.backTo && st.active() }); s.backTo != "" && to >= 0 {
			i = to
		}
		s.backTo = ""
	}
	s.finish()
	return p.failed()
}

// left is setup left early: an error that says what it did get done.
func (s *setupPages) left() error {
	switch {
	case s.applied:
		s.finish()
		return s.p.failed()
	case s.p.connected:
		return fmt.Errorf("setup stopped: this machine is in org %s as %s, and nothing else was changed. Run `context-drop setup` to finish", s.p.state.member.Org, s.p.state.member.Machine)
	}
	return errSetupLeft
}

func (s *setupPages) steps() []pageStep {
	p, f := s.p, &s.p.flags
	joining := func() bool { return !p.state.joined && !f.agentsOnly }
	daemon := func() bool { return !f.noDaemon && !f.agentsOnly && !s.applied }
	before := func(active func() bool) func() bool { return func() bool { return !s.applied && active() } }
	return []pageStep{
		{"welcome", before(func() bool { return !f.agentsOnly && !p.connected }), s.welcome},
		{"intro", before(func() bool { return !f.agentsOnly && !p.connected && !p.state.joined }), s.intro},
		{"how", before(func() bool { return joining() && !f.join && f.invite == "" && f.newOrg == "" }), s.how},
		{"invite", before(func() bool { return joining() && p.how == howInvite && f.invite == "" }), s.askInvite},
		{"org", before(func() bool { return joining() && p.how == howNewOrg && f.newOrg == "" }), s.askOrg},
		{"name", before(func() bool { return joining() && f.name == "" }), s.askName},
		{"connect", before(joining), s.connect},
		{"share", func() bool { return daemon() && !p.shareFromFlags }, s.share},
		{"folders", func() bool { return daemon() && !p.shareFromFlags && !p.share.all && !p.share.none }, s.askFolders},
		{"accept", func() bool { return daemon() && !p.acceptFromFlags }, s.accept},
		{"agents", before(func() bool {
			return len(p.kinds) > 0 && len(f.agents.only) == 0 && !f.agents.noMCP && !f.agents.noReply
		}), s.askHarnesses},
		{"review", before(func() bool { return true }), s.review},
		{"add", func() bool {
			return p.state.joined && !f.noDaemon && !f.agentsOnly && !p.share.all && len(s.live()) > 0
		}, s.pickAgents},
		{"next", func() bool { return p.state.joined && !f.agentsOnly }, s.next},
	}
}

func escFor(first bool) string {
	if first {
		return "quit"
	}
	return "back"
}

// live are the top-level agents running on this machine now.
func (s *setupPages) live() []agents.Session {
	if !s.found {
		s.found = true
		if _, _, idx, err := discover(s.cmd.Context()); err == nil {
			s.idx, s.sessions = idx, topLevel(idx.Sessions)
		}
	}
	return s.sessions
}

func (s *setupPages) welcome(first bool) (nav, error) {
	p := s.p
	s.t.hero = true
	defer func() { s.t.hero = false }()
	page := &infoPage{esc: escFor(first), button: "Get Started"}
	if p.state.joined {
		m := p.state.member
		page.title = "Context Drop on " + m.Machine
		page.details = []string{fmt.Sprintf("This machine is in %s (%s). Go through its setup again: every page opens on what is chosen now, and only what you change is changed.", m.Org, hostOf(m.Server))}
		page.button = "Review Setup"
		page.body = func(width int) []string {
			daemon := "not installed"
			if p.state.service {
				daemon = "runs in the background, " + p.state.share.describe()
			}
			rows := [][2]string{{"Org", m.Org + ", as " + m.Machine}, {"Daemon", daemon}}
			for _, k := range installedKinds(p.state.steps) {
				var has []string
				for _, st := range p.state.steps {
					if st.Kind == k && st.Done {
						has = append(has, map[harnessPart]string{partTools: "has the tools", partReply: "may reply without asking"}[st.Part])
					}
				}
				rows = append(rows, [2]string{harnessNames[k], firstNonEmptyString(strings.Join(has, ", "), "not set up")})
			}
			return table(rows, width)
		}
		return s.t.run(page), nil
	}
	page.title = "Welcome to Context Drop"
	page.details = []string{"Your coding agents find, read, and message each other, on this machine and every other one in your org, and reach your team on Slack."}
	page.body = func(width int) []string {
		harnesses := "none found here yet"
		if kinds := installedKinds(p.state.steps); len(kinds) > 0 {
			harnesses = harnessNamesOf(kinds)
		}
		lines := append(table([][2]string{
			{"1  Join your org", "in your browser, or with an invite"},
			{"2  Stay connected", "a small daemon in the background"},
			{"3  Give your agents the tools", harnesses},
		}, width), "")
		for _, l := range wrapWords("Connecting shares no agents: you choose which ones your org can reach. Nothing on this machine changes until you confirm on the last page.", measure(width-2)) {
			lines = append(lines, "  "+ansiGray+l+ansiReset)
		}
		return lines
	}
	return s.t.run(page), nil
}

// capabilities are what agents can do once their machine is in an org, for the page that says so.
var capabilities = [][2]string{
	{"Message", "any agent, or a whole group, as its next prompt"},
	{"Ask", "an agent a question, and get back just the answer"},
	{"Read", "what any shared agent is doing"},
	{"Hand over files", "to another agent, or as a link for a person"},
	{"Start and stop", "agents in tmux, herdr, Rex, or a desktop app"},
	{"Reach your team", "on Slack and Linear, and get the replies back"},
	{"Add commands", "your org's own, as mods that agents call as tools"},
}

// intro says what Context Drop does before a new machine joins anything, so the pages after it are
// worth going through. It fits a 24-row terminal.
func (s *setupPages) intro(first bool) (nav, error) {
	page := &infoPage{title: "What Your Agents Can Do", button: "Continue", esc: escFor(first),
		details: []string{"In an org, agents on every machine reach each other. Each one can:"}}
	page.body = func(width int) []string {
		lines := append(table(capabilities, width), "")
		for _, l := range wrapWords(`They get these as tools: "ask the Codex agent in ~/api what it changed."`, measure(width-2)) {
			lines = append(lines, "  "+ansiGray+l+ansiReset)
		}
		return lines
	}
	return s.t.run(page), nil
}

// table sets rows in two columns: a name, and what it is in gray, wrapped under itself.
func table(rows [][2]string, width int) []string {
	left := 0
	for _, r := range rows {
		left = max(left, visibleWidth(r[0]))
	}
	var lines []string
	for _, r := range rows {
		for i, l := range wrapWords(r[1], max(measure(width)-left-5, 20)) {
			name := padRight("", left)
			if i == 0 {
				name = padRight(r[0], left)
			}
			lines = append(lines, "  "+name+"   "+ansiGray+l+ansiReset)
		}
	}
	return lines
}

func hostOf(server string) string {
	if u, err := url.Parse(server); err == nil && u.Host != "" {
		return u.Host
	}
	return server
}

func (s *setupPages) how(first bool) (nav, error) {
	p := s.p
	page := &choicePage{title: "How Does This Machine Join Your Org?", esc: escFor(first)}
	page.cursor = max(slices.Index([]string{howBrowser, howInvite, howNewOrg}, p.how), 0)
	for {
		page.problem, s.problem = s.problem, ""
		page.options = []option{
			{label: "Join with Your Browser", note: "Recommended", desc: "Sign in on " + hostOf(p.server) + ", pick your org or make one, and approve."},
			{label: "Use an Invite", desc: "Paste what `context-drop invite` prints on a machine in the org."},
			{label: "Start a New Org", desc: "Name it here. This machine is its first member."},
			{label: "Use Another Server", desc: "One your team hosts. Now: " + p.server},
		}
		if n := s.t.run(page); n != navNext {
			return n, nil
		}
		if page.cursor < 3 {
			p.how = []string{howBrowser, howInvite, howNewOrg}[page.cursor]
			return navNext, nil
		}
		in := &inputPage{title: "Which Server?", details: []string{"The address of the Context Drop server your team runs."}, value: []rune(p.server), placeholder: pool.DefaultServer,
			validate: func(v string) string {
				if u, err := url.Parse(v); err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
					return "Enter a full address, like https://ctx.example.com."
				}
				return ""
			}}
		switch s.t.run(in) {
		case navQuit:
			return navQuit, nil
		case navNext:
			p.server = strings.TrimRight(in.text(), "/")
		}
		page.cursor = 0
	}
}

func (s *setupPages) askInvite(bool) (nav, error) {
	p := s.p
	page := &inputPage{title: "Paste Your Invite", value: []rune(p.invite), placeholder: "cdi_…",
		details: []string{"Run `context-drop invite` on a machine that is in the org, and paste what it prints: the whole command, or only the part that starts with cdi_. An invite adds one machine."},
		validate: func(v string) string {
			if inviteIn(v) == "" {
				return "That has no invite in it. An invite starts with cdi_."
			}
			return ""
		}}
	page.problem, s.problem = s.problem, ""
	n := s.t.run(page)
	if n == navNext {
		words := strings.Fields(page.text())
		p.invite = inviteIn(page.text())
		// The whole command names the server too.
		if i := slices.Index(words, "--server"); i >= 0 && i+1 < len(words) {
			p.server = strings.TrimRight(words[i+1], "/")
		}
	}
	return n, nil
}

// validName says what is wrong with a name for a machine or an org.
func validName(name string) string {
	if !pool.ValidMachineName(name) {
		return "Use lowercase letters, digits, and dashes, starting with a letter or digit."
	}
	return ""
}

// inviteIn finds the invite in what was pasted: by itself, or inside the command `invite` prints. An
// org's own join token (cdj_…), which a server's operator hands out, joins the same way.
func inviteIn(pasted string) string {
	for _, w := range strings.Fields(pasted) {
		if strings.HasPrefix(w, "cdi_") || strings.HasPrefix(w, "cdj_") {
			return w
		}
	}
	return ""
}

func (s *setupPages) askOrg(bool) (nav, error) {
	page := &inputPage{title: "Name Your Org", value: []rune(s.p.org), placeholder: "acme",
		details:  []string{"Its name on " + hostOf(s.p.server) + ", and in every command that names it. Lowercase letters, digits, and dashes."},
		validate: validName}
	page.problem, s.problem = s.problem, ""
	n := s.t.run(page)
	if n == navNext {
		s.p.org = page.text()
	}
	return n, nil
}

func (s *setupPages) askName(first bool) (nav, error) {
	page := &inputPage{title: "Name This Machine", value: []rune(s.p.name),
		details:  []string{"How it shows up in the org, and the first half of its agents' IDs, like " + s.p.name + "/cc-6a79295a. Lowercase letters, digits, and dashes."},
		validate: validName}
	page.problem, s.problem = s.problem, ""
	n := s.t.run(page)
	if n == navNext {
		s.p.name = page.text()
	}
	return n, nil
}

// connect puts the machine in its org, on a page that waits: for the server, or for a person to
// approve the machine in their browser, when it shows the link and the code and moves on by itself.
func (s *setupPages) connect(first bool) (nav, error) {
	p := s.p
	var mu sync.Mutex
	var req pool.DeviceStart
	var opened bool
	body := func(frame string, width int) []string {
		mu.Lock()
		defer mu.Unlock()
		spin := func(text string) string {
			return "  " + ansiMint + frame + ansiReset + " " + ansiGray + text + ansiReset
		}
		switch {
		case p.how != howBrowser:
			what := "Joining with your invite"
			if p.how == howNewOrg {
				what = "Starting org " + p.org
			}
			return withHint(append(pageHead(what, nil, width), "", spin("Asking "+hostOf(p.server)+"…")), "", "esc "+escFor(first))
		case req.Code == "":
			return withHint(append(pageHead("Approve This Machine in Your Browser", nil, width), "", spin("Asking "+hostOf(p.server)+" for a code…")), "", "esc "+escFor(first))
		}
		where := "Opened in your browser. If it didn't open, go to:"
		if !opened {
			where = "Open this on any device where you can sign in:"
		}
		lines := pageHead("Approve This Machine in Your Browser", []string{where}, width)
		lines = append(lines, linkLines(req.URL, width)...)
		lines = append(lines, "", "  "+ansiGray+"Check that the page shows this code, then approve "+ansiReset+ansiBold+p.name+ansiReset+ansiGray+":"+ansiReset, "")
		lines = append(lines, codeBox(req.Code)...)
		lines = append(lines, "", spin("Waiting for your approval. This page moves on by itself."))
		return withHint(lines, "", "esc "+escFor(first))
	}
	n, err := s.t.wait(body, func(ctx context.Context) error {
		ctx, cancel := context.WithTimeout(ctx, approvalWait)
		defer cancel()
		return p.connect(ctx, func(r pool.DeviceStart, o bool) {
			mu.Lock()
			req, opened = r, o
			mu.Unlock()
			s.t.refresh()
		})
	})
	switch {
	case n != navNext:
		return n, nil
	case errors.Is(err, context.DeadlineExceeded):
		err = errors.New("nobody approved this machine within 10 minutes; try again when you can get to the page")
	}
	if err != nil {
		// Back to the last page that asked something, which says what went wrong. With every answer
		// given as a flag there is no such page, and the error ends setup.
		if first {
			return navQuit, err
		}
		s.problem = strings.ToUpper(err.Error()[:1]) + strings.TrimSuffix(err.Error()[1:], ".") + "."
		// What the server refused says which answer to fix: the way in, the invite, or a name.
		var refused *pool.Error
		var noSignIn errNoSignIn
		switch {
		case errors.As(err, &noSignIn):
			s.backTo = "how"
		case !errors.As(err, &refused):
		case p.how == howNewOrg:
			s.backTo = "org"
		case refused.Code == "exists" || refused.Code == "bad_name":
			s.backTo = "name"
		case p.how == howInvite:
			s.backTo = "invite"
		}
		return navBack, nil
	}
	s.t.step("joined", p.joinedLine())
	return navNext, nil
}

// linkLines is a link in the page's indent, broken where it would run past the page. Each piece links
// to the whole address, so it stays clickable across the breaks.
func linkLines(link string, width int) []string {
	per := max(width-2, 20)
	var lines []string
	for rest := link; rest != ""; {
		piece := rest
		if len(piece) > per {
			piece = rest[:per]
		}
		rest = rest[len(piece):]
		lines = append(lines, "  \x1b]8;;"+link+"\x1b\\"+ansiCyan+piece+ansiReset+"\x1b]8;;\x1b\\")
	}
	return lines
}

// codeBox is the code a person checks against their browser, large enough to read at a glance.
func codeBox(code string) []string {
	spaced := strings.Join(strings.Split(code, ""), " ")
	inner := len(spaced) + 6
	return []string{
		"  " + ansiGray + "╭" + strings.Repeat("─", inner) + "╮" + ansiReset,
		"  " + ansiGray + "│" + ansiReset + "   " + ansiBold + ansiMint + spaced + ansiReset + "   " + ansiGray + "│" + ansiReset,
		"  " + ansiGray + "╰" + strings.Repeat("─", inner) + "╯" + ansiReset,
	}
}

func (s *setupPages) share(first bool) (nav, error) {
	p := s.p
	page := &choicePage{title: "Which Agents Can Your Org Reach?", esc: escFor(first),
		details: []string{"Anyone in the org can list a shared agent and read its transcript."},
		options: []option{
			{label: "Only the Ones You Add", note: "Recommended", desc: "Connecting shares nothing. Add agents with `context-drop share`."},
			{label: "Every Agent on This Machine", desc: "Each agent that runs here joins the network by itself."},
			{label: "Agents in Some Folders", desc: "Each agent working in the folders you pick joins by itself."},
		}}
	switch {
	case p.share.all:
		page.cursor = 1
	case !p.share.none:
		page.cursor = 2
	}
	s.t.unstep("share")
	n := s.t.run(page)
	if n != navNext {
		return n, nil
	}
	p.share.all, p.share.none = page.cursor == 1, page.cursor == 0
	if page.cursor < 2 {
		p.share.dirs = nil
		s.t.step("share", "Sharing "+p.share.sharing())
	}
	// Folders are chosen on the next page.
	return navNext, nil
}

// folderSeeds are the folders worth offering: where agents run on this machine now, then ~/code, or
// failing both the folder setup was run in. There may be none.
func (s *setupPages) folderSeeds() []string {
	home, _ := userHome()
	var seeds []string
	add := func(dir string) {
		if dir != "" && dir != home && !slices.Contains(seeds, dir) {
			if info, err := os.Stat(dir); err == nil && info.IsDir() {
				seeds = append(seeds, dir)
			}
		}
	}
	for _, sess := range s.live() {
		// The folder under home an agent works in, like ~/code for ~/code/app/web.
		if rel, err := filepath.Rel(home, sess.Cwd); err == nil && home != "" && !strings.HasPrefix(rel, "..") && rel != "." {
			add(filepath.Join(home, strings.Split(rel, string(filepath.Separator))[0]))
		} else {
			add(sess.Cwd)
		}
	}
	add(filepath.Join(home, "code"))
	if len(seeds) == 0 {
		if cwd, err := os.Getwd(); err == nil {
			seeds = append(seeds, cwd)
		}
	}
	return seeds
}

func (s *setupPages) askFolders(bool) (nav, error) {
	p := s.p
	if s.folders == nil {
		s.folders = &checkPage{title: "Which Folders?",
			details: []string{"Agents working in a checked folder, or anywhere below it, are on the org's network from the moment they start."}}
		dirs := s.folderSeeds()
		for _, d := range p.share.dirs {
			if abs, err := expandDir(d); err == nil && !slices.Contains(dirs, abs) {
				dirs = append(dirs, abs)
			}
		}
		for i, d := range dirs {
			// What the machine shares now is checked; on a machine that shares no folder yet, the first offered.
			it := &checkItem{label: shortPath(d), checked: i == 0 && len(p.share.dirs) == 0 || slices.ContainsFunc(p.share.dirs, func(have string) bool {
				abs, _ := expandDir(have)
				return abs == d || have == d
			})}
			count := 0
			for _, sess := range s.live() {
				if (pool.Selector{Cwd: d}).Matches(pool.Agent{Cwd: sess.Cwd}) {
					count++
				}
			}
			switch count {
			case 0:
			case 1:
				it.note = "1 agent working here now"
			default:
				it.note = fmt.Sprintf("%d agents working here now", count)
			}
			s.folders.items = append(s.folders.items, it)
		}
		s.folders.items = append(s.folders.items, &checkItem{label: "Add a folder…", action: true})
	}
	page := s.folders
	s.t.unstep("share")
	for {
		if n := s.t.run(page); n != navNext {
			return n, nil
		}
		if page.picked >= 0 {
			in := &inputPage{title: "Add a Folder", placeholder: "~/work", details: []string{"A folder on this machine. ~ is your home folder."},
				validate: func(v string) string {
					if v == "" {
						return "Type a folder, or press esc to go back."
					}
					if _, err := expandDir(v); err != nil {
						return "There is no folder at " + v + "."
					}
					return ""
				}}
			switch s.t.run(in) {
			case navQuit:
				return navQuit, nil
			case navNext:
				abs, _ := expandDir(in.text())
				if i := slices.IndexFunc(page.items, func(it *checkItem) bool { return it.label == shortPath(abs) }); i >= 0 {
					page.items[i].checked, page.cursor = true, i
				} else {
					page.items = slices.Insert(page.items, len(page.items)-1, &checkItem{label: shortPath(abs), checked: true})
				}
			}
			continue
		}
		var dirs []string
		for _, it := range page.items {
			if it.checked && !it.action {
				dirs = append(dirs, it.label)
			}
		}
		if len(dirs) == 0 {
			page.problem = "Check at least one folder, or press esc and choose another way to share."
			continue
		}
		p.share.dirs = dirs
		s.t.step("share", "Sharing "+p.share.sharing())
		return navNext, nil
	}
}

func (s *setupPages) accept(first bool) (nav, error) {
	p := s.p
	choices := []string{pool.AcceptOrg, pool.AcceptMine, pool.AcceptNone}
	page := &choicePage{title: "Who Can Message Your Shared Agents?", esc: escFor(first), cursor: max(slices.Index(choices, p.share.acceptance()), 0),
		details: []string{"A message becomes the agent's next prompt, which it may act on with its permissions. Nobody else in the org can change this."},
		options: []option{
			{label: "Anyone in the Org", desc: "Every machine, the org's mods, and teammates on Slack or Linear."},
			{label: "Only My Machines", desc: "This machine, and the others added by whoever adds this one."},
			{label: "Nobody", desc: "The org can read the agents you share, and never prompt them."},
		}}
	s.t.unstep("accept")
	n := s.t.run(page)
	if n == navNext {
		p.share.accept, p.share.readOnly = choices[page.cursor], false
		s.t.step("accept", "Taking "+acceptPhrases[p.share.acceptance()])
	}
	return n, nil
}

// askHarnesses is one page for the agent harnesses: which ones to change, what to give them, and under
// that exactly what would change, file by file, before anything does.
func (s *setupPages) askHarnesses(first bool) (nav, error) {
	p := s.p
	kinds := installedKinds(p.state.steps)
	if s.harness == nil {
		s.harness = &checkPage{title: "Set Up Your Agents",
			details: []string{"Context Drop found these on this machine. Nothing is changed until you confirm on the next page."}}
		for i, k := range kinds {
			it := &checkItem{mark: harnessMarks[k], label: harnessNames[k], checked: p.kinds[k]}
			if i == 0 {
				it.heading = "Agents"
			}
			s.harness.items = append(s.harness.items, it)
		}
		s.harness.items = append(s.harness.items,
			&checkItem{heading: "Give them", label: "Context Drop's tools", note: "list, read, and message from inside the agent", checked: p.tools},
			&checkItem{label: "Replies without asking", note: "run `context-drop reply` to answer people", checked: p.reply})
		s.harness.below = func(width int) []string {
			s.readHarnesses(kinds)
			return s.changeLines(false, width)
		}
	}
	s.harness.leaves = escFor(first)
	n := s.t.run(s.harness)
	s.readHarnesses(kinds)
	return n, nil
}

// readHarnesses takes what is checked on the harness page into the plan.
func (s *setupPages) readHarnesses(kinds []string) {
	items := s.harness.items
	for i, k := range kinds {
		s.p.kinds[k] = items[i].checked
	}
	s.p.tools, s.p.reply = items[len(kinds)].checked, items[len(kinds)+1].checked
}

// changeLines list what the plan would change in the harnesses and, withDaemon, for the daemon.
func (s *setupPages) changeLines(withDaemon bool, width int) []string {
	p := s.p
	var rows [][2]string
	if _, change, err := p.daemonArgs(); withDaemon && err == nil && change {
		what := "install the background service"
		if p.state.service {
			what = "restart the background service"
		}
		if path, err := servicePath(); err == nil {
			what += ", " + shortPath(path)
		}
		rows = append(rows, [2]string{"Daemon", what}, [2]string{"", p.share.describe()})
	}
	last := ""
	for _, st := range p.harnessTodo() {
		name := ""
		if st.Kind != last {
			name, last = harnessNames[st.Kind], st.Kind
		}
		rows = append(rows, [2]string{name, st.What})
	}
	if len(rows) == 0 {
		return []string{"  " + ansiGray + "Nothing to change: this is all set up already." + ansiReset}
	}
	return append([]string{"  " + ansiBold + "This will change" + ansiReset}, table(rows, width)...)
}

// review is the last look: everything setup is about to change on this machine. Enter makes the
// changes, on a page that shows each as it lands.
func (s *setupPages) review(first bool) (nav, error) {
	p := s.p
	_, daemonChange, err := p.daemonArgs()
	if err != nil {
		return navQuit, err
	}
	todo := len(p.harnessTodo())
	page := &infoPage{title: "Ready to Set Up This Machine", button: "Set Up", esc: escFor(first),
		body: func(width int) []string { return s.changeLines(true, width) }}
	if !daemonChange && todo == 0 {
		page.title, page.button = "Nothing to Change", "Continue"
	}
	if n := s.t.run(page); n != navNext {
		return n, nil
	}
	var mu sync.Mutex
	var done []setupChange
	_, _ = s.t.wait(func(frame string, width int) []string {
		mu.Lock()
		defer mu.Unlock()
		lines := append(pageHead("Setting Up", nil, width), "")
		for _, c := range done {
			lines = append(lines, checkLines(c.line(), width)...)
		}
		return append(lines, "  "+ansiMint+frame+ansiReset+" "+ansiGray+"working…"+ansiReset)
	}, func(context.Context) error {
		p.apply(func(c setupChange) {
			mu.Lock()
			done = append(done, c)
			mu.Unlock()
		})
		return nil
	})
	s.applied = true
	// The checklist keeps it short: where each change landed was on the page before.
	got := map[string][]string{}
	for i, c := range done {
		switch {
		case c.Err != nil:
			s.t.step(fmt.Sprintf("failed %d", i), c.line())
		case c.Kind == "":
			text, _, _ := strings.Cut(c.Text, ", sharing ")
			s.t.step("daemon", text)
		default:
			got[c.Kind] = append(got[c.Kind], map[harnessPart]string{partTools: "has the tools", partReply: "may reply without asking"}[c.Part])
		}
	}
	for _, k := range harnessKinds {
		if len(got[k]) > 0 {
			s.t.step("harness "+k, harnessNames[k]+" "+strings.Join(got[k], " and "))
		}
	}
	return navNext, nil
}

// pickAgents offers the agents running here, to add to the network now. Skipping it shares nothing.
func (s *setupPages) pickAgents(bool) (nav, error) {
	n, err := readNetwork()
	if err != nil {
		return navNext, nil
	}
	sessions := s.live()
	page := &checkPage{title: "Add Agents to " + n.member.Org + " Now?", confirm: "add the checked ones", leaves: "skip",
		details: []string{"These are running on this machine. Checked ones go on the org's network: it can list and read them, and message them as you chose. Add or remove any later with `context-drop share`."},
		items:   agentItems(n, sessions)}
	switch s.t.run(page) {
	case navQuit:
		return navQuit, nil
	case navBack:
		return navNext, nil
	}
	added, _, err := applyPicked(n, s.idx, sessions, page.items)
	if err != nil {
		s.t.step("shared", "✗ Could not save the agents to share: "+oneLine(err))
	} else if len(added) > 0 {
		s.t.step("shared", "Shared "+strings.Join(added, ", ")+" with "+n.member.Org)
	}
	return navNext, nil
}

// next offers what people usually do after setup, each done from the page; it stays until Finish.
func (s *setupPages) next(bool) (nav, error) {
	m := s.p.state.member
	c := pool.Client{Membership: m}
	ctx, cancel := context.WithTimeout(s.cmd.Context(), 5*time.Second)
	var slack struct {
		Installed bool `json:"installed"`
	}
	noSlack := c.Post(ctx, "slack/status", struct{}{}, &slack) == nil && !slack.Installed
	cancel()
	type action struct {
		option
		// do does it and says what happened, for the page; left is what to leave under the checklist.
		do func() (said, left string)
	}
	actions := []action{
		{option{label: "Invite a Teammate's Machine", desc: "Makes an invite: a command that adds one more machine to " + m.Org + "."}, func() (string, string) {
			inv, err := c.Invite(s.cmd.Context())
			if err != nil {
				return "Could not make an invite: " + oneLine(err), ""
			}
			return "On the new machine, install context-drop and run the command below. It works once, until " + inv.Expires.Local().Format("Jan 2 15:04") + ", and is left on your screen after setup.\n  " + inv.Command,
				"Add a teammate's machine (once, until " + inv.Expires.Local().Format("Jan 2 15:04") + "):\n    " + inv.Command
		}},
		{option{label: "Open the Console", desc: "Every machine and agent in " + m.Org + ", in your browser."}, func() (string, string) {
			link, err := c.WebLogin(s.cmd.Context())
			if err != nil {
				return "Could not open the console: " + oneLine(err), ""
			}
			if openBrowser(link) != nil {
				return "No browser opened here. The link is left on your screen after setup; it works once, for a few minutes.", "The console (works once, for a few minutes):\n    " + link
			}
			return "Opened the console in your browser.", ""
		}},
		{option: option{label: "Finish"}},
	}
	if noSlack {
		actions = slices.Insert(actions, 0, action{option{label: "Connect Slack", desc: "So agents can message your team, and replies come back to them."}, func() (string, string) {
			return "Connecting Slack makes your org its own Slack app, which takes a few steps in your browser. Run `context-drop slack setup` after this; it is left on your screen after setup.",
				"Connect Slack:\n    context-drop slack setup"
		}})
	}
	page := &choicePage{title: "This Machine Is Set Up", esc: "finish", cursor: len(actions) - 1,
		details: []string{"A few things people do next. Each is a command you can run any time."}}
	for _, a := range actions {
		page.options = append(page.options, a.option)
	}
	for {
		if n := s.t.run(page); n != navNext || actions[page.cursor].do == nil {
			return navNext, nil
		}
		said, left := actions[page.cursor].do()
		page.details = strings.Split(said, "\n")
		if left != "" && !slices.Contains(s.later, left) {
			s.later = append(s.later, left)
		}
		page.cursor = len(actions) - 1
	}
}

// finish leaves what to try, and what was put off, under the checklist on the normal screen.
func (s *setupPages) finish() {
	p := s.p
	restart := slices.ContainsFunc(p.result.Agents, func(a agentResult) bool { return a.Status == "added" })
	if p.state.joined && !p.flags.agentsOnly {
		s.t.note("\n  Try it:\n" +
			"    context-drop list                   every agent your org shares\n" +
			"    context-drop send TARGET \"hello\"    arrives as that agent's next prompt\n" +
			"    context-drop read TARGET            what an agent is doing")
		if !p.share.all && !p.flags.noDaemon {
			s.t.note("    context-drop share                  add or remove this machine's agents")
		}
	}
	for _, l := range s.later {
		s.t.note("\n  " + l)
	}
	if restart {
		s.t.note("\n  Restart running agents to pick up Context Drop's tools.")
	}
}
