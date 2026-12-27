package hires

// paidHistory is a console-only index. It grants no execution, tool or sandbox
// access. A new membership epoch does not inherit the previous one's receipts.
type paidHistory struct {
	Since  string   `json:"since"`
	Scopes []string `json:"scopes"`
}

// Bound transcript fan-out without deleting any underlying journals.
const maxPaidHistory = 30

func (c *hire) recordPaidHistory(input job) {
	if input.Grant == nil || input.Grant.Since == "" || input.Requester == "" || input.Scope == "" || input.API != nil {
		return
	}
	if c.PaidHistory == nil {
		c.PaidHistory = make(map[string]paidHistory)
	}
	h := c.PaidHistory[input.Requester]
	if h.Since != input.Grant.Since {
		h = paidHistory{Since: input.Grant.Since}
	}
	h.Scopes = append(h.Scopes, input.Scope)
	if len(h.Scopes) > maxPaidHistory {
		h.Scopes = h.Scopes[len(h.Scopes)-maxPaidHistory:]
	}
	c.PaidHistory[input.Requester] = h
}

func (c hire) paidScopes(requester, since string) []string {
	if requester == "" || since == "" {
		return nil
	}
	h := c.PaidHistory[requester]
	if h.Since != since {
		return nil
	}
	return h.Scopes
}
