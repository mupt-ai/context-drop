package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"contextdrop.dev/context-drop/api/orgserver"
	"contextdrop.dev/context-drop/internal/agents"
	"contextdrop.dev/context-drop/internal/pool"
)

// listedProvider is a harness whose sessions are given outright.
type listedProvider struct{ sessions []agents.Session }

func (listedProvider) Kind() string { return agents.Pi }
func (p listedProvider) Discover(context.Context, *agents.Env) ([]agents.Session, error) {
	return p.sessions, nil
}
func (listedProvider) Transcript(context.Context, *agents.Env, agents.Session) ([]agents.Message, error) {
	return nil, nil
}
func (listedProvider) Send(context.Context, *agents.Env, agents.Session, string, agents.SendOptions) (agents.Delivery, error) {
	return agents.Delivery{}, nil
}

// withSessions makes these the live sessions on a machine in no org.
func withSessions(t *testing.T, sessions ...agents.Session) {
	t.Helper()
	oldEnv, oldProviders := newEnv, allProviders
	t.Cleanup(func() { newEnv, allProviders = oldEnv, oldProviders })
	home := t.TempDir()
	allProviders = func() []agents.Provider { return []agents.Provider{listedProvider{sessions}} }
	newEnv = func() (*agents.Env, error) {
		return &agents.Env{
			Home:      home,
			Run:       func(context.Context, []byte, string, ...string) ([]byte, error) { return nil, os.ErrNotExist },
			Processes: func(context.Context) (map[int]agents.Process, error) { return nil, nil },
			OpenFiles: func(context.Context, []string) (map[string][]int, error) { return nil, nil },
			Cwds:      func(context.Context, []int) (map[int]string, error) { return nil, nil },
			Getenv:    func(string) string { return "" },
		}, nil
	}
}

// listedIDs is the IDs of a list's rows, in order.
func listedIDs(table string) []string {
	var ids []string
	for _, row := range strings.Split(strings.TrimSpace(table), "\n")[1:] {
		fields := strings.Fields(strings.TrimPrefix(row, "└ "))
		ids = append(ids, fields[0])
	}
	return ids
}

func TestListShowsBusyAgentsBlockedFirstAndIdleOnesWithAll(t *testing.T) {
	session := func(id, status, name, parent string) agents.Session {
		return agents.Session{ID: id, Agent: agents.Pi, NativeID: id, Status: status, Name: name, Cwd: "/work/" + name,
			ParentID: parent, ParentNativeID: parent, Subagent: parent != ""}
	}
	home, _ := userHome()
	blocked := session("pi-blocked", agents.StatusBlocked, "deploy", "")
	blocked.Cwd = home + "/code/deploy"
	// Idle, but active within the hour; the other idle sessions have no activity time at all.
	recent := session("pi-recent", agents.StatusIdle, "lint", "")
	recent.UpdatedAt = time.Now().Add(-20 * time.Minute)
	stale := session("pi-stale", agents.StatusIdle, "old spike", "")
	stale.UpdatedAt = time.Now().Add(-2 * time.Hour)
	withSessions(t, recent, stale,
		session("pi-working", agents.StatusWorking, "api", ""),
		session("pi-idlesub", agents.StatusIdle, "api tests", "pi-working"),
		session("pi-idle", agents.StatusIdle, "docs", ""),
		session("pi-quiet", agents.StatusIdle, "billing", ""),
		session("pi-busysub", agents.StatusWorking, "billing export", "pi-quiet"),
		blocked,
	)

	// Busy agents and the idle ones active within the hour, blocked first, then working, then those, each
	// in discovery's order (by native ID); an idle main stays above its busy subagent, and an idle
	// subagent goes.
	out, said, err := executeRoot(t, "list")
	if got, want := strings.Join(listedIDs(out), " "), "pi-blocked pi-quiet pi-busysub pi-working pi-recent"; err != nil || got != want {
		t.Fatalf("list = %q, want %q (%v)\n%s", got, want, err, out)
	}
	if !strings.Contains(said, "3 more are idle; --all lists them.") {
		t.Errorf("list did not say what it left out: %q", said)
	}

	out, _, err = executeRoot(t, "list", "--all")
	if got, want := strings.Join(listedIDs(out), " "), "pi-blocked pi-quiet pi-busysub pi-working pi-idlesub pi-recent pi-idle pi-stale"; err != nil || got != want {
		t.Fatalf("list --all = %q, want %q (%v)\n%s", got, want, err, out)
	}

	// --json leaves out the same agents, and says so where a reader of the JSON does not look.
	if _, said, err := executeRoot(t, "list", "--json"); err != nil || !strings.Contains(said, "3 more are idle") {
		t.Errorf("list --json did not say what it left out: %q (%v)", said, err)
	}

	// A search keeps the agents with every word in their name, directory, or ID, and ~ is the home
	// directory as CWD prints it.
	for search, want := range map[string]string{"BILLING export": "pi-busysub", "~/code": "pi-blocked"} {
		out, _, err = executeRoot(t, "list", "-a", search)
		if got := strings.Join(listedIDs(out), " "); err != nil || got != want {
			t.Fatalf("list -a %s = %q, want %q (%v)\n%s", search, got, want, err, out)
		}
	}

	// A main session that is idle still shows while a subagent of it is busy, whether or not the
	// subagent is listed.
	for _, args := range [][]string{{"--top-level"}, {"--top-level", "billing"}} {
		out, _, err = executeRoot(t, append([]string{"list"}, args...)...)
		if got, want := strings.Join(listedIDs(out), " "), map[int]string{1: "pi-blocked pi-quiet pi-working pi-recent", 2: "pi-quiet"}[len(args)]; err != nil || got != want {
			t.Fatalf("list %v = %q, want %q (%v)\n%s", args, got, want, err, out)
		}
	}
}

