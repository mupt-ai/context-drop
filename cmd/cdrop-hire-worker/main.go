// Command cdrop-hire-worker drains one hire's inbox using relay-backed personal
// plans or a configured Chat Completions endpoint. Only the relay receives the
// worker credential.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"log"
	"os"
	"os/signal"
	"regexp"
	"syscall"
	"time"

	"contextdrop.dev/context-drop/cmd/internal/workerkey"
	"contextdrop.dev/context-drop/modkit"
	"contextdrop.dev/context-drop/mods/hires/worker"
	"contextdrop.dev/context-drop/sdk"
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := run(ctx, os.Getenv, os.Args[1:]...); err != nil {
		log.Fatal(err)
	}
}

func run(ctx context.Context, get func(string) string, args ...string) error {
	id := get("HIRE_ID")
	if !regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`).MatchString(id) {
		return errors.New("expected a hire UUID in HIRE_ID")
	}
	if get("HIRE_OWNER_SESSION") != "" {
		return errors.New("keep the owner session separate from the worker")
	}
	if len(args) > 0 {
		if get("HIRE_SANDBOX") != "e2b-managed" {
			return errLifecycle
		}
		box, err := configureSandbox(ctx, get)
		if err != nil {
			return err
		}
		return box.remote.operate(ctx, args)
	}
	var relay modkit.Invoker
	endpoint, key, path := get("SERVER_URL"), get("HIRE_WORKER_KEY"), get("HIRE_WORKER_KEY_FILE")
	if path != "" {
		if key != "" {
			return errors.New("configure only one worker key source")
		}
		var err error
		key, err = workerkey.Read(path)
		if err != nil {
			return err
		}
	}
	client, err := sdk.New(endpoint, key)
	if err != nil {
		return err
	}
	relay = client.Invoker(ctx)
	if path != "" {
		relay = fileRelay{ctx, endpoint, path}
	}
	box, err := configureSandbox(ctx, get)
	if err != nil {
		return err
	}
	if box != nil && box.remote != nil && box.remote.managed != nil {
		lock, err := box.remote.attach()
		if err != nil {
			return err
		}
		defer lock.Close()
	}
	model, err := newModel(get("HIRE_MODEL_URL"), get("HIRE_MODEL"), get("HIRE_MODEL_KEY"), box)
	if err != nil {
		return err
	}
	var delay time.Duration
	for ctx.Err() == nil {
		turn, err := worker.RunOne(ctx, relay, id, model)
		var failure *sdk.Error
		switch {
		case ctx.Err() != nil:
			return nil
		case errors.Is(err, sdk.ErrUnauthorized):
			return errors.New("worker credential expired or revoked")
		case err == nil:
			delay = 0
			continue
		case turn.Status == "failed":
			log.Print("model turn failed")
			delay = 0
			continue
		case errors.As(err, &failure) && failure.Code == "unavailable":
			delay = time.Second
		default:
			if failure != nil {
				switch failure.Code {
				case "busy", "timeout", "internal", "canceled":
				default:
					return errors.New("relay rejected worker request")
				}
			}
			log.Print("relay request failed, backing off")
			delay = min(30*time.Second, max(time.Second, 2*delay))
		}
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(delay):
		}
	}
	return nil
}

type fileRelay struct {
	ctx            context.Context
	endpoint, path string
}

// Reopen even between claim and finish. Retry only a pre-dispatch 401
// with a different generation, never a possibly committed relay call.
func (r fileRelay) Invoke(name string, input json.RawMessage) (json.RawMessage, error) {
	token, err := workerkey.Read(r.path)
	if err != nil {
		return nil, sdk.ErrUnauthorized
	}
	client, err := sdk.New(r.endpoint, token)
	if err != nil {
		return nil, err
	}
	out, err := client.Invoke(r.ctx, name, input)
	if !errors.Is(err, sdk.ErrUnauthorized) {
		return out, err
	}
	for range 20 {
		select {
		case <-r.ctx.Done():
			return nil, r.ctx.Err()
		case <-time.After(100 * time.Millisecond):
		}
		next, err := workerkey.Read(r.path)
		if err == nil && next != token {
			client, err := sdk.New(r.endpoint, next)
			if err != nil {
				return nil, err
			}
			return client.Invoke(r.ctx, name, input)
		}
	}
	return nil, sdk.ErrUnauthorized
}
