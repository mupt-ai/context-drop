package hires

import (
	"cmp"
	"context"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"

	"contextdrop.dev/context-drop/core/hireapi"
)

// candidate is a model with what it is reached with: a key as it is, or one of from's saved credentials.
type candidate struct {
	model hireapi.Model
	key   string
	// from is whose saved credential it is on, and sub that credential where it is a subscription.
	from string
	sub  *savedKey
}

// chooseModel works out what a hire thinks with from what it asks for: a key of its own, the key it had before,
// saved credentials, or the server's. who is the person asking, whose subscriptions it may be put on, and fresh is
// set for a hire being made. It tries the model, so a wrong key fails here and not on the first message.
func (e *Ext) chooseModel(ctx context.Context, org string, in hireapi.Settings, was hire, who string, fresh bool) (thinking, error) {
	mind, err := e.findModel(ctx, org, in, was, who, fresh)
	mind.bindPlan(in, was)
	return mind, err
}

// findModel is chooseModel, before the choice is tied to the sign-in that pays for it.
func (e *Ext) findModel(ctx context.Context, org string, in hireapi.Settings, was hire, who string, fresh bool) (thinking, error) {
	key, model := strings.TrimSpace(in.Key), in.Model
	named := model != hireapi.Model{}
	switch {
	case in.SenderPlan && (!fresh || !e.SenderPlans || in.KeySaved || key != "" || named):
		return thinking{}, refuse("sender subscriptions require a new hire, an enabled server and no fixed model or key")
	case in.SenderPlan:
		return thinking{fromWho: senderPlan}, nil
	case was.ModelFrom == senderPlan && (named || key != "" || in.KeySaved):
		return thinking{}, refuse("a sender-funded hire cannot switch payment modes")
	case key != "" && (in.KeySaved || model.Credential != ""):
		return thinking{}, refuse("give it a key of its own or put it on saved credentials, not both")
	case model.Credential != "" && model.Provider == "":
		return thinking{}, refuse("name the provider for a saved credential")
	case hireapi.IsSub(was.Provider) && named && model.Provider == "" && key == "":
		// Neither the current payer's subscription nor the org's latest key is spent by inference.
		return thinking{}, refuse("name the provider when changing a subscription model")
	case key == "" && !in.KeySaved && !named && (was.KeySealed != "" || was.ModelFrom != "" || untaken(was.Provider)):
		return was.thinking(), nil
	}

	sameProvider := cmp.Or(model.Provider, was.Provider) == was.Provider
	if named && key == "" && !in.KeySaved && model.Credential == "" && was.ModelFrom != "" && was.Credential != "" && sameProvider {
		model.Provider, model.Credential = was.Provider, was.Credential
	}
	_, keyed := hireapi.DefaultModels[was.Provider]
	scope := payerScope(in, was, who, model)
	var got candidate
	var found bool
	var err error
	// saved looks for a saved credential for provider, where none was found yet. missing is what to say with none.
	saved := func(provider string, model hireapi.Model) {
		if !found && err == nil {
			got, found, err = e.savedChoice(org, scope, provider, model)
		}
	}
	var missing error
	switch {
	case key != "":
		if !named && (keyed || was.Provider == "") {
			model = was.Model // a key alone keeps the model it is on, unless that is a subscription's
		}
		return e.tried(ctx, candidate{model: model, key: key}, "")
	case in.KeySaved || model.Credential != "":
		if !named && (keyed || hireapi.IsSub(was.Provider)) {
			saved(was.Provider, was.Model)
		}
		saved(model.Provider, model)
		missing = refuse("nothing is saved for it to think with: save a key with `cdrop hire credentials set --org --key KEY`, or sign in to a plan you pay for with `cdrop hire credentials connect`")
	case !named:
		if fresh {
			saved("", model)
		}
		if !found && err == nil && e.Key != "" {
			return thinking{}, nil
		}
		missing = refusal{http.StatusBadRequest, "key_required", "this server has no model of its own for hires, so you bring one: give a key from Anthropic, OpenAI, Google, xAI, Meta, OpenRouter, or Dari with --key, or save one for shared agents with `cdrop hire credentials set --org --key KEY`"}
	case keyed && was.KeySealed != "" && sameProvider:
		// Another model of the provider it has a key for.
		if model.BaseURL != "" && endpoint(model.BaseURL) != was.BaseURL {
			return thinking{}, refuse("supply a new key to change endpoints")
		}
		model.Provider, model.BaseURL = was.Provider, was.BaseURL
		if key, err = e.host.Unseal(was.KeySealed); err != nil {
			return thinking{}, err
		}
		return e.tried(ctx, candidate{model: model, key: key}, was.KeySealed)
	default:
		if was.ModelFrom != "" && was.ModelFrom == scope && sameProvider {
			saved(was.Provider, model)
		}
		saved(model.Provider, model)
		missing = refuse("choosing a model takes a key for it: add --key, or save one with `cdrop hire credentials set --org --key KEY`")
		if hireapi.IsSub(model.Provider) {
			missing = refuse("you have no %s subscription connected: connect one under Credentials in the console, or with `cdrop hire credentials connect`", e.subName(ctx, model.Provider))
		}
	}
	switch {
	case err != nil:
		return thinking{}, err
	case !found:
		return thinking{}, missing
	case got.sub != nil:
		return onSubscription(in, was, got)
	}
	return e.tried(ctx, got, "")
}