func TestListPastTheCapAsksForASearch(t *testing.T) {
	var sessions []agents.Session
	for i := range pool.ListCap + 1 {
		sessions = append(sessions, agents.Session{ID: fmt.Sprintf("pi-%04d", i), Agent: agents.Pi, NativeID: fmt.Sprint(i),
			Status: agents.StatusWorking, Name: fmt.Sprintf("task %d", i)})
	}
	withSessions(t, sessions...)

	if out, _, err := executeRoot(t, "list", "--json"); err == nil || !strings.Contains(err.Error(), "cdrop list WORDS") {
		t.Fatalf("list of %d agents: %v\n%.200s", len(sessions), err, out)
	}
	if out, _, err := executeRoot(t, "list", "pi-0042"); err != nil || strings.Join(listedIDs(out), " ") != "pi-0042" {
		t.Fatalf("list pi-0042: %v\n%s", err, out)
	}
}

// joinedWithDevbox joins this machine to an org whose other machine, devbox, runs these agents. With
// old, the org's server is one from before it picked the agents `list` shows.
func joinedWithDevbox(t *testing.T, old bool, devbox ...pool.Agent) *orgserver.Store {
	t.Helper()
	newFakeMachine(t, "darwin")
	store, err := orgserver.OpenStore(filepath.Join(t.TempDir(), "orgs.json"))
	if err != nil {
		t.Fatal(err)
	}
	token, err := store.CreateOrg("acme")
	if err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	orgserver.New(store, "", nil).Register(mux)
	var handler http.Handler = mux
	if old {
		handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if strings.HasSuffix(r.URL.Path, "/list/view") {
				http.NotFound(w, r)
				return
			}
			mux.ServeHTTP(w, r)
		})
	}
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)
	if out, _, err := executeRoot(t, "setup", "--server", srv.URL, "--name", "laptop", "--invite", token, "--yes"); err != nil {
		t.Fatalf("setup: %v\n%s", err, out)
	}
	devbox = slices.Clone(devbox)
	for i := range devbox {
		devbox[i].Machine, devbox[i].Kind = "devbox", agents.Pi
		devbox[i].ID = "devbox/" + devbox[i].ID
		if devbox[i].Root != "" {
			devbox[i].Root = "devbox/" + devbox[i].Root
			devbox[i].Role = pool.RoleSubagent
		} else {
			devbox[i].Role = pool.RoleMain
		}
	}
	if err := store.Beat("server", ""); err != nil {
		t.Fatal(err)
	}
	if err := store.Connected("acme", "devbox", "server", "conn"); err != nil {
		t.Fatal(err)
	}
	if err := store.Report("acme", "devbox", "conn", devbox); err != nil {
		t.Fatal(err)
	}
	return store
}

