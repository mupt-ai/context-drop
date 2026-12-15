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
	"contextdrop.dev/context-drop/internal/persistent"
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
	// starters is the page of who may start agents here, and starterIDs what each of its lines allows.
	starters   *checkPage
	starterIDs []string
	// people are the org's people's names by their IDs, from its machines.
	people map[string]string
	// deliver is the harness page's line for messages without asking, on a machine with Claude Code.
	deliver *checkItem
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
	if p.found {
		s.t.step("tailnet", "Found "+hostOf(p.server)+" on your tailnet")
	}
	// With no org to join on the tailnet, joining it is starting one.
	if p.how == howTailnet && len(p.tailnet.Orgs) == 0 && p.tailnet.CanCreate {
		p.how = howNewOrg
	}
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
		return fmt.Errorf("setup stopped: this machine is in org %s as %s, and nothing else was changed. Run `cdrop setup` to finish", s.p.state.member.Org, s.p.state.member.Machine)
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
		{"how", before(func() bool { return joining() && !f.join && f.invite == "" && f.newOrg == "" }), s.how},
		{"invite", before(func() bool { return joining() && p.how == howInvite && f.invite == "" }), s.askInvite},
		{"tailnet-org", before(func() bool {
			return joining() && p.how == howTailnet && f.org == "" && len(p.tailnet.Orgs) > 1
		}), s.askTailnetOrg},
		{"org", before(func() bool { return joining() && p.how == howNewOrg && f.newOrg == "" }), s.askOrg},
		{"name", before(func() bool { return joining() && f.name == "" }), s.askName},
		{"connect", before(joining), s.connect},
		{"share", func() bool { return daemon() && !p.shareFromFlags }, s.share},
		{"folders", func() bool { return daemon() && !p.shareFromFlags && !p.share.all && !p.share.none }, s.askFolders},
		{"accept", func() bool { return daemon() && !p.acceptFromFlags }, s.accept},
		{"start", func() bool { return daemon() && !p.allowStartFromFlags }, s.allowStart},
		{"agents", before(func() bool {
			return len(p.kinds) > 0 && len(f.agents.only) == 0 && !f.agents.noMCP && !f.agents.noReply && !f.agents.noBrief && !f.agents.noDeliver
		}), s.askHarnesses},
		// With one multiplexer and no app there is nothing to choose: "whichever I'm in" is that one.
		{"launch", before(func() bool { _, values, apps := launchChoices(); return len(values) > 2 || apps != "" }), s.askLaunch},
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
		page.button = "Review Setup"
		page.body = func(width int) []string {
			rows := [][2]string{{"Org", m.Org + " on " + hostOf(m.Server)}}
			if p.state.service {
				rows = append(rows, [2]string{"Shares", p.state.share.sharing()}, [2]string{"Takes", acceptPhrases[p.state.share.acceptance()]})
			} else {
				rows = append(rows, [2]string{"Daemon", "not installed"})
			}
			for _, k := range installedKinds(p.state.steps) {
				var has []string
				for _, st := range p.state.steps {
					if st.Kind == k && st.Done {
						has = append(has, partNames[st.Part])
					}
				}
				rows = append(rows, [2]string{harnessNames[k], firstNonEmptyString(strings.Join(has, ", "), "not set up")})
			}
			return table(rows, width)
		}
		return s.t.run(page), nil
	}
	page.title = "Welcome to Context Drop"
	page.details = []string{"Your agents reach each other, and your team."}
	page.body = func(width int) []string { return table(capabilities, width) }
	return s.t.run(page), nil
}

