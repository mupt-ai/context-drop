package cli

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"contextdrop.dev/context-drop/internal/pool"
)

// runDaemon runs the daemon as the installed service does, with the service's own arguments, until the
// test ends.
func runDaemon(t *testing.T) (stop func()) {
	t.Helper()
	args, ok, err := serviceArgs()
	if err != nil || !ok {
		t.Fatalf("no daemon service to run: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cmd := NewRootCommand(BuildInfo{})
	cmd.SetContext(ctx)
	cmd.SetArgs(append([]string{"daemon"}, args...))
	cmd.SetOut(io.Discard)
	cmd.SetErr(io.Discard)
	done := make(chan struct{})
	go func() {
		defer close(done)
		cmd.Execute()
	}()
	stop = func() {
		cancel()
		<-done
	}
	t.Cleanup(stop)
	return stop
}

// teammate is another machine in the org: what it can see and do is what the org can.
type teammate struct {
	t *testing.T
	pool.Client
}

func joinTeammate(t *testing.T, server, token string) teammate {
	t.Helper()
	m, err := pool.Join(context.Background(), nil, server, token, "devbox")
	if err != nil {
		t.Fatal(err)
	}
	return teammate{t, pool.Client{Membership: m}}
}

// lists waits until the org lists exactly these agents of machine.
func (c teammate) lists(machine string, want ...string) {
	c.t.Helper()
	var got []string
	for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
		list, err := c.List(context.Background(), pool.Selector{Machine: machine})
		if err != nil {
			c.t.Fatal(err)
		}
		got = nil
		for _, a := range list {
			if a.Status != pool.StatusOffline {
				got = append(got, a.ID)
			}
		}
		slices.Sort(got)
		slices.Sort(want)
		if slices.Equal(got, want) {
			return
		}
	}
	c.t.Fatalf("the org lists %v on %s, want %v", got, machine, want)
}

// reaches reports whether the org can read and message an agent; one it cannot reach must look as if
// it were not there.
func (c teammate) reaches(id string) bool {
	c.t.Helper()
	notFound := func(err error) bool {
		var perr *pool.Error
		return errors.As(err, &perr) && perr.Code == "not_found"
	}
	_, readErr := c.Read(context.Background(), id, pool.ReadOptions{})
	out, sendErr := c.Send(context.Background(), pool.SendRequest{Target: pool.Selector{ID: id}, Text: "hello"})
	switch {
	case readErr == nil && sendErr == nil && len(out.Results) == 1 && out.Results[0].Error == nil:
		return true
	case notFound(readErr) && notFound(sendErr):
		return false
	}
	c.t.Fatalf("%s is half reachable: read %v, send %+v %v", id, readErr, out, sendErr)
	return false
}

func TestAConnectedMachineSharesOnlyTheAgentsSomeoneAdds(t *testing.T) {
	f := newFakeMachine(t, "darwin")
	app, taxes := f.agent(42, "/work/app"), f.agent(43, "/home/me/taxes")
	server, token := orgToJoin(t)
	if out, _, err := executeRoot(t, "setup", "--server", server, "--name", "laptop", "--invite", token, "--yes"); err != nil {
		t.Fatalf("setup: %v\n%s", err, out)
	}
	stop := runDaemon(t)
	org := joinTeammate(t, server, token)

	// Connected, and sharing nothing: the machine is in the org, its agents are not.
	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		machines, err := org.Machines(context.Background())
		if err != nil || time.Now().After(deadline) {
			t.Fatalf("laptop never connected: %+v, %v", machines, err)
		}
		if i := indexOfMachine(machines, "laptop"); i >= 0 && machines[i].Online {
			break
		}
	}
	org.lists("laptop")
	if org.reaches("laptop/"+app) || org.reaches("laptop/"+taxes) {
		t.Fatal("the org reaches an agent nobody added")
	}

	// Someone adds one, by a prefix of its ID.
	out, _, err := executeRoot(t, "share", app[:6])
	if err != nil || out != "Shared "+app+" (pi, /work/app) with acme as laptop/"+app+".\n" {
		t.Fatalf("share: %q, %v", out, err)
	}
	if !org.reaches("laptop/"+app) || org.reaches("laptop/"+taxes) {
		t.Fatal("after sharing one agent the org reaches the wrong ones")
	}
	org.lists("laptop", "laptop/"+app)
	if !strings.Contains(f.commands(), "tmux send-keys") {
		t.Errorf("the message to the shared agent was not delivered; ran:\n%s", f.commands())
	}

	// This machine's own list says which are on the network, in the table and in JSON.
	out, _, err = executeRoot(t, "list", "--local")
	if err != nil || !rowHas(out, app, "added") || !rowHas(out, taxes, "-") {
		t.Fatalf("list --local: %v\n%s", err, out)
	}
	var listed []struct{ ID, Network string }
	out, _, _ = executeRoot(t, "list", "--local", "--json")
	if err := json.Unmarshal([]byte(out), &listed); err != nil || len(listed) != 2 || listed[0].ID != app || listed[0].Network != "added" || listed[1].Network != "" {
		t.Fatalf("list --local --json: %v\n%s", err, out)
	}
	var shared struct {
		Org, Machine string
		Agents       []sharedAgent
	}
	out, _, _ = executeRoot(t, "share", "--json")
	if err := json.Unmarshal([]byte(out), &shared); err != nil || shared.Org != "acme" || shared.Machine != "laptop" || len(shared.Agents) != 1 ||
		shared.Agents[0] != (sharedAgent{ID: "laptop/" + app, Session: app, Agent: "pi", Cwd: "/work/app", By: "added"}) {
		t.Fatalf("share --json: %v\n%s", err, out)
	}

	// An agent adds itself, when its person asks: `self` is whoever runs the command.
	f.inside(43)
	if out, _, err := executeRoot(t, "share", "self"); err != nil || !strings.HasPrefix(out, "Shared "+taxes+" ") {
		t.Fatalf("share self: %q, %v", out, err)
	}
	if !org.reaches("laptop/" + taxes) {
		t.Fatal("the agent that added itself is not reachable")
	}

	// Taken off, an agent is gone for the org as if it had ended.
	if out, _, err := executeRoot(t, "unshare", app); err != nil || !strings.HasPrefix(out, "Took "+app+" ") {
		t.Fatalf("unshare: %q, %v", out, err)
	}
	if org.reaches("laptop/" + app) {
		t.Fatal("the org still reaches an agent that was taken off")
	}

	// Sharing by folder or every agent is still there for a machine that wants it, and unshare says why
	// an agent stays.
	stop()
	if _, _, err := executeRoot(t, "setup", "--share-all", "--yes"); err != nil {
		t.Fatal(err)
	}
	runDaemon(t)
	org.lists("laptop", "laptop/"+app, "laptop/"+taxes)
	if !org.reaches("laptop/" + app) {
		t.Fatal("a machine that shares every agent does not share one nobody added")
	}
	if out, _, err := executeRoot(t, "unshare", taxes); err != nil || !strings.Contains(out, "is still on acme's network: this machine shares every agent") {
		t.Fatalf("unshare on a machine that shares every agent: %q, %v", out, err)
	}
}

