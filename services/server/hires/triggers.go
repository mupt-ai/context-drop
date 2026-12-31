package hires

import (
	"context"
	"slices"
	"strings"

	"contextdrop.dev/context-drop/extensions/sdk"
	"contextdrop.dev/context-drop/mods/agents/agentapi"
	"contextdrop.dev/context-drop/mods/hires/hireapi"
)

func (e *Ext) triggers(ctx context.Context, org string) map[string][]sdk.TriggerSpec {
	if h, ok := e.host.(interface {
		ExtensionTriggers(context.Context, string) map[string][]sdk.TriggerSpec
	}); ok {
		return h.ExtensionTriggers(ctx, org)
	}
	return nil
}

func (c *hire) changeTriggers(in hireapi.Settings, available map[string][]sdk.TriggerSpec, st *orgState) error {
	if err := c.changeFilters(in, available, st); err != nil {
		return err
	}
	changes := in.TriggerChanges
	for key, on := range changes {
		ext, name, _ := strings.Cut(key, "/")
		if c.ModelFrom == senderPlan || !slices.ContainsFunc(available[ext], func(t sdk.TriggerSpec) bool { return t.Name == name }) {
			return refuse("trigger %q is unavailable", key)
		}
		if c.Triggers == nil {
			c.Triggers = map[string]bool{}
		}
		c.Triggers[key] = on
	}
	return nil
}

func (c hire) subscribed(key string, read sdk.ToolSpec) bool {
	return c.ModelFrom != senderPlan && c.Triggers[key] && (read.Name == "" || c.permitsExtension(read))
}

// TriggerRecipients returns a non-nil map on success, even with no subscribers.
func (e *Ext) TriggerRecipients(org, key string, read sdk.ToolSpec, facts *sdk.TriggerFacts) map[string]sdk.TriggerRecipient {
	if !e.ready {
		return nil
	}
	st, err := e.all(org)
	if err != nil {
		return nil
	}
	out := map[string]sdk.TriggerRecipient{}
	for _, c := range st.Agents {
		if !c.subscribed(key, read) {
			continue
		}
		scopes := []string{"*"}
		if read.RequiresRepos {
			scopes = c.Repos
			// Poll only explicitly selected repositories when every alternative narrows the grant.
			if rules := c.TriggerRules[key]; len(rules) > 0 {
				var selected []string
				for _, rule := range rules {
					repo := strings.ToLower(rule["repository"])
					if repo == "" {
						selected = c.Repos
						break
					}
					if slices.Contains(c.Repos, "*") || slices.Contains(c.Repos, repo) {
						selected = append(selected, repo)
					}
				}
				scopes = selected
			}
		}
		if facts != nil && !c.matches(org, key, facts, st) {
			continue
		}
		out[c.id(org)] = sdk.TriggerRecipient{Scopes: scopes, Filter: c.filterID(key)}
	}
	return out
}

// Recheck inside the same transaction as the ordinary inbox append.
func (c *hire) acceptTrigger(o *agentapi.Origin) error {
	d := o.Message
	if d == nil || o.Human || o.Requester != "" || !c.subscribed(d.Source+"/"+d.Sender, *o.Trigger) || (o.Trigger.RequiresRepos && !slices.Contains(c.Repos, "*") && !slices.Contains(c.Repos, d.Channel)) {
		return agentapi.Errorf("forbidden", "trigger is no longer permitted")
	}
	if o.TriggerFilter != c.filterID(d.Source+"/"+d.Sender) {
		return agentapi.Errorf("forbidden", "trigger conditions changed")
	}
	key := hashJSON([]string{d.Source, d.Sender, d.Channel, d.ID})
	if slices.Contains(c.RecentEvents, key) {
		return agentapi.Errorf("conflict", "event already delivered")
	}
	c.RecentEvents = append(c.RecentEvents, key)
	if len(c.RecentEvents) > 256 {
		c.RecentEvents = c.RecentEvents[1:]
	}
	return nil
}

func (e *Ext) RoutedTriggerEnabled(org, agent, key string, defaultOn bool) bool {
	if !e.ready {
		return false
	}
	c, err := e.byID(org, agent)
	// An ended route must still reach the ordinary not_found handler, which
	// removes it and tells the sender. Never opt a missing hire into reactions.
	if err == errNoAgent {
		return defaultOn
	}
	if err != nil {
		e.host.Log().Warn("cannot read routed trigger subscription", "org", org, "agent", agent, "trigger", key)
		return false
	}
	if c.ModelFrom == senderPlan {
		return false
	}
	on, set := c.Triggers[key]
	return on || (!set && defaultOn)
}
