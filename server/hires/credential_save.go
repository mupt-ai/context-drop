package hires

import (
	"context"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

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

// saveKeys tries the keys given and saves them as the org's. console limits the endpoints a key may be sent to.
func (e *Ext) saveKeys(ctx context.Context, org string, in SaveCredentials, op credentialWrite, console bool) error {
	key, e2b := strings.TrimSpace(in.Key), strings.TrimSpace(in.E2BKey)
	switch {
	case !in.Org:
		return refuse("API keys can only be saved for the organization; use --org")
	case key == "" && e2b == "":
		return refuse("give a key to save: one for a model, or an E2B key for agents' computers")
	case op.active() && key != "" && e2b != "":
		return refuse("add or replace one credential at a time")
	case op.ModelIDs != nil && (e2b != "" || in.Provider != custom):
		return errCredentialModels
	case e.off():
		return errNoWorker
	}
	st, err := e.all(org)
	if err != nil {
		return err
	}
	var k *savedKey
	slot := ""
	if key != "" {
		dest, err := (Model{Provider: in.Provider, BaseURL: in.BaseURL}).providerEndpoint(key)
		if err != nil {
			return refuse("%v", err)
		}
		slot = firstOf(op.ID, dest.Provider)
		if op.Add {
			slot = newID()
		}
		// Whether it may be saved, and where it goes, is settled before the key is sent anywhere.
		if err := op.checkKey(st.Creds[CredsOrg], slot, dest); err != nil {
			return err
		}
		if console && !allowedCredentialEndpoint(dest) {
			return refuse("this endpoint is not enabled for new credentials on this server")
		}
		if k, err = e.triedKey(ctx, dest, key); err != nil {
			return err
		}
	}
	sealedE2B := ""
	if e2b != "" {
		if err := op.checkE2B(st.Creds[CredsOrg]); err != nil {
			return err
		}
		if err := e.tryComputerKey(ctx, Settings{E2BKey: e2b}); err != nil {
			return err
		}
		if sealedE2B, err = e.host.Seal(e2b); err != nil {
			return err
		}
	}
	// had is the E2B key this one takes the place of.
	had := ""
	err = e.changeCreds(org, CredsOrg, "", func(cr *creds) error {
		had = ""
		if k != nil {
			if err := op.checkKey(cr, slot, k.Model); err != nil {
				return err
			}
			if cr.Keys == nil {
				cr.Keys = map[string]*savedKey{}
			}
			if op.Add {
				k.Meta.Label, k.Meta.ModelIDs = op.Label, op.ModelIDs
			} else if old := cr.Keys[slot]; old != nil {
				k.Meta.Label, k.Meta.ModelIDs = old.Meta.Label, old.Meta.ModelIDs
			}
			cr.Keys[slot] = k
		}
		if sealedE2B != "" {
			if err := op.checkE2B(cr); err != nil {
				return err
			}
			meta := describeKey(e2b)
			meta.Label = firstOf(op.Label, cr.E2BMeta.Label)
			had, cr.E2B, cr.E2BAt, cr.E2BMeta = cr.E2B, sealedE2B, time.Now().UTC(), meta
		}
		return nil
	})
	if err != nil {
		return err
	}
	// A key to another E2B account moves the agents on it there: the computers they had are thrown away, as
	// when an agent's own key is changed.
	e.dropComputers(org, CredsOrg, had)
	e.wake()
	return nil
}

// triedKey is a model key to save, sealed, once its provider did not refuse it. One the provider could not say
// anything of is marked unchecked.
func (e *Ext) triedKey(ctx context.Context, dest Model, key string) (*savedKey, error) {
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	var res struct {
		Checked bool   `json:"checked"`
		Failed  string `json:"failed"`
	}
	err := e.worker(ctx, "credentials/check", map[string]any{"model": workerModel(dest), "key": key}, &res)
	if err != nil || res.Failed != "" {
		return nil, refusal{http.StatusBadGateway, "model", "could not validate the API key; check the key and endpoint and try again"}
	}
	sealed, err := e.host.Seal(key)
	if err != nil {
		return nil, err
	}
	meta := describeKey(key)
	meta.Unchecked = !res.Checked
	return &savedKey{Model: dest, Sealed: sealed, At: time.Now().UTC(), Meta: meta}, nil
}

var (
	errEndpointChange    = refuse("that key belongs to a different endpoint; remove it before saving another endpoint")
	errCredentialLimit   = refuse("this list has %d saved credentials; remove one before adding another", maxSavedKeys)
	errCredentialModels  = refuse("model suggestions are only supported on custom endpoints")
	errCredentialChanged = refusal{http.StatusConflict, "credential_changed", "that credential changed; reload the list and try again"}
	errNoCredential      = refusal{http.StatusNotFound, "not_found", "nothing of that kind is saved"}
)

// unsave takes one of whose saved credentials away, by kind. The computers of the agents on an E2B key are
// thrown away while there is a key to do it with. Agents on what went get no answer until they are given another, and
// their pages say why.
func (e *Ext) unsave(org, id, kind string, expected *time.Time) error {
	kind = strings.TrimSpace(kind)
	e2b := ""
	err := e.changeCreds(org, id, "", func(cr *creds) error {
		e2b = ""
		if expected != nil {
			at, exists := credentialAt(cr, kind)
			if !exists || !at.Equal(*expected) {
				return errCredentialChanged
			}
		}
		switch {
		case kind == KindE2B && cr.E2B != "":
			e2b, cr.E2B, cr.E2BAt, cr.E2BMeta = cr.E2B, "", time.Time{}, keyMetadata{}
		case cr.Keys[kind] != nil:
			delete(cr.Keys, kind)
			// A sign-in to it that they started and have not finished does not bring it back.
			if cr.SubStart != nil && cr.SubStart.slot() == kind {
				cr.SubStart = nil
			}
		default:
			return errNoCredential
		}
		return nil
	})
	if err == nil {
		e.dropComputers(org, id, e2b)
	}
	return err
}

// credentialWrite is what a console save adds or replaces. A replacement names the slot, and when it was last
// saved as the owner saw it. A save from the terminal is neither: it puts the key in its provider's own slot.
type credentialWrite struct {
	Add      bool       `json:"add,omitempty"`
	ID       string     `json:"id,omitempty"`
	At       *time.Time `json:"at,omitempty"`
	Label    string     `json:"label,omitempty"`
	ModelIDs []string   `json:"model_ids,omitempty"`
}

func (op credentialWrite) active() bool { return op.Add || op.ID != "" }

func credentialLabel(label string) (string, bool) {
	label = strings.TrimSpace(label)
	return label, label != "" && utf8.RuneCountInString(label) <= 80 && strings.IndexFunc(label, unicode.IsControl) == -1
}

// check refuses a write that is neither an addition nor a replacement, and tidies its label and model IDs.
func (op *credentialWrite) check() error {
	var ok bool
	var err error
	switch {
	case op.Add && op.ID == "" && op.At == nil:
		if op.Label, ok = credentialLabel(op.Label); !ok {
			return refuse("enter a name of up to 80 characters")
		}
		op.ModelIDs, err = credentialModelIDs(op.ModelIDs)
		return err
	case !op.Add && op.Label == "" && op.ModelIDs == nil && (op.ID != "") == (op.At != nil):
		return nil
	}
	return refuse("name a new credential or choose a saved credential to replace")
}

// A curated list suggests model IDs; it is not an authorization allowlist.
func credentialModelIDs(ids []string) ([]string, error) {
	if len(ids) > 64 {
		return nil, refuse("list up to 64 model IDs")
	}
	var out []string
	for _, id := range ids {
		if id == "" || len(id) > 256 || strings.IndexFunc(id, func(r rune) bool { return unicode.IsSpace(r) || unicode.IsControl(r) }) != -1 {
			return nil, refuse("a model ID must be nonempty and contain no whitespace")
		}
		if !slices.Contains(out, id) {
			out = append(out, id)
		}
	}
	return out, nil
}

const maxSavedKeys = 64

func (op credentialWrite) checkKey(cr *creds, slot string, dest Model) error {
	if slot == KindE2B {
		return errCredentialChanged
	}
	if cr == nil {
		cr = &creds{}
	}
	old := cr.Keys[slot]
	if op.Add && len(cr.Keys) >= maxSavedKeys {
		return errCredentialLimit
	}
	if op.Add && old != nil || op.ID != "" && (old == nil || !old.At.Equal(*op.At)) {
		return errCredentialChanged
	}
	if old != nil && (old.Sub != nil || old.Provider != dest.Provider || old.BaseURL != dest.BaseURL) {
		return errEndpointChange
	}
	return nil
}

func (op credentialWrite) checkE2B(cr *creds) error {
	at, exists := credentialAt(cr, KindE2B)
	if op.Add && exists || op.ID != "" && (op.ID != KindE2B || !exists || !at.Equal(*op.At)) {
		return errCredentialChanged
	}
	return nil
}

func credentialHosts() []string {
	if raw := strings.TrimSpace(os.Getenv("CONTEXT_DROP_CREDENTIAL_ENDPOINT_HOSTS")); raw != "" {
		return strings.Split(strings.ToLower(raw), ",")
	}
	return nil
}

func allowedCredentialEndpoint(dest Model) bool {
	if dest.BaseURL == "" {
		return true
	}
	u, err := url.Parse(dest.BaseURL)
	if err != nil || u.Scheme != "https" || u.User != nil || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" {
		return false
	}
	host := strings.ToLower(u.Hostname())
	if port := u.Port(); port != "" && port != "443" {
		host = strings.ToLower(u.Host)
	}
	if dest.Provider == dari && host == "routing.dari.dev" {
		return true
	}
	return slices.ContainsFunc(credentialHosts(), func(entry string) bool { return strings.TrimSpace(entry) == host })
}
