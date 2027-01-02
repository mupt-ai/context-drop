package hires

import (
	"context"
	"contextdrop.dev/context-drop/modkit"
	"contextdrop.dev/context-drop/mods/hires/api"
	"contextdrop.dev/context-drop/mods/hires/plans"
	"encoding/base64"
	"errors"
	"path/filepath"
	"strings"
)

// The directory and key belong to exactly one server. The adapter is trusted
// operator code, not an executable or URL selected by an account holder.
func PlanEnvironment(get func(string) string) (*plans.Vault, error) {
	dir, exe, encoded := get("HIRE_PLANS_DIR"), get("HIRE_PLANS_ADAPTER"), get("HIRE_PLANS_KEY")
	if dir == "" && exe == "" && encoded == "" {
		return nil, nil
	}
	key, err := base64.StdEncoding.DecodeString(encoded)
	if err != nil || len(key) != 32 || !filepath.IsAbs(dir) || !filepath.IsAbs(exe) {
		return nil, errors.New("hire plans require absolute vault and adapter paths and a base64 encoded 32-byte key")
	}
	return plans.New(dir, exe, key)
}

type startPlan struct {
	Provider string `json:"provider"`
	Label    string `json:"label"`
}
type finishPlan struct {
	Attempt string `json:"attempt"`
}
type renamePlan struct {
	ID    string `json:"id"`
	Label string `json:"label"`
}
type planChange struct {
	OK bool `json:"ok"`
}
type planRequest struct {
	ID       string          `json:"id"`
	Lease    string          `json:"lease"`
	Messages []plans.Message `json:"messages"`
}
type planAnswer struct {
	Text string `json:"text"`
}

func planPerson(c modkit.Context) bool {
	id := c.Caller()
	return id == c.Invoker() && !id.Provider && id.Namespace == c.Self().Namespace && strings.HasPrefix(id.ID, "person:") && principal.MatchString(id.ID)
}
func personal[I, O any](desc string, fn func(context.Context, string, I) (O, error)) modkit.Method {
	return modkit.Handle(desc, func(c modkit.Context, in I) (O, error) {
		var zero O
		if !planPerson(c) {
			return zero, &modkit.Error{Code: "denied", Message: "personal accounts require a direct sign-in"}
		}
		out, err := fn(c, c.Caller().ID, in)
		if err != nil {
			return zero, &modkit.Error{Code: "unavailable", Message: "subscription operation unavailable"}
		}
		return out, nil
	})
}

func WithPlans(d modkit.Definition, v *plans.Vault) modkit.Definition {
	check := func(c modkit.Context, model string) error {
		model = strings.TrimSpace(model)
		if strings.HasPrefix(model, "plan:") && (v == nil || !planPerson(c) || v.Validate(c, c.Caller().ID, model) != nil) {
			return invalid("select an available model from your own subscription")
		}
		return nil
	}
	d.Methods["create"] = modkit.Handle(d.Methods["create"].Description, func(c modkit.Context, in api.CreateInput) (api.Hire, error) {
		if err := check(c, in.Model); err != nil {
			return api.Hire{}, err
		}
		return create(c, in)
	})
	d.Methods["update"] = modkit.Handle(d.Methods["update"].Description, func(c modkit.Context, in api.Settings) (api.Hire, error) {
		if err := check(c, in.Model); err != nil {
			return api.Hire{}, err
		}
		return update(c, in)
	})
	if v == nil {
		return d
	}
	d.Methods["plans"] = personal("List your personal model subscriptions", func(c context.Context, owner string, _ struct{}) (plans.Catalog, error) { return v.List(c, owner) })
	d.Methods["planStart"] = personal("Start provider sign-in for your own account", func(c context.Context, owner string, in startPlan) (plans.Challenge, error) {
		return v.Start(c, owner, in.Provider, in.Label)
	})
	d.Methods["planFinish"] = personal("Check your provider sign-in", func(c context.Context, owner string, in finishPlan) (plans.Progress, error) {
		return v.Finish(c, owner, in.Attempt)
	})
	d.Methods["planRename"] = personal("Rename your model subscription", func(c context.Context, owner string, in renamePlan) (planChange, error) {
		err := v.Rename(c, owner, in.ID, in.Label)
		return planChange{err == nil}, err
	})
	d.Methods["planRemove"] = personal("Disconnect your model subscription", func(c context.Context, owner string, in api.ByID) (planChange, error) {
		err := v.Remove(c, owner, in.ID)
		return planChange{err == nil}, err
	})
	d.Methods["planComplete"] = modkit.Handle("Run a model step on the current hire lease", func(c modkit.Context, in planRequest) (planAnswer, error) {
		var zero planAnswer
		if c.Caller() != c.Invoker() || !uuid.MatchString(in.Lease) || len(in.Messages) < 2 || len(in.Messages) > 10 {
			return zero, invalid("invalid model step")
		}
		total := 0
		for i, m := range in.Messages {
			total += len(m.Content)
			if total > 512<<10 || (i == 0 && m.Role != "system") || (i > 0 && m.Role != "user" && m.Role != "assistant") {
				return zero, invalid("invalid model conversation")
			}
		}
		// The lease fixes the account, model, and payer; the worker supplies none.
		use, err := one[struct{ Owner, Model string }](c, "planComplete", args{"id": in.ID, "lease": in.Lease})
		if err != nil {
			return zero, err
		}
		answer, err := v.Complete(c, use.Owner, use.Model, in.Messages)
		if err != nil {
			return zero, &modkit.Error{Code: "unavailable", Message: "model completion unavailable"}
		}
		return planAnswer{answer}, nil
	})
	return d
}
