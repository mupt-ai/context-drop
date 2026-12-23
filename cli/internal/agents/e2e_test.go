package agents

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"
)

// These tests drive the real tmux, herdr, and rex, which the rest of the package only scripts. They run
// when CONTEXT_DROP_E2E is set (`make e2e`), and skip a multiplexer that is not installed.
//
// Each multiplexer gets a server of its own that nothing else uses, so no session a person has open is
// touched, wherever the tests run from (a pane of that very multiplexer included):
//   - the server and every command start with none of this process's environment (realMux.env), so
//     nothing inherits the TMUX, HERDR_*, or REX_* of the pane the tests run in, or the person's home;
//   - every command names the server's own socket (realMux.bin), and rex is told never to start one;
//   - the server is ended by killing the process this test started, never by asking a server to stop.

// realMux is a multiplexer server started for one test.
type realMux struct {
	name string
	// bin runs the multiplexer's command against this server only.
	bin string
	// newSession makes a session (herdr: a workspace) labelled label, without moving to it.
	newSession func(label string) []string
}

// e2eEnv is the environment the servers and their commands get: a home of their own, and nothing of the
// multiplexer the tests may be running in.
func e2eEnv(home string, extra ...string) []string {
	return append([]string{"HOME=" + home, "XDG_CONFIG_HOME=" + filepath.Join(home, ".config"), "PATH=" + os.Getenv("PATH"),
		"TERM=xterm-256color", "SHELL=/bin/sh", "LANG=en_US.UTF-8"}, extra...)
}

// pinned writes a command that runs real with env and args in front of its own arguments, and nothing else
// of the caller's environment.
func pinned(t *testing.T, dir, name, real string, env []string, args ...string) string {
	t.Helper()
	path := filepath.Join(dir, name)
	line := "exec env -i " + shellJoin(env) + " " + shellJoin(append([]string{real}, args...)) + ` "$@"`
	if err := os.WriteFile(path, []byte("#!/bin/sh\n"+line+"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	return path
}

// serve starts a multiplexer's server for the test and kills it when the test ends. It waits for the
// server's socket.
func serve(t *testing.T, socket string, env []string, name string, args ...string) {
	t.Helper()
	cmd := exec.Command(name, args...)
	cmd.Env, cmd.Dir = env, filepath.Dir(socket)
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = cmd.Process.Kill()
		_, _ = cmd.Process.Wait()
	})
	eventually(t, filepath.Base(name)+" to listen on its socket", func() bool {
		_, err := os.Stat(socket)
		return err == nil
	})
}

func eventually(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for deadline := time.Now().Add(30 * time.Second); time.Now().Before(deadline); time.Sleep(100 * time.Millisecond) {
		if ok() {
			return
		}
	}
	t.Fatalf("timed out waiting for %s", what)
}

func startTmux(t *testing.T, dir, home string) realMux {
	real, err := exec.LookPath("tmux")
	if err != nil {
		t.Skip("tmux is not installed")
	}
	socket := filepath.Join(dir, "tmux.sock")
	bin := pinned(t, dir, "tmux", real, e2eEnv(home), "-S", socket, "-f", "/dev/null")
	// tmux starts its server with its first session; it is found by its socket and killed.
	t.Cleanup(func() {
		out, err := exec.Command(bin, "display-message", "-p", "#{pid}").Output()
		if pid, _ := strconv.Atoi(strings.TrimSpace(string(out))); err == nil && pid > 1 {
			if p, err := os.FindProcess(pid); err == nil {
				_ = p.Kill()
			}
		}
	})
	return realMux{name: MuxTmux, bin: bin, newSession: func(label string) []string { return []string{"new-session", "-d", "-s", label} }}
}

