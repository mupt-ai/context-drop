package hires

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"contextdrop.dev/context-drop/extensionapi"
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

// save tries the keys given and saves them as whose. It reports whether it did; when not, it has answered.
func (e *Ext) save(w http.ResponseWriter, r *http.Request, org, id, name string, in SaveCredentials, op credentialWrite, console bool) bool {
	if !in.Org || id != CredsOrg {
		bad(w, "API keys can only be saved for the organization; use --org")
		return false
	}
	key, e2b := strings.TrimSpace(in.Key), strings.TrimSpace(in.E2BKey)
	if op.active() && (key == "") == (e2b == "") {
		bad(w, "add or replace one credential at a time")
		return false
	}
	if key == "" && e2b == "" {
		bad(w, "give a key to save: one for a model, or an E2B key for agents' computers")
		return false
	}
	if op.ModelIDs != nil && (e2b != "" || in.Provider != custom) {
		return credsChanged(w, errCredentialModels)
	}
	models, err := credentialModelIDs(op.ModelIDs)
	if err != nil {
		bad(w, "%s", err)
		return false
	}
	if e.off() {
		noWorker(w)
		return false
	}
	var k *savedKey
	slot := KindE2B
	if key != "" {
		// Older clients sent a model. It never determines a saved key's scope.
		dest, err := (Model{Provider: in.Provider, BaseURL: in.BaseURL}).providerEndpoint(key)
		if err != nil {
			bad(w, "%v", err)
			return false
		}
		slot = dest.Provider
		if op.ID != "" {
			slot = op.ID
		}
		// Validate scope, version, and destination before sending a key anywhere.
		st, err := e.all(org)
		if err != nil {
			return credsChanged(w, err)
		}
		cr := st.Creds[id]
		if op.Add {
			slot = newID()
		}
		if err := op.checkKey(cr, slot, dest); err != nil {
			return credsChanged(w, err)
		}
		if console && !allowedCredentialEndpoint(dest) {
			bad(w, "this endpoint is not enabled for new credentials on this server")
			return false
		}
		_ = http.NewResponseController(w).SetWriteDeadline(time.Now().Add(2 * time.Minute))
		var unchecked bool
		if op.active() {
			var result struct {
				Checked bool   `json:"checked"`
				Failed  string `json:"failed"`
			}
			ctx, cancel := context.WithTimeout(r.Context(), 20*time.Second)
			err := e.worker(ctx, "credentials/check", map[string]any{"model": workerModel(dest), "key": key}, &result)
			cancel()
			if err != nil || result.Failed != "" {
				extensionapi.WriteError(w, http.StatusBadGateway, "model", "could not validate the API key; check the key and endpoint and try again")
				return false
			}
			unchecked = !result.Checked
		} else {
			// Keep the old CLI and inline checkout behavior with older workers.
			probe := dest
			probe.Model = defaultModels[dest.Provider]
			if err := e.check(r.Context(), probe, key); err != nil {
				extensionapi.WriteError(w, http.StatusBadGateway, "model", "could not validate the API key; check the key and endpoint and try again")
				return false
			}
		}
		sealed, err := e.host.Seal(key)
		if err != nil {
			extensionapi.WriteError(w, http.StatusInternalServerError, "failed", err.Error())
			return false
		}
		k = &savedKey{Model: dest, Sealed: sealed, Meta: describeKey(key)}
		k.Meta.Unchecked = unchecked
	}
	sealedE2B := ""
	if e2b != "" {
		st, err := e.all(org)
		if err != nil {
			return credsChanged(w, err)
		}
		if !credsChanged(w, op.checkE2B(st.Creds[id])) {
			return false
		}
		if !e.validateSavedE2B(w, r, e2b) {
			return false
		}
		if sealedE2B, err = e.host.Seal(e2b); err != nil {
			extensionapi.WriteError(w, http.StatusInternalServerError, "failed", err.Error())
			return false
		}
	}
	// had is the E2B key this one takes the place of.
	had := ""
	err = e.changeCreds(org, id, name, func(cr *creds) error {
		had = ""
		if k != nil {
			if cr.Keys == nil {
				cr.Keys = map[string]*savedKey{}
			}
			if err := op.checkKey(cr, slot, k.Model); err != nil {
				return err
			}
			if old := cr.Keys[slot]; old != nil {
				k.Meta.Label, k.Meta.ModelIDs = old.Meta.Label, old.Meta.ModelIDs
			}
			if op.Add {
				k.Meta.Label, k.Meta.ModelIDs = op.Label, models
			}
			k.At = time.Now().UTC()
			cr.Keys[slot] = k
		}
		if sealedE2B != "" {
			if err := op.checkE2B(cr); err != nil {
				return err
			}
			meta := describeKey(e2b)
			meta.Label = cr.E2BMeta.Label
			if op.Add {
				meta.Label = op.Label
			}
			had, cr.E2B, cr.E2BAt, cr.E2BMeta = cr.E2B, sealedE2B, time.Now().UTC(), meta
		}
		return nil
	})
	if !credsChanged(w, err) {
		return false
	}
	// A key to another E2B account moves the agents on it there: the computers they had are thrown away, as
	// when an agent's own key is changed.
	e.dropComputers(org, id, had)
	e.wake()
	return true
}