func indexOfMachine(list []pool.MachineInfo, name string) int {
	for i, m := range list {
		if m.Name == name {
			return i
		}
	}
	return -1
}

// rowHas reports whether the table row that starts with id ends with last.
func rowHas(table, id, last string) bool {
	for _, row := range strings.Split(table, "\n") {
		if fields := strings.Fields(row); len(fields) > 1 && fields[0] == id {
			return fields[len(fields)-1] == last
		}
	}
	return false
}

func TestSharePickerAddsAndRemovesWhatIsChecked(t *testing.T) {
	f := newFakeMachine(t, "darwin")
	app, taxes := f.agent(42, "/work/app"), f.agent(43, "/home/me/taxes")
	server, token := orgToJoin(t)
	if _, _, err := executeRoot(t, "setup", "--server", server, "--name", "laptop", "--invite", token, "--yes"); err != nil {
		t.Fatal(err)
	}
	if _, _, err := executeRoot(t, "share", app); err != nil {
		t.Fatal(err)
	}
	// The picker opens with what is shared checked: uncheck the first, check the second, save.
	_, screen, err := atTerminal(t, []press{{"Which Agents Can acme Reach?", tab + down + tab + enter}}, "share")
	if err != nil {
		t.Fatalf("share: %v\n%s", err, screen)
	}
	out, _, _ := executeRoot(t, "list", "--local")
	if !rowHas(out, app, "-") || !rowHas(out, taxes, "added") {
		t.Fatalf("after the picker:\n%s\n%s", out, screen)
	}
	// esc leaves it as it was.
	if _, _, err := atTerminal(t, []press{{"Which Agents Can acme Reach?", " " + esc}}, "share"); err != nil {
		t.Fatal(err)
	}
	if out, _, _ := executeRoot(t, "list", "--local"); !rowHas(out, taxes, "added") {
		t.Fatalf("esc in the picker changed what is shared:\n%s", out)
	}
}

