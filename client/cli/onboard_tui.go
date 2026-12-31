package cli

import (
	"cmp"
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

	"contextdrop.dev/context-drop/client/agents"
	"contextdrop.dev/context-drop/mods/agents/agentapi"
	"contextdrop.dev/context-drop/mods/hires/hireapi"
	"github.com/spf13/cobra"
)

// errSetupLeft is setup left before it changed anything.
var errSetupLeft = errors.New("setup cancelled; nothing was changed")

// setupPages is setup at a terminal: a page for each thing the plan was not told and cannot settle by
// itself. esc goes back a page. Joining the org happens when its page says so; everything else on the
// machine waits until the questions are answered, so leaving before then leaves the machine as it was.
//
// A machine's first setup asks little: how to get in, which opens on signing in with the browser, and
// which agents to set up. It keeps the name its hostname gives it, and leaves who may start agents here
// and where new ones open as they are. Someone alone in a new org is not asked what to share with it
// either. Setup run again on a machine that is set up has a page for each of those.
type setupPages struct {
	cmd *cobra.Command
	p   *setupPlan
	t   *tui
	// problem is why joining failed, shown on the page setup went back to: backTo, the page that asked
	// for what was wrong, or the page before when that is "".
	problem, backTo string
	// applied is set once the plan's changes are made: there is no going back past that.
	applied bool
	// fresh is set when the machine was in no org as setup began: its first setup.
	fresh bool
	// daemonOff is --no-daemon as it was given, while a local setup has it on.
	daemonOff bool
	// rename brings up a page a first setup passes by: this machine's name, once the server refused the
	// one from its hostname.
	rename bool
	// list is the org's machines, asked for once (asked), and listed whether the server gave them.
	list          []agentapi.MachineInfo
	listed, asked bool
	// The pages that keep what was checked when setup comes back to them.
	folders, harness *checkPage
	// starters is the page of who may start agents here, and starterIDs what each of its lines allows.
	starters   *checkPage
	starterIDs []string
	// people are the org's people's names by their IDs, from its machines.
	people map[string]string
	// First setup offers MCP. Later runs also offer permissions, a briefing and Claude Code delivery.
	mcp, permissions, brief, deliver *checkItem
	// sessions are the agents running here now; found once, when a page first needs them.
	sessions []agents.Session
	idx      agents.Index
	found    bool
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
		if p.flags.local {
			subtitle = "Local messaging on this device only"
		}
	}
	s := &setupPages{cmd: cmd, p: p, t: newTUI(cmd, subtitle), fresh: !p.state.joined && !p.flags.agentsOnly}
	if s.fresh {
		s.t.subtitle = "Let your coding agents find and message each other."
	}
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
	again := func() bool { return !s.fresh }
	sharing := func() bool { return daemon() && !s.alone() }
	return []pageStep{
		{"welcome", before(func() bool { return again() && !f.agentsOnly && !p.connected }), s.welcome},
		{"how", before(func() bool { return (joining() || s.fresh && f.local) && s.canAskHow() }), s.how},
		{"invite", before(func() bool { return joining() && p.how == howInvite && f.invite == "" }), s.askInvite},
		{"tailnet-org", before(func() bool {
			return joining() && p.how == howTailnet && f.org == "" && len(p.tailnet.Orgs) > 1
		}), s.askTailnetOrg},
		{"org", before(func() bool { return joining() && p.how == howNewOrg && f.newOrg == "" }), s.askOrg},
		{"name", before(func() bool { return joining() && f.name == "" && s.rename }), s.askName},
		{"connect", before(joining), s.connect},
		{"share", func() bool { return sharing() && !p.shareFromFlags }, s.share},
		{"folders", func() bool { return sharing() && !p.shareFromFlags && !p.share.all && !p.share.none }, s.askFolders},
		{"accept", func() bool { return sharing() && !p.acceptFromFlags }, s.accept},
		{"start", func() bool { return again() && daemon() && !p.allowStartFromFlags }, s.allowStart},
		{"agents", before(func() bool {
			return len(p.kinds) > 0 && len(f.agents.only) == 0 && !f.agents.mcp && !f.agents.briefing && !f.agents.noMCP && !f.agents.noReply && !f.agents.noBrief && !f.agents.noDeliver
		}), s.askHarnesses},
		// With one multiplexer and no app there is nothing to choose: "whichever I'm in" is that one.
		{"launch", before(func() bool {
			if f.local {
				return false
			}
			_, values, apps := launchChoices()
			return again() && (len(values) > 2 || apps != "")
		}), s.askLaunch},
		{"review", before(again), s.review},
		{"apply", before(func() bool { return true }), s.apply},
		{"add", func() bool {
			return p.state.joined && !f.noDaemon && !f.agentsOnly && !p.share.all && len(s.live()) > 0
		}, s.pickAgents},
		{"try", func() bool {
			return p.connected && !f.noDaemon && !f.agentsOnly && s.alone() && len(s.live()) > 0
		}, s.try},
	}
}

