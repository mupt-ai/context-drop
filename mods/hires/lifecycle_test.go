package hires

import (
	"context"
	"errors"
	"testing"
	"testing/synctest"
)

func TestHireLifecycleIsPerHireAndCancelable(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var lifecycle hireLifecycle
		const first = "10000000-0000-0000-0000-000000000001"
		const second = "10000000-0000-0000-0000-000000000002"
		release, err := lifecycle.acquire(t.Context(), first)
		if err != nil {
			t.Fatal(err)
		}
		unrelated, err := lifecycle.acquire(t.Context(), second)
		if err != nil {
			t.Fatal("unrelated hire", err)
		}
		defer unrelated()
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		done := make(chan error, 1)
		go func() {
			unlock, err := lifecycle.acquire(ctx, first)
			if unlock != nil {
				unlock()
			}
			done <- err
		}()
		synctest.Wait()
		select {
		case err := <-done:
			t.Fatal("same-hire waiter returned before cancellation", err)
		default:
		}
		cancel()
		if err := <-done; !errors.Is(err, context.Canceled) {
			t.Fatal("canceled waiter", err)
		}
		release()
		again, err := lifecycle.acquire(t.Context(), first)
		if err != nil {
			t.Fatal("hire unavailable after cancellation and release", err)
		}
		again()
	})
}