func TestShareNeedsAnOrgAndALiveAgentOnThisMachine(t *testing.T) {
	f := newFakeMachine(t, "darwin")
	app := f.agent(42, "/work/app")
	if _, _, err := executeRoot(t, "share", app); !errors.Is(err, pool.ErrNotJoined) {
		t.Fatalf("share before joining an org: %v", err)
	}
	server, token := orgToJoin(t)
	if _, _, err := executeRoot(t, "setup", "--server", server, "--name", "laptop", "--invite", token, "--no-daemon", "--yes"); err != nil {
		t.Fatal(err)
	}
	for target, want := range map[string]string{
		"cc-00000000":        "no live session",
		"devbox/cc-00000000": "is on devbox",
		"self":               "not running inside one",
	} {
		if _, _, err := executeRoot(t, "share", target); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("share %s: %v", target, err)
		}
	}
	// With no daemon, a shared agent is still out of the org's reach, and share says so.
	if _, said, err := executeRoot(t, "share", app); err != nil || !strings.Contains(said, "The daemon is not installed here") {
		t.Fatalf("share with no daemon: %q, %v", said, err)
	}
}

func TestStartWithShareStartsAnAgentAlreadyOnTheNetwork(t *testing.T) {
	f := newFakeMachine(t, "darwin")
	server, token := orgToJoin(t)
	if _, _, err := executeRoot(t, "setup", "--server", server, "--name", "laptop", "--invite", token, "--no-daemon", "--yes"); err != nil {
		t.Fatal(err)
	}
	id, said, err := executeRoot(t, "start", "pi", "--in", "tmux", "--cwd", t.TempDir(), "--share")
	id = strings.TrimSpace(id)
	if err != nil || !strings.Contains(said, "shared "+id+" with acme as laptop/"+id) {
		t.Fatalf("start --share: %q %q, %v\n%s", id, said, err, f.commands())
	}
	if out, _, _ := executeRoot(t, "list", "--local"); !rowHas(out, id, "added") {
		t.Fatalf("the started agent is not on the network:\n%s", out)
	}
}

// online waits until the org sees a machine connected.
func (c teammate) online(machine string) {
	c.t.Helper()
	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		machines, err := c.Machines(context.Background())
		if err != nil || time.Now().After(deadline) {
			c.t.Fatalf("%s never connected: %+v, %v", machine, machines, err)
		}
		if i := indexOfMachine(machines, machine); i >= 0 && machines[i].Online {
			return
		}
	}
}