func TestListInAnOrgShowsBusyAgentsWhateverTheServer(t *testing.T) {
	for _, old := range []bool{false, true} {
		t.Run(map[bool]string{false: "server picks", true: "old server"}[old], func(t *testing.T) {
			joinedWithDevbox(t, old,
				pool.Agent{ID: "pi-working", Status: agents.StatusWorking, Name: "api", LastActive: "2026-12-04T10:00:03Z"},
				pool.Agent{ID: "pi-idlesub", Status: agents.StatusIdle, Name: "api tests", Root: "pi-working"},
				pool.Agent{ID: "pi-idle", Status: agents.StatusIdle, Name: "docs", LastActive: "2026-12-04T10:00:02Z"},
				pool.Agent{ID: "pi-blocked", Status: agents.StatusBlocked, Name: "deploy", LastActive: "2026-12-04T10:00:01Z"},
				pool.Agent{ID: "pi-recent", Status: agents.StatusIdle, Name: "lint", LastActive: time.Now().Add(-20 * time.Minute).UTC().Format(time.RFC3339Nano)},
			)
			out, said, err := executeRoot(t, "list")
			if got, want := strings.Join(listedIDs(out), " "), "devbox/pi-blocked devbox/pi-working devbox/pi-recent"; err != nil || got != want {
				t.Fatalf("list = %q, want %q (%v)\n%s", got, want, err, out)
			}
			if !strings.Contains(said, "2 more are idle or offline; --all lists them.") {
				t.Errorf("list did not say what it left out: %q", said)
			}
			out, _, err = executeRoot(t, "list", "--all")
			if got, want := strings.Join(listedIDs(out), " "), "devbox/pi-blocked devbox/pi-working devbox/pi-idlesub devbox/pi-recent devbox/pi-idle"; err != nil || got != want {
				t.Fatalf("list --all = %q, want %q (%v)\n%s", got, want, err, out)
			}
			out, _, err = executeRoot(t, "list", "-a", "devbox", "DOCS")
			if got := strings.Join(listedIDs(out), " "); err != nil || got != "devbox/pi-idle" {
				t.Fatalf("list -a devbox docs = %q (%v)\n%s", got, err, out)
			}
		})
	}
}

func TestListOfALargeOrgAsksForASearchAndTheServerSendsNoAgents(t *testing.T) {
	var devbox []pool.Agent
	for i := range pool.ListCap + 1 {
		devbox = append(devbox, pool.Agent{ID: fmt.Sprintf("pi-%04d", i), Status: agents.StatusWorking, Name: fmt.Sprintf("task %d", i)})
	}
	for _, old := range []bool{false, true} {
		t.Run(map[bool]string{false: "server picks", true: "old server"}[old], func(t *testing.T) {
			joinedWithDevbox(t, old, devbox...)
			if out, _, err := executeRoot(t, "list", "--json"); err == nil || !strings.Contains(err.Error(), "1001 agents match") {
				t.Fatalf("list of %d agents: %v\n%.200s", len(devbox), err, out)
			}
			if out, _, err := executeRoot(t, "list", "pi-0042"); err != nil || strings.Join(listedIDs(out), " ") != "devbox/pi-0042" {
				t.Fatalf("list pi-0042: %v\n%s", err, out)
			}
			if old {
				return
			}
			// A server that picks sends none of them when there are too many.
			m, err := membership()
			if err != nil {
				t.Fatal(err)
			}
			page, err := (pool.Client{Membership: m}).ListView(context.Background(), pool.ListQuery{Limit: pool.ListCap})
			if err != nil || len(page.Agents) != 0 || page.Matched != pool.ListCap+1 {
				t.Fatalf("ListView = %d agents, %d matched (%v)", len(page.Agents), page.Matched, err)
			}
		})
	}
}

