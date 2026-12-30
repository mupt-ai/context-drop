package hires

import (
	"errors"
	"fmt"
	"net/http"

	"contextdrop.dev/context-drop/extensions/sdk"
)

// refusal is an error that says the HTTP status and code to answer with. Any other error is answered with a 500.
type refusal struct {
	status        int
	code, message string
}

func (r refusal) Error() string { return r.message }

// refuse is a refusal with status 400.
func refuse(format string, args ...any) error {
	return refusal{http.StatusBadRequest, "bad_request", fmt.Sprintf(format, args...)}
}

// errAnswered is returned once the response is already written, as when a change waits for an owner's approval.
var errAnswered = errors.New("the request was answered")

var errNoWorker = refusal{http.StatusServiceUnavailable, "no_worker", "this server has no worker to run hires; set CONTEXT_DROP_AGENTS_WORKER to the address of one (see services/hires/README.md)"}

// errNeedsComputer has a code of its own, so a person at a terminal is asked for the key.
var errNeedsComputer = refusal{http.StatusBadRequest, "e2b_required", "a hire has a computer of its own, an E2B sandbox, and this server has no E2B account for it: give a key from e2b.dev with --e2b-key, or save one for shared agents with `cdrop hire credentials set --org --e2b-key KEY`"}

// succeeded reports whether err is nil. When it is not, it writes err as the response.
func succeeded(w http.ResponseWriter, err error) bool {
	var r refusal
	switch {
	case err == nil:
		return true
	case errors.Is(err, errAnswered):
	case errors.As(err, &r):
		sdk.WriteError(w, r.status, r.code, r.message)
	default:
		sdk.WriteError(w, http.StatusInternalServerError, "failed", err.Error())
	}
	return false
}

func bad(w http.ResponseWriter, format string, args ...any) {
	succeeded(w, refuse(format, args...))
}
