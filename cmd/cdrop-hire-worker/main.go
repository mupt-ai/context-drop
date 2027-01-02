// Command cdrop-hire-worker runs the runner package.
package main

import (
	"context"
	"log"
	"os"
	"os/signal"
	"syscall"

	"contextdrop.dev/context-drop/mods/hires/runner"
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := runner.Run(ctx, os.Getenv, os.Args[1:]...); err != nil {
		log.Fatal(err)
	}
}