// capabilities are what agents can do once their machine is in an org.
var capabilities = [][2]string{
	{"Message", "any agent, as its next prompt"},
	{"Ask", "an agent, and get just the answer"},
	{"Read", "what any agent is doing"},
	{"Send files", "to agents or people"},
	{"Start", "agents in tmux, herdr, Rex, or an app"},
	{"Reach people", "through connected extensions"},
	{"Mods", "your org's own commands, as tools"},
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
	page := &choicePage{title: "Join an Org", esc: escFor(first)}
	// The way in that needs nobody else comes first: the tailnet, on a server in one, else the browser.
	ways := func() []string {
		if p.tailnet != nil {
			return []string{howTailnet, howInvite, howNewOrg}
		}
		return []string{howBrowser, howInvite, howNewOrg}
	}
	page.cursor = max(slices.Index(ways(), p.how), 0)
	for {
		page.problem, s.problem = s.problem, ""
		first := option{label: "Sign In with Your Browser", note: "Recommended"}
		if p.tailnet != nil {
			first = option{label: "Use Your Tailnet", note: "as " + p.tailnetWho()}
		}
		page.options = []option{first, {label: "Use an Invite"}, {label: "Start a New Org"}, {label: "Use Another Server", desc: hostOf(p.server)}}
		if n := s.t.run(page); n != navNext {
			return n, nil
		}
		if page.cursor < 3 {
			how := ways()[page.cursor]
			if how == howTailnet && len(p.tailnet.Orgs) == 0 {
				if !p.tailnet.CanCreate {
					page.problem = "No org on " + hostOf(p.server) + " lets you join. Ask whoever runs it."
					continue
				}
				how = howNewOrg
			}
			if p.tailnet != nil && how != howInvite {
				p.server = strings.TrimRight(firstNonEmptyString(p.tailnet.Server, p.server), "/")
			}
			p.how = how
			return navNext, nil
		}
		in := &inputPage{title: "Which Server?", value: []rune(p.server), placeholder: pool.DefaultServer,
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
			p.found = false
			s.t.unstep("tailnet")
			p.askTailnet(s.cmd.Context())
		}
		page.cursor = 0
	}
}

// askTailnetOrg picks the org to join when the tailnet lets this device join several.
func (s *setupPages) askTailnetOrg(bool) (nav, error) {
	p := s.p
	ids := p.tailnetOrgs()
	page := &choicePage{title: "Which Org?", cursor: max(slices.Index(ids, p.joinOrg), 0)}
	for _, o := range p.tailnet.Orgs {
		page.options = append(page.options, option{label: o.ID, desc: o.Role})
	}
	page.problem, s.problem = s.problem, ""
	n := s.t.run(page)
	if n == navNext {
		p.joinOrg = ids[page.cursor]
	}
	return n, nil
}

func (s *setupPages) askInvite(bool) (nav, error) {
	p := s.p
	page := &inputPage{title: "Paste Your Invite", value: []rune(p.invite), placeholder: "cdi_…",
		details: []string{"From `cdrop invite` on a machine in the org."},
		validate: func(v string) string {
			if inviteIn(v) == "" {
				return "No invite there. It starts with cdi_."
			}
			return ""
		}}
	page.problem, s.problem = s.problem, ""
	n := s.t.run(page)
	if n == navNext {
		p.invite = inviteIn(page.text())
		p.server = inviteServer(page.text(), p.server, p.found)
	}
	return n, nil
}

// validName says what is wrong with a name for a machine or an org.
func validName(name string) string {
	if !pool.ValidMachineName(name) {
		return "Lowercase letters, digits, and dashes only."
	}
	return ""
}

