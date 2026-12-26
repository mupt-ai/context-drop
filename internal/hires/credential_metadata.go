package hires

import (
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

// Metadata is computed when a key is sealed. Old keys do not need to be opened just to list them.
type keyMetadata struct {
	ModelIDs    []string `json:"model_ids,omitempty"`
	Label       string   `json:"label,omitempty"`
	LastFour    string   `json:"last_four,omitempty"`
	Fingerprint string   `json:"fingerprint,omitempty"`
	Unchecked   bool     `json:"unchecked,omitempty"`
}

func describeKey(key string) keyMetadata {
	// Don't disclose part of a short key. Provider keys are printable ASCII.
	if len(key) < 16 {
		return keyMetadata{}
	}
	meta := keyMetadata{Fingerprint: digest(key)}
	if end := key[len(key)-4:]; strings.IndexFunc(end, func(r rune) bool { return r < 33 || r > 126 }) == -1 {
		meta.LastFour = end
	}
	return meta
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

func (e *Ext) handleWebRenameCredential(w http.ResponseWriter, r *http.Request, c extensionapi.WebCaller) {
	scope, slot := r.PathValue("whose"), r.PathValue("kind")
	if scope != "mine" && scope != CredsOrg {
		extensionapi.WriteError(w, http.StatusNotFound, "not_found", "saved credentials are mine or org")
		return
	}
	id, ok := webCreds(w, c, scope == CredsOrg)
	if !ok {
		return
	}
	var in struct {
		Label    string     `json:"label"`
		At       *time.Time `json:"at"`
		ModelIDs *[]string  `json:"model_ids,omitempty"`
	}
	if !extensionapi.Decode(w, r, &in) {
		return
	}
	label, ok := credentialLabel(in.Label)
	if !ok || in.At == nil {
		bad(w, "enter a name of up to 80 characters and the credential version")
		return
	}
	var models []string
	if in.ModelIDs != nil {
		var err error
		if models, err = credentialModelIDs(*in.ModelIDs); err != nil {
			bad(w, "%s", err)
			return
		}
	}
	err := e.changeCreds(c.Org, id, "", func(cr *creds) error {
		at, exists := credentialAt(cr, slot)
		if !exists || !at.Equal(*in.At) {
			return errCredentialChanged
		}
		if in.ModelIDs != nil {
			key := cr.Keys[slot]
			if id != CredsOrg || key == nil || key.Provider != custom {
				return errCredentialModels
			}
			key.Meta.ModelIDs = models
		}
		if slot == KindE2B {
			cr.E2BMeta.Label = label
		} else {
			cr.Keys[slot].Meta.Label = label
		}
		return nil
	})
	if credsChanged(w, err) {
		e.webCredsAnswer(w, r, c, id, "renamed")
	}
}
