// Command context-drop-managed runs the Context Drop org server with the
// first-party Devin, GitHub, Linear, and Slack extensions compiled in-process.
package main

import (
	_ "contextdrop.dev/context-drop/extensions/devin"
	_ "contextdrop.dev/context-drop/extensions/github"
	_ "contextdrop.dev/context-drop/extensions/linear"
	_ "contextdrop.dev/context-drop/extensions/slack"

	"contextdrop.dev/context-drop/server"
)

func main() {
	server.Main()
}
