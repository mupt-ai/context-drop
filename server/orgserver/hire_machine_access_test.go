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
	"contextdrop.dev/context-drop/server/corehost"
	"contextdrop.dev/context-drop/server/orgserver/workertest"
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
	go (local.Daemon{Membership: member, ScanEvery: 20 * time.Millisecond, Local: local.Shared{Local: accessMachine{m}, Machine: m.name, All: true, Accept: pool.AcceptOrg}}).Run(ctx)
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
	requiretest.Contains(t, f.chat(f.bob, strings.Replace(command, "fixture-desk", "fixture-laptop", 1), "request_machine_access", 2), "only the machine owner or an org owner can request access")
	own := f.chat(f.bob, command, "request_machine_access", 3)
	requiretest.That(t, machineRequestLink.MatchString(own) && string(f.machineRow(f.bob).Grant) == "null", "expected pending self-request: %s", own)
	got := f.chat(f.ada, command, "request_machine_access", 4)
	match := machineRequestLink.FindStringSubmatch(got)
	if len(match) != 2 || !strings.Contains(got, "Nothing has changed yet") {
		t.Fatal(got)
	}
	row := f.machineRow(f.bob)
	if !row.CanRequest || !row.CanManage || !row.CanRevoke || row.LegacyGiven || string(row.Grant) != "null" || len(row.Pending) != 1 || row.Pending[0].ID != match[1] || !row.Pending[0].CanConfirm {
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
	// Bob can request only his own desk. An org owner can still request it on his behalf.
	own := f.stage(f.bob, 201, read)
	requiretest.Equal(t, string(f.machineRow(f.bob).Grant), "null")
	requiretest.Equal(t, f.ada.call("POST", accessCollection+"?org=lab&agent=old", true, nil, nil), 409)
	first := f.stage(f.ada, 201, read)
	status, _ := f.decide(f.bob, own.ID, true)
	requiretest.Equal(t, status, 404)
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

func TestHireMachineAccessMidTurnGrantRaceAndRevocation(t *testing.T) {
	ext, w := steeringAgents(t)
	l := newLab(t, ext)
	folder, err := filepath.EvalSymlinks(t.TempDir())
	requiretest.NoError(t, err)

	desk := &startingMachine{fakeMachine: &fakeMachine{name: "fixture-desk", agents: []pool.Agent{
		agent("fixture-desk", "cc-00000001", folder, pool.RoleMain, "", time.Now().UTC().Format(time.RFC3339Nano)),
	}}}
	deskMember, err := pool.Join(t.Context(), nil, l.srv.URL, l.invite(l.bob), desk.name)
	requiretest.NoError(t, err)
	ctx, cancel := context.WithCancel(context.Background())
	l.cancel = append(l.cancel, cancel)
	go (local.Daemon{Membership: deskMember, ScanEvery: 20 * time.Millisecond, Local: local.Shared{Local: desk, Machine: desk.name, All: true, Accept: pool.AcceptOrg}}).Run(ctx)

	laptop := &fakeMachine{name: "fixture-laptop", agents: []pool.Agent{
		agent("fixture-laptop", "cc-00000002", folder, pool.RoleMain, "", time.Now().UTC().Format(time.RFC3339Nano)),
	}}
	l.add(l.invite(l.ada), laptop, pool.AcceptOrg)

	var st hireapi.Status
	requiretest.Equal(t, l.ada.call("POST", "agents?org=lab", true, hireapi.Settings{Name: "scout", Key: "sk-ant-right"}, &st), http.StatusCreated)
	// Give scout pre-existing legacy access to fixture-laptop (mirroring the production hire state).
	changeAgentsState(t, l, func(state map[string]any) {
		state["agents"].(map[string]any)["scout"].(map[string]any)["machines"] = []string{"fixture-laptop"}
	})
	waitFor(t, "hire and machines online", func() bool {
		a := l.server.agents("lab")
		return slices.ContainsFunc(a, func(a pool.Agent) bool { return a.ID == st.Agent }) &&
			slices.ContainsFunc(a, func(a pool.Agent) bool { return a.Machine == desk.name }) &&
			slices.ContainsFunc(a, func(a pool.Agent) bool { return a.Machine == laptop.name })
	})

	f := accessFixture{lab: l, hire: st, machine: desk, folder: folder}
	callTool := func(turn workertest.WorkerTurn, toolName string, args map[string]any) (int, string) {
		t.Helper()
		log := &workertest.Log{API: l.srv.URL, Org: "lab", Token: turn.Token}
		var out struct {
			Text string `json:"text"`
		}
		code, err := log.Call("tool", map[string]any{
			"tool": toolName, "args": args, "turn": turn.ID, "scope": turn.Scope,
		}, &out)
		if err != nil {
			return code, err.Error()
		}
		return code, out.Text
	}

	// Stage a machine access request for fixture-desk before starting a turn.
	req := f.stage(f.ada, http.StatusCreated, map[string]any{"read": true, "start": true, "folders": []string{folder}})

	// 1. Mid-turn additive grant: confirm fixture-desk while turn 1 is held in-flight.
	release1 := w.HoldTurns()
	defer release1()
	consoleSend(t, l.ada, "scout", "check status")
	waitFor(t, "turn 1 in-flight", func() bool { return len(w.Given()) == 1 })
	turn1 := w.Given()[0]

	status, confirmed := f.decide(f.bob, req.ID, true)
	requiretest.That(t, status == http.StatusOK && confirmed.Status == "approved", "confirm=%d %+v", status, confirmed)

	// In-flight journal open on the original scope succeeds (not 409 Conflict).
	log1 := &workertest.Log{API: l.srv.URL, Org: "lab", Token: turn1.Token}
	openCode, openErr := log1.Call("log/open", map[string]any{"seq": 0, "turn": turn1.ID, "scope": turn1.Scope}, nil)
	requiretest.That(t, openCode == http.StatusOK && openErr == nil, "in-flight log/open failed: %d %v", openCode, openErr)

	// In-flight tool calls keep pre-grant access to fixture-laptop, but do NOT gain newly granted fixture-desk.
	code, text := callTool(turn1, "members", map[string]any{"machine": "fixture-laptop"})
	requiretest.That(t, code == http.StatusOK && strings.Contains(text, "fixture-laptop/cc-00000002"), "pre-grant laptop tool failed: %d %s", code, text)
	code, text = callTool(turn1, "members", map[string]any{"machine": "fixture-desk"})
	requiretest.That(t, code == http.StatusOK && !strings.Contains(text, "fixture-desk/cc-00000001"), "in-flight turn leaked newly granted desk: %d %s", code, text)
	code, text = callTool(turn1, "start_agent", map[string]any{"machine": "fixture-desk", "harness": "claude", "name": "Too Early", "prompt": "hi"})
	requiretest.That(t, code == http.StatusUnprocessableEntity && strings.Contains(text, "does not have approved start access") && desk.starts() == 0,
		"in-flight turn started agent on newly granted desk: %d %s (starts=%d)", code, text, desk.starts())

	// Console live machines view still reflects the newly confirmed grant immediately.
	var liveMachines []corehost.AgentMachine
	requiretest.Equal(t, l.ada.call("GET", "agents/scout/machines?org=lab", true, nil, &liveMachines), http.StatusOK)
	requiretest.That(t, slices.ContainsFunc(liveMachines, func(m corehost.AgentMachine) bool { return m.Name == "fixture-desk" && m.Given }),
		"console machines missing live grant: %+v", liveMachines)

	// A follow-up message from the same user must NOT steer into the pre-grant turn; instead it runs in a new scope with desk access.
	consoleSend(t, l.ada, "scout", `call members {"machine":"fixture-desk"}`)
	tookNoSteer(t, w)
	// Releasing turn 1 has FakeWorker commit its journal entries on turn1.Scope; it must finish cleanly without parking.
	release1()

	waitFor(t, "both turns finish cleanly with zero parked inputs", func() bool {
		a := consoleAgents(t, l.ada)["scout"]
		return len(w.Given()) == 2 && a.Waiting == 0 && a.Parked == nil && a.Failed == ""
	})
	turn2 := w.Given()[1]
	requiretest.That(t, turn2.Scope != turn1.Scope, "post-grant turn reused pre-grant scope %q", turn1.Scope)
	requiretest.Contains(t, turn2.Text, "fixture-desk")
	// Verify the second turn ran with the expanded desk permission (tool result recorded in journal).
	var readOut struct {
		Entries []struct {
			Type, Name, Result string
		} `json:"entries"`
	}
	requiretest.Equal(t, l.ada.call("POST", "read?org=lab", true, map[string]any{"id": st.Agent, "last": 20, "activity": true}, &readOut), http.StatusOK)
	requiretest.That(t, slices.ContainsFunc(readOut.Entries, func(e struct{ Type, Name, Result string }) bool {
		return e.Type == "tool" && e.Name == "members" && strings.Contains(e.Result, "fixture-desk/cc-00000001")
	}), "post-grant turn did not gain desk access: %+v", readOut.Entries)

	// 2. Mid-turn revocation: revoking fixture-desk fences the active turn immediately (403 tool, 409 log commit),
	// parks the uncertain turn on retry, reports a superseded-scope notice, and keeps unaffected conversations running.
	release3 := w.HoldTurns()
	defer release3()
	consoleSend(t, l.ada, "scout", "check before revoke")
	waitFor(t, "turn 3 in-flight", func() bool { return len(w.Given()) == 3 })
	turn3 := w.Given()[2]

	row := f.machineRow(f.bob)
	requiretest.Equal(t, f.bob.call("DELETE", accessCollection+"/"+row.ID+"?org=lab", true, nil, nil), http.StatusNoContent)

	code, _ = callTool(turn3, "members", map[string]any{"machine": "fixture-desk"})
	requiretest.Equal(t, code, http.StatusForbidden)
	log3 := &workertest.Log{API: l.srv.URL, Org: "lab", Token: turn3.Token}
	commitCode, _ := log3.Call("log/commit", map[string]any{
		"turn": turn3.ID, "scope": turn3.Scope, "seq": 1, "id": "c-revoked", "data": `{"role":"assistant","text":"must not commit"}`,
	}, nil)
	requiretest.Equal(t, commitCode, http.StatusConflict)

	// Releasing turn 3 lets FakeWorker hit the real 409 conflict on its journal, retry, and park the uncertain turn.
	release3()
	waitFor(t, "revoked turn parked with superseded-scope status", func() bool {
		a := consoleAgents(t, l.ada)["scout"]
		return a.Parked != nil && a.Parked.Inputs == 1
	})

	scout := consoleAgents(t, l.ada)["scout"]
	requiretest.That(t, scout.Parked != nil && scout.Parked.Inputs == 1 && !scout.Parked.ActiveScope, "expected superseded-scope parked summary: %+v", scout.Parked)
	requiretest.Equal(t, scout.ModelError, "")
	requiretest.Contains(t, scout.Failed, "current conversations continue normally")
	requiretest.That(t, !strings.Contains(scout.Failed, "A conversation is paused"), "superseded parked input should not claim a conversation is paused: %q", scout.Failed)

	// Current conversations continue normally even while the earlier parked input stays visible.
	consoleSend(t, l.bob, "scout", "unaffected conversation check")
	waitFor(t, "unaffected conversation runs while earlier parked input stays visible", func() bool {
		return len(w.Given()) == 4 && consoleAgents(t, l.ada)["scout"].Waiting == 1
	})
	scout = consoleAgents(t, l.ada)["scout"]
	requiretest.That(t, scout.Parked != nil && scout.Parked.Inputs == 1 && !scout.Parked.ActiveScope, "parked input should remain visible until archived: %+v", scout.Parked)

	// Owner archives the parked input via the parked endpoint -> clears the notice cleanly.
	var parkedList struct {
		Agent  string `json:"agent"`
		Parked []struct {
			ID string `json:"id"`
		} `json:"parked"`
	}
	requiretest.Equal(t, l.ada.call("GET", "agents/scout/parked?org=lab", true, nil, &parkedList), http.StatusOK)
	requiretest.Equal(t, len(parkedList.Parked), 1)
	requiretest.Equal(t, archiveParked(l.ada, "agents/scout/parked?org=lab", parkedList.Agent, parkedList.Parked[0].ID, true), http.StatusNoContent)
	waitFor(t, "parked notice cleared after archive", func() bool {
		a := consoleAgents(t, l.ada)["scout"]
		return a.Waiting == 0 && a.Parked == nil && a.Failed == ""
	})
}

type accessMachine struct{ *startingMachine }

func (m accessMachine) Stop(_ context.Context, in pool.LocalStop) (pool.StopResult, error) {
	if in.HireScope == nil || !in.HireScope.StopOwn || in.Force || in.RemoveWorktree || in.ID != "cc-0000000a" {
		return pool.StopResult{}, fmt.Errorf("unexpected stop: %+v", in)
	}
	return pool.StopResult{Stopped: true}, nil
}

func TestHireMachineAccessStopOwn(t *testing.T) {
	f := newAccessFixture(t)
	f.stage(f.ada, 400, map[string]bool{"read": true, "stop_own": true})
	scope := map[string]bool{"start": true, "all_folders": true}
	original := f.stage(f.ada, 201, scope)
	requiretest.Equal(t, f.bob.call("POST", "agent-machine-access/"+original.ID+"/confirm?org=lab", true, map[string]bool{"approve": true}, nil), 200)
	start := `call start_agent {"machine":"fixture-desk","harness":"claude","name":"Fixture Review","prompt":"Read the synthetic fixture"}`
	requiretest.Contains(t, f.chat(f.bob, start, "start_agent", 1), "Started fixture-desk/cc-0000000a")
	c := Caller{Org: "lab"}
	c.Name, c.ReplyTo, c.Starts = "scout", f.hire.Agent, true
	const own = `{"id":"fixture-desk/cc-0000000a"}`
	denied := func(args string) {
		t.Helper()
		if _, err := f.server.toolStopAgent(t.Context(), c, json.RawMessage(args)); err == nil {
			t.Fatal("stop allowed", args)
		}
	}
	denied(own)
	pending := f.stage(f.ada, 201, scope)
	scope["stop_own"] = true
	req := f.stage(f.ada, 201, scope)
	if pending.ID == req.ID {
		t.Fatal("reused different scope")
	}
	status, _ := f.decide(f.bob, req.ID, true)
	requiretest.Equal(t, status, 400)
	denied(own)
	path := "agent-machine-access/" + req.ID + "/confirm?org=lab"
	approval := map[string]bool{"approve": true, "stop_own": true}
	requiretest.Equal(t, f.ada.call("POST", path, true, approval, nil), 403)
	requiretest.Equal(t, f.bob.call("POST", path, true, approval, nil), 200)
	denied(`{"id":"fixture-desk/cc-00000001"}`)
	denied(`{"id":"fixture-desk/cc-0000000a","force":true}`)
	denied(`{"id":"fixture-desk/cc-0000000a","remove_worktree":true}`)
	c.Keyed = true
	denied(own)
	c.Keyed = false
	c.Starts = false
	denied(own)
	c.Starts = true
	if err := f.server.mayHandle(c, "fixture-desk"); err == nil {
		t.Fatal("general control allowed")
	}
	got, err := f.server.toolStopAgent(t.Context(), c, json.RawMessage(own))
	requiretest.NoError(t, err)
	requiretest.Contains(t, got, "Stopped fixture-desk")
	requiretest.NoError(t, f.server.store.RecordStarter("lab", "fixture-desk/cc-0000000a", Started{From: "agent-scout/pi-87654321"}))
	denied(own)
	requiretest.NoError(t, f.server.store.RecordStarter("lab", "fixture-desk/cc-0000000a", Started{From: c.ReplyTo}))
	requiretest.Equal(t, f.bob.call("DELETE", accessCollection+"/"+req.Machine+"?org=lab", true, nil, nil), 204)
	denied(own)
}

func TestHireMachineAccessPiStarter(t *testing.T) {
	f := newAccessFixture(t)
	m := f.machine
	pi := agent(m.name, pool.MakeID(pool.Pi, "file"), f.folder, pool.RoleMain, "", time.Now().UTC().Format(time.RFC3339Nano))
	pi.Kind, pi.Process = pool.Pi, "10-123"
	m.mu.Lock()
	m.agents = append(m.agents, pi)
	m.mu.Unlock()
	provisional := m.name + "/" + pool.MakeID(pool.Pi, "pid-"+pi.Process)
	requiretest.NoError(t, f.server.store.RecordStarter("lab", provisional, Started{From: f.hire.Agent}))
	own := func() bool { return f.server.launchedByHire("lab", m.name, pi.ID, f.hire.Agent) }
	waitFor(t, "Pi process attribution", own)
	requiretest.NoError(t, f.server.store.RecordStarter("lab", pi.ID, Started{From: "agent-other/pi-12345678"}))
	requiretest.That(t, !own(), "provisional ID overrode a different direct starter")
}

func TestMemberManagesHireAccessOnlyOnOwnMachine(t *testing.T) {
	f := newAccessFixture(t)
	read := map[string]bool{"read": true}
	var all struct {
		Machines []accessRowSnapshot `json:"machines"`
	}
	requiretest.Equal(t, f.ada.call("GET", accessCollection+"?org=lab", true, nil, &all), 200)
	other := slices.IndexFunc(all.Machines, func(row accessRowSnapshot) bool { return row.Name == "fixture-laptop" })
	requiretest.That(t, other >= 0, "missing org owner's laptop")
	key := all.Machines[other].ID
	requiretest.Equal(t, f.bob.call("POST", accessCollection+"?org=lab", true, map[string]any{"machine": key, "scope": read}, nil), 403)
	requiretest.Equal(t, f.bob.call("DELETE", accessCollection+"/"+key+"?org=lab", true, nil, nil), 403)

	pending := f.stage(f.bob, 201, read)
	requiretest.That(t, pending.CanConfirm && pending.Status == "pending", "request not pending: %+v", pending)
	requiretest.Equal(t, string(f.machineRow(f.bob).Grant), "null")
	status, _ := f.decide(f.ada, pending.ID, true)
	requiretest.Equal(t, status, 403)
	// Even the same signed-in person owning another org cannot use the link there.
	requiretest.Equal(t, f.bob.call("POST", "orgs", true, map[string]string{"name": "elsewhere"}, nil), 201)
	requiretest.Equal(t, f.bob.call("POST", "agent-machine-access/"+pending.ID+"/confirm?org=elsewhere", true, map[string]bool{"approve": true}, nil), 404)
	status, _ = f.decide(f.bob, pending.ID, true)
	requiretest.Equal(t, status, 200)
	var grant struct{ Read, Start bool }
	requiretest.NoError(t, json.Unmarshal(f.machineRow(f.bob).Grant, &grant))
	requiretest.That(t, grant.Read && !grant.Start, "unexpected read grant: %+v", grant)
	edit := f.stage(f.bob, 201, map[string]any{"start": true, "folders": []string{f.folder}})
	requiretest.NoError(t, json.Unmarshal(f.machineRow(f.bob).Grant, &grant))
	requiretest.That(t, grant.Read && !grant.Start, "pending edit changed access")
	status, _ = f.decide(f.bob, edit.ID, true)
	requiretest.Equal(t, status, 200)
	requiretest.NoError(t, json.Unmarshal(f.machineRow(f.bob).Grant, &grant))
	requiretest.That(t, !grant.Read && grant.Start, "unexpected replacement: %+v", grant)
	pending = f.stage(f.bob, 201, read)
	requiretest.Equal(t, f.bob.call("DELETE", accessCollection+"/"+pending.Machine+"?org=lab", true, nil, nil), 204)
	status, _ = f.decide(f.bob, pending.ID, true)
	requiretest.Equal(t, status, 404)
	requiretest.Equal(t, string(f.machineRow(f.bob).Grant), "null")
}

func TestHireMachineAccessRechecksOrgOwnerForSomeoneElsesMachine(t *testing.T) {
	f := newAccessFixture(t)
	pending := f.stage(f.ada, 201, map[string]bool{"read": true})
	_, err := f.server.store.db.Exec("UPDATE org_members SET role='member' WHERE org='lab' AND user_id=?", f.ada.me().User.ID)
	requiretest.NoError(t, err)
	status, _ := f.decide(f.bob, pending.ID, true)
	requiretest.Equal(t, status, 410)
	requiretest.Equal(t, string(f.machineRow(f.bob).Grant), "null")
}

func TestMemberMachineRequestExpiresWithOwnershipOrMembership(t *testing.T) {
	f := newAccessFixture(t)
	read := map[string]bool{"read": true}
	pending := f.stage(f.bob, 201, read)
	_, err := f.server.store.db.Exec(`UPDATE org_members SET added_at=? WHERE org='lab' AND user_id=(SELECT user_id FROM machine_owners WHERE org='lab' AND machine=?)`, now(), f.machine.name)
	requiretest.NoError(t, err)
	status, _ := f.decide(f.bob, pending.ID, true)
	requiretest.Equal(t, status, 404)
	pending = f.stage(f.bob, 201, read)
	_, err = f.server.store.db.Exec(`UPDATE machine_owners SET user_id=(SELECT user_id FROM org_members WHERE org='lab' AND role=?) WHERE org='lab' AND machine=?`, roleOwner, f.machine.name)
	requiretest.NoError(t, err)
	status, _ = f.decide(f.bob, pending.ID, true)
	requiretest.Equal(t, status, 403)
	status, _ = f.decide(f.ada, pending.ID, true)
	requiretest.Equal(t, status, 404)
	requiretest.Equal(t, string(f.machineRow(f.ada).Grant), "null")
}

func TestHireMachineAccessOwnerSave(t *testing.T) {
	f := newAccessFixture(t)
	pending := f.stage(f.ada, 201, map[string]bool{"read": true})
	scope := map[string]any{"start": true, "folders": []string{f.folder}, "stop_own": true, "args": true}
	save := func(b *browser) int {
		return b.call("PUT", accessCollection+"?org=lab&agent="+f.hire.Agent, true, map[string]any{"machine": pending.Machine, "scope": scope}, nil)
	}
	requiretest.Equal(t, save(f.ada), 403)
	requiretest.Equal(t, save(f.bob), 400)
	f.stage(f.ada, 400, scope)
	scope["args"] = false
	requiretest.Equal(t, save(f.bob), 204)
	row := f.machineRow(f.bob)
	requiretest.Equal(t, len(row.Pending), 0)
	var grant struct {
		pool.HireStartScope
		Start, Read bool
	}
	requiretest.NoError(t, json.Unmarshal(row.Grant, &grant))
	requiretest.That(t, grant.Start && grant.StopOwn && !grant.Read && !grant.Args && !grant.AllFolders && slices.Equal(grant.Folders, []string{f.folder}), "wrong grant: %s", row.Grant)
	status, _ := f.decide(f.bob, pending.ID, true)
	requiretest.Equal(t, status, 404)
	scope = map[string]any{"start": true, "all_folders": true, "args": true}
	requiretest.Equal(t, save(f.bob), 204)
	requiretest.NoError(t, json.Unmarshal(f.machineRow(f.bob).Grant, &grant))
	requiretest.That(t, grant.AllFolders && grant.Args, "missing launch arguments")
}
