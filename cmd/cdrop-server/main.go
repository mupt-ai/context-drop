// Command cdrop-server runs the host package.
package main

import (
	"log"

	"contextdrop.dev/context-drop/server/host"
)

func main() {
	if err := host.Run(); err != nil {
		log.Fatal(err)
	}
}