// A folder is shared like an agent: `share DIR` puts every agent working in it on the network, and
// `unshare DIR` takes them off, with the daemon left running as it was.
func TestShareAFolderPutsItsAgentsOnTheNetworkWithoutARestart(t *testing.T) {
	f := newFakeMachine(t, "darwin")
	code := f.path("code")
	os.MkdirAll(filepath.Join(code, "app"), 0o755)
	inCode, elsewhere := f.agent(42, filepath.Join(code, "app")), f.agent(43, "/srv/notes")
	server, token := orgToJoin(t)
	if out, _, err := executeRoot(t, "setup", "--server", server, "--name", "laptop", "--invite", token, "--yes"); err != nil {
		t.Fatalf("setup: %v\n%s", err, out)
	}
	defer runDaemon(t)()
	org := joinTeammate(t, server, token)
	org.online("laptop")
	service := daemonArgsIn(t)
	installs := strings.Count(f.commands(), "launchctl bootstrap")

	out, _, err := executeRoot(t, "share", code)
	if err != nil || !strings.HasPrefix(out, "Shared "+shortPath(code)+" with acme") || !strings.Contains(out, "1 agent there now") {
		t.Fatalf("share DIR: %q, %v", out, err)
	}
	org.lists("laptop", "laptop/"+inCode)
	if !org.reaches("laptop/"+inCode) || org.reaches("laptop/"+elsewhere) {
		t.Fatal("after sharing a folder the org reaches the wrong agents")
	}
	if out, _, _ := executeRoot(t, "list", "--local"); !rowHas(out, inCode, "folder") || !rowHas(out, elsewhere, "-") {
		t.Fatalf("list --local:\n%s", out)
	}
	var shared struct {
		Folders []string
		Agents  []sharedAgent
	}
	out, _, _ = executeRoot(t, "share", "--json")
	if err := json.Unmarshal([]byte(out), &shared); err != nil || !slices.Equal(shared.Folders, []string{code}) || len(shared.Agents) != 1 || shared.Agents[0].By != "folder" {
		t.Fatalf("share --json: %v\n%s", err, out)
	}
	if out, _, _ := executeRoot(t, "share", code); !strings.Contains(out, "is already shared with acme") {
		t.Errorf("sharing it again: %q", out)
	}

	// An agent in it stays on the network when taken off by itself, and is told how to take the folder off.
	out, _, err = executeRoot(t, "unshare", inCode)
	if err != nil || !strings.Contains(out, "is still on acme's network: this machine shares "+shortPath(code)) || !strings.Contains(out, "context-drop unshare "+shortPath(code)) {
		t.Fatalf("unshare an agent in a shared folder: %q, %v", out, err)
	}
	if !org.reaches("laptop/" + inCode) {
		t.Fatal("an agent in a shared folder went off the network")
	}

	out, _, err = executeRoot(t, "unshare", code)
	if err != nil || !strings.HasPrefix(out, "Took "+shortPath(code)+" off acme's network") {
		t.Fatalf("unshare DIR: %q, %v", out, err)
	}
	org.lists("laptop")
	if org.reaches("laptop/" + inCode) {
		t.Fatal("the org still reaches an agent whose folder was taken off")
	}
	if out, _, _ := executeRoot(t, "unshare", code); !strings.Contains(out, "is not a shared folder") {
		t.Errorf("taking it off again: %q", out)
	}
	// --all-agents and --all-folders each take off their own kind. There is no --all: it does not say which.
	for _, target := range []string{code, inCode, elsewhere} {
		if _, _, err := executeRoot(t, "share", target); err != nil {
			t.Fatal(err)
		}
	}
	if _, _, err := executeRoot(t, "unshare", "--all"); err == nil || !strings.Contains(err.Error(), "unknown flag") {
		t.Fatalf("unshare --all: %v", err)
	}
	if out, _, err := executeRoot(t, "unshare", "--all-agents"); err != nil || !slices.Equal(foldersIn(t, f), []string{code}) {
		t.Fatalf("unshare --all-agents: %q, %v; folders %v", out, err, foldersIn(t, f))
	}
	org.lists("laptop", "laptop/"+inCode)
	if _, _, err := executeRoot(t, "share", elsewhere); err != nil {
		t.Fatal(err)
	}
	if out, _, err := executeRoot(t, "unshare", "--all-folders"); err != nil || !strings.Contains(out, "Took "+shortPath(code)+" off") || len(foldersIn(t, f)) != 0 {
		t.Fatalf("unshare --all-folders: %q, %v; folders %v", out, err, foldersIn(t, f))
	}
	org.lists("laptop", "laptop/"+elsewhere)
	if out, _, err := executeRoot(t, "unshare", "--all-agents", "--all-folders"); err != nil || !strings.Contains(out, "This machine shares no folders.") {
		t.Fatalf("unshare --all-agents --all-folders: %q, %v", out, err)
	}
	org.lists("laptop")
	if _, _, err := executeRoot(t, "unshare"); err == nil || !strings.Contains(err.Error(), "--all-agents") {
		t.Errorf("unshare with nothing named: %v", err)
	}
	if _, _, err := executeRoot(t, "share", filepath.Join(code, "nope")); err == nil || !strings.Contains(err.Error(), "there is no folder at") {
		t.Errorf("sharing a folder that is not there: %v", err)
	}
	if daemonArgsIn(t) != service || strings.Count(f.commands(), "launchctl bootstrap") != installs {
		t.Errorf("sharing a folder changed or restarted the daemon's service: %q", daemonArgsIn(t))
	}
}

