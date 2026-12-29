package orgserver

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"contextdrop.dev/context-drop/client/local"
	"contextdrop.dev/context-drop/core/hireapi"
	"contextdrop.dev/context-drop/core/pool"
	"contextdrop.dev/context-drop/core/requiretest"
)

type accessFixture struct {
	lab
	hire    hireapi.Status
	machine *startingMachine
	creator pool.Client
	folder  string
}

func newAccessFixture(t *testing.T) accessFixture {
	t.Helper()
	l := newLab(t, newAgents(t, ""))
	folder, err := filepath.EvalSymlinks(t.TempDir())
	requiretest.NoError(t, err)
	m := &startingMachine{fakeMachine: &fakeMachine{name: "fixture-desk", agents: []pool.Agent{
		agent("fixture-desk", "cc-00000001", folder, pool.RoleMain, "", time.Now().UTC().Format(time.RFC3339Nano)),
	}}}
	member, err := pool.Join(t.Context(), nil, l.srv.URL, l.invite(l.bob), m.name)
	requiretest.NoError(t, err)
	ctx, cancel := context.WithCancel(context.Background())
	l.cancel = append(l.cancel, cancel)
	go (local.Daemon{Membership: member, ScanEvery: 20 * time.Millisecond, Local: local.Shared{Local: m, Machine: m.name, All: true, Accept: pool.AcceptOrg}}).Run(ctx)
	creator := l.add(l.invite(l.ada), &fakeMachine{name: "fixture-laptop"}, pool.AcceptOrg)
	var st hireapi.Status
	requiretest.Equal(t, l.ada.call("POST", "agents?org=lab", true, hireapi.Settings{Name: "scout", Key: "sk-ant-right"}, &st), 201)
	waitFor(t, "fixture hire and machine", func() bool {
		a := l.server.agents("lab")
		return slices.ContainsFunc(a, func(a pool.Agent) bool { return a.ID == st.Agent }) && slices.ContainsFunc(a, func(a pool.Agent) bool { return a.Machine == m.name })
	})
	return accessFixture{l, st, m, creator.Client, folder}
}

type accessRequestSnapshot struct {
	ID         string          `json:"id"`
	HireID     string          `json:"hire_id"`
	Machine    string          `json:"machine"`
	Status     string          `json:"status"`
	Scope      json.RawMessage `json:"scope"`
	URL        string          `json:"url"`
	CanConfirm bool            `json:"can_confirm"`
}

type accessRowSnapshot struct {
	ID           string                  `json:"id"`
	Name         string                  `json:"name"`
	OwnerName    string                  `json:"owner_name"`
	CanManage    bool                    `json:"can_manage"`
	CanRequest   bool                    `json:"can_request"`
	CanRevoke    bool                    `json:"can_revoke"`
	LegacyGiven  bool                    `json:"legacy_given"`
	LegacyTarget string                  `json:"legacy_target"`
	Revoked      bool                    `json:"revoked"`
	Grant        json.RawMessage         `json:"grant"`
	Pending      []accessRequestSnapshot `json:"pending"`
}

const accessCollection = "agents/scout/machine-access"

func (f accessFixture) machineRow(b *browser) accessRowSnapshot {
	f.t.Helper()
	var out struct {
		Machines []accessRowSnapshot `json:"machines"`
	}
	if status := b.call("GET", accessCollection+"?org=lab", true, nil, &out); status != 200 {
		f.t.Fatal(status)
	}
	for _, row := range out.Machines {
		if row.Name == f.machine.name {
			return row
		}
	}
	f.t.Fatalf("missing %s: %+v", f.machine.name, out)
	return accessRowSnapshot{}
}

func (f accessFixture) stage(b *browser, want int, scope any) accessRequestSnapshot {
	f.t.Helper()
	var out accessRequestSnapshot
	row := f.machineRow(b)
	if status := b.call("POST", accessCollection+"?org=lab&agent="+f.hire.Agent, true, map[string]any{"machine": row.ID, "scope": scope}, &out); status != want {
		f.t.Fatalf("stage: got %d, want %d", status, want)
	}
	return out
}

func (f accessFixture) decide(b *browser, id string, approve bool) (int, accessRequestSnapshot) {
	f.t.Helper()
	var out accessRequestSnapshot
	status := b.call("POST", "agent-machine-access/"+id+"/confirm?org=lab", true, map[string]bool{"approve": approve}, &out)
	return status, out
}

