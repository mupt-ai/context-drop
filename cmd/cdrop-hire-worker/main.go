// Command cdrop-hire-worker drains one hire's inbox using a configured
// Chat Completions endpoint. Only the relay receives the worker credential.
package main

import (
	"context"
	"errors"
	"log"
	"os"
	"os/signal"
	"regexp"
	"syscall"
	"time"

	"contextdrop.dev/context-drop/mods/hires/worker"
	"contextdrop.dev/context-drop/sdk"
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := run(ctx, os.Getenv); err != nil {
		log.Fatal(err)
	}
}

func run(ctx context.Context, get func(string) string) error {
	id := get("HIRE_ID")
	if !regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`).MatchString(id) {
		return errors.New("expected a hire UUID in HIRE_ID")
	}
	relay, err := sdk.New(get("SERVER_URL"), get("HIRE_WORKER_KEY"))
	if err != nil {
		return err
	}
	model, err := newModel(get("HIRE_MODEL_URL"), get("HIRE_MODEL"), get("HIRE_MODEL_KEY"))
	if err != nil {
		return err
	}
	var delay time.Duration
	for ctx.Err() == nil {
		turn, err := worker.RunOne(ctx, relay.Invoker(ctx), id, model)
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
