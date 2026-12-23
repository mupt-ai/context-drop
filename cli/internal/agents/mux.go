package agents

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
	"unicode"
)

// Multiplexers Context Drop can start agents in, locate them in, and type into.
const (
	MuxTmux  = "tmux"
	MuxHerdr = "herdr"
	MuxRex   = "rex"
)

// Multiplexers lists the supported multiplexers, in the order a process is
// looked up in them (innermost first: a tmux running inside a rex block wins).
var Multiplexers = []string{MuxTmux, MuxHerdr, MuxRex}

// Placement says where to open a new pane, in each multiplexer's own terms:
//
//	        Session    Window  Pane
//	tmux    session    window  pane
//	herdr   workspace  tab     pane
//	rex     session    window  block
//
// A Window or Pane opens a new pane split beside it; a Session alone opens a
// new window (a tab in herdr). Each value is an ID or a label. Empty fields
// leave the choice to the multiplexer.
type Placement struct {
	Session string `json:"session,omitempty"`
	Window  string `json:"window,omitempty"`
	Pane    string `json:"pane,omitempty"`
}

// IsZero reports whether no place is named.
func (p Placement) IsZero() bool { return p.Session == "" && p.Window == "" && p.Pane == "" }

// MuxSession is a place a Placement's Session can name: a tmux or rex session, or a herdr workspace.
type MuxSession struct {
	// Name is what people call it: a tmux session's name, or a rex session's or herdr workspace's label.
	Name string `json:"name,omitempty"`
	ID   string `json:"id,omitempty"`
}

// SessionWord is what a multiplexer calls the place a Placement's Session names.
func SessionWord(mux string) string {
	if mux == MuxHerdr {
		return "workspace"
	}
	return "session"
}

// DefaultPlace says, to finish a sentence, where a multiplexer opens an agent that is started with no place named.
func DefaultPlace(mux string) string {
	switch mux {
	case MuxTmux:
		return "a new window of the session " + tmuxDefaultSession + ", which is made when there is none"
	case MuxRex:
		return "a new window of the session labelled like the folder the agent starts in (or a folder above it, or the repository its git worktree belongs to); " +
			"with no such session, of the starter's own when it runs in a rex block, and otherwise of the session " + rexDefaultSession + ", which is made when there is none"
	}
	return "a new tab of herdr's active workspace, or of a workspace " + herdrDefaultWorkspace + ", which is made when herdr has none"
}

// Where names a pane and the session it is in, like "rex session context-drop, pane block:1".
func Where(mux, session, pane string) string {
	if session == "" {
		return mux + " pane " + pane
	}
	return fmt.Sprintf("%s %s %s, pane %s", mux, SessionWord(mux), session, pane)
}

// Sessions lists the sessions of a multiplexer (herdr: its workspaces), which `start --session` opens a
// new window in. It starts no server: a multiplexer that is not running has none.
func Sessions(ctx context.Context, env *Env, mux string) ([]MuxSession, error) {
	m, err := muxFor(mux)
	if err != nil {
		return nil, err
	}
	return m.sessions(ctx, env)
}

// SessionNames lists sessions for a sentence, each by its name. One with no name goes by its ID, and ones
// that share a name (rex labels and herdr's can repeat) get their IDs beside it, since only the ID tells
// them apart.
func SessionNames(sessions []MuxSession) string {
	names := make([]string, len(sessions))
	for i, s := range sessions {
		names[i] = firstNonEmpty(s.Name, s.ID)
		if s.Name != "" && s.ID != "" && len(sessionsNamed(sessions, s.Name)) > 1 {
			names[i] = fmt.Sprintf("%s (%s)", s.Name, s.ID)
		}
	}
	return strings.Join(names, ", ")
}

// sessionsNamed are the sessions that go by a name, whatever its case.
func sessionsNamed(sessions []MuxSession, name string) []MuxSession {
	var out []MuxSession
	for _, s := range sessions {
		if strings.EqualFold(s.Name, name) {
			out = append(out, s)
		}
	}
	return out
}

