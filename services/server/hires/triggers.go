package hires

import (
	"context"
	"slices"
	"strings"

	"contextdrop.dev/context-drop/core/agentapi"
	"contextdrop.dev/context-drop/extensions/sdk"
)

func (e *Ext) triggers(ctx context.Context, org string) map[string][]sdk.TriggerSpec {
	if h, ok := e.host.(interface {
		ExtensionTriggers(context.Context, string) map[string][]sdk.TriggerSpec
	}); ok {
		return h.ExtensionTriggers(ctx, org)
	}
	return nil
}

func (c *hire) changeTriggers(changes map[string]bool, available map[string][]sdk.TriggerSpec) error {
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
func (e *Ext) TriggerRecipients(org, key string, read sdk.ToolSpec) map[string][]string {
	if !e.ready {
		return nil
	}
	st, err := e.all(org)
	if err != nil {
		return nil
	}
	out := map[string][]string{}
	for _, c := range st.Agents {
		if !c.subscribed(key, read) {
			continue
		}
		scopes := []string{"*"}
		if read.RequiresRepos {
			scopes = c.Repos
		}
		out[c.id(org)] = scopes
	}
	return out
}

// Recheck inside the same transaction as the ordinary inbox append.
func (c *hire) acceptTrigger(o *agentapi.Origin) error {
	d := o.Message
	if d == nil || o.Human || o.Requester != "" || !c.subscribed(d.Source+"/"+d.Sender, *o.Trigger) || (o.Trigger.RequiresRepos && !slices.Contains(c.Repos, "*") && !slices.Contains(c.Repos, d.Channel)) {
		return agentapi.Errorf("forbidden", "trigger is no longer permitted")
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
	if err != nil || c.ModelFrom == senderPlan {
		return false
	}
	on, set := c.Triggers[key]
	return on || (!set && defaultOn)
}
