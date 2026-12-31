package slack

import (
	"testing"
	"time"

	"contextdrop.dev/context-drop/legacy/extensions/sdk"
)

type parentHost struct {
	sdk.Host
	post parentPost
}

func (h *parentHost) Get(_, org string, dst any) (bool, error) {
	if org != "acme" {
		return false, nil
	}
	dst.(*state).Parents = []parentPost{h.post}
	return true, nil
}

func (h *parentHost) Unseal(s string) (string, error) { return s, nil }

func TestParentRequiresSameDeliveryAndExpires(t *testing.T) {
	k := parentKey{"T1", "A1", "agent-ops/pi-00000001", "D1", "1.1", "U1"}
	h := &parentHost{post: parentPost{Key: k, Sealed: "private", At: time.Now()}}
	e := Ext{host: h}
	if e.parent("acme", k) != "private" || e.parent("other", k) != "" {
		t.Fatal("wrong organization scope")
	}
	for _, change := range []func(*parentKey){
		func(p *parentKey) { p.Team = "T2" },
		func(p *parentKey) { p.App = "A2" },
		func(p *parentKey) { p.Agent = "agent-ops/pi-00000002" },
		func(p *parentKey) { p.Channel = "D2" },
		func(p *parentKey) { p.TS = "1.2" },
		func(p *parentKey) { p.Peer = "U2" },
	} {
		other := k
		change(&other)
		if e.parent("acme", other) != "" {
			t.Fatalf("parent leaked to %+v", other)
		}
	}
	h.post.At = time.Now().Add(-parentLifetime)
	if e.parent("acme", k) != "" {
		t.Fatal("expired parent returned")
	}
	h.post.At = time.Now()
	k.Peer, h.post.Key.Peer = "", ""
	if e.parent("acme", k) != "" {
		t.Fatal("parent returned without a known DM peer")
	}
}