// noSuchSession is why opening a pane in a named session failed, when the reason is that the multiplexer
// has no such session, or several by that name: it names the ones there are, for the caller to pick from.
// Any other failure is returned as it is, and one in a session whose name repeats keeps its own words.
func noSuchSession(ctx context.Context, env *Env, m multiplexer, mux, session string, failure error) error {
	sessions, err := m.sessions(ctx, env)
	if err != nil {
		return failure
	}
	if same := sessionsNamed(sessions, session); len(same) > 1 {
		ids := make([]string, len(same))
		for i, s := range same {
			ids[i] = s.ID
		}
		// The failure may have another cause than the name, so it is still told.
		return fmt.Errorf("%s has %d %ss called %q: name the one you mean by its ID, %s (%w)", mux, len(same), SessionWord(mux), session, strings.Join(ids, " or "), failure)
	}
	for _, s := range sessions {
		// tmux also takes the start of a name, so a session that could have been meant is not called missing.
		if nameMatches(session, s.Name, s.ID) || strings.HasPrefix(strings.ToLower(s.Name), strings.ToLower(session)) {
			return failure
		}
	}
	word := SessionWord(mux)
	if len(sessions) == 0 {
		return fmt.Errorf("%s has no %s %q: it has none at all; leave the %s out and one is picked", mux, word, session, word)
	}
	return fmt.Errorf("%s has no %s %q; its %ss are %s: name one of those, or leave the %s out and one is picked", mux, word, session, word, SessionNames(sessions), word)
}

// folderNames are the names a folder goes by, nearest first: its own and those of the folders above it,
// short of home and of the root, and then the same for the checkout a git worktree belongs to. A
// multiplexer session labelled with one of them is where the folder's agents belong.
func folderNames(dir, home string) []string {
	var names []string
	walk := func(d string) {
		for d = filepath.Clean(d); d != filepath.Clean(home) && d != filepath.Dir(d); d = filepath.Dir(d) {
			names = append(names, filepath.Base(d))
		}
	}
	walk(dir)
	if repo := worktreeRepo(dir); repo != "" {
		walk(repo)
	}
	return names
}

// worktreeRepo is the main checkout of the git worktree dir is in, or "" when it is in none. A worktree's
// .git is a file that points into its repository's .git/worktrees.
func worktreeRepo(dir string) string {
	for d := filepath.Clean(dir); ; d = filepath.Dir(d) {
		dotGit := filepath.Join(d, ".git")
		if info, err := os.Stat(dotGit); err == nil {
			if info.IsDir() {
				return ""
			}
			data, _ := os.ReadFile(dotGit)
			line, _, _ := strings.Cut(string(data), "\n")
			gitDir := strings.TrimSpace(strings.TrimPrefix(line, "gitdir:"))
			if !filepath.IsAbs(gitDir) {
				gitDir = filepath.Join(d, gitDir)
			}
			if repo, _, ok := strings.Cut(filepath.Clean(gitDir), filepath.FromSlash("/.git/worktrees/")); ok {
				return repo
			}
			return ""
		}
		if d == filepath.Dir(d) {
			return ""
		}
	}
}

// Location is the pane a process runs in.
type Location struct {
	Mux     string `json:"mux"`
	Session string `json:"session,omitempty"`
	Window  string `json:"window,omitempty"`
	Pane    string `json:"pane"`
	Label   string `json:"label,omitempty"`

	// scope qualifies Pane in commands (the rex session ID).
	scope string
	// aliases are the other names each level answers to: [session, window, pane].
	aliases [3][]string
}

// describe names the pane as a delivery channel, e.g. "rex pane block:1".
func (l Location) describe() string {
	if l.Mux == "" {
		return ""
	}
	return l.Mux + " pane " + l.Pane
}

// String is a short human-readable place, e.g. "rex calm-prairie/reviewer".
func (l Location) String() string {
	switch l.Mux {
	case "":
		return ""
	case MuxTmux:
		return fmt.Sprintf("tmux %s:%s %s", l.Session, l.Window, l.Pane)
	case MuxRex:
		return "rex " + strings.Trim(l.Session+"/"+firstNonEmpty(l.Label, shortRexID(l.Pane)), "/")
	}
	return l.Mux + " " + l.Pane
}

// Matches reports whether the location is in the named place. Each named
// level must match the location's ID or label at that level.
func (l Location) Matches(at Placement) bool {
	want := [3]string{at.Session, at.Window, at.Pane}
	have := [3][]string{{l.Session}, {l.Window}, {l.Pane, l.Label}}
	for i, w := range want {
		if w != "" && !nameMatches(w, append(have[i], l.aliases[i]...)...) {
			return false
		}
	}
	return true
}