func TestListStartedByJSONAndTable(t *testing.T) {
	const main = "devbox/cc-00000001"
	const starter = "laptop/cc-00000006"
	store := joinedWithDevbox(t, false,
		pool.Agent{ID: "cc-00000001", Status: agents.StatusWorking},
		pool.Agent{ID: "cx-00000002", Root: "cc-00000001", Status: agents.StatusWorking},
		pool.Agent{ID: "cx-00000003", Status: agents.StatusIdle},
		pool.Agent{ID: "cx-00000004", Status: agents.StatusWorking},
	)
	for _, id := range []string{main, "devbox/cx-00000003"} {
		if err := store.RecordStarter("acme", id, orgserver.Started{From: starter}); err != nil {
			t.Fatal(err)
		}
	}
	out, said, err := executeRoot(t, "list", "--started-by", starter, "--json")
	var rows []map[string]any
	if err != nil || json.Unmarshal([]byte(out), &rows) != nil || len(rows) != 2 ||
		rows[0]["id"] != main || rows[0]["started_by"] != starter || rows[1]["id"] != "devbox/cx-00000002" || !strings.Contains(said, "1 more") {
		t.Fatalf("filtered JSON = %s, stderr %q (%v)", out, said, err)
	}
	if _, ok := rows[1]["started_by"]; ok {
		t.Fatal("subagent inherited its root's annotation")
	}
	out, _, err = executeRoot(t, "list", "--machine", "devbox", "--all")
	if err != nil || !strings.Contains(out, "STARTED BY") || strings.Count(out, starter) != 2 || !strings.Contains(out, "devbox/cx-00000004") {
		t.Fatalf("unfiltered table = %s (%v)", out, err)
	}
	out, _, err = executeRoot(t, "list", "--started-by", "no-such-machine", "--json")
	if err != nil || strings.TrimSpace(out) != "[]" {
		t.Fatalf("no matches = %s (%v)", out, err)
	}

	m, err := membership()
	if err != nil {
		t.Fatal(err)
	}
	q := pool.ListQuery{StartedBy: starter, Limit: 1, Here: []pool.Agent{
		{ID: "laptop/cx-00000005", Machine: "laptop", Role: pool.RoleSubagent, Root: starter},
	}}
	client := pool.Client{Membership: m}
	page, err := client.ListView(t.Context(), q)
	if err != nil || page.Matched != 2 || len(page.Agents) != 0 || page.Hidden != 1 {
		t.Fatalf("filtered page cap or here-only root: %+v (%v)", page, err)
	}
	// Replacing the org's offline copy with local presence keeps server-owned provenance.
	local := pool.Agent{ID: "laptop/cc-00000007", Machine: "laptop", Role: pool.RoleMain, Status: pool.StatusOffline}
	if err := store.Connected("acme", "laptop", "server", "conn"); err != nil {
		t.Fatal(err)
	}
	if err := store.Report("acme", "laptop", "conn", []pool.Agent{local}); err != nil {
		t.Fatal(err)
	}
	if err := store.RecordStarter("acme", local.ID, orgserver.Started{From: starter}); err != nil {
		t.Fatal(err)
	}
	local.Status = agents.StatusWorking
	q.Selector, q.Here = pool.Selector{Machine: "laptop"}, []pool.Agent{local}
	page, err = client.ListView(t.Context(), q)
	if err != nil || len(page.Agents) != 1 || !page.Agents[0].HereOnly || page.Agents[0].StartedBy != starter {
		t.Fatalf("offline org session replaced by local: %+v (%v)", page, err)
	}
}

func TestListStartedByRequiresOrgSupport(t *testing.T) {
	original := membership
	t.Cleanup(func() { membership = original })
	membership = func() (pool.Membership, error) { return pool.Membership{}, pool.ErrNotJoined }
	for _, args := range [][]string{{"--started-by", "laptop"}, {"--started-by", "laptop", "--local"}, {"--started-by", "me"}, {"--started-by="}} {
		if _, _, err := executeRoot(t, append([]string{"list"}, args...)...); err == nil || !strings.Contains(err.Error(), "--started-by") {
			t.Fatalf("list %v: %v", args, err)
		}
	}
	for _, status := range []int{http.StatusNotFound, http.StatusOK} {
		t.Run(fmt.Sprint(status), func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if !strings.HasSuffix(r.URL.Path, "/list/view") {
					t.Errorf("unexpected fallback: %s", r.URL.Path)
				}
				w.WriteHeader(status)
				fmt.Fprint(w, `{"agents":[{"id":"devbox/cc-00000001"}],"matched":1}`)
			}))
			defer srv.Close()
			membership = func() (pool.Membership, error) {
				return pool.Membership{Org: "acme", Server: srv.URL, Machine: "laptop"}, nil
			}
			out, _, err := executeRoot(t, "list", "--machine", "devbox", "--started-by", "laptop", "--json")
			if err == nil || !strings.Contains(err.Error(), "update the org server") || strings.Contains(out, "cc-00000001") {
				t.Fatalf("unsupported server: %q (%v)", out, err)
			}
		})
	}
}