// A service installed with folders of its own (by a setup from before folders were kept in the file)
// still shares them. The first change to the folders moves them into the file and restarts the daemon
// without them, once; after that a change needs no restart.
func TestFoldersTheServiceWasInstalledWithMoveToTheFileOnTheirFirstChange(t *testing.T) {
	f := newFakeMachine(t, "darwin")
	code, work := f.path("code"), f.path("work")
	os.MkdirAll(filepath.Join(code, "app"), 0o755)
	os.MkdirAll(work, 0o755)
	inCode := f.agent(42, filepath.Join(code, "app"))
	server, token := orgToJoin(t)
	if _, _, err := executeRoot(t, "setup", "--server", server, "--name", "laptop", "--invite", token, "--yes"); err != nil {
		t.Fatal(err)
	}
	if _, _, err := executeRoot(t, "daemon", "install", "--share", code, "--accept", "mine"); err != nil {
		t.Fatal(err)
	}
	if got := daemonArgsIn(t); got != "--share "+code+" --accept mine" {
		t.Fatalf("the service runs with %q", got)
	}
	if out, _, _ := executeRoot(t, "list", "--local"); !rowHas(out, inCode, "folder") {
		t.Fatalf("a folder the service was installed with is not shared:\n%s", out)
	}

	out, _, err := executeRoot(t, "share", work)
	if err != nil || !strings.Contains(out, movedNote) {
		t.Fatalf("share DIR: %q, %v", out, err)
	}
	if got, folders := daemonArgsIn(t), foldersIn(t, f); got != "--accept mine" || !slices.Equal(folders, []string{code, work}) {
		t.Fatalf("the service runs with %q and the file holds %v", got, folders)
	}
	installs := strings.Count(f.commands(), "launchctl bootstrap")
	out, _, err = executeRoot(t, "unshare", code)
	if err != nil || strings.Contains(out, movedNote) || strings.Count(f.commands(), "launchctl bootstrap") != installs {
		t.Fatalf("a later change restarted the daemon: %q, %v", out, err)
	}
	if folders := foldersIn(t, f); !slices.Equal(folders, []string{work}) {
		t.Errorf("the file holds %v", folders)
	}
	if out, _, _ := executeRoot(t, "list", "--local"); !rowHas(out, inCode, "-") {
		t.Errorf("an agent whose folder was taken off is still shared:\n%s", out)
	}
}

