package orgserver

import (
	"errors"
	"net/http"
	"os/exec"
	"strings"
	"testing"
	"time"

	"contextdrop.dev/context-drop/core/agentapi"
	"contextdrop.dev/context-drop/mods"
)

func TestPluginOwnerReviewUpdateAndRevoke(t *testing.T) {
	if _, err := exec.LookPath("deno"); err != nil {
		t.Skip("deno is not installed")
	}
	l := newLab(t)
	l.runMods()
	c := l.add(l.invite(l.bob), &fakeMachine{name: "laptop"}, agentapi.AcceptOrg).Client
	const route = "mods/deploy"
	const revoke = "plugins/demo/revoke"
	const source = `import {mod} from "@contextdrop/mod"
 export default mod({name:"demo",description:"",panel:{title:"Demo"},can:["kv"],async run(_,cd){
 const n=Number(await cd.kv.get("n")??0)+1;await cd.kv.set("n",n);return n
 }})`
	request := func(path string, in any) agentapi.Approval {
		t.Helper()
		status, e := post(t, c, path, agentapi.ApprovalAsk, in)
		if status != 403 || e.Code != "approval_required" || e.Approval == nil {
			t.Fatalf("%s = %d %+v", path, status, e)
		}
		return *e.Approval
	}
	send := func(path, token string, in any, want int) {
		t.Helper()
		if status, e := post(t, c, path, token, in); status != want {
			t.Fatalf("%s = %d %+v want %d", path, status, e, want)
		}
	}
	approve := func(a agentapi.Approval) {
		t.Helper()
		if status := decide(l.ada, shown{Approval: a}, true); status != http.StatusNoContent {
			t.Fatalf("approve = %d", status)
		}
	}
	run := func(want string) {
		t.Helper()
		if out, err := call(c, "demo", nil); err != nil || string(out) != want {
			t.Fatalf("demo = %s, %v", out, err)
		}
	}
	initial := map[string]any{"source": source}
	for _, name := range []string{"briefing", "plugin"} {
		status, e := post(t, c, route, agentapi.ApprovalAsk, map[string]any{"source": strings.Replace(source, `name:"demo"`, `name:"`+name+`"`, 1)})
		if status != 400 || e.Code != "bad_request" || e.Approval != nil {
			t.Fatalf("reserved %s: %d %+v", name, status, e)
		}
	}
	a := request(route, initial)
	var review webApproval
	labCall(t, l.ada, "GET", "approval?code="+a.Code, nil, &review, 200)
	if review.Action != "plugin.deploy" || review.Plugin == nil || review.Plugin.Source != source || strings.Join(review.Plugin.Can, ",") != "kv" || review.Plugin.Panel.Title != "Demo" {
		t.Fatalf("review = %+v", review)
	}
	var member webApproval
	labCall(t, l.bob, "GET", "approval?code="+a.Code, nil, &member, 200)
	if member.Plugin != nil || member.CanDecide {
		t.Fatal("member received owner review")
	}
	if status := decide(l.bob, shown{Approval: a}, true); status != 403 {
		t.Fatalf("non-owner approval = %d", status)
	}
	approve(a)
	update := map[string]any{"source": strings.Replace(source, `["kv"]`, `["kv","list"]`, 1)}
	send(route, a.Poll, update, 410)
	send(route, a.Poll, initial, 200)
	send(route, a.Poll, initial, 410)
	run("1")
	stale := request(revoke, nil)
	approve(stale)
	// A legacy deploy cannot strip the panel, or replace code under the same grants.
	request(route, map[string]any{"source": strings.Replace(source, `panel:{title:"Demo"},`, "", 1)})
	request(route, map[string]any{"source": source + "\n"})
	l.approved(t, c, route, update)
	send(revoke, stale.Poll, nil, 410)
	run("2")
	refresh := func() mods.History {
		t.Helper()
		var page struct{ Mod mods.History }
		labCall(t, l.bob, "GET", "mods/demo", nil, &page, 200)
		return page.Mod
	}
	before := refresh()
	l.approved(t, c, revoke, struct{}{})
	labCall(t, l.bob, "POST", "mods/demo/call", map[string]any{"version": before.Deployed, "input": map[string]any{}}, nil, 409)
	revoked := refresh()
	if revoked.Panel != nil || revoked.Source != before.Source || len(revoked.Versions) != len(before.Versions)+1 || revoked.Versions[1].Source != before.Source {
		t.Fatalf("revoked history: panel=%+v, versions=%d", revoked.Panel, len(revoked.Versions))
	}
	if _, err := call(c, "demo", nil); code(err) != "not_found" {
		t.Fatalf("revoked call = %v", err)
	}
	var list []mods.Summary
	if err := c.Post(t.Context(), "mods", struct{}{}, &list); err != nil || len(list) != 0 {
		t.Fatalf("revoked list = %+v, %v", list, err)
	}
	l.approved(t, c, route, initial)
	restored := refresh()
	if restored.Panel == nil || restored.Panel.Title != "Demo" || !restored.Deployed.After(revoked.Deployed) {
		t.Fatalf("reinstalled panel = %+v", restored.Panel)
	}
	var result struct{ Output int }
	labCall(t, l.bob, "POST", "mods/demo/call", map[string]any{"version": restored.Deployed, "input": map[string]any{}}, &result, 200)
	if result.Output != 3 {
		t.Fatalf("reinstalled counter = %d", result.Output)
	}
	// A CLI plugin with no panel stays subject to review on legacy deploy.
	plain := strings.Replace(stuckMod, `"stuck"`, `"plain"`, 1)
	l.approved(t, c, route, map[string]any{"plugin": true, "source": plain})
	request(route, map[string]any{"source": plain + "\n"})
}

