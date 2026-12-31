// Command context-drop-managed runs the Context Drop org server with the
// first-party GitHub, Linear, and Slack extensions compiled in-process.
package main

import (
	_ "contextdrop.dev/context-drop/legacy/extensions/github"
	_ "contextdrop.dev/context-drop/legacy/extensions/linear"
	_ "contextdrop.dev/context-drop/legacy/extensions/slack"

	"contextdrop.dev/context-drop/legacy/services/server"
)

func main() {
	server.Main()
}
