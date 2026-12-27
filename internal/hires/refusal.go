package hires

import (
	"errors"
	"fmt"
	"net/http"

	"contextdrop.dev/context-drop/extensionapi"
)

func noWorker(w http.ResponseWriter) {
	extensionapi.WriteError(w, http.StatusServiceUnavailable, "no_worker", "this server has no worker to run hires; set CONTEXT_DROP_AGENTS_WORKER to the address of one (see hires/README.md)")
}

// errNeedsComputer is a hire with no E2B account to have its computer in.
var errNeedsComputer = errors.New("a hire has a computer of its own, an E2B sandbox, and this server has no E2B account for it: give a key from e2b.dev with --e2b-key, or save one for shared agents with `cdrop hire credentials set --org --e2b-key KEY`")

// refused answers a create or edit whose settings will not do. One that only lacks an E2B key has a code of
// its own, so a person at a terminal is asked for the key.
func refused(w http.ResponseWriter, err error) {
	if errors.Is(err, errNeedsComputer) {
		extensionapi.WriteError(w, http.StatusBadRequest, "e2b_required", err.Error())
		return
	}
	bad(w, "%v", err)
}

func bad(w http.ResponseWriter, format string, args ...any) {
	extensionapi.WriteError(w, http.StatusBadRequest, "bad_request", fmt.Sprintf(format, args...))
}
