// Command cdrop-hire-supervisor rotates one existing hire credential.
// Run separately from the worker. Only this process receives the owner session.
package main

import (
	"context"
	"errors"
	"log"
	"os"
	"os/signal"
	"syscall"
	"time"

	"contextdrop.dev/context-drop/cmd/internal/workerkey"
	"contextdrop.dev/context-drop/mods/hires/api"
	"contextdrop.dev/context-drop/sdk"
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	owner, err := sdk.New(os.Getenv("SERVER_URL"), os.Getenv("HIRE_OWNER_SESSION"))
	if err != nil {
		log.Fatal(err)
	}
	if err := supervise(ctx, owner, os.Getenv("HIRE_ID"), os.Getenv("HIRE_WORKER_KEY_FILE")); err != nil {
		log.Fatal(err)
	}
}

func supervise(ctx context.Context, owner *sdk.Client, id, path string) error {
	current, err := workerkey.Read(path)
	if err != nil {
		return err
	}
	for ctx.Err() == nil {
		// Complete the handoff even if signaled while the relay is committing.
		next, err := api.RotateWorkerKey(owner.Invoker(context.WithoutCancel(ctx)), id, current)
		if err != nil {
			var failure *sdk.Error
			if errors.Is(err, sdk.ErrUnauthorized) || errors.As(err, &failure) && (failure.Code == "denied" || failure.Code == "invalid_input" || failure.Code == "unavailable") {
				return errors.New("rotation rejected, check owner session and live worker binding")
			}
			log.Print("rotation uncertain, retrying same generation")
			select {
			case <-ctx.Done():
				return nil
			case <-time.After(15 * time.Second):
			}
			continue
		}
		if err := workerkey.Replace(path, next); err != nil {
			return errors.New("rotation committed but key file update failed, revoke and reprovision worker")
		}
		current = next
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(30 * time.Minute):
		}
	}
	return nil
}
