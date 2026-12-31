package cloud

import (
	"context"
	"contextdrop.dev/context-drop/cloud/vm"
	"contextdrop.dev/context-drop/core/agentapi"
	"embed"
	"encoding/json"
	"time"
)

//go:embed console/cloud.js console/cloud.css
var Assets embed.FS

type View struct {
	Plan    string `json:"plan,omitempty"`
	Diff    string `json:"diff,omitempty"`
	Browser string `json:"browser,omitempty"`
	PR      *struct {
		URL   string `json:"url"`
		Green bool   `json:"green"`
	} `json:"pr,omitempty"`
	Decision *Decision `json:"decision,omitempty"`
}
type Decision struct {
	ID   string `json:"id"`
	Text string `json:"text"`
}

func (s *Service) Inspect(ctx context.Context, org, machine, name, status string, approve bool, origin *agentapi.Origin) (v View) {

	if s.Manager == nil || status == agentapi.StatusOffline {
		return
	}
	// Allow two parallel rounds of six seconds each and transport time.
	inspect, cancel := context.WithTimeout(ctx, 16*time.Second)
	defer cancel()
	_ = s.Manager.Inspect(inspect, machine, func(ctx context.Context, vm cloudvm.VM) error {
		raw, err := vm.Exec(ctx, []string{"/usr/sbin/runuser", "-u", "pi", "--", "/usr/local/bin/cdrop-inspect"}, nil)
		if err == nil && len(raw) < 2<<20 {
			_ = json.Unmarshal(raw, &v)
		}
		return err
	})
	v.Decision = nil
	if approve && status == agentapi.StatusBlocked {
		raw, perr := s.Call(ctx, 10*time.Second, org, machine, agentapi.CallApprovals, agentapi.LocalApprovals{Origin: origin})
		var out agentapi.ApprovalsResult
		if perr == nil && json.Unmarshal(raw, &out) == nil {
			for _, a := range out.Approvals {
				if machine+"/"+a.Session == name {
					v.Decision = &Decision{a.Asking, a.Prompt}
				}
			}
		}
	}
	return
}
