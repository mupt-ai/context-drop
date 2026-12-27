package hires

import (
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"

	"contextdrop.dev/context-drop/extensionapi"
)

// model works out the model a hire runs with from what it asks for: a key of its own, the key it
// had before, saved credentials, or the server's. who is the person asking, whose saved credentials it may be
// put on beside the org's (see credentialSource), and fresh is set for one being made. It tries the model, so a wrong
// key fails here and not on the first message. It returns the model, the sealed key (empty for none of its
// own), and whose saved credentials it thinks with (empty for none).
func (e *Ext) model(w http.ResponseWriter, r *http.Request, org string, in Settings, was hire, who string, fresh bool) (Model, string, string, bool) {
	if in.SenderPlan {
		if !fresh || !e.SenderPlans || in.KeySaved || in.Key != "" || in.Model != (Model{}) {
			bad(w, "sender subscriptions require a new hire, an enabled server and no fixed model or key")
			return Model{}, "", "", false
		}
		return in.Model, "", senderPlan, true
	}
	if was.ModelFrom == senderPlan && (in.Model != (Model{}) || in.Key != "" || in.KeySaved) {
		bad(w, "a sender-funded hire cannot switch payment modes")
		return Model{}, "", "", false
	}
	key, model := strings.TrimSpace(in.Key), in.Model
	if key != "" && (in.KeySaved || model.Credential != "") {
		bad(w, "give it a key of its own or put it on saved credentials, not both")
		return Model{}, "", "", false
	}
	if model.Credential != "" && model.Provider == "" {
		bad(w, "name the provider for a saved credential")
		return Model{}, "", "", false
	}
	named := model != Model{}
	// A partial model edit must neither spend the current payer's subscription
	// by inference nor fall through to the most recent organization key.
	if isSub(was.Provider) && named && model.Provider == "" && key == "" {
		bad(w, "name the provider when changing a subscription model")
		return Model{}, "", "", false
	}
	// wasKeyed is whether it was on a provider a key is for, and wasTaken on one this server takes at all. What
	// was kept for one it does not take is never used as a key for another.
	_, wasKeyed := defaultModels[was.Provider]
	wasTaken := wasKeyed || isSub(was.Provider)
	wasKey, wasFrom := was.KeySealed, was.ModelFrom
	if untaken(was.Provider) {
		wasKey, wasFrom = "", ""
	}
	// from is whose saved key it comes to think with.
	// sub is the subscription of theirs it comes to think with instead, where that is what was found.
	from := ""
	var sub *savedKey
	// unread is what was saved not being readable when it was looked for: nothing is then decided as if
	// nothing were saved, and unreadable answers for it.
	var unread error
	unreadable := func() bool {
		if unread != nil {
			extensionapi.WriteError(w, http.StatusInternalServerError, "failed", unread.Error())
		}
		return unread != nil
	}
	scope := was.credentialSource(who, model.Provider)
	if isSub(model.Provider) && in.sharedPayer != "" && in.sharedPayer != CredsOrg {
		scope = in.sharedPayer
	} else if isSub(model.Provider) && in.PlanAt.IsZero() && was.Credential != "" && was.Provider == model.Provider &&
		firstOf(model.Credential, was.Credential) == was.Credential && !was.SharedPlanAt.IsZero() && was.ModelFrom == who && who != CredsOrg {
		// The approved CLI edit may keep the same payer and sign-in, not pick a new one.
		scope = who
	}
	saved := func(provider string) bool {
		// Once something saved could not be read, nothing else is looked for in its place.
		if unread != nil {
			return false
		}
		st, err := e.all(org)
		if err != nil {
			unread = err
			return false
		}
		k, err := e.pick(st, org, scope, firstOf(model.Credential, provider))
		if err != nil {
			unread = err
			return false
		}
		if k == nil || (provider != "" && k.Provider != provider) {
			return false
		}
		if k.Sub != nil {
			// A subscription is not opened here: it is named, and its sign-in goes with each message.
			sub, from, model.Provider = k, scope, k.Provider
			if model.Model == "" {
				model.Model = k.Model.Model
			}
			return true
		}
		plain, err := e.host.Unseal(k.Sealed)
		if err != nil {
			// A key that is saved and cannot be opened is not a key that was never saved.
			unread = fmt.Errorf("the saved %s key could not be read, try again: %w", k.Provider, err)
			return false
		}
		key, from = plain, scope
		if model.Provider == "" {
			model.Provider = k.Provider
		}
		if model.BaseURL == "" && model.Provider == k.Provider {
			model.BaseURL = k.BaseURL
		}
		// An org key never follows an endpoint supplied by a hire. Validate
		// the hire's own model, not a model recorded by an older key save.
		if strings.TrimRight(strings.TrimSpace(model.BaseURL), "/") != k.BaseURL {
			return false
		}
		return true
	}
	if named && key == "" && !in.KeySaved && model.Credential == "" && was.Credential != "" &&
		firstOf(model.Provider, was.Provider) == was.Provider {
		model.Provider, model.Credential = was.Provider, was.Credential
	}
	var err error
	switch {
	case key != "":
	case in.KeySaved || model.Credential != "":
		// With no model named, it stays on the one it has where a key is saved for its provider.
		stays := false
		if !named && wasTaken {
			if model = was.Model; saved(was.Provider) {
				stays = true
			} else {
				model = Model{}
			}
		}
		if !stays && !saved(model.Provider) {
			if unreadable() {
				return Model{}, "", "", false
			}
			bad(w, "nothing is saved for it to think with: save a key with `cdrop hire credentials set --org --key KEY`, or sign in to a plan you pay for with `cdrop hire credentials connect`")
			return Model{}, "", "", false
		}
	case !named && (was.KeySealed != "" || was.ModelFrom != "" || untaken(was.Provider)):
		// Nothing about the model changes, on a provider this server does not take either: it stays there,
		// saying so, until it is given another.
		return was.Model, was.KeySealed, was.ModelFrom, true
	case !named && fresh && saved(""):
		// A new agent given nothing thinks with what was saved.
	case !named && e.Key != "":
		if unreadable() {
			return Model{}, "", "", false
		}
		return was.Model, "", "", true
	case !named:
		if unreadable() {
			return Model{}, "", "", false
		}
		extensionapi.WriteError(w, http.StatusBadRequest, "key_required", "this server has no model of its own for hires, so you bring one: give a key from Anthropic, OpenAI, Google, xAI, Meta, OpenRouter, or Dari with --key, or save one for shared agents with `cdrop hire credentials set --org --key KEY`")
		return Model{}, "", "", false
	case wasKey != "" && firstOf(model.Provider, was.Provider) == was.Provider && !isSub(model.Provider):
		if model.BaseURL != "" && strings.TrimRight(strings.TrimSpace(model.BaseURL), "/") != was.BaseURL {
			bad(w, "supply a new key to change endpoints")
			return Model{}, "", "", false
		}
		model.Provider, model.BaseURL = was.Provider, was.BaseURL
		if key, err = e.host.Unseal(wasKey); err != nil {
			extensionapi.WriteError(w, http.StatusInternalServerError, "failed", err.Error())
			return Model{}, "", "", false
		}
	case wasFrom != "" && wasFrom == scope && firstOf(model.Provider, was.Provider) == was.Provider && saved(was.Provider):
		// Another model of the provider whose saved key it thinks with.
	case saved(model.Provider):
		// Another provider's model takes that provider's saved key, of the org's or of whoever asks.
	case isSub(model.Provider):
		if unreadable() {
			return Model{}, "", "", false
		}
		bad(w, "you have no %s subscription connected: connect one under Credentials in the console, or with `cdrop hire credentials connect`", e.subName(r.Context(), model.Provider))
		return Model{}, "", "", false
	default:
		if unreadable() {
			return Model{}, "", "", false
		}
		bad(w, "choosing a model takes a key for it: add --key, or save one with `cdrop hire credentials set --org --key KEY`")
		return Model{}, "", "", false
	}
	if sub != nil {
		// A subscription serves the models it lists, and is not tried: nothing is spent on a plan to make a hire.
		switch {
		case !in.PlanAt.IsZero() && !sub.At.Equal(in.PlanAt), model.Credential != "" && in.PlanAt.IsZero() &&
			(model.Credential != was.Credential || was.Provider != model.Provider || from != was.ModelFrom ||
				(was.SharedPlanAt.IsZero() && was.PersonalPlanAt.IsZero()) || !was.matchesPlan(sub)):
			bad(w, "Your sign-in changed. Reload and confirm your subscription again.")
		case sub.Sub.Ended:
			bad(w, "that %s sign-in ended: %s", sub.Sub.Name, subAgain)
		case model.BaseURL != "":
			bad(w, "a subscription has no endpoint: leave out --base-url")
		case !slices.Contains(sub.Sub.Models, model.Model):
			bad(w, "that %s subscription does not serve %s; it serves %s", sub.Sub.Name, firstOf(model.Model, "a model"), firstOf(strings.Join(sub.Sub.Models, ", "), "none: sign in to it again"))
		default:
			return Model{Provider: sub.Provider, Model: model.Model, Credential: model.Credential}, "", from, true
		}
		return Model{}, "", "", false
	}
	if !named && from == "" && (was.Provider == "" || wasKeyed) {
		// A key alone on one that was on a subscription is a key for its own provider.
		model = was.Model
	}
	if model, err = model.complete(key); err != nil {
		bad(w, "%v", err)
		return Model{}, "", "", false
	}
	if e.off() {
		noWorker(w)
		return Model{}, "", "", false
	}
	_ = http.NewResponseController(w).SetWriteDeadline(time.Now().Add(2 * time.Minute))
	if err := e.check(r.Context(), model, key); err != nil {
		extensionapi.WriteError(w, http.StatusBadGateway, "model", fmt.Sprintf("%s did not answer as %s: %v", model.Provider, model.Model, err))
		return Model{}, "", "", false
	}
	if from != "" {
		return model, "", from, true
	}
	sealed, err := e.host.Seal(key)
	if err != nil {
		extensionapi.WriteError(w, http.StatusInternalServerError, "failed", err.Error())
		return Model{}, "", "", false
	}
	return model, sealed, "", true
}