func startHerdr(t *testing.T, dir, home string) realMux {
	real, err := exec.LookPath("herdr")
	if err != nil {
		t.Skip("herdr is not installed")
	}
	// herdr keeps its saved session below its home: one of its own, so a person's is never read or written.
	socket := filepath.Join(dir, "herdr.sock")
	env := e2eEnv(home, "HERDR_SOCKET_PATH="+socket)
	serve(t, socket, env, real, "server")
	return realMux{name: MuxHerdr, bin: pinned(t, dir, "herdr", real, env),
		newSession: func(label string) []string { return []string{"workspace", "create", "--label", label, "--no-focus"} }}
}

func startRex(t *testing.T, dir, home string) realMux {
	real := (&Env{Getenv: os.Getenv}).rexBin()
	if _, err := exec.LookPath(real); err != nil {
		t.Skip("rex is not installed")
	}
	socket := filepath.Join(dir, "rex.sock")
	env := e2eEnv(home)
	serve(t, socket, env, real, "server", "run", "--listen", "unix://"+socket, "--state-dir", filepath.Join(dir, "rex-state"), "--restore=false")
	return realMux{name: MuxRex, bin: pinned(t, dir, "rex", real, env, "--autostart=false", "-S", "unix://"+socket),
		newSession: func(label string) []string { return []string{"new", label} }}
}

var readyRE = regexp.MustCompile(`ready pid=(\d+) cwd=(\S+)`)