// inviteIn finds the invite in what was pasted: by itself, or inside the command `invite` prints. An
// org's own join token (cdj_…), which a server's operator hands out, joins the same way.
// inviteServer is the server a pasted invite is for: the one its whole command names, else the one
// setup was going to use. A server setup found on the tailnet makes no invites (cdi_), so one of those
// is for contextdrop.dev, as with no tailnet; an org's join token (cdj_) may well be its own.
func inviteServer(pasted, server string, found bool) string {
	words := strings.Fields(pasted)
	if i := slices.Index(words, "--server"); i >= 0 && i+1 < len(words) {
		return strings.TrimRight(words[i+1], "/")
	}
	if found && strings.HasPrefix(inviteIn(pasted), "cdi_") {
		return pool.DefaultServer
	}
	return server
}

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
			switch p.how {
			case howNewOrg:
				what = "Starting org " + p.org
			case howTailnet:
				what = "Joining " + firstNonEmptyString(p.joinOrg, "over your tailnet")
			}
			return withHint(append(pageHead(what, nil, width), "", spin("Asking "+hostOf(p.server)+"…")), "", "esc "+escFor(first))
		case req.Code == "":
			return withHint(append(pageHead("Approve This Machine", nil, width), "", spin("Asking "+hostOf(p.server)+"…")), "", "esc "+escFor(first))
		}
		where := "Opened in your browser:"
		if !opened {
			where = "Open this link:"
		}
		lines := pageHead("Approve This Machine", []string{where}, width)
		lines = append(lines, linkLines(req.URL, width)...)
		lines = append(lines, "", "  "+ansiGray+"Check the code, then approve "+ansiReset+ansiBold+p.name+ansiReset+ansiGray+"."+ansiReset, "")
		lines = append(lines, codeBox(req.Code)...)
		lines = append(lines, "", spin("Waiting…"))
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
		case p.how == howTailnet && (refused.Code == "choose_org" || refused.Code == "forbidden"):
			s.backTo = "tailnet-org"
		case p.how == howTailnet:
			s.backTo = "how"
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
		options: []option{
			{label: "Only the Ones You Add", note: "Recommended"},
			{label: "Every Agent on This Machine"},
			{label: "Agents in Some Folders"},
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
		s.folders = &checkPage{title: "Which Folders?", noun: "Folder"}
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
				it.note = "1 agent here now"
			default:
				it.note = fmt.Sprintf("%d agents here now", count)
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
			in := addFolderPage()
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
		// No folder checked shares none: the machine goes back to only the agents added to it.
		p.share.dirs, p.share.none = dirs, len(dirs) == 0
		s.t.step("share", "Sharing "+p.share.sharing())
		return navNext, nil
	}
}

func (s *setupPages) accept(first bool) (nav, error) {
	p := s.p
	choices := []string{pool.AcceptOrg, pool.AcceptMine, pool.AcceptNone}
	page := &choicePage{title: "Who Can Message Your Agents?", esc: escFor(first), cursor: max(slices.Index(choices, p.share.acceptance()), 0),
		details: []string{"A message arrives as the agent's next prompt."},
		options: []option{
			{label: "Anyone in the Org", desc: "including connected extensions"},
			{label: "Only My Machines"},
			{label: "Nobody", desc: "read-only"},
		}}
	s.t.unstep("accept")
	n := s.t.run(page)
	if n == navNext {
		took := p.takesMessages()
		p.share.accept, p.share.readOnly = choices[page.cursor], false
		// Messages without asking follows the answer when it changes whether the machine takes any, in
		// place of what was checked for the other answer.
		if p.takesMessages() != took {
			p.deliver = p.deliverDefault()
			if s.deliver != nil {
				s.deliver.checked = p.deliver
			}
		}
		s.t.step("accept", "Taking "+acceptPhrases[p.share.acceptance()])
	}
	return n, nil
}

// allowStart asks who may start new agents here: anyone in the org, this machine's owner's machines,
// or by name people and machines, from the org's list of machines. Nothing is checked unless the machine
// already allows someone, so a new machine lets nobody.
func (s *setupPages) allowStart(first bool) (nav, error) {
	p := s.p
	if s.starters == nil {
		s.starters = &checkPage{title: "Who Can Start Agents Here?", confirm: "save",
			details: []string{"Whoever you check can start a new agent here. It runs with its usual permissions in a new tmux, herdr, or rex pane, and is shared with the org. They also choose the command that starts it, which can be any program run as you. Leave everything unchecked to let nobody."}}
		people, machines, owner := s.orgMachines()
		s.starters.items, s.starterIDs = s.starterLines(p.share.allowStart, owner, people, machines, s.orgAgents())
	}
	page := s.starters
	s.t.unstep("start")
	n := s.t.run(page)
	if n != navNext {
		return n, nil
	}
	var who []string
	for i, it := range page.items {
		if it.checked {
			who = append(who, s.starterIDs[i])
		}
	}
	// Anyone in the org takes in everyone else.
	if slices.Contains(who, pool.StartOrg) {
		who = []string{pool.StartOrg}
	}
	p.share.allowStart = who
	if len(who) == 0 {
		s.t.step("start", "Letting nobody else start agents here")
	} else {
		s.t.step("start", "Letting "+startersPhrase(who, s.people)+" start agents here")
	}
	return navNext, nil
}