func (f accessFixture) chat(b *browser, text, tool string, count int) string {
	f.t.Helper()
	if status := b.call("POST", "agents/scout/messages?org=lab", true, map[string]string{"text": text}, nil); status != http.StatusAccepted {
		f.t.Fatal(status)
	}
	staff := &staffed{org: f.org, c: f.creator}
	return toolSaid(f.t, staff, f.hire.Agent, tool, count)
}

var machineRequestLink = regexp.MustCompile(`[?&]machine_access_request=([A-Za-z0-9_-]+)`)

func TestHireMachineAccessChatApprovalAndRevocation(t *testing.T) {
	f := newAccessFixture(t)
	scope := fmt.Sprintf(`{"read":true,"start":true,"folders":[%q]}`, f.folder)
	command := `call request_machine_access {"machine":"fixture-desk","scope":` + scope + `}`
	start := `call start_agent {"machine":"fixture-desk","harness":"claude","name":"Fixture Review","prompt":"Read the synthetic fixture"}`
	if got := f.chat(f.ada, `call request_machine_access {}`, "request_machine_access", 1); !strings.Contains(got, "which joined machine") || machineRequestLink.MatchString(got) {
		t.Fatal(got)
	}
	requiretest.Contains(t, f.chat(f.bob, command, "request_machine_access", 2), "only an owner of the org can request access")
	got := f.chat(f.ada, command, "request_machine_access", 3)
	match := machineRequestLink.FindStringSubmatch(got)
	if len(match) != 2 || !strings.Contains(got, "Nothing has changed yet") {
		t.Fatal(got)
	}
	row := f.machineRow(f.bob)
	if row.CanRequest || !row.CanManage || !row.CanRevoke || row.LegacyGiven || string(row.Grant) != "null" || len(row.Pending) != 1 || row.Pending[0].ID != match[1] || !row.Pending[0].CanConfirm {
		t.Fatalf("owner's row: %+v", row)
	}
	if got := f.chat(f.bob, start, "start_agent", 1); !strings.Contains(got, "was not given machine") || f.machine.starts() != 0 {
		t.Fatal(got)
	}
	if status, _ := f.decide(f.ada, match[1], true); status != 403 {
		t.Fatal(status)
	}
	if status, confirmed := f.decide(f.bob, match[1], true); status != 200 || confirmed.Status != "approved" || confirmed.HireID != f.hire.Agent {
		t.Fatalf("confirm=%d %+v", status, confirmed)
	}
	if status, _ := f.decide(f.bob, match[1], true); status != 410 {
		t.Fatal(status)
	}
	requiretest.Contains(t, f.chat(f.bob, `call members {"machine":"fixture-desk"}`, "members", 1), "fixture-desk/cc-00000001")
	if got := f.chat(f.bob, start, "start_agent", 2); !strings.Contains(got, "Started fixture-desk/cc-0000000a") || !strings.Contains(got, "Ask the machine owner to stop") || strings.Contains(got, "stop_agent") || f.machine.starts() != 1 {
		t.Fatal(got)
	}
	if got := f.chat(f.bob, strings.TrimSuffix(start, "}")+`,"cwd":"/"}`, "start_agent", 3); !strings.Contains(got, "outside the approved hire scope") || f.machine.starts() != 1 {
		t.Fatal(got)
	}
	requiretest.Equal(t, f.bob.call("DELETE", accessCollection+"/"+row.ID+"?org=lab", true, nil, nil), 204)
	if got := f.chat(f.bob, start, "start_agent", 4); !strings.Contains(got, "does not have approved start access") || f.machine.starts() != 1 {
		t.Fatal(got)
	}
	if got := f.chat(f.bob, `call members {"machine":"fixture-desk"}`, "members", 2); strings.Contains(got, "fixture-desk/cc-00000001") {
		t.Fatal(got)
	}
	if row := f.machineRow(f.bob); !row.Revoked || len(row.Pending) != 0 {
		t.Fatalf("revoked row: %+v", row)
	}
}

