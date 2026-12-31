// Command modkit-demo runs the native example on loopback, with no product services.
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
	"contextdrop.dev/context-drop/modkit"
	"contextdrop.dev/context-drop/mods/counter"
	"contextdrop.dev/context-drop/mods/people"
	"contextdrop.dev/context-drop/mods/storage"
)

func main() {
	port := flag.Uint("port", 18787, "loopback port")
	postgres := flag.Bool("postgres", false, "persist data in Postgres using DATABASE_URL")
	namespace := flag.String("namespace", "demo", "organization served by this host")
	flag.Parse()
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	token := os.Getenv("CDROP_RELAY_TOKEN")
	if token == "" {
		log.Fatal("set CDROP_RELAY_TOKEN")
	}
	mods := []modkit.Definition{counter.Mod()}
	if *postgres {
		directory := people.Mod()
		schema := storage.Schema{Mod: directory.Name, Migrations: people.Migrations(), Statements: people.Statements()}
		mods = append(mods, storage.Postgres(os.Getenv("DATABASE_URL"), *namespace, schema), directory)
	} else {
		mods = append(mods, storage.Mod())
	}
	if err := run(ctx, token, *port, *namespace, mods...); err != nil {
		log.Fatal(err)
	}
}

func run(ctx context.Context, token string, port uint, namespace string, mods ...modkit.Definition) (err error) {
	relay := core.New(core.Config{
		Authenticate: func(_ context.Context, s string) (core.Identity, error) {
			if subtle.ConstantTimeCompare([]byte(s), []byte(token)) != 1 {
				return core.Identity{}, errors.New("invalid token")
			}
			return core.Identity{Namespace: namespace, ID: "client"}, nil
		},
		Authorize: func(_ context.Context, subject core.Identity, a core.Access) bool {
			switch a.Action {
			case "invoke":
				if a.Name == "storage.query" {
					return len(a.Via) == 1 && a.Via[0].ID == "people"
				}
				if a.Owner.ID == "people" || a.Name == "counter.increment" {
					return subject.ID == "client"
				}
				return (a.Name == "storage.get" || a.Name == "storage.cas") && len(a.Via) == 1 && a.Via[0].ID == "counter"
			case "subscribe":
				return a.Name == "counter.incremented"
			case "publish":
				return a.Name == "counter.incremented" && len(a.Via) == 1 && a.Via[0].ID == "counter"
			}
			return false
		},
	})
	defer relay.Close()
	host := modkit.NewHost(relay, namespace)
	defer func() { err = errors.Join(err, host.Close()) }()
	if err := host.Install(mods...); err != nil {
		return err
	}
	return relay.Run(ctx, fmt.Sprintf("127.0.0.1:%d", port))
}