// Setup moves them too: run again on such a machine, it keeps what is shared and takes the folders out
// of the service.
func TestSetupMovesTheFoldersAServiceWasInstalledWithIntoTheFile(t *testing.T) {
	f := newFakeMachine(t, "darwin")
	code := f.path("code")
	os.MkdirAll(code, 0o755)
	server, token := orgToJoin(t)
	if _, _, err := executeRoot(t, "setup", "--server", server, "--name", "laptop", "--invite", token, "--yes"); err != nil {
		t.Fatal(err)
	}
	if _, _, err := executeRoot(t, "daemon", "install", "--share", code); err != nil {
		t.Fatal(err)
	}
	if out, _, err := executeRoot(t, "setup", "--yes"); err != nil {
		t.Fatalf("setup: %v\n%s", err, out)
	}
	if got, folders := daemonArgsIn(t), foldersIn(t, f); got != "" || !slices.Equal(folders, []string{code}) {
		t.Errorf("the service runs with %q and the file holds %v", got, folders)
	}
}

// When the folders cannot be saved, the service keeps the ones it was installed with: they are nowhere else.
func TestSetupLeavesAServicesFoldersWhereTheyAreWhenTheyCannotBeSaved(t *testing.T) {
	f := newFakeMachine(t, "darwin")
	code := f.path("code")
	os.MkdirAll(code, 0o755)
	server, token := orgToJoin(t)
	if _, _, err := executeRoot(t, "setup", "--server", server, "--name", "laptop", "--invite", token, "--yes"); err != nil {
		t.Fatal(err)
	}
	if _, _, err := executeRoot(t, "daemon", "install", "--share", code); err != nil {
		t.Fatal(err)
	}
	// A folder where the file belongs: nothing can be written there.
	file := pool.AddedPath(filepath.Join(f.home, ".context-drop"))
	os.RemoveAll(file)
	if err := os.Mkdir(file, 0o755); err != nil {
		t.Fatal(err)
	}
	if _, _, err := executeRoot(t, "setup", "--yes"); err == nil {
		t.Error("setup said nothing of the folders it could not save")
	}
	if got := daemonArgsIn(t); got != "--share "+code {
		t.Errorf("the service runs with %q", got)
	}
}

// A machine that shares every agent can have a folder shared by hand as well, which changes nothing
// while it does. Setup goes through, and leaves both as they are.
func TestSetupOnAMachineThatSharesEveryAgentKeepsAFolderSharedByHand(t *testing.T) {
	f := newFakeMachine(t, "darwin")
	code := f.path("code")
	os.MkdirAll(code, 0o755)
	server, token := orgToJoin(t)
	if _, _, err := executeRoot(t, "setup", "--server", server, "--name", "laptop", "--invite", token, "--share-all", "--yes"); err != nil {
		t.Fatal(err)
	}
	if _, _, err := executeRoot(t, "share", code); err != nil {
		t.Fatal(err)
	}
	before := f.commands()
	if out, _, err := executeRoot(t, "setup", "--yes"); err != nil {
		t.Fatalf("setup: %v\n%s", err, out)
	}
	if got, folders := daemonArgsIn(t), foldersIn(t, f); got != "--share-all" || !slices.Equal(folders, []string{code}) || f.commands() != before {
		t.Errorf("the service runs with %q and the file holds %v; ran:\n%s", got, folders, strings.TrimPrefix(f.commands(), before))
	}
}

