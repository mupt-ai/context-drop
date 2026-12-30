package hires

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"unicode/utf8"

	"contextdrop.dev/context-drop/core/agentapi"
	"contextdrop.dev/context-drop/core/hireapi"
)

// binding is what an owner's approval of a change is for: the settings, with keys as hashes.
func binding(action string, in hireapi.Settings) string {
	in.Key, in.E2BKey = digest(in.Key), digest(in.E2BKey)
	b, _ := json.Marshal(in)
	return action + " " + string(b)
}

func digest(s string) string {
	if s == "" {
		return ""
	}
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:8])
}

// apply makes the settings' changes to c, a hire being made when fresh, except for its model.
func (e *Ext) apply(org string, c *hire, in hireapi.Settings, fresh bool) error {
	if err := e.applyMachines(org, c, in.Machines); err != nil {
		return err
	}
	if err := e.applyRepos(c, in.Repos); err != nil {
		return err
	}
	if err := e.applyChannels(org, c, in); err != nil {
		return err
	}
	if fresh || len(in.Allow)+len(in.Deny) > 0 {
		if err := c.applyTools(e.catalog(context.Background(), org), in, fresh); err != nil {
			return err
		}
	}
	if fresh && len(in.TriggerAccounts) > 0 {
		return refuse("configure a trigger account after creating the hire")
	}
	if fresh && (len(in.TriggerChanges) > 0 || len(in.TriggerRules) > 0) {
		if err := c.changeTriggers(in, e.triggers(context.Background(), org), nil); err != nil {
			return err
		}
	}
	if in.Prompt != nil {
		c.Prompt = strings.TrimSpace(*in.Prompt)
		if n := utf8.RuneCountInString(c.Prompt); n > hireapi.MaxPrompt {
			return refuse("its prompt is %d characters; the most is %d", n, hireapi.MaxPrompt)
		}
	}
	if in.Front != nil {
		if *in.Front && (in.SenderPlan || c.ModelFrom == senderPlan) {
			return refuse("a sender-funded hire only takes messages in the console")
		}
		c.Front = *in.Front
	}
	if in.Console != nil {
		if !*in.Console && (in.SenderPlan || c.ModelFrom == senderPlan) {
			return refuse("a sender-funded hire only takes messages in the console")
		}
		c.ConsoleDisabled = !*in.Console
	}
	return e.applyComputer(c, in, fresh)
}

func (e *Ext) applyMachines(org string, c *hire, machines []string) error {
	switch {
	case machines == nil:
	case slices.Equal(machines, []string{hireapi.None}):
		c.Machines = []string{}
	case slices.Contains(machines, hireapi.All):
		c.Machines = []string{hireapi.All}
	default:
		for _, m := range machines {
			if !e.host.HasMachine(org, m) {
				return refuse("the org has no machine %s (`cdrop machines` lists them)", m)
			}
		}
		c.Machines = slices.Sorted(slices.Values(machines))
	}
	return nil
}

func (e *Ext) applyRepos(c *hire, repos []string) error {
	switch {
	case repos == nil:
	case len(repos) == 0:
		return refuse("use none to clear the repositories")
	case slices.Equal(repos, []string{hireapi.None}):
		c.Repos = nil
	case slices.Equal(repos, []string{"all"}), slices.Equal(repos, []string{hireapi.All}):
		c.Repos = []string{hireapi.All}
	default:
		names := make([]string, len(repos))
		for i, raw := range repos {
			var err error
			if names[i], err = e.host.NormalizeRepo(raw); err != nil {
				return refuse("%v", err)
			}
		}
		slices.Sort(names)
		c.Repos = slices.Compact(names)
	}
	return nil
}

func (e *Ext) applyChannels(org string, c *hire, in hireapi.Settings) error {
	switch {
	case in.Channels == nil:
	case slices.Equal(in.Channels, []string{hireapi.None}):
		c.Channels, c.ChannelNames = nil, nil
	case slices.Contains(in.Channels, hireapi.All):
		c.Channels, c.ChannelNames = []string{hireapi.All}, []string{"all"}
	case len(in.ChannelNames) == 0:
		ids, err := e.host.Places(context.Background(), "", org, in.Channels)
		// A machine can still save bare IDs before a source is installed.
		var problem *agentapi.Error
		if errors.As(err, &problem) && problem.Code == "no_source" && !slices.ContainsFunc(in.Channels, agentapi.IsPeopleTarget) {
			ids, err = in.Channels, nil
		}
		if err != nil {
			return refuse("%v", err)
		}
		c.Channels, c.ChannelNames = ids, in.Channels
	default:
		c.Channels, c.ChannelNames = in.Channels, in.ChannelNames
		if len(c.ChannelNames) != len(c.Channels) {
			c.ChannelNames = in.Channels
		}
	}
	return nil
}

// applyComputer gives c the E2B key its computer runs with. Every hire has a computer of its own, in the server's
// E2B account or one the org brings, and none gives its up. One made before that, on a server with no E2B
// account, stays without until it is given a key.
func (e *Ext) applyComputer(c *hire, in hireapi.Settings, fresh bool) error {
	if key := strings.TrimSpace(in.E2BKey); key != "" {
		sealed, err := e.host.Seal(key)
		if err != nil {
			return err
		}
		c.E2BSealed, c.E2BFrom = sealed, ""
	}
	if e.E2BKey != "" || c.ownE2B() {
		c.Sandbox = true
	} else if fresh {
		return errNeedsComputer
	}
	return nil
}

// useSavedComputerKey puts the hire's computer on the org's saved E2B key: a new hire given no key of its own, or one
// moved there.
func (e *Ext) useSavedComputerKey(org string, draft *hire, in hireapi.Settings, fresh bool) error {
	own := strings.TrimSpace(in.E2BKey) != ""
	switch {
	case in.E2BServer:
		if !fresh || own || in.E2BSaved {
			return refuse("choose the server's E2B account only when creating a hire with no other computer key")
		}
		if e.E2BKey == "" {
			return refuse("this server has no E2B account for hires")
		}
		return nil
	case own && in.E2BSaved:
		return refuse("give its computer a key of its own or put it on the saved one, not both")
	case own || !fresh && !in.E2BSaved:
		return nil
	}
	st, err := e.all(org)
	if err != nil {
		return err
	}
	if cr := st.Creds[hireapi.CredsOrg]; cr != nil && cr.E2B != "" {
		draft.E2BFrom, draft.E2BSealed = hireapi.CredsOrg, ""
	} else if in.E2BSaved {
		return refuse("no E2B key is saved for its computer: save one with `cdrop hire credentials set --org --e2b-key KEY`")
	}
	return nil
}

// tryComputerKey tries the E2B key the settings give, if any. A refusal by E2B is the one for a missing key, so a
// person is asked again.
func (e *Ext) tryComputerKey(ctx context.Context, in hireapi.Settings) error {
	key := strings.TrimSpace(in.E2BKey)
	if key == "" {
		return nil
	}
	if e.off() {
		return errNoWorker
	}
	refused, err := e.checkComputer(ctx, key)
	switch {
	case err != nil:
		// The worker did not answer: nothing is known of the key, so no other is asked for.
		return refusal{http.StatusBadGateway, "failed", fmt.Sprintf("could not try the E2B key: %v", err)}
	case refused != "":
		return refusal{http.StatusBadRequest, errNeedsComputer.code, "E2B did not take that key: " + refused}
	}
	return nil
}