func TestHireMachineAccessRequestsAreBoundToCurrentPeopleAndInstances(t *testing.T) {
	f := newAccessFixture(t)
	read := map[string]bool{"read": true}
	_ = f.stage(f.bob, 403, read)
	requiretest.Equal(t, f.ada.call("POST", accessCollection+"?org=lab&agent=old", true, nil, nil), 409)
	first := f.stage(f.ada, 201, read)
	same := f.stage(f.ada, 201, read)
	requiretest.Equal(t, same.ID, first.ID)
	newer := f.stage(f.ada, 201, map[string]bool{"start": true, "all_folders": true})
	if status, _ := f.decide(f.bob, first.ID, true); status != 404 {
		t.Fatal(status)
	}
	if status, out := f.decide(f.bob, newer.ID, false); status != 200 || out.Status != "denied" {
		t.Fatalf("deny=%d %+v", status, out)
	}
	if status, _ := f.decide(f.bob, newer.ID, true); status != 410 {
		t.Fatal(status)
	}
	expired := f.stage(f.ada, 201, read)
	changeAgentsState(t, f.lab, func(st map[string]any) {
		p := st["agents"].(map[string]any)["scout"].(map[string]any)["machine_access"].(map[string]any)[f.machine.name].(map[string]any)
		p["request"].(map[string]any)["expires_at"] = time.Now().Add(-time.Minute).UTC()
	})
	if status, _ := f.decide(f.bob, expired.ID, true); status != 410 {
		t.Fatal(status)
	}
	pending := f.stage(f.ada, 201, read)
	if _, err := f.server.store.db.Exec(`UPDATE org_members SET added_at=? WHERE org='lab' AND role=?`, now(), roleOwner); err != nil {
		t.Fatal(err)
	}
	if status, _ := f.decide(f.bob, pending.ID, true); status != 410 {
		t.Fatal(status)
	}
	pending = f.stage(f.ada, 201, read)
	if _, err := f.server.store.db.Exec(`UPDATE machines SET joined_at=? WHERE org='lab' AND name=?`, now(), f.machine.name); err != nil {
		t.Fatal(err)
	}
	if status, _ := f.decide(f.bob, pending.ID, true); status != 404 {
		t.Fatal(status)
	}
	fresh := f.stage(f.ada, 201, read)
	requiretest.Equal(t, f.ada.call("DELETE", accessCollection+"/"+fresh.Machine+"?org=lab", true, nil, nil), 204)
	if status, _ := f.decide(f.bob, fresh.ID, true); status != 404 {
		t.Fatal(status)
	}
}

