package client

import (
	"context"
	"contextdrop.dev/context-drop/modkit"
	"contextdrop.dev/context-drop/mods/harnesses"
	"os"
)

// Run remote launches only on machines explicitly enabled by their owner.
func (s *session) runWorker(server string) {
	if os.Getenv("CDROP_ALLOW_START") != "1" {
		return
	}
	w := harnesses.Worker{
		Runner: harnesses.Runner{RelayURL: server, Env: os.Environ()},
		Client: func(ctx context.Context) modkit.Invoker { return invoker{ctx, s} },
	}
	_ = w.Run(s.ctx)
}
