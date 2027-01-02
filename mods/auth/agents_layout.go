package auth

import (
	"errors"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"unicode/utf16"

	"contextdrop.dev/context-drop/modkit"
	storage "contextdrop.dev/context-drop/mods/storage/api"
)

func (cfg Config) agentsLayout(ctx modkit.Context, w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if r.Method == http.MethodPost && r.Header.Get("Origin") != cfg.PublicURL {
		w.WriteHeader(http.StatusForbidden)
		return
	}
	cookie, err := r.Cookie(SessionCookie)
	if err != nil {
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	c, err := inspect(ctx, cookie.Value)
	switch {
	case errors.Is(err, denied), err == nil && c.Kind != "session":
		w.WriteHeader(http.StatusUnauthorized)
		return
	case err != nil:
		w.WriteHeader(http.StatusServiceUnavailable)
		return
	}
	// The session in the cookie can change while this page is still open.
	if r.Header.Get("X-Console-Session") != c.ID {
		w.WriteHeader(http.StatusConflict)
		return
	}
	if r.Method == http.MethodGet {
		out, err := one[args](ctx, "agentsLayout", args{"person": c.PersonID})
		if err != nil {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		respond(w, out)
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 128<<10)
	var in struct {
		Revision string       `json:"revision"`
		Change   string       `json:"change"`
		Layout   agentsLayout `json:"layout"`
	}
	if !decode(r, &in) || !layoutChangeID.MatchString(in.Change) || !in.Layout.valid() {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	revision, err := strconv.ParseInt(in.Revision, 10, 64)
	if err != nil || revision < 0 {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	rows, err := storage.Query[args](ctx, "saveAgentsLayout", args{"person": c.PersonID, "revision": revision, "change": in.Change, "layout": in.Layout})
	if err != nil {
		w.WriteHeader(http.StatusServiceUnavailable)
		return
	}
	if len(rows) == 0 {
		w.WriteHeader(http.StatusPreconditionFailed)
		return
	}
	respond(w, rows[0])
}

type agentsLayout struct {
	Order  []string      `json:"order"`
	Groups []layoutGroup `json:"groups"`
	Pinned []string      `json:"pinned"`
	Folded []string      `json:"folded"`
}

type layoutGroup struct {
	ID      string   `json:"id"`
	Name    string   `json:"name"`
	Members []string `json:"members"`
}

const layoutUUID = `[a-f0-9]{8}(-[a-f0-9]{4}){3}-[a-f0-9]{12}`

var (
	layoutMachineID = regexp.MustCompile(`^machine:` + layoutUUID + `$`)
	layoutChangeID  = regexp.MustCompile(`^` + layoutUUID + `$`)
	layoutGroupID   = regexp.MustCompile(`^group:[0-9]{1,10}(-[0-9]{1,10}){3}$`)
)

func (l agentsLayout) valid() bool {
	if l.Groups == nil {
		return false
	}
	groups, members := map[string]bool{}, map[string]bool{}
	for _, g := range l.Groups {
		if groups[g.ID] || !layoutGroupID.MatchString(g.ID) || len(g.Members) == 0 ||
			strings.TrimSpace(g.Name) == "" || strings.ContainsRune(g.Name, 0) || len(utf16.Encode([]rune(g.Name))) > 48 {
			return false
		}
		groups[g.ID] = true
		for _, id := range g.Members {
			if members[id] || !layoutMachineID.MatchString(id) {
				return false
			}
			members[id] = true
		}
	}
	for _, list := range []struct {
		ids      []string
		topLevel bool
	}{{l.Order, true}, {l.Pinned, true}, {l.Folded, false}} {
		if list.ids == nil {
			return false
		}
		seen := map[string]bool{}
		for _, id := range list.ids {
			if seen[id] || (!groups[id] && !layoutMachineID.MatchString(id)) || (list.topLevel && members[id]) {
				return false
			}
			seen[id] = true
		}
	}
	return true
}
