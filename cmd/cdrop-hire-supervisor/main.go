// Command cdrop-hire-supervisor runs the supervisor package.
package main

import (
	"context"
	"log"
	"os"
	"os/signal"
	"syscall"

	"contextdrop.dev/context-drop/sdk"

	"contextdrop.dev/context-drop/mods/hires/supervisor"
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	owner, err := sdk.New(os.Getenv("SERVER_URL"), os.Getenv("HIRE_OWNER_SESSION"))
	if err != nil {
		log.Fatal(err)
	}
	if err := supervisor.Supervise(ctx, owner, os.Getenv("HIRE_ID"), os.Getenv("HIRE_WORKER_KEY_FILE")); err != nil {
		log.Fatal(err)
	}
}
