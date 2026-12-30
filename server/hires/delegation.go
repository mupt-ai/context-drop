package hires

import (
	"encoding/xml"
	"errors"
	"slices"
	"time"
)

const delegationLifetime = 30 * 24 * time.Hour

// A machine can speak for any session on it. Match the joined machine,
// child ID, recorded starter requester, membership and current policy.
// Never promote a machine's words to a human message or authorize via
// machine ownership alone.
type delegation struct {
	Route      string             `json:"route,omitempty"`
	Agent      string             `json:"agent"`
	Source     string             `json:"source"`
	Scope      string             `json:"scope"`
	TurnAccess *turnMachineAccess `json:"turn_access,omitempty"`
	Address    string             `json:"address"`
	At         time.Time          `json:"at"`
}

func (c *hire) delegate(j job, agent, source string) {
	c.Reports = slices.DeleteFunc(c.Reports, func(d delegation) bool { return d.Agent == agent })
	c.Delegates = slices.DeleteFunc(c.Delegates, func(d delegation) bool { return d.Agent == agent })
	c.Delegates = append(c.Delegates, delegation{Agent: agent, Source: source, Scope: j.Scope, TurnAccess: j.TurnAccess, Address: j.Address, At: time.Now().UTC()})
	c.Delegates = c.Delegates[max(0, len(c.Delegates)-maxPending):]
	// Bind any unclaimed report from this child that arrived while start_agent was still in flight.
	for i := range c.Pending {
		p := &c.Pending[i]
		if p.Tries == 0 && p.Steer == "" && p.Callback == "" && p.ReplyAgent == agent {
			c.resume(p, p.ReplyAgent)
		}
	}
}

// The bare hire ID remains the return address of the start prompt. Give each
// different destination its own address so late and repeated replies can arrive
// in any order. Only a confirmed child can acquire a private return route.
func (c *hire) followUp(j job, agent string) (string, error) {
	for _, d := range c.Delegates {
		// An expired binding grants no return route and cannot restrict ordinary sends.
		if d.Agent != agent || time.Since(d.At) > delegationLifetime {
			continue
		}
		if !j.Direct || j.Address == "" || !d.matches(*c, j, j.Scope) {
			return "", errors.New("this agent belongs to a different conversation")
		}
		if j.Address == d.Address {
			return "", nil
		}
		route := newID()
		c.Reports = append(c.Reports, delegation{
			Agent: agent, Source: d.Source, Scope: j.Scope, TurnAccess: j.TurnAccess,
			Address: j.Address, At: time.Now().UTC(), Route: route,
		})
		c.Reports = c.Reports[max(0, len(c.Reports)-maxPending):]
		return route, nil
	}
	return "", nil
}

func (d delegation) matches(c hire, candidate job, liveScope string) bool {
	if d.Scope == liveScope {
		return true
	}
	return d.TurnAccess != nil && c.scopeWithAccess(candidate, d.TurnAccess) == d.Scope && c.stillAllowsMachineAccess(d.TurnAccess)
}

func (c hire) resume(j *job, agent string) {
	if agent == "" || !machineSource(j.Sender) || j.Requester == "" || j.MemberSince == "" || j.OrgKey != "" || j.Grant != nil {
		return
	}
	routes := c.Delegates
	if j.ReportRoute != "" {
		routes = c.Reports
	}
	for _, d := range routes {
		if d.Route != j.ReportRoute || d.Agent != agent || d.Source != j.Sender || time.Since(d.At) > delegationLifetime {
			continue
		}
		candidate := *j
		candidate.Direct = true
		liveScope := c.inputScope(candidate)
		if !d.matches(c, candidate, liveScope) {
			return
		}
		j.Direct, j.Address, j.Callback, j.CallbackScope = true, d.Address, agent, liveScope
		if turn := c.turnJob(); turn != nil && turn.Sender == "website" && turn.Scope == liveScope {
			j.InterruptedTurn = turn.ID
		}
		data, _ := xml.Marshal(struct {
			XMLName xml.Name `xml:"agent_report"`
			Agent   string   `xml:"agent,attr"`
			Address string   `xml:"report_to,attr"`
		}{Agent: agent, Address: d.Address})
		j.Prefix = string(data) + "\n"
		return
	}
}
