package auth

import (
	"net/http"
	"regexp"

	"contextdrop.dev/context-drop/modkit"
	storage "contextdrop.dev/context-drop/mods/storage/api"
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
	rows, err := storage.Query[[]string](ctx, "saveConsolePins", args{"person": c.PersonID, "previous": input.Previous, "pins": input.Pins})
	if err != nil {
		w.WriteHeader(http.StatusServiceUnavailable)
		return
	}
	if len(rows) == 0 {
		w.WriteHeader(http.StatusPreconditionFailed)
		return
	}
	respond(w, args{"pins": rows[0]})
}

type pinUpdate struct {
	Session  string   `json:"session"`
	Previous []string `json:"previous"`
	Pins     []string `json:"pins"`
}

func consolePinsInput(r *http.Request, session string) (pinUpdate, int) {
	var in pinUpdate
	if !decode(r, &in) || !validPins(in.Previous) || !validPins(in.Pins) {
		return pinUpdate{}, http.StatusBadRequest
	}
	// An old tab must not overwrite a newly signed-in person's preferences.
	if in.Session != session {
		return pinUpdate{}, http.StatusConflict
	}
	return in, http.StatusOK
}

func validPins(pins []string) bool {
	if pins == nil || len(pins) > 8 {
		return false
	}
	seen := map[string]bool{}
	for _, name := range pins {
		if !pinName.MatchString(name) || seen[name] {
			return false
		}
		seen[name] = true
	}
	return true
}