// nameMatches compares a user-supplied name with a pane's names. Rex IDs
// ("block:01a1…") also match without their kind and by the short form Rex
// prints: a suffix of at least six characters. Prefixes are not accepted,
// because Rex IDs are time-ordered and blocks made near each other share them.
func nameMatches(want string, names ...string) bool {
	for _, n := range names {
		if n == "" {
			continue
		}
		if strings.EqualFold(n, want) {
			return true
		}
		// Only rex IDs have a word kind; herdr's "w1:p2" does not.
		if kind, id, ok := strings.Cut(n, ":"); ok && len(want) >= 6 && (kind == "session" || kind == "window" || kind == "block") &&
			(id == strings.TrimPrefix(want, kind+":") || strings.HasSuffix(id, want)) {
			return true
		}
	}
	return false
}

func shortRexID(id string) string {
	if len(id) > 8 && strings.Contains(id, ":") {
		return id[len(id)-8:]
	}
	return id
}

// multiplexer is what Context Drop needs from tmux, herdr, and rex.
type multiplexer interface {
	// open starts argv in a new pane at the placement.
	open(ctx context.Context, env *Env, at Placement, dir, label string, argv []string) (Location, error)
	// sessions lists the places a Placement's Session can name, without starting a server.
	sessions(ctx context.Context, env *Env) ([]MuxSession, error)
	// locate finds the pane that runs pid (or owns tty).
	locate(ctx context.Context, env *Env, pid int, tty string) (Location, bool)
	// capture requests recent screen text. Some multiplexers return additional history.
	capture(ctx context.Context, env *Env, at Location, lines int) (string, error)
	// screen returns what the pane shows now, with the escape sequences that style it.
	screen(ctx context.Context, env *Env, at Location) (string, error)
	// paste puts text into the pane as one bracketed paste, which the program in it takes whole
	// rather than as a key press for every character. The text has no control characters (pasteLine).
	paste(ctx context.Context, env *Env, at Location, text string) error
	// press sends one named key, including the internal delivery key alt+m.
	press(ctx context.Context, env *Env, at Location, key string) error
	// close closes the pane and ends what runs in it.
	close(ctx context.Context, env *Env, at Location) error
}

var muxes = map[string]multiplexer{MuxTmux: tmuxMux{}, MuxHerdr: herdrMux{}, MuxRex: rexMux{}}

func muxFor(name string) (multiplexer, error) {
	if m, ok := muxes[name]; ok {
		return m, nil
	}
	return nil, fmt.Errorf("unknown multiplexer %q (want tmux, herdr, or rex)", name)
}

// locate finds the pane that runs pid in any multiplexer.
func locate(ctx context.Context, env *Env, pid int, tty string) (Location, bool) {
	for _, name := range Multiplexers {
		if loc, ok := muxes[name].locate(ctx, env, pid, tty); ok {
			return loc, true
		}
	}
	return Location{}, false
}

// Locate fills in the Location of every session whose process runs in a
// tmux, herdr, or rex pane, whether or not Context Drop started it.
func Locate(ctx context.Context, env *Env, sessions []Session) {
	// Read the three multiplexers at once; each caches its panes on env.
	var wg sync.WaitGroup
	wg.Go(func() { env.tmuxPanes(ctx) })
	wg.Go(func() { env.herdrPanes(ctx) })
	wg.Go(func() { env.rexPanes(ctx) })
	wg.Wait()
	found := map[int]*Location{}
	for i := range sessions {
		s := &sessions[i]
		if s.Location != nil || s.PID <= 0 {
			continue
		}
		loc, seen := found[s.PID]
		if !seen {
			if l, ok := locate(ctx, env, s.PID, s.TTY); ok {
				loc = &l
			}
			found[s.PID] = loc
		}
		if loc != nil {
			l := *loc
			s.Location = &l
		}
	}
}

// Capture returns the last lines of the screen of the pane s runs in.
func Capture(ctx context.Context, env *Env, s Session, lines int) (string, error) {
	if s.Location == nil && s.PID > 0 {
		if loc, ok := locate(ctx, env, s.PID, s.TTY); ok {
			s.Location = &loc
		}
	}
	if s.Location == nil {
		return "", fmt.Errorf("%s is not running in a tmux, herdr, or rex pane", s.ID)
	}
	m, err := muxFor(s.Location.Mux)
	if err != nil {
		return "", err
	}
	screen, err := m.capture(ctx, env, *s.Location, lines)
	return lastLines(screen, lines), err
}