// credsChanged answers a change to saved credentials that failed, and reports whether it was made.
var errEndpointChange = errors.New("that key belongs to a different endpoint; remove it before saving another endpoint")

func credsChanged(w http.ResponseWriter, err error) bool {
	switch {
	case errors.Is(err, errEndpointChange), errors.Is(err, errCredentialLimit), errors.Is(err, errCredentialModels):
		bad(w, "%s", err)
	case errors.Is(err, errCredentialChanged):
		extensionapi.WriteError(w, http.StatusConflict, "credential_changed", err.Error())
	case errors.Is(err, errNotMember):
		extensionapi.WriteError(w, http.StatusForbidden, "forbidden", err.Error())
	case errors.Is(err, errNoCredential):
		extensionapi.WriteError(w, http.StatusNotFound, "not_found", err.Error())
	case err != nil:
		extensionapi.WriteError(w, http.StatusInternalServerError, "failed", err.Error())
	}
	return err == nil
}

var errNoCredential = errors.New("nothing of that kind is saved")

// unsave takes one of whose saved credentials away, by kind. The computers of the agents on an E2B key are
// thrown away while there is a key to do it with. Agents on what
// went get no answer until they are given another, and their pages say why.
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

// Console adds and replacements are distinct actions. A replacement is pinned to
// the slot and rotation timestamp the owner saw. Legacy CLI puts still use the
// original provider slot, never an additional named slot.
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

func (op *credentialWrite) valid(w http.ResponseWriter) bool {
	switch {
	case op.Add && op.ID == "" && op.At == nil:
		if label, ok := credentialLabel(op.Label); ok {
			op.Label = label
			return true
		}
		bad(w, "enter a name of up to 80 characters")
	case !op.Add && op.Label == "" && op.ModelIDs == nil && (op.ID != "") == (op.At != nil):
		return true
	default:
		bad(w, "name a new credential or choose a saved credential to replace")
	}
	return false
}

// A curated list suggests model IDs; it is not an authorization allowlist.
func credentialModelIDs(ids []string) ([]string, error) {
	if len(ids) > 64 {
		return nil, errors.New("list up to 64 model IDs")
	}
	var out []string
	for _, id := range ids {
		if id == "" || len(id) > 256 || strings.IndexFunc(id, func(r rune) bool { return unicode.IsSpace(r) || unicode.IsControl(r) }) != -1 {
			return nil, errors.New("a model ID must be nonempty and contain no whitespace")
		}
		if !slices.Contains(out, id) {
			out = append(out, id)
		}
	}
	return out, nil
}

const maxSavedKeys = 64

var errCredentialLimit = errors.New("this list has 64 saved credentials; remove one before adding another")

var errCredentialModels = errors.New("model suggestions are only supported on custom endpoints")

var errCredentialChanged = errors.New("that credential changed; reload the list and try again")

func credentialAt(cr *creds, slot string) (time.Time, bool) {
	if cr != nil {
		if slot == KindE2B {
			return cr.E2BAt, cr.E2B != ""
		}
		if k := cr.Keys[slot]; k != nil {
			return k.At, true
		}
	}
	return time.Time{}, false
}

func (op credentialWrite) checkKey(cr *creds, slot string, dest Model) error {
	if slot == KindE2B {
		return errCredentialChanged
	}
	var old *savedKey
	if cr != nil {
		old = cr.Keys[slot]
	}
	if op.Add && cr != nil && len(cr.Keys) >= maxSavedKeys {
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

func (e *Ext) validateSavedE2B(w http.ResponseWriter, r *http.Request, key string) bool {
	refused, err := e.checkComputer(r.Context(), key)
	if err != nil {
		extensionapi.WriteError(w, http.StatusBadGateway, "failed", "could not validate the E2B key; try again")
		return false
	}
	if refused != "" {
		extensionapi.WriteError(w, http.StatusBadRequest, "e2b_required", "E2B did not take that key")
		return false
	}
	return true
}