// orgMachines are the people in the org other than this machine's owner, by ID, the org's other
// machines, and the owner's ID, for the page of who may start agents here. It also fills in people's
// names. Without the server's list there are none, and the page offers the org and the owner's machines
// only.
func (s *setupPages) orgMachines() (people []string, machines []pool.MachineInfo, owner string) {
	s.people = map[string]string{}
	m := s.p.state.member
	if m.Org == "" {
		return nil, nil, ""
	}
	ctx, cancel := context.WithTimeout(s.cmd.Context(), 10*time.Second)
	defer cancel()
	list, err := pool.Client{Membership: m}.Machines(ctx)
	if err != nil {
		return nil, nil, ""
	}
	for _, info := range list {
		if info.Name == m.Machine {
			owner = info.AddedByID
		}
	}
	for _, info := range list {
		if info.Name == m.Machine {
			continue
		}
		machines = append(machines, info)
		if id := info.AddedByID; id != "" && id != owner && s.people[id] == "" {
			s.people[id] = firstNonEmptyString(info.AddedBy, id)
			people = append(people, id)
		}
	}
	slices.SortFunc(people, func(a, b string) int { return strings.Compare(s.people[a], s.people[b]) })
	return people, machines, owner
}

// starterLines are the lines of the page of who may start agents here, and what each line lets in: the
// org and the owner's machines, then the org's other people, its other machines, and its persistent
// agents, each group under its heading. A line is checked when allow has it. One allow has that the org's
// lists lack (a person with no other machine, a machine taken out, or lists the server did not give) keeps
// a line in its own group, by name where the org has one, so saving the page leaves it as it was. The
// owner's own ID is no line of its own: it lets in every machine they added, which is My Machines, so it
// checks that line.
func (s *setupPages) starterLines(allow []string, owner string, people []string, machines []pool.MachineInfo, agents []persistent.Status) ([]*checkItem, []string) {
	type line struct {
		item *checkItem
		id   string
	}
	groups := []struct {
		heading string
		lines   []line
	}{
		{"", []line{
			{&checkItem{label: "Anyone in the Org", note: "any machine in it"}, pool.StartOrg},
			{&checkItem{label: "My Machines", note: "the machines you added"}, pool.StartMine},
		}},
		{heading: "People"},
		{heading: "Machines"},
		{heading: "Persistent Agents"},
	}
	orgs, persons, machs, agentLines := &groups[0].lines, &groups[1].lines, &groups[2].lines, &groups[3].lines
	for _, id := range people {
		*persons = append(*persons, line{&checkItem{label: s.people[id], note: "any machine they added"}, id})
	}
	for _, m := range machines {
		it := &checkItem{label: m.Name}
		if m.AddedBy != "" {
			it.note = m.AddedBy + "'s"
		}
		*machs = append(*machs, line{it, pool.StartMachine(m.Name)})
	}
	// A persistent agent is let in by its full ID, which is that one agent's alone; one its name made, from
	// before agents had sessions of their own, stays as the list names it.
	for _, a := range agents {
		it := &checkItem{label: a.Name, note: "the org's persistent agent, in the folders you share or name with `cdrop agent start-here`"}
		if a.Personal {
			it.note = a.Owner + "'s persistent agent"
		}
		id := a.Agent
		if named := pool.StartMachine(persistent.Machine(a.Name)); a.ByName && slices.Contains(allow, named) {
			id = named
		}
		s.people[id] = a.Name
		*agentLines = append(*agentLines, line{it, id})
	}
	listed := func(id string) bool {
		for _, g := range groups {
			if slices.ContainsFunc(g.lines, func(l line) bool { return l.id == id }) {
				return true
			}
		}
		return false
	}
	for _, id := range allow {
		switch {
		case listed(id):
		case owner != "" && id == owner:
			(*orgs)[1].item.checked = true
		case pool.IsPersonID(id):
			person, found := s.orgPerson(id)
			if found && person.You && owner == "" {
				(*orgs)[1].item.checked = true
				continue
			}
			it := &checkItem{label: id}
			if found {
				it.label, it.note = person.Name, "any machine they added"
				s.people[id] = person.Name
			}
			*persons = append(*persons, line{it, id})
		case pool.IsPersistentID(id):
			machine, _, _ := pool.SplitID(id)
			*agentLines = append(*agentLines, line{&checkItem{label: strings.TrimPrefix(machine, pool.AgentPrefix)}, id})
		default:
			name, _ := pool.StarterMachine(id)
			if !pool.IsAgentMachine(name) {
				*machs = append(*machs, line{&checkItem{label: name}, id})
				break
			}
			// An agent its name let in, from before agents had sessions of their own; one listed under the name
			// now is another agent, which its own line lets in.
			it := &checkItem{label: strings.TrimPrefix(name, pool.AgentPrefix)}
			if slices.ContainsFunc(agents, func(a persistent.Status) bool { return persistent.Machine(a.Name) == name }) {
				it.note = "an earlier agent of this name"
			}
			*agentLines = append(*agentLines, line{it, id})
		}
	}
	var items []*checkItem
	var ids []string
	for _, g := range groups {
		for i, l := range g.lines {
			if i == 0 {
				l.item.heading = g.heading
			}
			l.item.checked = l.item.checked || slices.Contains(allow, l.id)
			items, ids = append(items, l.item), append(ids, l.id)
		}
	}
	return items, ids
}

