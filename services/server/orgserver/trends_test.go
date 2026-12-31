package orgserver

import (
	"testing"
	"time"

	"contextdrop.dev/context-drop/mods/agents/agentapi"
)

func TestTrend(t *testing.T) {
	store := testStore(t)
	ago := func(d time.Duration) string { return time.Now().Add(-d).Format(time.RFC3339Nano) }
	agents := []agentapi.Agent{
		{ID: "m1/a", Role: "main", Status: "working"},
		{ID: "m1/b", Role: "subagent", Status: "working", LastActive: ago(time.Minute)},
		{ID: "m1/old", Role: "subagent", Status: "working", LastActive: ago(subagentShown + time.Minute)},
		{ID: "m1/c", Role: "main", Status: "idle"},
		{ID: "agent-ops/pi-00000001", Role: "main", Status: "working"},
	}
	machines := []agentapi.MachineInfo{{Name: "m1", Online: true}, {Name: "m2"}}
	p := countTrend(agents, machines)
	if p.Agents != 3 || p.Working != 2 || p.Online != 1 {
		t.Fatalf("counted %+v, want 3 agents, 2 working, 1 online: no old subagent and no hire", p)
	}

	now := time.Now()
	slot := now.Truncate(trendStep)
	if err := store.RecordTrend("o", now, p); err != nil {
		t.Fatal(err)
	}
	// Another server sampling the same slot leaves the first sample.
	if err := store.RecordTrend("o", slot.Add(time.Second), TrendPoint{Agents: 9}); err != nil {
		t.Fatal(err)
	}
	if err := store.RecordTrend("o", now.Add(-trendKept-time.Hour), TrendPoint{Agents: 5}); err != nil {
		t.Fatal(err)
	}
	if err := store.RecordTrend("other", now, TrendPoint{Agents: 7}); err != nil {
		t.Fatal(err)
	}
	got, err := store.Trend("o", now.Add(-trendShown))
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0] != (TrendPoint{At: slot.UnixMilli(), Agents: 3, Working: 2, Online: 1}) {
		t.Fatalf("trend %+v, want the first sample of this slot only", got)
	}

	// A sweep forgets samples older than a week.
	if err := store.Sweep(); err != nil {
		t.Fatal(err)
	}
	all, err := store.Trend("o", time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	if len(all) != 1 {
		t.Fatalf("after a sweep, %d samples, want 1", len(all))
	}
}
