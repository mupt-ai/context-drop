package discord

import (
	"context"
	"crypto/rand"
	"errors"
	"slices"
	"time"

	"contextdrop.dev/context-drop/extensionapi"
)

// The host stores org state and routing keys separately. Serialize changes
// to the set of keys, and journal keys before claiming or releasing them.
// After a crash the next change releases any keys absent from the
// committed state. Normal message traffic never takes this lease.
type changes struct {
	ID    string
	Until time.Time
	Keys  []string
}

func (e *Ext) changeBindings(ctx context.Context, org string, add string, fn func(*state) error) error {
	var before state
	ticket := rand.Text()
	err := e.host.Update(ctx, Name, org, &before, func() error {
		if time.Now().Before(before.Pending.Until) {
			return extensionapi.Errorf("refused", "Discord setup in progress, try again")
		}
		keys := append(before.Pending.Keys, before.keys()...)
		if add != "" {
			keys = append(keys, add)
		}
		slices.Sort(keys)
		before.Pending = changes{ticket, time.Now().Add(time.Minute), slices.Compact(keys)}
		return nil
	})
	if err != nil {
		return err
	}
	if add != "" {
		err = e.host.Claim(Name, add, org)
	}
	var after state
	expired := errors.New("Discord setup expired, retry")
	if err == nil {
		err = e.host.Update(ctx, Name, org, &after, func() error {
			if after.Pending.ID != ticket || !time.Now().Before(after.Pending.Until) {
				return expired
			}
			return fn(&after)
		})
	}
	// Read committed state even if the caller was cancelled during commit.
	current, readErr := e.get(org)
	if readErr != nil {
		return errors.Join(err, readErr)
	}
	if current.Pending.ID != ticket {
		return errors.Join(err, expired)
	}
	keep := current.keys()
	var pending []string
	for _, key := range current.Pending.Keys {
		if slices.Contains(keep, key) {
			continue
		}
		if !time.Now().Before(current.Pending.Until) {
			return errors.Join(err, expired)
		}
		if releaseErr := e.host.Release(Name, key, org); releaseErr != nil {
			pending = append(pending, key)
			err = errors.Join(err, releaseErr)
		}
	}
	var final state
	clearErr := e.host.Update(context.WithoutCancel(ctx), Name, org, &final, func() error {
		if final.Pending.ID != ticket {
			return expired
		}
		final.Pending = changes{Keys: pending}
		return nil
	})
	return errors.Join(err, clearErr)
}
