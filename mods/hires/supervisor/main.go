package supervisor

import (
	"context"
	"errors"
	"log"

	"time"

	"contextdrop.dev/context-drop/mods/hires/api"
	"contextdrop.dev/context-drop/mods/hires/internal/workerkey"
	"contextdrop.dev/context-drop/sdk"
)

func Supervise(ctx context.Context, owner *sdk.Client, id, path string) error {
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
