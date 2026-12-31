package hires

import (
	"encoding/xml"
	"errors"
	"slices"
	"time"
)

const delegationLifetime = 30 * 24 * time.Hour

// asker is a person in the org who asked for work, by their membership.
type asker struct {
	Person string `json:"person,omitempty"`
	Since  string `json:"since,omitempty"`
}

// chat is where work was asked for, and by whom: no address when that was several places, and nobody when several people.
type chat struct {
	Address string `json:"address"`
	asker
}

// same reports whether two are one place. An address is one place's, but for the console, where each person has their own.
func (c chat) same(d chat) bool {
	return c.Address == d.Address && (c.Address != "console" || c.asker == d.asker)
}

// chat is where the answer to j belongs.
func (j job) chat() chat {
	if j.For != nil {
		return chat{j.Address, *j.For}
	}
	return chat{j.Address, asker{j.Requester, j.MemberSince}}
}

// actsFor is the person j may have things done as: whoever it is from, but nobody for a report that answers someone else.
func (j job) actsFor() asker {
	from := asker{j.Requester, j.MemberSince}
	if j.For != nil && *j.For != from {
		return asker{}
	}
	return from
}

// delegation is where what an agent on a machine reports belongs: the chat its work was asked for in. A machine can speak
// for any session on it, so it is matched by the agent and the machine as it joined. It says only where an answer goes: a
// machine's words are never a person's.
type delegation struct {
	Route  string `json:"route,omitempty"`
	Agent  string `json:"agent"`
	Source string `json:"source"`
	chat
	At time.Time `json:"at"`
}

// delegate records that the hire started agent for what was asked in a chat.
func (c *hire) delegate(asked chat, agent, source string) {
	c.Reports = slices.DeleteFunc(c.Reports, func(d delegation) bool { return d.Agent == agent })
	c.Delegates = slices.DeleteFunc(c.Delegates, func(d delegation) bool { return d.Agent == agent })
	c.Delegates = append(c.Delegates, delegation{Agent: agent, Source: source, chat: asked, At: time.Now().UTC()})
	c.Delegates = c.Delegates[max(0, len(c.Delegates)-maxPending):]
	// A report from it can come while start_agent is still in flight.
	for i := range c.Pending {
		if p := &c.Pending[i]; p.Tries == 0 && p.Steer == "" && p.Address == "" && p.ReplyAgent == agent {
			c.report(p)
		}
	}
}

// followUp is the return address for a message to agent on behalf of a chat. The bare hire ID remains that of the
// start prompt. Give each different destination its own address so late and repeated replies can arrive in any order.
func (c *hire) followUp(j job, asked chat, agent string) (string, error) {
	for _, d := range c.Delegates {
		// An expired binding grants no return route and cannot restrict ordinary sends.
		if d.Agent != agent || time.Since(d.At) > delegationLifetime {
			continue
		}
		if !j.ofOrg() {
			return "", errors.New("this agent belongs to a different conversation")
		}
		if asked.same(d.chat) {
			return "", nil
		}
		route := newID()
		c.Reports = append(c.Reports, delegation{Agent: agent, Source: d.Source, chat: asked, At: time.Now().UTC(), Route: route})
		c.Reports = c.Reports[max(0, len(c.Reports)-maxPending):]
		return route, nil
	}
	return "", nil
}

// report gives j, a message from an agent on a machine, the chat it answers, and reports whether it is known: that the
// hire started the agent, or gave it the address it answers at.
func (c hire) report(j *job) bool {
	if j.ReplyAgent == "" || !machineSource(j.Sender) || !j.ofOrg() {
		return false
	}
	routes := c.Delegates
	if j.ReportRoute != "" {
		routes = c.Reports
	}
	for _, d := range routes {
		if d.Route == j.ReportRoute && d.Agent == j.ReplyAgent && d.Source == j.Sender && time.Since(d.At) <= delegationLifetime {
			j.Address, j.For = d.Address, &d.asker
			return true
		}
	}
	return false
}

// reportHeader tells the model whose report a message is, and where the answer belongs: in the console, that is with
// whoever asked, called name, whom send reaches by their ID.
func (j job) reportHeader(name string) string {
	if j.ReplyAgent == "" || j.Address == "" || j.Prefix != "" {
		return ""
	}
	var id string
	if name != "" {
		id = j.For.Person
	}
	data, _ := xml.Marshal(struct {
		XMLName xml.Name `xml:"agent_report"`
		Agent   string   `xml:"agent,attr"`
		Address string   `xml:"report_to,attr"`
		For     string   `xml:"asked_by,attr,omitempty"`
		ID      string   `xml:"asked_by_id,attr,omitempty"`
	}{Agent: j.ReplyAgent, Address: j.Address, For: name, ID: id})
	return string(data) + "\n"
}
