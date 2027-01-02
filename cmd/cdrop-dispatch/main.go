// Command cdrop-dispatch runs the dispatch package.
package main

import (
	"context"
	"fmt"
	"os"

	"contextdrop.dev/context-drop/extensions/dispatch"
)

func main() {
	if err := dispatch.Run(context.Background(), os.Args[1:], os.Stdout); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
