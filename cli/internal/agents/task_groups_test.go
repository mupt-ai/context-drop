package agents

import (
	"strings"
	"testing"
	"time"
)

func TestTaskGroupLaunch(t *testing.T) {
	h, dir := launchHost(t, MuxTmux, func(a []string) []byte { return when(a[0] == "tmux" && a[1] == "new-session", "%7\n") })
	res, err := Launch(t.Context(), newEnvFor(h), []Provider{claudeProvider{}}, LaunchOptions{Kind: Claude, Dir: dir, Name: "red", Mux: MuxTmux, Group: "red", Timeout: 5 * time.Second, Interval: time.Millisecond})
	if err != nil || !res.Registered || !strings.Contains(res.Command, "CDROP_TASK_GROUP=red") {
		t.Fatalf("launch: %+v %v", res, err)
	}
	scan := func() string {
		idx := Discover(t.Context(), h.env(), []Provider{claudeProvider{}})
		if len(idx.Sessions) != 1 || idx.GroupError != nil {
			t.Fatalf("scan: %+v", idx)
		}
		return idx.Sessions[0].Group
	}
	if scan() != "red" {
		t.Fatal("lost group")
	}
	p := h.procs[900]
	p.Start = p.Start.Add(time.Hour)
	h.procs[900] = p
	if scan() != "" {
		t.Fatal("reused PID inherited group")
	}
}