func endpoint(url string) string { return strings.TrimRight(strings.TrimSpace(url), "/") }

// payerScope is whose saved credentials the settings may put a hire on for model.
func payerScope(in hireapi.Settings, was hire, who string, model hireapi.Model) string {
	if hireapi.IsSub(model.Provider) && in.SharedPayer != "" && in.SharedPayer != hireapi.CredsOrg {
		return in.SharedPayer
	}
	if hireapi.IsSub(model.Provider) && in.PlanAt.IsZero() && was.Credential != "" && was.Provider == model.Provider &&
		cmp.Or(model.Credential, was.Credential) == was.Credential && !was.SharedPlanAt.IsZero() && was.ModelFrom == who && who != hireapi.CredsOrg {
		// An owner-approved edit keeps the same payer and sign-in, and never picks a new one.
		return who
	}
	return was.credentialSource(who, model.Provider)
}

// savedChoice is model on the credential scope saved for provider, or the most recent there is when provider is
// empty. found is false when none will do.
func (e *Ext) savedChoice(org, scope, provider string, model hireapi.Model) (got candidate, found bool, err error) {
	st, err := e.all(org)
	if err != nil {
		return got, false, err
	}
	k, err := e.pick(st, org, scope, cmp.Or(model.Credential, provider))
	if err != nil || k == nil || (provider != "" && k.Provider != provider) {
		return got, false, err
	}
	model.Provider = cmp.Or(model.Provider, k.Provider)
	if k.Sub != nil {
		// Its sign-in is not opened here: it goes with each message.
		model.Provider, model.Model = k.Provider, cmp.Or(model.Model, k.Model.Model)
		return candidate{model: model, from: scope, sub: k}, true, nil
	}
	if model.BaseURL == "" && model.Provider == k.Provider {
		model.BaseURL = k.BaseURL
	}
	if endpoint(model.BaseURL) != k.BaseURL {
		return got, false, nil // the org's key never follows an endpoint a hire supplies
	}
	key, err := e.host.Unseal(k.Sealed)
	if err != nil {
		return got, false, fmt.Errorf("the saved %s key could not be read, try again: %w", k.Provider, err)
	}
	return candidate{model: model, key: key, from: scope}, true, nil
}

// onSubscription puts a hire on a subscription for one of the models it lists. The model is not tried: nothing is
// spent on a plan to make a hire.
func onSubscription(in hireapi.Settings, was hire, got candidate) (thinking, error) {
	model, sub := got.model, got.sub
	confirmed := sub.At.Equal(in.PlanAt)
	if in.PlanAt.IsZero() {
		// A named account is bound to the sign-in that was confirmed for it before.
		confirmed = model.Credential == "" || model.Credential == was.Credential && was.Provider == model.Provider && got.from == was.ModelFrom &&
			!(was.SharedPlanAt.IsZero() && was.PersonalPlanAt.IsZero()) && was.matchesPlan(sub)
	}
	switch {
	case !confirmed:
		return thinking{}, refuse("Your sign-in changed. Reload and confirm your subscription again.")
	case sub.Sub.Ended:
		return thinking{}, refuse("that %s sign-in ended: %s", sub.Sub.Name, subAgain)
	case model.BaseURL != "":
		return thinking{}, refuse("a subscription has no endpoint: leave out --base-url")
	case !slices.Contains(sub.Sub.Models, model.Model):
		return thinking{}, refuse("that %s subscription does not serve %s; it serves %s", sub.Sub.Name, cmp.Or(model.Model, "a model"), cmp.Or(strings.Join(sub.Sub.Models, ", "), "none: sign in to it again"))
	}
	return thinking{model: model, fromWho: got.from}, nil
}

// tried is a choice whose model answered with its key. A key of the hire's own is sealed, unless sealed is that
// key already.
func (e *Ext) tried(ctx context.Context, got candidate, sealed string) (thinking, error) {
	if got.from == "" {
		got.model.Credential = "" // a key of its own is in no saved slot
	}
	model, err := complete(got.model, got.key)
	if err != nil {
		return thinking{}, refuse("%v", err)
	}
	if e.off() {
		return thinking{}, errNoWorker
	}
	if err := e.check(ctx, model, got.key); err != nil {
		return thinking{}, refusal{http.StatusBadGateway, "model", fmt.Sprintf("%s did not answer as %s: %v", model.Provider, model.Model, err)}
	}
	if got.from == "" && sealed == "" {
		if sealed, err = e.host.Seal(got.key); err != nil {
			return thinking{}, err
		}
	}
	return thinking{model: model, sealed: sealed, fromWho: got.from}, nil
}

// bindPlan ties what a hire thinks with to the sign-in whoever pays for it confirmed, and frees it from one it
// has left. An edit that confirms nothing keeps the one it had, on the same subscription.
func (t *thinking) bindPlan(in hireapi.Settings, was hire) {
	t.sharedPlanAt, t.personalPlanAt = time.Time{}, time.Time{}
	switch {
	case !hireapi.IsSub(t.model.Provider):
	case in.PlanAt.IsZero() && (t.fromWho != was.ModelFrom || t.model.Slot() != was.Slot()):
	case in.PlanAt.IsZero():
		t.sharedPlanAt, t.personalPlanAt = was.SharedPlanAt, was.PersonalPlanAt
	case in.SharedPayer != "":
		t.sharedPlanAt = in.PlanAt.UTC()
	case t.model.Credential != "":
		t.personalPlanAt = in.PlanAt.UTC()
	}
}