func TestPluginConditionalWritesAreOrgScoped(t *testing.T) {
	o := withMods(t)
	client := o.server.Mods
	ctx := t.Context()
	meta := mods.Meta{Name: "demo", Plugin: true}
	put := func(org string, version time.Time, wantConflict bool) time.Time {
		t.Helper()
		m, err := client.PutIfVersion(ctx, org, "author", "source", meta, version)
		var me *mods.Error
		if wantConflict {
			if !errors.As(err, &me) || me.Code != "conflict" {
				t.Fatalf("wanted conflict, got %v", err)
			}
		} else if err != nil {
			t.Fatal(err)
		}
		return m.Deployed
	}
	a := put("acme", time.Time{}, false)
	if _, err := client.Put(ctx, "acme", "author", "unreviewed", mods.Meta{Name: "demo"}); err == nil {
		t.Fatal("unversioned write replaced plugin")
	}
	if _, exists, err := o.server.currentModCan(ctx, "acme", "demo", ""); err != nil || exists {
		t.Fatalf("unversioned grant accepted: %v %v", exists, err)
	}
	put("acme", time.Time{}, true)
	put("other", a, true)
	put("other", time.Time{}, false)
	b := put("acme", a, false)
	if _, exists, err := o.server.currentModCan(ctx, "acme", "demo", a.Format(time.RFC3339Nano)); err != nil || exists {
		t.Fatalf("superseded grant accepted: %v %v", exists, err)
	}
	put("acme", a, true)
	h, err := client.History(ctx, "acme", "demo")
	if err != nil || len(h.Versions) != 2 || !h.Deployed.Equal(b) {
		t.Fatalf("history = %+v, %v", h, err)
	}
}

func TestPluginRevokeLeavesOrdinaryModsAlone(t *testing.T) {
	o := withMods(t)
	c := o.join(&fakeMachine{name: "laptop"})
	const src = `import {mod} from "@contextdrop/mod"
 export default mod({name:"briefing",description:"legacy",run(){return "first"}})`
	for _, value := range []string{"first", "second"} {
		if _, err := deploy(t, c, strings.Replace(src, "first", value, 1)); err != nil {
			t.Fatal(err)
		}
		status, e := post(t, c, "plugins/briefing/revoke", agentapi.ApprovalAsk, struct{}{})
		if status != 400 || e.Approval != nil {
			t.Fatalf("ordinary revoke = %d %+v", status, e)
		}
		if out, err := call(c, "briefing", nil); err != nil || string(out) != `"`+value+`"` {
			t.Fatalf("ordinary call = %s %v", out, err)
		}
	}
}
