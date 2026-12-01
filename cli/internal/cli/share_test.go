package cli

import (
	"context"
	"encoding/json"
	"errors"
	"io"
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