// orgPerson is one of the org's people by ID, for a line of the start page the org's machines do not name;
// not found where the server has no such person or cannot be asked.
func (s *setupPages) orgPerson(id string) (pool.Person, bool) {
	m := s.p.state.member
	if m.Org == "" {
		return pool.Person{}, false
	}
	ctx, cancel := context.WithTimeout(s.cmd.Context(), 10*time.Second)
	defer cancel()
	people, err := pool.Client{Membership: m}.People(ctx, pool.PeopleRequest{Person: id})
	if err != nil || len(people) != 1 || people[0].ID != id {
		return pool.Person{}, false
	}
	return people[0], true
}

// orgAgents are the org's persistent agents, which a machine may let start agents on it; none where the
// server has none or cannot be asked.
func (s *setupPages) orgAgents() []persistent.Status {
	m := s.p.state.member
	if m.Org == "" {
		return nil
	}
	ctx, cancel := context.WithTimeout(s.cmd.Context(), 10*time.Second)
	defer cancel()
	var l persistent.List
	if err := (pool.Client{Membership: m}).Post(ctx, "agents/list", struct{}{}, &l); err != nil {
		return nil
	}
	return l.Agents
}

// askHarnesses is one page for the agent harnesses: which ones to change, what to give them, and under
// that exactly what would change, file by file, before anything does.
func (s *setupPages) askHarnesses(first bool) (nav, error) {
	p := s.p
	kinds := installedKinds(p.state.steps)
	if s.harness == nil {
		s.harness = &checkPage{title: "Set Up Your Agents", noun: "Agent"}
		for i, k := range kinds {
			it := &checkItem{agent: k, label: harnessNames[k], checked: p.kinds[k]}
			if i == 0 {
				it.heading = "Agents"
			}
			s.harness.items = append(s.harness.items, it)
		}
		s.harness.items = append(s.harness.items,
			&checkItem{heading: "Give them", label: "Context Drop's tools", checked: p.tools, uncounted: true},
			&checkItem{label: "No approval prompts", note: "for Context Drop's tools and commands", checked: p.reply, uncounted: true},
			&checkItem{label: "A briefing at session start", note: "what Context Drop is for", checked: p.briefing, uncounted: true})
		// Only Claude Code holds messages for its person to let in, so only a machine with it is asked.
		if slices.Contains(kinds, "claude") {
			s.deliver = &checkItem{label: "Messages without asking", note: "for Claude Code sessions that run commands without asking", checked: p.deliver, uncounted: true}
			s.harness.items = append(s.harness.items, s.deliver)
		}
	}
	s.harness.leaves = escFor(first)
	n := s.t.run(s.harness)
	s.readHarnesses(kinds)
	return n, nil
}