// canAskHow reports whether the way into an org is the person's to choose: no flag chose it.
func (s *setupPages) canAskHow() bool {
	f := &s.p.flags
	return !f.join && f.invite == "" && f.newOrg == ""
}

// machines are the org's machines, this one among them; ok is false where the server cannot be asked.
func (s *setupPages) machines() (list []agentapi.MachineInfo, ok bool) {
	m := s.p.state.member
	if m.Org == "" {
		return nil, false
	}
	if !s.asked {
		s.asked = true
		ctx, cancel := context.WithTimeout(s.cmd.Context(), 10*time.Second)
		defer cancel()
		list, err := agentapi.Client{Membership: m}.Machines(ctx)
		s.list, s.listed = list, err == nil
	}
	return s.list, s.listed
}

// alone reports whether setup just put this machine in an org with no other machine in it. There is
// nobody to share with yet, so what to share is not asked: it stays only the agents added, and the
// questions come up when setup is run again, or with `cdrop share`.
func (s *setupPages) alone() bool {
	if !s.fresh || !s.p.connected {
		return false
	}
	list, ok := s.machines()
	return ok && len(list) <= 1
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

// welcome opens setup on a machine that is set up already: what it is set up with now.
func (s *setupPages) welcome(first bool) (nav, error) {
	p := s.p
	m := p.state.member
	page := &infoPage{title: "Context Drop on " + m.Machine, esc: escFor(first), button: "Review Setup"}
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
				if st.Kind == k && st.Done && !slices.Contains(has, partNames[st.Part]) {
					has = append(has, partNames[st.Part])
				}
			}
			rows = append(rows, [2]string{harnessNames[k], cmp.Or(strings.Join(has, ", "), "not set up")})
		}
		return table(rows, width)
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
		for i, l := range wrapWords(r[1], max(measure(width)-left-3, 20)) {
			name := padRight("", left)
			if i == 0 {
				name = padRight(r[0], left)
			}
			lines = append(lines, name+"   "+ansiGray+l+ansiReset)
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
	page := &choicePage{title: "Where will you use cdrop?", esc: escFor(first)}
	// The way in that needs nobody else comes first: the tailnet, on a server in one, else the browser.
	ways := func() []string {
		if p.tailnet != nil {
			return []string{howTailnet, howInvite, howNewOrg}
		}
		return []string{howBrowser, howInvite, howNewOrg}
	}
	// Beside the ways into an org is staying out of one, unless an org's service is installed already.
	const elsewhere = "server"
	picks := func() []string {
		in := ways()
		if !p.state.service {
			in = slices.Insert(in, 1, howLocal)
		}
		return append(in, elsewhere)
	}
	was := p.how
	s.setLocal(false)
	page.cursor = max(slices.Index(picks(), was), 0)
	for {
		page.problem, s.problem = s.problem, ""
		first := option{label: "With my team", desc: "sign in with your browser"}
		if p.tailnet != nil {
			first = option{label: "With my team", desc: "over your tailnet, as " + p.tailnetWho()}
		}
		as := map[string]option{ways()[0]: first, howLocal: {label: "On this computer only", desc: "no account"},
			howInvite: {label: "I have an invite", desc: "it starts with cdi_"}, howNewOrg: {label: "Start a new org", desc: "name it here"},
			elsewhere: {label: "Use another server", desc: "now " + hostOf(p.server)}}
		page.options = nil
		for _, pick := range picks() {
			page.options = append(page.options, as[pick])
		}
		if n := s.t.run(page); n != navNext {
			return n, nil
		}
		if how := picks()[page.cursor]; how == howLocal {
			p.how = how
			s.setLocal(true)
			return navNext, nil
		} else if how != elsewhere {
			if how == howTailnet && len(p.tailnet.Orgs) == 0 {
				if !p.tailnet.CanCreate {
					page.problem = "No org on " + hostOf(p.server) + " lets you join. Ask whoever runs it."
					continue
				}
				how = howNewOrg
			}
			if p.tailnet != nil && how != howInvite {
				p.server = strings.TrimRight(cmp.Or(p.tailnet.Server, p.server), "/")
			}
			p.how = how
			return navNext, nil
		}
		in := &inputPage{title: "Which server?", value: []rune(p.server), placeholder: agentapi.DefaultServer,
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

// setLocal turns setup into the one `--local` runs, or back: this device only, with no org or daemon.
func (s *setupPages) setLocal(on bool) {
	f := &s.p.flags
	if on == f.local {
		return
	}
	if on {
		s.daemonOff = f.noDaemon
		f.local, f.agentsOnly, f.noDaemon = true, true, true
		s.t.step("how", "On this computer only")
	} else {
		f.local, f.agentsOnly, f.noDaemon = false, false, s.daemonOff
		s.p.how = ""
		s.t.unstep("how")
	}
	s.harness = nil // it says what a local setup gives agents
}

// askTailnetOrg picks the org to join when the tailnet lets this device join several.
func (s *setupPages) askTailnetOrg(bool) (nav, error) {
	p := s.p
	ids := p.tailnetOrgs()
	page := &choicePage{title: "Which org?", cursor: max(slices.Index(ids, p.joinOrg), 0)}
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
	page := &inputPage{title: "Paste your invite", value: []rune(p.invite), placeholder: "cdi_…",
		details: []string{"From `cdrop machines invite` on a machine in the org."},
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
	if !agentapi.ValidMachineName(name) {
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
		return agentapi.DefaultServer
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
	page := &inputPage{title: "Name your org", value: []rune(s.p.org), placeholder: "acme",
		validate: validName}
	page.problem, s.problem = s.problem, ""
	n := s.t.run(page)
	if n == navNext {
		s.p.org = page.text()
	}
	return n, nil
}

func (s *setupPages) askName(first bool) (nav, error) {
	page := &inputPage{title: "Name this machine", value: []rune(s.p.name),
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
	var req agentapi.DeviceStart
	var opened bool
	esc := "esc " + escFor(first)
	body := func(frame string, width int) []string {
		mu.Lock()
		defer mu.Unlock()
		asking := ansiGray + "Asking " + hostOf(p.server) + ansiReset
		switch {
		case p.how != howBrowser:
			what := "Joining with your invite"
			switch p.how {
			case howNewOrg:
				what = "Starting org " + p.org
			case howTailnet:
				what = "Joining " + cmp.Or(p.joinOrg, "over your tailnet")
			}
			return withHint(append(pageHead(what, nil, width), asking), "", esc)
		case req.Code == "":
			return withHint(append(pageHead("Approve this machine in your browser", nil, width), asking), "", esc)
		}
		where := "It should have opened. If not, open this link:"
		if !opened {
			where = "Open this link:"
		}
		lines := append(pageHead("Approve this machine in your browser", nil, width), ansiGray+where+ansiReset)
		lines = append(lines, linkLines(req.URL, width)...)
		lines = append(lines, "", ansiGray+"Check that it shows this code:"+ansiReset, ansiBold+req.Code+ansiReset,
			"", ansiGray+"Then approve "+ansiReset+p.name+ansiGray+". This page goes on by itself."+ansiReset)
		return withHint(lines, "", esc)
	}
	n, err := s.t.wait(body, func(ctx context.Context) error {
		ctx, cancel := context.WithTimeout(ctx, approvalWait)
		defer cancel()
		return p.connect(ctx, func(r agentapi.DeviceStart, o bool) {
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
		// What the server refused says which answer to fix: the way in, the invite, or a name. Setup goes
		// back to the page that asks for it, which says what went wrong. The page for the name is one a
		// first setup passed by.
		var refused *agentapi.Error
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
		if s.backTo == "name" && p.flags.name == "" {
			s.rename, first = true, false
		}
		// With every answer given as a flag there is no page to go back to, and the error ends setup.
		if first {
			s.backTo = ""
			return navQuit, err
		}
		s.problem = strings.TrimSuffix(err.Error(), ".") + "."
		if !strings.HasPrefix(s.problem, "http") {
			s.problem = strings.ToUpper(s.problem[:1]) + s.problem[1:]
		}
		return navBack, nil
	}
	m := p.state.member
	if p.how == howNewOrg {
		s.t.step("joined", "Started "+m.Org, "this machine is "+m.Machine)
	} else {
		s.t.step("joined", "Joined "+m.Org, "this machine is "+m.Machine)
	}
	return navNext, nil
}

// linkLines is a link, broken where it would run past the page. Each piece links to the whole address,
// so it stays clickable across the breaks.
func linkLines(link string, width int) []string {
	per := max(width, 20)
	var lines []string
	for rest := link; rest != ""; {
		piece := rest
		if len(piece) > per {
			piece = rest[:per]
		}
		rest = rest[len(piece):]
		lines = append(lines, "\x1b]8;;"+link+"\x1b\\"+ansiMint+"\x1b[4m"+piece+ansiReset+"\x1b]8;;\x1b\\")
	}
	return lines
}

func (s *setupPages) share(first bool) (nav, error) {
	p := s.p
	page := &choicePage{title: "Which agents can " + p.state.member.Org + " see?", esc: escFor(first),
		options: []option{
			{label: "Only the ones I pick", note: "recommended"},
			{label: "Every agent on this machine"},
			{label: "Agents in some folders"},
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
		s.t.step("share", page.title, page.options[page.cursor].label)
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
		s.folders = &checkPage{title: "Which folders?", noun: "Folder", confirm: "share"}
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
				if (agentapi.Selector{Cwd: d}).Matches(agentapi.Agent{Cwd: sess.Cwd}) {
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
		s.t.step("share", "Which agents can "+p.state.member.Org+" see?", strings.ToUpper(p.share.sharing()[:1])+p.share.sharing()[1:])
		return navNext, nil
	}
}

func (s *setupPages) accept(first bool) (nav, error) {
	p := s.p
	choices := []string{agentapi.AcceptOrg, agentapi.AcceptMine, agentapi.AcceptNone}
	page := &choicePage{title: "Who can message them?", esc: escFor(first), cursor: max(slices.Index(choices, p.share.acceptance()), 0),
		details: []string{"A message arrives as the agent's next prompt."},
		options: []option{
			{label: "Anyone in " + p.state.member.Org, desc: "including connected extensions"},
			{label: "Only my machines"},
			{label: "Nobody", desc: "read-only"},
		}}
	s.t.unstep("accept")
	n := s.t.run(page)
	if n == navNext {
		took := p.takesMessages()
		p.share.accept = choices[page.cursor]
		// Messages without asking follows the answer when it changes whether the machine takes any, in
		// place of what was checked for the other answer.
		if p.takesMessages() != took {
			p.deliver = p.deliverDefault()
			if s.deliver != nil {
				s.deliver.checked = p.deliver
			}
		}
		s.t.step("accept", page.title, page.options[page.cursor].label)
	}
	return n, nil
}

// allowStart asks who may start new agents here: anyone in the org, this machine's owner's machines,
// or by name people and machines, from the org's list of machines. Nothing is checked unless the machine
// already allows someone, so a new machine lets nobody.
func (s *setupPages) allowStart(first bool) (nav, error) {
	p := s.p
	if s.starters == nil {
		s.starters = &checkPage{title: "Who can start agents here?", confirm: "save",
			details: []string{"They can run any program here as you: they pick the command that starts the agent.", "",
				"What they start is shared with the org. Check nothing to let nobody."}}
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
	if slices.Contains(who, agentapi.StartOrg) {
		who = []string{agentapi.StartOrg}
	}
	p.share.allowStart = who
	if len(who) == 0 {
		s.t.step("start", page.title, "Nobody else")
	} else {
		s.t.step("start", page.title, startersPhrase(who, s.people))
	}
	return navNext, nil
}

// orgMachines are the people in the org other than this machine's owner, by ID, the org's other
// machines, and the owner's ID, for the page of who may start agents here. It also fills in people's
// names. Without the server's list there are none, and the page offers the org and the owner's machines
// only.
func (s *setupPages) orgMachines() (people []string, machines []agentapi.MachineInfo, owner string) {
	s.people = map[string]string{}
	m := s.p.state.member
	list, ok := s.machines()
	if !ok {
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
			s.people[id] = cmp.Or(info.AddedBy, id)
			people = append(people, id)
		}
	}
	slices.SortFunc(people, func(a, b string) int { return strings.Compare(s.people[a], s.people[b]) })
	return people, machines, owner
}

// starterLines are the lines of the page of who may start agents here, and what each line lets in: the
// org and the owner's machines, then the org's other people, its other machines, and its hires,
// each group under its heading. A line is checked when allow has it. One allow has that the org's
// lists lack (a person with no other machine, a machine taken out, or lists the server did not give) keeps
// a line in its own group, by name where the org has one, so saving the page leaves it as it was. The
// owner's own ID is no line of its own: it lets in every machine they added, which is My Machines, so it
// checks that line.
func (s *setupPages) starterLines(allow []string, owner string, people []string, machines []agentapi.MachineInfo, agents []hireapi.Status) ([]*checkItem, []string) {
	type line struct {
		item *checkItem
		id   string
	}
	groups := []struct {
		heading string
		lines   []line
	}{
		{"", []line{
			{&checkItem{label: "Anyone in the org", note: "any machine in it"}, agentapi.StartOrg},
			{&checkItem{label: "My machines", note: "the machines you added"}, agentapi.StartMine},
		}},
		{heading: "People"},
		{heading: "Machines"},
		{heading: "Hires"},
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
		*machs = append(*machs, line{it, agentapi.StartMachine(m.Name)})
	}
	// A hire is let in by its full ID, which is that one agent's alone; one its name made, from
	// before agents had sessions of their own, stays as the list names it.
	for _, a := range agents {
		it := &checkItem{label: a.Name, note: "hire, in the folders you share or name with `cdrop hire start-here`"}
		id := a.Agent
		if named := agentapi.StartMachine(hireapi.Machine(a.Name)); a.ByName && slices.Contains(allow, named) {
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
		case agentapi.IsPersonID(id):
			person, you := s.orgPerson(id)
			if you && owner == "" {
				(*orgs)[1].item.checked = true
				continue
			}
			it := &checkItem{label: id}
			if person != "" {
				it.label, it.note = person, "any machine they added"
				s.people[id] = person
			}
			*persons = append(*persons, line{it, id})
		case agentapi.IsHireID(id):
			machine, _, _ := agentapi.SplitID(id)
			*agentLines = append(*agentLines, line{&checkItem{label: strings.TrimPrefix(machine, agentapi.AgentPrefix)}, id})
		default:
			name, _ := agentapi.StarterMachine(id)
			if !agentapi.IsAgentMachine(name) {
				*machs = append(*machs, line{&checkItem{label: name}, id})
				break
			}
			// An agent its name let in, from before agents had sessions of their own; one listed under the name
			// now is another agent, which its own line lets in.
			it := &checkItem{label: strings.TrimPrefix(name, agentapi.AgentPrefix)}
			if slices.ContainsFunc(agents, func(a hireapi.Status) bool { return hireapi.Machine(a.Name) == name }) {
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

// orgPerson is what one of the org's people is called, by ID, for a line of the start page the org's machines do not
// name, and whether they added this machine; empty where the server has no such person or cannot be asked.
func (s *setupPages) orgPerson(id string) (name string, you bool) {
	m := s.p.state.member
	if m.Org == "" {
		return "", false
	}
	ctx, cancel := context.WithTimeout(s.cmd.Context(), 10*time.Second)
	defer cancel()
	page, err := (agentapi.Client{Membership: m}).ListView(ctx, agentapi.ListQuery{Selector: agentapi.Selector{Kind: agentapi.KindPerson}, Owner: id})
	if err != nil || len(page.Members) != 1 {
		return "", false
	}
	return page.Members[0].Name, page.Members[0].You
}

// orgAgents are the org's hires, which a machine may let start agents on it; none where the
// server has none or cannot be asked.
func (s *setupPages) orgAgents() []hireapi.Status {
	m := s.p.state.member
	if m.Org == "" {
		return nil
	}
	ctx, cancel := context.WithTimeout(s.cmd.Context(), 10*time.Second)
	defer cancel()
	var l hireapi.List
	if err := (agentapi.Client{Membership: m}).Post(ctx, "agents/list", struct{}{}, &l); err != nil {
		return nil
	}
	return l.Agents
}

// askHarnesses is one page for the agent harnesses: which ones to set up. A machine set up before is
// also asked what to give them; a first setup offers MCP separately.
func (s *setupPages) askHarnesses(first bool) (nav, error) {
	p := s.p
	kinds := installedKinds(p.state.steps)
	if s.harness == nil {
		s.harness = &checkPage{title: "Set up your agents", noun: "Agent", confirm: "set up"}
		for i, k := range kinds {
			it := &checkItem{agent: k, label: harnessNames[k], checked: p.kinds[k]}
			if i == 0 && !s.fresh {
				it.heading = "Agents"
			}
			s.harness.items = append(s.harness.items, it)
		}
		s.mcp = &checkItem{heading: "Options", label: "Add MCP server", note: "optional", checked: p.tools, uncounted: true}
		if s.p.flags.local && slices.Contains(kinds, "pi") {
			s.mcp.note = "optional; Pi messaging works without MCP"
		} else if slices.Contains(kinds, "pi") {
			s.mcp.note = "optional; includes Pi's messaging extension"
		}
		s.harness.items = append(s.harness.items, s.mcp)
		if s.fresh {
			s.harness.details = []string{"They get a cdrop skill, and can run cdrop without asking you."}
			if p.deliver && slices.Contains(kinds, "claude") {
				s.harness.details = append(s.harness.details, "Claude Code also takes messages from other agents without asking.")
			}
		} else {
			s.harness.details = []string{"They get the cdrop skill. What they have already stays."}
			s.permissions = &checkItem{label: "No approval prompts", note: "for Context Drop's tools and commands", checked: p.reply, uncounted: true}
			s.brief = &checkItem{label: "Add session-start briefing", note: "what Context Drop is for", checked: p.briefing, uncounted: true}
			s.harness.items = append(s.harness.items, s.permissions, s.brief)
			// Only Claude Code holds messages for its person to let in, so only a machine with it is asked.
			if slices.Contains(kinds, "claude") {
				s.deliver = &checkItem{label: "Messages without asking", note: "for Claude Code sessions that run commands without asking", checked: p.deliver, uncounted: true}
				s.harness.items = append(s.harness.items, s.deliver)
			}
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
	page := &choicePage{title: "Where should new agents open?", esc: escFor(first), cursor: max(slices.Index(values, p.launchIn), 0),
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
		s.t.step("launch", page.title, launchLabel(p.launchIn))
	}
	return n, nil
}

// readHarnesses takes what is checked on the harness page into the plan.
func (s *setupPages) readHarnesses(kinds []string) {
	items := s.harness.items
	for i, k := range kinds {
		s.p.kinds[k] = items[i].checked
	}
	s.p.tools = s.mcp.checked
	if s.permissions != nil {
		s.p.reply, s.p.briefing = s.permissions.checked, s.brief.checked
	}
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

// review is the last look on a machine set up before: everything setup is about to change on it.
func (s *setupPages) review(first bool) (nav, error) {
	p := s.p
	_, daemonChange, err := p.daemonArgs()
	if err != nil {
		return navQuit, err
	}
	todo := len(p.harnessTodo())
	page := &infoPage{title: "Ready to set up", button: "Set Up", esc: escFor(first),
		body: s.changeLines}
	if _, foldersChange := p.sharedFolders(); !daemonChange && !foldersChange && todo == 0 && !p.launchChange() {
		page.title, page.button, page.body = "Nothing to change", "Continue", nil
	}
	return s.t.run(page), nil
}

// apply makes the plan's changes, on a page that shows each as it lands.
func (s *setupPages) apply(bool) (nav, error) {
	p := s.p
	if _, _, err := p.daemonArgs(); err != nil {
		return navQuit, err
	}
	var mu sync.Mutex
	var done []setupChange
	// The changes are not ones to stop halfway: leaving here leaves once they are made.
	n, _ := s.t.wait(func(frame string, width int) []string {
		mu.Lock()
		defer mu.Unlock()
		lines := pageHead("Setting up", nil, width)
		for _, c := range done {
			mark, text, _ := strings.Cut(c.line(), " ")
			color := ansiGreen
			if c.Err != nil {
				color = ansiRed
			}
			for i, l := range wrapWords(text, max(width-2, 20)) {
				if i == 0 {
					lines = append(lines, color+mark+ansiReset+" "+ansiGray+l+ansiReset)
				} else {
					lines = append(lines, "  "+ansiGray+l+ansiReset)
				}
			}
		}
		return lines
	}, func(context.Context) error {
		p.apply(func(c setupChange) {
			mu.Lock()
			done = append(done, c)
			mu.Unlock()
			s.t.refresh()
		})
		return nil
	})
	s.applied = true
	// What is kept is short: where each change landed was on the page as it was made.
	got := map[string]bool{}
	for i, c := range done {
		switch {
		case c.Err != nil:
			s.t.step(fmt.Sprintf("failed %d", i), c.line())
		case c.Kind == "" && strings.HasPrefix(c.Text, "Sharing "):
			// The folders, saved with no change to the daemon: the answer the folders page left already.
		case c.Kind == "":
			// Its sharing was on the pages before; a daemon left to run by hand says so in full.
			text := c.Text
			if strings.HasPrefix(text, "Daemon running") {
				text = "Running in the background"
			}
			s.t.step("daemon", text)
		default:
			got[c.Kind] = true
		}
	}
	var names []string
	for _, k := range harnessKinds {
		if got[k] {
			names = append(names, agentMark(k)+ansiGray+harnessNames[k])
		}
	}
	switch len(names) {
	case 0:
	case 1:
		s.t.step("harnesses", "Set up 1 agent", names...)
	default:
		s.t.step("harnesses", fmt.Sprintf("Set up %d agents", len(names)), strings.Join(names, ", "))
	}
	if n == navQuit {
		return navQuit, nil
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
	// many it would change, and what is kept what it did.
	items := agentItems(n, sessions)
	if !slices.ContainsFunc(items, func(it *checkItem) bool { return !it.locked }) {
		return navNext, nil // all shared already, by their folders
	}
	page := &checkPage{title: "Share agents running here with " + n.member.Org + "?", noun: "Change", changes: true, confirm: "save", leaves: "skip",
		details: []string{"Change it later with `cdrop share`."},
		items:   items}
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
		s.t.step("shared", "Shared with "+n.member.Org, strings.Join(added, ", "))
	}
	if len(removed) > 0 {
		s.t.step("unshared", "Took off "+n.member.Org+"'s network", strings.Join(removed, ", "))
	}
	return navNext, nil
}

// tryQuestion is what setup asks an agent running here, to show its person Context Drop reaching it.
const tryQuestion = "In one short line: what are you working on?"

// askAgent is a seam for tests.
var askAgent = func(ctx context.Context, id, question, from string) (string, error) {
	return communications().LocalAsk(ctx, id, question, from)
}

// try ends the setup of someone alone in a new org by reaching one of the agents running here: it asks
// the agent what it is working on, and shows the answer. The agent answers from a copy of itself, so
// the one running is not interrupted.
func (s *setupPages) try(bool) (nav, error) {
	agent := s.live()[0]
	name := agentMark(agent.Agent) + cmp.Or(agent.Name, agent.Title, agent.ID)
	page := &choicePage{title: "See it work?", across: true, esc: "skip",
		details: []string{"Asks " + name + ansiGray + " what it is working on, without interrupting it."},
		options: []option{{label: "Yes, ask it"}, {label: "Not now"}}}
	if n := s.t.run(page); n != navNext || page.cursor != 0 {
		if n == navQuit {
			return navQuit, nil
		}
		return navNext, nil
	}
	var answer string
	n, err := s.t.wait(func(frame string, width int) []string {
		return withHint(pageHead("Asking "+name, []string{tryQuestion}, width), "", "esc skip")
	}, func(ctx context.Context) error {
		ctx, cancel := context.WithTimeout(ctx, 3*time.Minute)
		defer cancel()
		var err error
		answer, err = askAgent(ctx, agent.ID, tryQuestion, "cdrop setup")
		return err
	})
	switch {
	case n == navQuit:
		return navQuit, nil
	case n != navNext:
	case err != nil:
		s.t.step("try", "✗ Could not ask "+name+": "+oneLine(err))
	default:
		s.t.step("try", "Asked "+name+ansiReset+" what it is working on", truncateRunes(strings.Join(strings.Fields(answer), " "), 300))
	}
	return navNext, nil
}

// finish leaves where things stand and what to run next, in a box under everything setup did.
func (s *setupPages) finish() {
	p := s.p
	m := p.state.member
	var body []string
	var next [][2]string
	noteWidth := s.t.width() - 3 // flowNote adds three cells on each side; width already excludes the left gutter.
	switch {
	case p.flags.local:
		s.t.outroTitle = "Local messaging is set up"
		next = append(next, [2]string{"cdrop list", "see your agents"}, [2]string{"cdrop send ID \"hello\"", "message one"})
	case p.flags.agentsOnly || !p.state.joined:
		s.t.outroTitle = "Your agents are set up"
	case !p.connected:
		s.t.outroTitle = m.Machine + " is set up"
	case p.how == howNewOrg || s.alone():
		s.t.outroTitle = m.Org + " is ready"
		body = append(body, "Nobody else is in it yet.")
	default:
		s.t.outroTitle = "You're in " + m.Org
		if list, ok := s.machines(); ok && len(list) > 1 {
			body = append(body, fmt.Sprintf("%d machines are in it.", len(list)))
		}
	}
	// A few things to do next, not everything there is: `cdrop --help` has the rest.
	if p.state.joined && !p.flags.agentsOnly {
		next = append(next, [2]string{"cdrop list", "see your org's agents"})
		if !p.share.all && !p.flags.noDaemon {
			next = append(next, [2]string{"cdrop share", "choose which of yours it sees"})
		}
		if s.alone() || p.how == howNewOrg {
			next = append(next, [2]string{"cdrop machines invite", "add another machine"})
		}
		next = append(next, [2]string{"cdrop web", "open the console and connect extensions"})
	}
	if len(body) > 0 && len(next) > 0 {
		body = append(body, "")
	}
	left := 0
	for _, n := range next {
		left = max(left, visibleWidth(n[0]))
	}
	for _, n := range next {
		body = append(body, ansiMint+padRight(n[0], left)+ansiReset+"   "+ansiGray+n[1]+ansiReset)
	}
	if slices.ContainsFunc(p.result.Agents, func(a agentResult) bool { return a.Status == "added" }) {
		if len(body) > 0 {
			body = append(body, "")
		}
		for _, l := range wrapWords(sessionHint, noteWidth) {
			body = append(body, ansiGray+l+ansiReset)
		}
	}
	s.t.outro = body
	if len(p.result.Failed) == 0 {
		s.t.end = "Done."
	}
}
