// Command context-drop-server runs the pure Context Drop org server with no
// first-party extensions compiled in. Extensions can be added remotely at
// runtime via `cdrop extension add`, or compiled into a custom build via blank
// imports (see cmd/context-drop-managed).
package main

import "contextdrop.dev/context-drop/internal/servermain"

func main() {
	servermain.Main()
}
