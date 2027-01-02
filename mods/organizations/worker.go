package organizations

import (
	"context"
	"errors"
	"strings"
	"time"

	"contextdrop.dev/context-drop/modkit"
	storage "contextdrop.dev/context-drop/mods/storage/api"
)

// ReadyOrigin returns only a provisioned origin on this directory's configured domain.
func ReadyOrigin(ctx context.Context, host *modkit.Host, domain, name string) string {
	if !slug.MatchString(name) || strings.Contains(name, "--") {
		return ""
	}
	var rows []string
	err := host.Service(ctx, Name, func(c modkit.Context) error {
		var err error
		rows, err = storage.Query[string](c, "ready", map[string]string{"slug": name})
		return err
	})
	if err != nil || len(rows) != 1 || rows[0] != "https://"+name+"."+domain {
		return ""
	}
	return rows[0]
}

const provisionTimeout = 4 * time.Minute

// Job is private to the trusted provisioner. ID is a stable idempotency key.
// OwnerID is the signup host principal, not an account on another runtime.
type Job struct {
	ID         string `json:"id"`
	Slug       string `json:"slug"`
	URL        string `json:"url"`
	OwnerID    string `json:"owner_id"`
	OwnerEmail string `json:"owner_email"`
}

type claim struct {
	Job
	Attempt int  `json:"attempt"`
	Expired bool `json:"expired"`
}

// ProcessOne claims at most one due job. The callback must honor cancellation,
// provision a separate runtime and database, and tolerate redelivery by ID.
// A false result with nil error means the queue currently has no due work.
func ProcessOne(ctx context.Context, host *modkit.Host, provision func(context.Context, Job) error) (bool, error) {
	if host == nil || provision == nil {
		return false, errors.New("organizations: worker not configured")
	}
	var rows []claim
	err := host.Service(ctx, Name, func(c modkit.Context) error {
		var err error
		rows, err = storage.Query[claim](c, "claim", map[string]int{"lease_seconds": int((provisionTimeout + time.Minute) / time.Second)})
		return err
	})
	if err != nil || len(rows) == 0 {
		return false, err
	}
	task := rows[0]
	if task.Expired {
		return true, errors.New("organizations: final lease expired")
	}

	// Don't hold a relay call, connection or transaction during deployment.
	ok := dispatch(ctx, task.Job, provision)
	err = host.Service(ctx, Name, func(c modkit.Context) error {
		result, err := storage.Query[string](c, "finish", map[string]any{"id": task.ID, "attempt": task.Attempt, "success": ok})
		if err != nil {
			return err
		}
		if len(result) != 1 {
			return errors.New("organizations: lease lost")
		}
		return nil
	})
	if err == nil && !ok {
		err = errors.New("organizations: provisioning attempt failed")
	}
	return true, err
}

// Never persist or propagate the provisioner's errors or panic payloads.
func dispatch(ctx context.Context, job Job, provision func(context.Context, Job) error) (ok bool) {
	ctx, cancel := context.WithTimeout(ctx, provisionTimeout)
	defer cancel()
	defer func() {
		if recover() != nil {
			ok = false
		}
	}()
	return ctx.Err() == nil && provision(ctx, job) == nil && ctx.Err() == nil
}
