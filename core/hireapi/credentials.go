package hireapi

import (
	"time"
)

// SavedItem is one saved credential, as it is shown: never the key.
type SavedItem struct {
	// Kind is e2b for an E2B key, a model provider's ID for its key, with
	// an optional endpoint, or for a person's
	// subscription (Subscription), its kind, with what it is called and whose account it is there.
	// ID is the stable slot, equal to Kind for the original provider slot.
	ID         string `json:"id"`
	CanReplace bool   `json:"can_replace"`
	KeyMetadata
	Kind         string `json:"kind"`
	Subscription bool   `json:"subscription,omitempty"`
	Name         string `json:"name,omitempty"`
	Account      string `json:"account,omitempty"`

	Model   string    `json:"model,omitempty"`
	BaseURL string    `json:"base_url,omitempty"`
	At      time.Time `json:"at,omitzero"`
	// UsedBy are the agents on it, by name.
	UsedBy []string `json:"used_by"`
	// Models are what a subscription serves, and Reconnect why only signing in again would serve it: "sign_in"
	// once its provider ended the sign-in.
	Models    []SubModel `json:"models,omitempty"`
	Reconnect string     `json:"reconnect,omitempty"`
}

// Credentials are what `cdrop hire credentials` shows: what the org saved, and what whoever asks did.
type Credentials struct {
	// Subscriptions are the kinds of subscription a person signs in to here, which the server then keeps.
	Subscriptions []SubKind `json:"subscriptions,omitempty"`
	// Mine are the asker's own, nil for a machine no person added. Name is what they are called.
	Mine *[]SavedItem `json:"mine,omitempty"`
	Name string       `json:"name,omitempty"`
	Org  []SavedItem  `json:"org"`
	// CanOrg is whether whoever asks may change the org's from where they ask: an owner, in the console.
	CanOrg          bool `json:"can_org"`
	CustomEndpoints bool `json:"custom_endpoints"`
	CanValidate     bool `json:"can_validate"`
}

// SaveCredentials is a key to save: a model's, an E2B key, or both. Org saves it as the org's.
type SaveCredentials struct {
	Org bool   `json:"org,omitempty"`
	Key string `json:"key,omitempty"`
	Model
	E2BKey string `json:"e2b_key,omitempty"`
}

// RemoveCredentials names one saved credential to take away, by its kind.
type RemoveCredentials struct {
	Org  bool   `json:"org,omitempty"`
	Kind string `json:"kind"`
}

// CredsOrg is whose the org's own saved credentials are. A person's are theirs by their ID.
const CredsOrg = "org"

// KindE2B is the saved E2B key, among the kinds of saved credential: the others are each model provider's ID,
// and each kind of subscription.
const KindE2B = "e2b"

// KeyMetadata is what a saved key is listed with, taken when it is sealed, so it is never opened to list it.
type KeyMetadata struct {
	ModelIDs    []string `json:"model_ids,omitempty"`
	Label       string   `json:"label,omitempty"`
	LastFour    string   `json:"last_four,omitempty"`
	Fingerprint string   `json:"fingerprint,omitempty"`
	Unchecked   bool     `json:"unchecked,omitempty"`
}
