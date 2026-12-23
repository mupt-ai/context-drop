package agents

import (
	"context"
	"os"
	"regexp"
)

// UnknownGroup is outside the space of launchable groups. Keep human oversight
// when the journal is unreadable without publishing the sessions as ungrouped.
const UnknownGroup = "?"

var taskName = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9._-]{0,63}$`)

func ValidGroup(name string) bool { return taskName.MatchString(name) }

// A group belongs to a live launch, not a directory, session name or reusable PID.
// Read the journal once per scan, including for harness-native subagents.
func applyGroups(ctx context.Context, e *Env, sessions []Session) error {
	if len(sessions) == 0 || e.Processes == nil || e.Getenv == nil {
		return nil
	}
	if _, err := os.Stat(e.launchesPath()); os.IsNotExist(err) {
		return nil
	}
	records, err := e.launches()
	if err != nil {
		return err
	}
	byPID := map[int]launchRecord{}
	for _, r := range records {
		if r.PID > 0 && r.Session != "" {
			byPID[r.PID] = r
		}
	}
	byID := map[string]*Session{}
	for i := range sessions {
		s := &sessions[i]
		r := byPID[s.PID]
		if r.Group != "" && r.Agent == s.Agent && (r.Session == s.ID || s.Agent == Pi) {
			if p, ok := e.Alive(ctx, s.PID); ok && !r.Started.IsZero() && r.Started.Equal(p.Start) {
				s.Group = r.Group
			}
		}
		byID[s.ID] = s
	}
	// Follow the whole chain regardless of provider order. Bound malformed cycles.
	for i := range sessions {
		s := &sessions[i]
		if !s.Subagent {
			continue
		}
		parent := byID[s.ParentID]
		for n := 0; parent != nil && parent.Subagent && n < len(sessions); n++ {
			parent = byID[parent.ParentID]
		}
		if parent != nil && !parent.Subagent {
			s.Group = parent.Group
		}
	}
	return nil
}