// typeMessage pastes text into the pane s runs in, presses Enter, then presses
// each key of after: the keys an agent's terminal UI needs to take a message
// mid-turn rather than hold it until the turn ends. It pastes nothing while s
// waits at a permission prompt, where the keys would answer the prompt, once
// s has ended, or while its input box holds a half-written prompt (holdForBox).
func typeMessage(ctx context.Context, env *Env, s Session, text string, opts SendOptions, after ...string) error {
	if s.Status == StatusBlocked {
		return fmt.Errorf("%s is waiting at a permission prompt, and typing the message there would answer it; send it again once the prompt is answered", s.ID)
	}
	m, err := muxFor(s.Location.Mux)
	if err != nil {
		return err
	}
	release, err := holdForBox(ctx, env, m, s, opts.Began)
	if err != nil {
		return err
	}
	defer release()
	// From here on, a sender that gives up must not leave the message in the box without its Enter, to be
	// joined to whatever is typed next. A multiplexer that hangs still ends the send.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), typeFor)
	defer cancel()
	if line := pasteLine(text); line != "" {
		if err := m.paste(ctx, env, *s.Location, line); err != nil {
			return err
		}
	}
	// Text and Enter arriving together read as one paste to some agents (Muse Code), which keep the
	// Enter in it and never submit, so the UI gets a moment to take the paste first.
	time.Sleep(submitPause)
	if err := m.press(ctx, env, *s.Location, "enter"); err != nil {
		return err
	}
	// The message is in once Enter is pressed: the keys after it only hurry it along, so a key that
	// fails leaves it queued for the end of the turn, and the send still succeeded. Reporting an error
	// here would have the sender send it again.
	for _, key := range after {
		time.Sleep(submitPause) // let the UI take the Enter before the next key
		if m.press(ctx, env, *s.Location, key) != nil {
			return nil
		}
	}
	return nil
}

// stillRuns fails when s's process has ended since the scan that found s, which a send may reuse. Its pane
// may be back at the shell the agent was started from, which would run the message as a command. A process
// never moves to another pane, so while it runs, its pane is still the one the scan found.
func stillRuns(ctx context.Context, env *Env, s Session) error {
	if s.PID <= 0 {
		return nil
	}
	found, _ := env.Procs(ctx)
	procs, err := env.FreshProcs(ctx)
	if err != nil {
		return fmt.Errorf("could not check that %s still runs in %s, so nothing was typed: %w", s.ID, s.Location.describe(), err)
	}
	now, ok := procs[s.PID]
	// The start time tells a PID given to another process. Linux works it out anew each time, to within a second.
	was := found[s.PID].Start
	if !ok || !was.IsZero() && now.Start.Sub(was).Abs() > 2*time.Second {
		return fmt.Errorf("%s has ended and no longer runs in %s; nothing was typed", s.ID, s.Location.describe())
	}
	return nil
}

// ancestorPane walks pid and its parents until one is a process known to a
// pane, so a wrapper such as `dari pi` still matches.
func ancestorPane(ctx context.Context, env *Env, pid int, panes map[int]Location) (Location, bool) {
	if len(panes) == 0 {
		return Location{}, false
	}
	procs, _ := env.Procs(ctx)
	for seen := 0; pid > 1 && seen < 64; seen++ {
		if loc, ok := panes[pid]; ok {
			return loc, true
		}
		p, ok := procs[pid]
		if !ok {
			break
		}
		pid = p.PPID
	}
	return Location{}, false
}

// typeFor is how long pasting a message and pressing its keys may take in all.
const typeFor = 20 * time.Second

// submitPause is the time between pasting a message into a pane and pressing Enter.
var submitPause = 300 * time.Millisecond

// pasteLine is a message as it is pasted into a pane: its lines joined with spaces, since a newline would
// submit early in a UI that takes the paste unbracketed, keeping the spacing within each line. Control
// characters are dropped, so nothing in the message can end the paste early (ESC [201~), start an
// escape sequence, or act as a key such as Ctrl-C; invalid UTF-8, which could hold a C1 control such as
// the 8-bit CSI, becomes U+FFFD.
func pasteLine(text string) string {
	line := lineBreaks.Replace(text)
	return strings.TrimSpace(strings.Map(func(r rune) rune {
		if r != '\t' && unicode.IsControl(r) {
			return -1
		}
		return r
	}, line))
}

var lineBreaks = strings.NewReplacer("\r\n", " ", "\n", " ", "\r", " ")

// Bracketed paste marks: a program that turned bracketed paste on reads what comes between them as
// one paste.
const (
	pasteStart = "\x1b[200~"
	pasteEnd   = "\x1b[201~"
)

// lastLines keeps the last n lines of s, without trailing blank lines.
func lastLines(s string, n int) string {
	lines := strings.Split(strings.TrimRight(s, " \n"), "\n")
	if n > 0 && len(lines) > n {
		lines = lines[len(lines)-n:]
	}
	return strings.Join(lines, "\n")
}