// A folder shared on a machine with no daemon installed yet is still shared once setup installs one.
func TestSetupThatInstallsTheDaemonKeepsAFolderSharedBeforeIt(t *testing.T) {
	f := newFakeMachine(t, "darwin")
	code := f.path("code")
	os.MkdirAll(code, 0o755)
	server, token := orgToJoin(t)
	if _, _, err := executeRoot(t, "setup", "--server", server, "--name", "laptop", "--invite", token, "--no-daemon", "--yes"); err != nil {
		t.Fatal(err)
	}
	if _, _, err := executeRoot(t, "share", code); err != nil {
		t.Fatal(err)
	}
	if out, _, err := executeRoot(t, "setup", "--yes"); err != nil {
		t.Fatalf("setup: %v\n%s", err, out)
	}
	if got, folders := daemonArgsIn(t), foldersIn(t, f); got != "" || !slices.Equal(folders, []string{code}) {
		t.Errorf("the service runs with %q and the file holds %v", got, folders)
	}
}

// A shared folder that has since been deleted does not stop setup, which leaves it shared.
func TestSetupGoesThroughWhenASharedFolderIsGone(t *testing.T) {
	f := newFakeMachine(t, "darwin")
	code := f.path("code")
	os.MkdirAll(code, 0o755)
	server, token := orgToJoin(t)
	if _, _, err := executeRoot(t, "setup", "--server", server, "--name", "laptop", "--invite", token, "--yes"); err != nil {
		t.Fatal(err)
	}
	if _, _, err := executeRoot(t, "share", code); err != nil {
		t.Fatal(err)
	}
	os.RemoveAll(code)
	if out, _, err := executeRoot(t, "setup", "--yes"); err != nil {
		t.Fatalf("setup: %v\n%s", err, out)
	}
	if folders := foldersIn(t, f); !slices.Equal(folders, []string{code}) {
		t.Errorf("the file holds %v", folders)
	}
}

// The picker lists the shared folders above the agents. A folder added there shows its agents as shared
// at once, and saving shares it.
func TestSharePickerSharesAFolderAndShowsItsAgentsAsShared(t *testing.T) {
	f := newFakeMachine(t, "darwin")
	code := f.path("code")
	os.MkdirAll(filepath.Join(code, "app"), 0o755)
	inCode, taxes := f.agent(42, filepath.Join(code, "app")), f.agent(43, "/home/me/taxes")
	server, token := orgToJoin(t)
	if _, _, err := executeRoot(t, "setup", "--server", server, "--name", "laptop", "--invite", token, "--yes"); err != nil {
		t.Fatal(err)
	}
	_, screen, err := atTerminal(t, []press{
		{"Which Agents Can acme Reach?", up + enter}, // from the first agent up to "Add a folder…"
		{"Add a Folder", code + enter},
		{"its folder is shared", enter},
	}, "share")
	if err != nil {
		t.Fatalf("share: %v\n%s", err, screen)
	}
	for _, want := range []string{"Folders", "+  Add a folder…", "Agents", "[✓] " + shortPath(code), "1 agent here now", "Save 1 Change →", "Shared " + shortPath(code) + " with acme"} {
		if !strings.Contains(screen, want) {
			t.Errorf("the screen lacks %q:\n%s", want, screen)
		}
	}
	if folders := foldersIn(t, f); !slices.Equal(folders, []string{code}) {
		t.Fatalf("the file holds %v", folders)
	}
	if out, _, _ := executeRoot(t, "list", "--local"); !rowHas(out, inCode, "folder") || !rowHas(out, taxes, "-") {
		t.Fatalf("after the picker:\n%s", out)
	}
	// Unchecking the folder there takes it off, and its agent is its own line again.
	_, screen, err = atTerminal(t, []press{{"Which Agents Can acme Reach?", up + up + tab + enter}}, "share")
	if err != nil {
		t.Fatalf("share: %v\n%s", err, screen)
	}
	if !strings.Contains(screen, "Took "+shortPath(code)+" off acme's network") || len(foldersIn(t, f)) != 0 {
		t.Errorf("unchecking the folder did not take it off: %v\n%s", foldersIn(t, f), screen)
	}
}
