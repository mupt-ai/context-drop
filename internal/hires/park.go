package hires

import "slices"

// Parked work stays in Pending, including its linked steering offers. Never
// dispatch a later job from that journal, even across restart or a policy
// change. Preserve FIFO among jobs that are still eligible to run.
func (c hire) runnable() []job {
	if !slices.ContainsFunc(c.Pending, func(j job) bool { return j.Parked }) {
		return c.Pending
	}
	blocked := make(map[string]bool)
	for _, j := range c.Pending {
		if j.Parked {
			if j.Scope == "" {
				return nil
			}
			blocked[j.Scope] = true
			blocked[c.inputScope(j)] = true
		}
	}
	var ready []job
	for _, j := range c.Pending {
		if !blocked[j.Scope] && !blocked[c.inputScope(j)] {
			ready = append(ready, j)
		}
	}
	return ready
}

func (r *runner) park(j job) error {
	return r.update(func(c *hire) error {
		head := c.turnJob()
		if head == nil || head.ID != j.ID || head.Tries != j.Tries || head.Scope != j.Scope {
			return errNoAgent
		}
		head.Parked = true
		c.Turn = ""
		// Sender grants have a unique per-input journal. The parked job retains
		// that grant and journal, but neither can follow another payer.
		if j.Grant != nil && c.Unsettled == j.ID && c.UnsettledScope == j.Scope && j.Scope != "" {
			c.Unsettled, c.UnsettledScope = "", ""
		}
		return nil
	})
}
