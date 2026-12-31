// Command context-drop-relay runs an empty relay on loopback. Its optional
// two-principal bootstrap policy is for local development only.
package main

import (
	"context"
	"crypto/subtle"
	"errors"
	"flag"
	"fmt"
	"log"
	"os"
	"os/signal"
	"syscall"

	"contextdrop.dev/context-drop/core"
)

func main() {
	port := flag.Uint("port", 8080, "loopback port")
	flag.Parse()
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	client, provider := os.Getenv("RELAY_CLIENT_TOKEN"), os.Getenv("RELAY_PROVIDER_TOKEN")
	cfg := core.Config{}
	if client != "" || provider != "" {
		if client == "" || provider == "" || client == provider {
			log.Fatal("set two distinct relay tokens")
		}
		cfg.Authenticate = func(_ context.Context, token string) (core.Identity, error) {
			if subtle.ConstantTimeCompare([]byte(token), []byte(client)) == 1 {
				return core.Identity{Namespace: "local", ID: "client"}, nil
			}
			if subtle.ConstantTimeCompare([]byte(token), []byte(provider)) == 1 {
				return core.Identity{Namespace: "local", ID: "provider", Provider: true}, nil
			}
			return core.Identity{}, errors.New("unknown token")
		}
		cfg.Authorize = func(_ context.Context, subject core.Identity, a core.Access) bool {
			if a.Action == "register" {
				return a.Caller.Provider
			}
			return a.Caller.ID == "client" && a.Owner.ID == "provider"
		}
	}
	r := core.New(cfg)
	if err := r.Run(ctx, fmt.Sprintf("127.0.0.1:%d", *port)); err != nil {
		log.Fatal(err)
	}
}
