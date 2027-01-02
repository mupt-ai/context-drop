package auth

import (
	"net/http"
	"regexp"

	"contextdrop.dev/context-drop/modkit"
)

var pinName = regexp.MustCompile(`^[a-z][a-z0-9-]{0,39}$`)

func (cfg Config) saveConsolePins(ctx modkit.Context, w http.ResponseWriter, r *http.Request) {
	if r.Header.Get("Origin") != cfg.PublicURL {
		w.WriteHeader(http.StatusForbidden)
		return
	}
	c, err := current(ctx, r)
	if err != nil {
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 4096)
	input, status := consolePinsInput(r, c.ID)
	if status != http.StatusOK {
		w.WriteHeader(status)
		return
	}
	pins, err := one[[]string](ctx, "saveConsolePins", args{"person": c.PersonID, "pins": input})
	if err != nil {
		w.WriteHeader(http.StatusServiceUnavailable)
		return
	}
	respond(w, args{"pins": pins})
}

func consolePinsInput(r *http.Request, session string) ([]string, int) {
	var in struct {
		Session string   `json:"session"`
		Pins    []string `json:"pins"`
	}
	if !decode(r, &in) || in.Pins == nil || len(in.Pins) > 8 {
		return nil, http.StatusBadRequest
	}
	// An old tab must not overwrite a newly signed-in person's preferences.
	if in.Session != session {
		return nil, http.StatusConflict
	}
	seen := map[string]bool{}
	for _, name := range in.Pins {
		if !pinName.MatchString(name) || seen[name] {
			return nil, http.StatusBadRequest
		}
		seen[name] = true
	}
	return in.Pins, http.StatusOK
}
