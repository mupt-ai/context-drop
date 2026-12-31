package hires

import (
	"regexp"
	"slices"
	"strconv"
	"strings"

	"contextdrop.dev/context-drop/legacy/extensions/sdk"
	"contextdrop.dev/context-drop/legacy/hireapi"
)

var triggerLogin = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_-]{0,99}(\[bot\])?$`)

func accountField(field string) bool {
	return field == "author" || field == "assignee" || field == "reviewer" || field == "merged_by"
}

// A dialog edits one trigger and may also change the shared account.
func (c hire) triggerRevision() string {
	return hashJSON([]any{c.Triggers, c.TriggerRules, c.TriggerAccounts})
}

func (c *hire) changeFilters(in hireapi.Settings, available map[string][]sdk.TriggerSpec, st *orgState) error {
	if len(in.TriggerRules)+len(in.TriggerAccounts) == 0 {
		return nil
	}
	if in.SenderPlan || c.ModelFrom == senderPlan {
		return refuse("sender-funded hires cannot receive triggers")
	}
	for ext, login := range in.TriggerAccounts {
		supported := slices.ContainsFunc(available[ext], func(t sdk.TriggerSpec) bool {
			return slices.ContainsFunc(t.Fields, func(f sdk.TriggerField) bool { return f.Kind == "account" })
		})
		if !supported || st == nil || (login != "" && !triggerLogin.MatchString(login)) {
			return refuse("invalid trigger account")
		}
		if login == "" {
			// Validate the final set, including simultaneous removals on this save.
			for key, rules := range c.TriggerRules {
				if !strings.HasPrefix(key, ext+"/") {
					continue
				}
				if replacement, ok := in.TriggerRules[key]; ok {
					rules = replacement
				}
				for _, rule := range rules {
					for field, value := range rule {
						if value == "@self" && accountField(field) {
							return refuse("remove This Hire account conditions from %s before clearing the login", key)
						}
					}
				}
			}
		}
		for _, other := range st.Agents {
			if other != c && login != "" && strings.EqualFold(other.TriggerAccounts[ext], login) {
				return refuse("that account is already assigned to another hire")
			}
		}
		if c.TriggerAccounts == nil {
			c.TriggerAccounts = map[string]string{}
		}
		c.TriggerAccounts[ext] = login
	}
	for key, rules := range in.TriggerRules {
		ext, name, _ := strings.Cut(key, "/")
		var fields []sdk.TriggerField
		for _, spec := range available[ext] {
			if spec.Name == name && !spec.Routed {
				fields = spec.Fields
			}
		}
		if len(fields) == 0 || len(rules) > 16 || rules == nil {
			return refuse("invalid rules for %q", key)
		}
		for _, rule := range rules {
			if len(rule) == 0 {
				return refuse("add a condition to each rule")
			}
			for field, value := range rule {
				i := slices.IndexFunc(fields, func(f sdk.TriggerField) bool { return f.Name == field })
				if i < 0 || value == "" || len(value) > 256 || strings.TrimSpace(value) != value || strings.ContainsAny(value, "\n\r\x00") {
					return refuse("invalid trigger condition %q", field)
				}
				switch fields[i].Kind {
				case "number":
					if n, err := strconv.Atoi(value); err != nil || n < 1 || strconv.Itoa(n) != value {
						return refuse("enter a positive number without #")
					}
				case "repository":
					if owner, repo, ok := strings.Cut(value, "/"); !ok || owner == "" || repo == "" || strings.ContainsAny(repo, "/ ") || strings.Contains(owner, " ") {
						return refuse("enter a repository as owner/repo")
					}
				case "account":
					if value == "@self" && c.TriggerAccounts[ext] == "" {
						return refuse("set a dedicated account for This Hire")
					}
					if value != "@self" && value != "@other" && !triggerLogin.MatchString(value) {
						return refuse("enter a login without @")
					}
				case "work":
					if value != "self" && value != "other" {
						return refuse("invalid involvement")
					}
				}
			}
		}
		if c.TriggerRules == nil {
			c.TriggerRules = map[string][]hireapi.TriggerRule{}
		}
		if len(rules) == 0 {
			delete(c.TriggerRules, key)
		} else {
			c.TriggerRules[key] = rules
		}
	}
	return nil
}

// Bind delivery to the same settings that passed matching, even if the
// owner edits the rules between recipient selection and the inbox write.
func (c hire) filterID(key string) string {
	if len(c.TriggerRules[key]) == 0 {
		return ""
	}
	ext, _, _ := strings.Cut(key, "/")
	return hashJSON([]any{c.TriggerRules[key], c.TriggerAccounts[ext]})
}

func (c hire) matches(org, key string, facts *sdk.TriggerFacts, st orgState) bool {
	rules := c.TriggerRules[key]
	if len(rules) == 0 {
		return true
	}
	ext, _, _ := strings.Cut(key, "/")
	match := func(field, want string) bool {
		if field == "work" {
			if want == "self" {
				return slices.Contains(facts.Workers, c.id(org))
			}
			for _, other := range st.Agents {
				if other.id(org) != c.id(org) && slices.Contains(facts.Workers, other.id(org)) {
					return true
				}
			}
			return false
		}
		values := facts.Values[field]
		has := func(login string) bool {
			return login != "" && slices.ContainsFunc(values, func(v string) bool { return strings.EqualFold(v, login) })
		}
		switch {
		case accountField(field):
			if want == "@self" {
				return has(c.TriggerAccounts[ext])
			}
			if want == "@other" {
				for _, other := range st.Agents {
					if other.id(org) != c.id(org) && has(other.TriggerAccounts[ext]) {
						return true
					}
				}
				return false
			}
			return has(want)
		case field == "repository" || field == "label":
			return has(want)
		}
		return slices.Contains(values, want)
	}
	for _, rule := range rules {
		ok := len(rule) > 0
		for field, want := range rule {
			if !match(field, want) {
				ok = false
				break
			}
		}
		if ok {
			return true
		}
	}
	return false
}
