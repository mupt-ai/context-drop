// Command mockrelay hosts synthetic mailboxes and a recording extension on loopback.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log"
	"os"
	"os/signal"
	"sync"

	"contextdrop.dev/context-drop/core"
	"contextdrop.dev/context-drop/modkit"
)

const namespace = "sdkdemo"

func main() {
	port := flag.Uint("port", 18787, "loopback port")
	flag.Parse()
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	if err := serve(ctx, *port); err != nil {
		log.Fatal(err)
	}
}

func serve(ctx context.Context, port uint) error {
	r := core.New(core.Config{
		Authenticate: func(_ context.Context, token string) (core.Identity, error) {
			switch token {
			case "bot", "logic", "tests", "docs", "runtime":
				return core.Identity{Namespace: namespace, ID: "agent:" + token}, nil
			}
			return core.Identity{}, errors.New("unknown demo identity")
		},
		Authorize: func(_ context.Context, _ core.Identity, a core.Access) bool {
			if a.Name == "storage.query" {
				return a.Action == "invoke" && len(a.Via) == 1 && a.Via[0].ID == "messages"
			}
			if a.Name == "mock.issue" {
				return a.Caller.ID == "agent:bot" && (a.Action == "publish" || a.Action == "subscribe")
			}
			return a.Action == "invoke" && (a.Name == "routing.post" || a.Owner.ID == "messages" || a.Owner.ID == "mock" && a.Caller.ID == "agent:bot")
		},
	})
	defer r.Close()
	host := modkit.NewHost(r, namespace)
	defer host.Close()
	if err := host.Install(append(mailboxes(), extension(), routing())...); err != nil {
		return err
	}
	return r.Run(ctx, fmt.Sprintf("127.0.0.1:%d", port))
}

type issue struct {
	ID   string `json:"id"`
	Text string `json:"text"`
}

// Match the provider extension send contract. Keep the outbox observable
// through a public method so tests can count actual submissions.
type post struct {
	Target string `json:"target"`
	Text   string `json:"text"`
	Thread string `json:"thread,omitempty"`
}

type receipt struct {
	ID string `json:"id"`
}

func extension() modkit.Definition {
	var mu sync.Mutex
	outbox := []post{}
	return modkit.Definition{
		Name: "mock", Version: "1.0.0",
		Events: map[string]modkit.Event{"issue": modkit.Emits[issue]()},
		Methods: map[string]modkit.Method{
			"send": modkit.Handle("Record a review or issue answer", func(_ modkit.Context, p post) (receipt, error) {
				mu.Lock()
				defer mu.Unlock()
				outbox = append(outbox, p)
				return receipt{fmt.Sprint(len(outbox))}, nil
			}),
			"outbox": modkit.Handle("List recorded posts", func(_ modkit.Context, _ struct{}) ([]post, error) {
				mu.Lock()
				defer mu.Unlock()
				return outbox[:len(outbox):len(outbox)], nil
			}),
		},
	}
}

// Routing may be invoked by any fixture agent. Its child call still needs
// the original caller's permission to post to the extension.
func routing() modkit.Definition {
	return modkit.Definition{Name: "routing", Version: "1.0.0", Requires: map[string]string{"mock": "1.0.0"}, Permissions: []string{"mock.send"}, Methods: map[string]modkit.Method{
		"post": modkit.Handle("Forward a reply to the tracker", func(ctx modkit.Context, in post) (receipt, error) {
			return modkit.Invoke[receipt](ctx, "mock.send", in)
		}),
	}}
}