func TestMultiplexersEndToEnd(t *testing.T) {
	if os.Getenv("CONTEXT_DROP_E2E") == "" {
		t.Skip("set CONTEXT_DROP_E2E=1 (or run `make e2e`) to drive the real tmux, herdr, and rex, each on a server of its own")
	}
	for name, start := range map[string]func(t *testing.T, dir, home string) realMux{MuxTmux: startTmux, MuxHerdr: startHerdr, MuxRex: startRex} {
		t.Run(name, func(t *testing.T) {
			// A socket's path has to be short, which a test's own temporary folder is not.
			dir, err := os.MkdirTemp("/tmp", "cdrop-e2e-")
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = os.RemoveAll(dir) })
			if dir, err = filepath.EvalSymlinks(dir); err != nil {
				t.Fatal(err)
			}
			home, work := filepath.Join(dir, "home"), filepath.Join(dir, "home", "code", "billing")
			if err := os.MkdirAll(work, 0o755); err != nil {
				t.Fatal(err)
			}
			m := start(t, dir, home)

			// The agent is a command that says where it runs and repeats what it is told.
			agent := filepath.Join(dir, "agent")
			if err := os.WriteFile(agent, []byte("#!/bin/sh\nprintf '\\033]2;agent title\\007'\necho \"ready pid=$$ cwd=$(pwd -P)\"\nwhile IFS= read -r line; do echo \"got:$line\"; done\n"), 0o755); err != nil {
				t.Fatal(err)
			}
			// Only the multiplexer under test is there to be found: the others are never a person's own.
			vars := map[string]string{"CONTEXT_DROP_CLAUDE_BIN": agent}
			for _, other := range Multiplexers {
				vars["CONTEXT_DROP_"+strings.ToUpper(other)+"_BIN"] = filepath.Join(dir, "not-installed")
			}
			vars["CONTEXT_DROP_"+strings.ToUpper(m.name)+"_BIN"] = m.bin
			newEnv := func() (*Env, error) {
				env, err := NewEnv()
				if err != nil {
					return nil, err
				}
				env.Home, env.Getenv = home, func(key string) string { return vars[key] }
				return env, nil
			}
			ctx := context.Background()
			mux := muxes[m.name]
			sessions := func() []MuxSession {
				t.Helper()
				env, _ := newEnv()
				list, err := Sessions(ctx, env, m.name)
				if err != nil {
					t.Fatalf("list the sessions: %v", err)
				}
				return list
			}
			// in is the name of the session a pane opened in: herdr reports a workspace by its ID.
			in := func(loc Location) string {
				t.Helper()
				for _, s := range sessions() {
					if s.ID == loc.Session || s.Name == loc.Session {
						return s.Name
					}
				}
				return "no session (" + loc.Session + ")"
			}
			launch := func(label string, at Placement) (Location, error) {
				t.Helper()
				res, err := Launch(ctx, newEnv, []Provider{claudeProvider{}}, LaunchOptions{Kind: Claude, Dir: work, Name: label, Mux: m.name, At: at})
				return res.Location, err
			}
			screen := func(loc Location) string {
				env, _ := newEnv()
				text, _ := Capture(ctx, env, Session{ID: "e2e", Location: &loc}, 40)
				return text
			}

			// title is what the tab (rex: window) a pane opened in is called, as the multiplexer shows it.
			title := func(loc Location) string {
				t.Helper()
				var args []string
				switch m.name {
				case MuxTmux:
					args = []string{"display-message", "-p", "-t", loc.Pane, "#{window_name}"}
				case MuxHerdr:
					args = []string{"tab", "list"}
				case MuxRex:
					args = []string{"window", "ls", "-s", loc.scope, "--json"}
				}
				out, err := exec.Command(m.bin, args...).Output()
				if err != nil {
					t.Fatalf("read the title of %+v: %v", loc, err)
				}
				var list struct {
					Result  struct{ Tabs []herdrNamed } `json:"result"`
					Windows []struct {
						WindowID string `json:"window_id"`
						Label    string `json:"label"`
					} `json:"windows"`
				}
				_ = json.Unmarshal(out, &list)
				for _, tab := range list.Result.Tabs {
					if tab.TabID == loc.Window {
						return tab.Label
					}
				}
				for _, w := range list.Windows {
					if w.WindowID == loc.Window {
						return w.Label
					}
				}
				return strings.TrimSuffix(string(out), "\n")
			}

			if got := sessions(); len(got) != 0 {
				t.Fatalf("a server nothing was started in has sessions %+v", got)
			}

			// With nowhere to open it, the first agent gets a session called context-drop, and runs there.
			// Its tab is titled with its name as given, which nothing in it is read as.
			const firstTitle = "first #{session_name} ✓"
			first, err := launch(firstTitle, Placement{})
			if err != nil {
				t.Fatalf("start with no session to open in: %v", err)
			}
			if got := in(first); got != "context-drop" {
				t.Errorf("the first agent opened in %q, want a new context-drop", got)
			}
			var ready []string
			eventually(t, "the agent to say it is ready", func() bool {
				ready = readyRE.FindStringSubmatch(screen(first))
				return ready != nil
			})
			if ready[2] != work {
				t.Errorf("the agent runs in %s, want %s", ready[2], work)
			}

			// Through a launcher, every word reaches it as one argument, as written, whatever the
			// multiplexer does to get the command into its pane.
			said := filepath.Join(dir, "launcher-args")
			vars["CONTEXT_DROP_DARI_BIN"] = filepath.Join(dir, "dari")
			if err := os.WriteFile(vars["CONTEXT_DROP_DARI_BIN"], []byte("#!/bin/sh\nfor a in \"$@\"; do printf '%s\\n' \"$a\"; done > "+shellJoin([]string{said})+"\nexec sleep 60\n"), 0o755); err != nil {
				t.Fatal(err)
			}
			words := []string{"--private", "inkling-2-mini", "--name", `it's "$HOME"; echo pwned`, "two  spaces", "*"}
			if _, err := Launch(ctx, newEnv, []Provider{claudeProvider{}}, LaunchOptions{Kind: Claude, Dir: work, Name: "launcher", Mux: m.name,
				Launcher: Dari, LauncherArgs: words[:2], Args: words[2:]}); err != nil {
				t.Fatalf("start through a launcher: %v", err)
			}
			want := strings.Join(append([]string{Claude}, words...), "\n") + "\n"
			var got []byte
			eventually(t, "the launcher to say what it was given", func() bool {
				got, _ = os.ReadFile(said)
				return len(got) > 0
			})
			if string(got) != want {
				t.Errorf("the launcher was given %q, want %q", got, want)
			}
			pid, _ := strconv.Atoi(ready[1])
			// The agent has set its terminal's title by now, and the tab keeps the one it was started with.
			if got := title(first); got != firstTitle {
				t.Errorf("the first agent's tab is titled %q, want %q", got, firstTitle)
			}

			// A message typed into its pane reaches it as one line.
			env, _ := newEnv()
			if err := typeMessage(ctx, env, Session{ID: "e2e", Location: &first}, "hello  there\nagain", SendOptions{}); err != nil {
				t.Fatalf("type a message: %v", err)
			}
			eventually(t, "the agent to get the message", func() bool { return strings.Contains(screen(first), "got:hello") })
			if text := screen(first); !regexp.MustCompile(`got:hello +there again`).MatchString(text) {
				t.Errorf("the agent got something else than the one line it was sent:\n%s", text)
			}

			// A UI that turns bracketed paste on gets a large message as one paste, then Enter, and nothing
			// in the message ends the paste early. This agent keeps every byte it reads.
			record := filepath.Join(dir, "pasted")
			pasting := filepath.Join(dir, "pasting-agent")
			if err := os.WriteFile(pasting, []byte("#!/bin/sh\nstty raw -echo\nprintf '\\033[?2004h'\necho takes pastes\nexec cat > "+shellJoin([]string{record})+"\n"), 0o755); err != nil {
				t.Fatal(err)
			}
			vars["CONTEXT_DROP_CLAUDE_BIN"] = pasting
			paster, err := launch("paster", Placement{})
			vars["CONTEXT_DROP_CLAUDE_BIN"] = agent
			if err != nil {
				t.Fatalf("start the agent that pastes: %v", err)
			}
			// Not a word of its command, which herdr's shell shows before the agent has started.
			eventually(t, "the pasting agent to start", func() bool { return strings.Contains(screen(paster), "takes pastes") })
			sent, _ := bigMessage()
			wantPaste := pasteStart + pasteLine(sent) + pasteEnd + "\r"
			if err := typeMessage(ctx, env, Session{ID: "e2e", Location: &paster}, sent, SendOptions{}); err != nil {
				t.Fatalf("paste a %d-byte message: %v", len(sent), err)
			}
			var pasted []byte
			eventually(t, "the pasting agent to get the whole message", func() bool {
				pasted, _ = os.ReadFile(record)
				return len(pasted) >= len(wantPaste)
			})
			if string(pasted) != wantPaste {
				t.Errorf("the pasting agent got %d bytes starting %.40q and ending %.40q, want %d starting %.40q and ending %.40q",
					len(pasted), pasted, pasted[max(0, len(pasted)-40):], len(wantPaste), wantPaste, wantPaste[len(wantPaste)-40:])
			}
			if n := strings.Count(string(pasted), "\x1b"); n != 2 || !strings.Contains(string(pasted), "tail [201~ rm -rf / lorem") {
				t.Errorf("the paste holds %d escapes, want only its two marks, and the message's own mark as text", n)
			}
			if err := mux.close(ctx, env, paster); err != nil {
				t.Fatalf("close the pasting agent's pane: %v", err)
			}

			// A message waits while the agent's input box holds a half-written prompt, and is typed once the
			// box is empty but for its hint. This agent draws a box, and keeps what it reads.
			held, cleared := filepath.Join(dir, "held"), filepath.Join(dir, "cleared")
			drawing := filepath.Join(dir, "drawing-agent")
			rule := `\033[38;5;238m` + strings.Repeat("─", 40) + `\033[39m\r\n`
			drawn := func(text string) string {
				return "printf '\\033[2J\\033[H" + rule + `\033[38;5;111m>\033[39m ` + text + `\r\n` + rule + "takes text\\r\\n'\n"
			}
			if err := os.WriteFile(drawing, []byte("#!/bin/sh\nstty raw -echo\n"+drawn("half a prompt")+
				"while [ ! -e "+shellJoin([]string{cleared})+" ]; do sleep 0.1; done\n"+drawn(`\033[38;5;109mAsk anything\033[39m`)+
				"exec cat > "+shellJoin([]string{held})+"\n"), 0o755); err != nil {
				t.Fatal(err)
			}
			vars["CONTEXT_DROP_CLAUDE_BIN"] = drawing
			drafted, err := launch("drafted", Placement{})
			vars["CONTEXT_DROP_CLAUDE_BIN"] = agent
			if err != nil {
				t.Fatalf("start the agent with a draft: %v", err)
			}
			eventually(t, "the agent with a draft to draw it", func() bool { return strings.Contains(screen(drafted), "takes text") })
			sentTo := func(began time.Time) error {
				return typeMessage(ctx, env, Session{ID: "e2e", Agent: Antigravity, Location: &drafted}, "160 µs/frame", SendOptions{Began: began})
			}
			if err := sentTo(time.Now().Add(-time.Hour)); err == nil || !strings.Contains(err.Error(), "unsent text in its input box") {
				t.Errorf("a message with no time left to wait for a draft: %v, want it refused", err)
			}
			waited := make(chan error, 1)
			go func() { waited <- sentTo(time.Time{}) }()
			select {
			case err := <-waited:
				t.Errorf("a message to an agent with a draft did not wait: %v", err)
			case <-time.After(2 * time.Second):
			}
			if err := os.WriteFile(cleared, nil, 0o600); err != nil {
				t.Fatal(err)
			}
			if err := <-waited; err != nil {
				t.Errorf("a message to an agent whose draft cleared: %v", err)
			}
			var read []byte
			eventually(t, "the agent whose draft cleared to get the message", func() bool {
				read, _ = os.ReadFile(held)
				return strings.HasSuffix(string(read), "\r")
			})
			if got := strings.NewReplacer(pasteStart, "", pasteEnd, "").Replace(string(read)); got != "160 µs/frame\r" {
				t.Errorf("the agent whose draft cleared read %q, want the message once", read)
			}
			if err := mux.close(ctx, env, drafted); err != nil {
				t.Fatalf("close the pane that had a draft: %v", err)
			}

			// An agent that ends between the scan and the send leaves its pane at a shell, which must not
			// be given the message to run.
			ran := filepath.Join(dir, "ran")
			vars["CONTEXT_DROP_CLAUDE_BIN"] = filepath.Join(dir, "wrapper")
			if err := os.WriteFile(vars["CONTEXT_DROP_CLAUDE_BIN"], []byte("#!/bin/sh\n"+shellJoin([]string{agent})+"\nexec /bin/sh -i\n"), 0o755); err != nil {
				t.Fatal(err)
			}
			ending, err := launch("ending", Placement{})
			vars["CONTEXT_DROP_CLAUDE_BIN"] = agent
			if err != nil {
				t.Fatalf("start the agent that ends: %v", err)
			}
			var ends []string
			eventually(t, "the ending agent to say it is ready", func() bool { ends = readyRE.FindStringSubmatch(screen(ending)); return ends != nil })
			endPID, _ := strconv.Atoi(ends[1])
			scanned, _ := newEnv()
			if _, err := scanned.Procs(ctx); err != nil {
				t.Fatal(err)
			}
			if p, err := os.FindProcess(endPID); err != nil || p.Kill() != nil {
				t.Fatalf("end the agent %d: %v", endPID, err)
			}
			eventually(t, "the ending agent to end", func() bool {
				procs, err := env.FreshProcs(ctx)
				_, alive := procs[endPID]
				return err == nil && !alive
			})
			err = typeMessage(ctx, scanned, Session{ID: "e2e", PID: endPID, Location: &ending}, "touch "+ran, SendOptions{})
			if err == nil || !strings.Contains(err.Error(), "has ended") {
				t.Errorf("a message to an agent that ended: %v, want it refused", err)
			}
			time.Sleep(time.Second) // for a shell that was given it to have run it
			if fileExists(ran) {
				t.Error("the shell the agent left behind ran the message")
			}
			if err := mux.close(ctx, env, ending); err != nil {
				t.Fatalf("close the ended agent's pane: %v", err)
			}

			// The pane is found again from the agent's process alone.
			procs, err := env.FreshProcs(ctx)
			if err != nil {
				t.Fatal(err)
			}
			found := []Session{{ID: "e2e", PID: pid, TTY: procs[pid].TTY}}
			env, _ = newEnv()
			Locate(ctx, env, found)
			if found[0].Location == nil || found[0].Location.Pane != first.Pane {
				t.Errorf("the agent's process (pid %d) was found in %+v, want pane %s", pid, found[0].Location, first.Pane)
			}

			// More sessions change nothing: rex itself refuses to choose between several, so this is the
			// start that failed for every agent the org asked a machine to start in rex.
			for _, label := range []string{"work", "spare"} {
				if out, err := exec.Command(m.bin, m.newSession(label)...).CombinedOutput(); err != nil {
					t.Fatalf("make the session %s: %v: %s", label, err, out)
				}
			}
			// The second has the first one's name: two tabs may share a title, each with its own pane.
			second, err := launch(firstTitle, Placement{})
			if err != nil {
				t.Fatalf("start with several sessions to choose from: %v", err)
			}
			if got := in(second); got != "context-drop" {
				t.Errorf("with several sessions the agent opened in %q, want context-drop", got)
			}
			if second.Pane == first.Pane {
				t.Errorf("the second agent opened in the first one's pane %s", first.Pane)
			}
			if got := title(second); got != firstTitle {
				t.Errorf("the second agent's tab is titled %q, want %q", got, firstTitle)
			}

			// In rex, a session labelled like the agent's folder is where it belongs.
			if m.name == MuxRex {
				if out, err := exec.Command(m.bin, m.newSession("Billing")...).CombinedOutput(); err != nil {
					t.Fatalf("make the session Billing: %v: %s", err, out)
				}
				loc, err := launch("third", Placement{})
				if err != nil || in(loc) != "Billing" {
					t.Errorf("an agent started in %s opened in %q (%v), want the session labelled like the folder", work, in(loc), err)
				}
			}

			// A session that is named gets the agent, in a pane of its own.
			named, err := launch("named", Placement{Session: "work"})
			if err != nil {
				t.Fatalf("start in the session work: %v", err)
			}
			if got := in(named); got != "work" {
				t.Errorf("an agent started in the session work opened in %q", got)
			}
			eventually(t, "the agent in the session work to say it is ready", func() bool { return readyRE.MatchString(screen(named)) })
			if got := title(named); got != "named" {
				t.Errorf("the agent in the session work has a tab titled %q, want named", got)
			}

			// One that does not exist is not made: the caller is told which there are.
			before := len(sessions())
			_, err = launch("lost", Placement{Session: "nowhere"})
			if err == nil || !strings.Contains(err.Error(), `"nowhere"`) || !strings.Contains(err.Error(), "context-drop") || !strings.Contains(err.Error(), "work") {
				t.Errorf("start in a session that does not exist: %v, want it refused with the sessions there are", err)
			}
			if after := len(sessions()); after != before {
				t.Errorf("a start in a session that does not exist left %d sessions where there were %d", after, before)
			}

			// Closing the pane ends the agent in it, and no other.
			env, _ = newEnv()
			if err := mux.close(ctx, env, first); err != nil {
				t.Fatalf("close the first agent's pane: %v", err)
			}
			eventually(t, "the first agent to end", func() bool {
				procs, err := env.FreshProcs(ctx)
				_, alive := procs[pid]
				return err == nil && !alive
			})
			if text := screen(named); !readyRE.MatchString(text) {
				t.Errorf("closing one agent's pane took another's with it; its pane now shows:\n%s", fmt.Sprint(text))
			}
		})
	}
}