// askLaunch asks where `cdrop start` opens new agents on this machine: a multiplexer, or an
// app that runs agents. Like everything else, it is saved on the last page.
func (s *setupPages) askLaunch(first bool) (nav, error) {
	p := s.p
	labels, values, hint := launchChoices()
	page := &choicePage{title: "Where Should New Agents Open?", esc: escFor(first), cursor: max(slices.Index(values, p.launchIn), 0),
		details: []string{"When you or an agent runs `cdrop start` on this machine."}}
	if hint != "" {
		page.details = append(page.details, hint)
	}
	for _, l := range labels {
		page.options = append(page.options, option{label: l})
	}
	s.t.unstep("launch")
	n := s.t.run(page)
	if n == navNext {
		p.launchIn = values[page.cursor]
		s.t.step("launch", "New agents open: "+launchLabel(p.launchIn))
	}
	return n, nil
}

// readHarnesses takes what is checked on the harness page into the plan.
func (s *setupPages) readHarnesses(kinds []string) {
	items := s.harness.items
	for i, k := range kinds {
		s.p.kinds[k] = items[i].checked
	}
	s.p.tools, s.p.reply, s.p.briefing = items[len(kinds)].checked, items[len(kinds)+1].checked, items[len(kinds)+2].checked
	if s.deliver != nil {
		s.p.deliver = s.deliver.checked
	}
}