func TestHireSingleMachineAccessPathCoversUnjoinedAndFutureLegacyGrants(t *testing.T) {
	f := newAccessFixture(t)
	allRows := func(b *browser) []accessRowSnapshot {
		t.Helper()
		var out struct {
			Machines []accessRowSnapshot `json:"machines"`
		}
		requiretest.Equal(t, b.call("GET", accessCollection+"?org=lab", true, nil, &out), 200)
		return out.Machines
	}
	rowByID := func(rows []accessRowSnapshot, id string) (accessRowSnapshot, bool) {
		for _, r := range rows {
			if r.ID == id {
				return r, true
			}
		}
		return accessRowSnapshot{}, false
	}
	rowByName := func(rows []accessRowSnapshot, name string) (accessRowSnapshot, bool) {
		for _, r := range rows {
			if r.Name == name {
				return r, true
			}
		}
		return accessRowSnapshot{}, false
	}

	// Give scout wildcard legacy access ("*") to simulate a pre-existing hire.
	changeAgentsState(t, f.lab, func(st map[string]any) {
		st["agents"].(map[string]any)["scout"].(map[string]any)["machines"] = []string{hireapi.All}
	})

	// Org owner sees both joined machines plus the wildcard future-machines row; non-owner sees only their machine.
	adaRows := allRows(f.ada)
	futureRow, ok := rowByID(adaRows, "legacy:all")
	requiretest.That(t, ok && futureRow.LegacyGiven && futureRow.LegacyTarget == "future" && futureRow.CanRevoke && !futureRow.CanRequest, "future row: %+v", adaRows)
	deskRow, ok := rowByName(adaRows, f.machine.name)
	requiretest.That(t, ok && deskRow.LegacyGiven, "desk row: %+v", deskRow)
	laptopRow, ok := rowByName(adaRows, "fixture-laptop")
	requiretest.That(t, ok && laptopRow.LegacyGiven, "laptop row: %+v", laptopRow)

	bobRows := allRows(f.bob)
	_, bobSeesFuture := rowByID(bobRows, "legacy:all")
	requiretest.That(t, !bobSeesFuture && len(bobRows) == 1 && bobRows[0].Name == f.machine.name, "bob rows: %+v", bobRows)
	requiretest.Equal(t, f.bob.call("DELETE", accessCollection+"/legacy%3Aall?org=lab&agent="+f.hire.Agent, true, nil, nil), 403)

	// Revoke fixture-laptop first, then revoke legacy:all: fixture-desk must keep its existing access (no silent drop).
	requiretest.Equal(t, f.ada.call("DELETE", accessCollection+"/"+laptopRow.ID+"?org=lab&agent="+f.hire.Agent, true, nil, nil), 204)
	requiretest.Equal(t, f.ada.call("DELETE", accessCollection+"/legacy%3Aall?org=lab&agent="+f.hire.Agent, true, nil, nil), 204)

	adaRows = allRows(f.ada)
	_, stillHasFuture := rowByID(adaRows, "legacy:all")
	requiretest.That(t, !stillHasFuture, "legacy:all still listed after revoke: %+v", adaRows)
	deskRow, _ = rowByName(adaRows, f.machine.name)
	laptopRow, _ = rowByName(adaRows, "fixture-laptop")
	requiretest.That(t, deskRow.LegacyGiven && !deskRow.Revoked, "fixture-desk silently lost access: %+v", deskRow)
	requiretest.That(t, !laptopRow.LegacyGiven && laptopRow.Revoked, "fixture-laptop did not stay revoked: %+v", laptopRow)
	requiretest.Contains(t, f.chat(f.bob, `call members {"machine":"fixture-desk"}`, "members", 1), "fixture-desk/cc-00000001")

	// A brand-new machine joining after legacy:all is revoked gets no access.
	_ = f.add(f.invite(f.ada), &fakeMachine{name: "fixture-new", agents: []pool.Agent{
		agent("fixture-new", "cc-00000002", f.folder, pool.RoleMain, "", time.Now().UTC().Format(time.RFC3339Nano)),
	}}, pool.AcceptOrg)
	waitFor(t, "fixture-new joined", func() bool {
		_, found := rowByName(allRows(f.ada), "fixture-new")
		return found
	})
	newRow, _ := rowByName(allRows(f.ada), "fixture-new")
	requiretest.That(t, !newRow.LegacyGiven && string(newRow.Grant) == "null", "fixture-new got unexpected access: %+v", newRow)
	if got := f.chat(f.ada, `call members {"machine":"fixture-new"}`, "members", 2); strings.Contains(got, "fixture-new/cc-00000002") {
		t.Fatalf("fixture-new agents leaked after legacy:all revoke: %s", got)
	}

	// Unjoined named legacy machines remain visible and revokable through the same endpoint,
	// even if "*" is also stored alongside them.
	changeAgentsState(t, f.lab, func(st map[string]any) {
		st["agents"].(map[string]any)["scout"].(map[string]any)["machines"] = []string{hireapi.All, f.machine.name, "offline-workstation"}
	})
	adaRows = allRows(f.ada)
	unjoinedRow, ok := rowByID(adaRows, "legacy:machine:offline-workstation")
	requiretest.That(t, ok && unjoinedRow.Name == "offline-workstation" && unjoinedRow.LegacyGiven && unjoinedRow.LegacyTarget == "unjoined" && unjoinedRow.CanRevoke && !unjoinedRow.CanRequest, "unjoined row: %+v", adaRows)
	requiretest.Equal(t, f.bob.call("DELETE", accessCollection+"/legacy%3Amachine%3Aoffline-workstation?org=lab&agent="+f.hire.Agent, true, nil, nil), 403)
	requiretest.Equal(t, f.ada.call("DELETE", accessCollection+"/legacy%3Amachine%3Aoffline-workstation?org=lab&agent="+f.hire.Agent, true, nil, nil), 204)

	adaRows = allRows(f.ada)
	_, stillHasUnjoined := rowByID(adaRows, "legacy:machine:offline-workstation")
	requiretest.That(t, !stillHasUnjoined, "offline-workstation still listed: %+v", adaRows)
	deskRow, _ = rowByName(adaRows, f.machine.name)
	requiretest.That(t, deskRow.LegacyGiven, "fixture-desk affected by unjoined revoke: %+v", deskRow)

	// Joining offline-workstation later does not grant access, even while "*" remains active.
	_ = f.add(f.invite(f.ada), &fakeMachine{name: "offline-workstation"}, pool.AcceptOrg)
	waitFor(t, "offline-workstation joined", func() bool {
		_, found := rowByName(allRows(f.ada), "offline-workstation")
		return found
	})
	rejoined, _ := rowByName(allRows(f.ada), "offline-workstation")
	requiretest.That(t, !rejoined.LegacyGiven && rejoined.Revoked && string(rejoined.Grant) == "null", "rejoined machine got legacy access: %+v", rejoined)
}
