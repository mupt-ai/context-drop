// Package managed keeps what the server's operator lets an org spend on a model and computers the server
// pays for, and what it has spent: the policy for each org, and a ledger every call is held against before it
// is made and settled against after.
//
// Nothing here spends. An org has no policy until the operator sets one with the admin token, and an org
// with no policy, or one turned off, is refused every hold. A hold is the most a call may cost, taken
// before the call is made: the call is refused when its hold would put the org over its cap for the month,
// or when the org has as many calls open as it is allowed. Once the call ends, the hold is settled at what
// it cost. A hold that can't be settled (the call's answer was cut off, or whoever held it went away) is
// charged in full and stays charged until a cost source says what the call really cost: an ambiguous hold
// is never given back without that evidence.
package managed

import (
	"errors"
	"fmt"
	"time"
)

// Meter is what an org spends: model calls in millionths of a dollar, or computer time in seconds.
type Meter string

const (
	Model   Meter = "model"
	Sandbox Meter = "sandbox"
)

func (m Meter) valid() bool { return m == Model || m == Sandbox }

// most is the most one call may cost on the meter: a month's most. A cost past it is a wrong report.
func (m Meter) most() int64 {
	if m == Model {
		return MaxMicros
	}
	return MaxSeconds
}

// Policy is what the server's operator lets one org spend each calendar month (UTC).
type Policy struct {
	// Enabled lets the org's persistent agents use what the server pays for. Off, every hold is refused.
	Enabled bool `json:"enabled"`
	// ModelMicros is the most its model calls may cost in a month, in millionths of a dollar.
	ModelMicros int64 `json:"model_micros"`
	// SandboxSeconds is the most computer time it may have in a month.
	SandboxSeconds int64 `json:"sandbox_seconds"`
	// MaxCalls is how many model calls it may have open at once, and MaxSandboxes how many computers.
	MaxCalls     int `json:"max_calls"`
	MaxSandboxes int `json:"max_sandboxes"`
}

// MaxMicros is the most a policy may let an org spend on models in a month ($100,000): a cap past it is a
// typo, not a policy.
const MaxMicros = 100_000 * 1_000_000

// MaxSeconds is the most computer time a policy may give an org in a month: a year of one computer.
const MaxSeconds = 365 * 24 * 3600

// MaxOpen is the most calls or computers a policy may allow open at once.
const MaxOpen = 1000

// check reports what is wrong with a policy, if anything, as an ErrBadPolicy.
func (p Policy) check() error {
	if err := p.problem(); err != nil {
		return fmt.Errorf("%w: %v", ErrBadPolicy, err)
	}
	return nil
}

func (p Policy) problem() error {
	switch {
	case p.ModelMicros < 0 || p.SandboxSeconds < 0 || p.MaxCalls < 0 || p.MaxSandboxes < 0:
		return errors.New("a policy's limits are not negative")
	case p.ModelMicros > MaxMicros:
		return fmt.Errorf("model_micros is at most %d", int64(MaxMicros))
	case p.SandboxSeconds > MaxSeconds:
		return fmt.Errorf("sandbox_seconds is at most %d", MaxSeconds)
	case p.MaxCalls > MaxOpen || p.MaxSandboxes > MaxOpen:
		return fmt.Errorf("max_calls and max_sandboxes are at most %d", MaxOpen)
	}
	return nil
}

// limits are a meter's monthly cap and how many holds may be open on it at once.
func (p Policy) limits(m Meter) (capacity int64, open int) {
	if m == Model {
		return p.ModelMicros, p.MaxCalls
	}
	return p.SandboxSeconds, p.MaxSandboxes
}

// Why a hold or a change is refused. Each is wrapped with the numbers behind it.
var (
	// ErrBadPolicy is a policy whose limits can't be.
	ErrBadPolicy = errors.New("not a policy")
	// ErrNotEnabled is an org the operator has not let spend, or has stopped.
	ErrNotEnabled = errors.New("this org has no managed model or computers")
	// ErrOverCap is a hold that would put the org over its cap for the month.
	ErrOverCap = errors.New("over the org's managed limit for this month")
	// ErrBusy is an org with as many holds open on a meter as it is allowed.
	ErrBusy = errors.New("the org has as many managed calls running as it is allowed")
	// ErrDuplicate is a hold asked for again under an ID it has already: the call it is for was let through
	// once, and must not be made again.
	ErrDuplicate = errors.New("that call was held already")
	// ErrConflict is a settlement that disagrees with an earlier one, or a hold settled for another meter.
	ErrConflict = errors.New("that hold was settled differently already")
	// ErrNoHold is a settlement of a hold the org does not have.
	ErrNoHold = errors.New("the org has no such hold")
	// ErrNotOpen is a hold given back after it was settled or charged: only one never made can be.
	ErrNotOpen = errors.New("that hold is not open")
)

// Period is the month t is in, as holds and usage are filed under it.
func Period(t time.Time) string { return t.UTC().Format("2006-01") }