// changeLines list what the plan would change: the daemon, then the harnesses, file by file.
func (s *setupPages) changeLines(width int) []string {
	p := s.p
	var rows [][2]string
	if _, change, err := p.daemonArgs(); err == nil && change {
		what := "install"
		if p.state.service {
			what = "restart"
		}
		if path, err := servicePath(); err == nil {
			what += " " + shortPath(path)
		}
		rows = append(rows, [2]string{"Daemon", what})
	}
	if folders, change := p.sharedFolders(); change {
		what := "share none"
		if len(folders) > 0 {
			short := make([]string, len(folders))
			for i, dir := range folders {
				short[i] = shortPath(dir)
			}
			what = "share " + strings.Join(short, ", ")
		}
		rows = append(rows, [2]string{"Folders", what})
	}
	last := ""
	for _, st := range p.harnessTodo() {
		name := ""
		if st.Kind != last {
			name, last = harnessNames[st.Kind], st.Kind
		}
		rows = append(rows, [2]string{name, st.What})
	}
	if p.launchChange() {
		rows = append(rows, [2]string{"New agents", "open: " + launchLabel(p.launchIn)})
	}
	return table(rows, width)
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
	page := &infoPage{title: "Ready to Set Up", button: "Set Up", esc: escFor(first),
		body: s.changeLines}
	if _, foldersChange := p.sharedFolders(); !daemonChange && !foldersChange && todo == 0 && !p.launchChange() {
		page.title, page.button, page.body = "Nothing to Change", "Continue", nil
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
		case c.Kind == "" && strings.HasPrefix(c.Text, "Sharing "):
			// The folders, saved with no change to the daemon: the line the folders page left already.
			s.t.step("share", c.Text)
		case c.Kind == "":
			// Its sharing was on the page before; a daemon left to run by hand says so in full.
			text, _, _ := strings.Cut(c.Text, ", ")
			if !strings.HasPrefix(c.Text, "Daemon running") {
				text = c.Text
			}
			s.t.step("daemon", text)
		default:
			got[c.Kind] = append(got[c.Kind], partNames[c.Part])
		}
	}
	for _, k := range harnessKinds {
		if len(got[k]) > 0 {
			s.t.step("harness "+k, harnessNames[k]+": "+strings.Join(got[k], ", "))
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
	// The agents already on the network open checked, and unchecking one takes it off: the page says how
	// many it would change, and the checklist what it did.
	page := &checkPage{title: "Add Agents to " + n.member.Org + "?", noun: "Change", changes: true, confirm: "save", leaves: "skip",
		details: []string{"Change it later with `cdrop share`."},
		items:   agentItems(n, sessions)}
	switch s.t.run(page) {
	case navQuit:
		return navQuit, nil
	case navBack:
		return navNext, nil
	}
	env, _ := newEnv() // without one, the agents are shared and their processes are not followed
	added, removed, err := applyPicked(s.cmd.Context(), n, env, s.idx, sessions, page.items)
	if err != nil {
		s.t.step("shared", "✗ Could not save the agents to share: "+oneLine(err))
		return navNext, nil
	}
	if len(added) > 0 {
		s.t.step("shared", "Shared "+strings.Join(added, ", ")+" with "+n.member.Org)
	}
	if len(removed) > 0 {
		s.t.step("unshared", "Took "+strings.Join(removed, ", ")+" off "+n.member.Org+"'s network")
	}
	return navNext, nil
}

// next offers what people usually do after setup, each done from the page; it stays until Finish.
func (s *setupPages) next(bool) (nav, error) {
	m := s.p.state.member
	c := pool.Client{Membership: m}
	ctx, cancel := context.WithTimeout(s.cmd.Context(), 5*time.Second)
	exts, _ := listExtensions(ctx, c)
	cancel()
	type action struct {
		option
		// do does it and says what happened, for the page; left is what to leave under the checklist.
		do func() (said, left string)
	}
	actions := []action{
		{option{label: "Invite a Machine"}, func() (string, string) {
			inv, err := c.Invite(s.cmd.Context())
			if err != nil {
				return "Could not make an invite: " + oneLine(err), ""
			}
			until := inv.Expires.Local().Format("Jan 2 15:04")
			return "Run on the new machine (once, until " + until + "):\n  " + inv.Command,
				"Invite a machine (once, until " + until + "):\n    " + inv.Command
		}},
		{option{label: "Open the Console"}, func() (string, string) {
			link, err := c.WebLogin(s.cmd.Context())
			if err != nil {
				return "Could not open the console: " + oneLine(err), ""
			}
			if openBrowser(link) != nil {
				return "No browser here. The link is below after setup.", "The console (once, for a few minutes):\n    " + link
			}
			return "Opened the console.", ""
		}},
		{option: option{label: "Finish"}},
	}
	for i := len(exts) - 1; i >= 0; i-- {
		e := exts[i]
		if e.Connected {
			continue
		}
		var sub string
		for _, c := range e.Commands {
			if c.Name == "setup" || c.Name == "install" {
				sub = c.Name
				break
			}
		}
		if sub == "" {
			continue
		}
		title := firstNonEmptyString(e.Title, e.Name)
		connect := "cdrop " + e.Name + " " + sub
		actions = slices.Insert(actions, 0, action{option{label: "Connect " + title}, func() (string, string) {
			return "Run `" + connect + "` after this.",
				"Connect " + title + ":\n    " + connect
		}})
	}
	page := &choicePage{title: "This Machine Is Set Up", esc: "finish", cursor: len(actions) - 1}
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
			"    cdrop list                   your org's agents\n" +
			"    cdrop send TARGET \"hello\"    message one\n" +
			"    cdrop read TARGET            see what it's doing")
		if !p.share.all && !p.flags.noDaemon {
			s.t.note("    cdrop share                  choose what's shared")
		}
	}
	for _, l := range s.later {
		s.t.note("\n  " + l)
	}
	if restart {
		s.t.note("\n  Restart running agents to give them the tools.")
	}
}
