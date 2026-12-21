package hires

import (
	"errors"
	"net/http"
	"regexp"
	"slices"
	"sort"
	"strings"
	"time"

	"contextdrop.dev/context-drop/extensionapi"
	"contextdrop.dev/context-drop/internal/devin"
)

// The org owns the key and quota. Access and sessions live on each hire, not
// under its reusable name. Neither the sealed key nor the plaintext is a view.
type cloudConfig struct {
	OrgID    string `json:"org_id"`
	Sealed   string `json:"sealed"`
	Revision string `json:"revision"`
	ACU      int    `json:"acu"`
	Limit    int    `json:"limit"`
	Month    string `json:"month"`
	Used     int    `json:"used"`
}

type cloudSettings struct {
	OrgID    string   `json:"org_id"`
	APIKey   string   `json:"api_key,omitempty"`
	Revision string   `json:"revision"`
	ACU      int      `json:"acu"`
	Limit    int      `json:"limit"`
	Allowed  []string `json:"allowed"`
}

func (d cloudConfig) usage(month string) int {
	if d.Month != month {
		return 0
	}
	return d.Used
}

func cloudView(org string, st orgState) any {
	type choice struct {
		ID     string `json:"id"`
		Name   string `json:"name"`
		Starts bool   `json:"starts"`
	}
	d := st.Devin
	settings := cloudSettings{OrgID: d.OrgID, Revision: d.Revision, ACU: d.ACU, Limit: d.Limit, Allowed: []string{}}
	choices := []choice{}
	for _, h := range st.Agents {
		id := h.id(org)
		choices = append(choices, choice{id, h.preferred(), h.has("start_agent")})
		if h.Cloud != nil {
			settings.Allowed = append(settings.Allowed, id)
		}
	}
	sort.Slice(choices, func(i, j int) bool { return choices[i].Name < choices[j].Name })
	slices.Sort(settings.Allowed)
	return struct {
		cloudSettings
		Used  int      `json:"used"`
		Hires []choice `json:"hires"`
	}{settings, d.usage(time.Now().UTC().Format("2006-01")), choices}
}

// Do not accept an endpoint from the console or follow a redirect with a key.
func (e *Ext) cloudClient(id, key string) *devin.Client {
	c := devin.New(devin.Credentials{OrgID: id, APIKey: key, BaseURL: e.devinTestURL})
	c.HTTP.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	return c
}

var devinOrgID = regexp.MustCompile(`^[A-Za-z0-9_-]{1,128}$`)
var errCloudChanged = errors.New("Devin settings or hires changed; reload and try again")

func (e *Ext) webDevin(w http.ResponseWriter, r *http.Request, c extensionapi.WebCaller) {
	if _, ok := webCreds(w, c, true); !ok {
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	fail := func(status int, msg string) { extensionapi.WriteError(w, status, "devin", msg) }
	st, err := e.all(c.Org)
	if err != nil {
		fail(500, "Could not read Devin settings")
		return
	}
	if r.Method == http.MethodGet {
		extensionapi.WriteJSON(w, 200, cloudView(c.Org, st))
		return
	}
	var in cloudSettings
	if !extensionapi.Decode(w, r, &in) {
		return
	}
	d := st.Devin
	if in.Revision != d.Revision {
		fail(409, errCloudChanged.Error())
		return
	}
	disconnect := r.Method == http.MethodDelete
	if disconnect {
		in = cloudSettings{Revision: d.Revision}
		d.Sealed = ""
	} else {
		in.OrgID = strings.TrimSpace(in.OrgID)
		in.APIKey = strings.TrimSpace(in.APIKey)
		if !devinOrgID.MatchString(in.OrgID) || in.ACU < 1 || in.ACU > 10000 || in.Limit < 1 || in.Limit > 10000 {
			fail(400, "Enter a Devin organization ID and limits from 1 to 10,000")
			return
		}
		if d.OrgID != "" && d.OrgID != in.OrgID {
			fail(400, "Disconnect before changing the Devin organization")
			return
		}
		if in.APIKey != "" {
			sealed, err := e.host.Seal(in.APIKey)
			if err != nil {
				fail(503, "Configure the server token key before connecting Devin")
				return
			}
			if e.cloudClient(in.OrgID, in.APIKey).Check(r.Context()) != nil {
				fail(422, "Could not verify Devin access. Check the organization ID and API key.")
				return
			}
			d.Sealed = sealed
		} else if d.Sealed == "" {
			fail(400, "Enter a Devin API key")
			return
		}
	}
	err = e.change(c.Org, func(s *orgState) error {
		if s.Devin.Revision != in.Revision {
			return errCloudChanged
		}
		n := 0
		for _, h := range s.Agents {
			if !slices.Contains(in.Allowed, h.id(c.Org)) {
				h.Cloud = nil
				continue
			}
			n++
			if h.Cloud == nil {
				h.Cloud = &cloudAccess{Grant: newID()}
			}
		}
		if n != len(in.Allowed) {
			return errCloudChanged
		}
		// An edit (including disconnect/reconnect) must not reset a concurrent charge.
		s.Devin = cloudConfig{OrgID: in.OrgID, Sealed: d.Sealed, Revision: newID(), ACU: in.ACU, Limit: in.Limit, Used: s.Devin.Used, Month: s.Devin.Month}
		return nil
	})
	if errors.Is(err, errCloudChanged) {
		fail(409, err.Error())
		return
	}
	if err != nil {
		fail(500, "Could not save Devin settings")
		return
	}
	w.WriteHeader(http.StatusNoContent)
}
