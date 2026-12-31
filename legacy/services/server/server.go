// Package server provides the public entrypoint for running a Context Drop org server.
//
// External Go modules can build a custom server binary with compiled-in extensions
// by blank-importing each extension package alongside server.Main:
//
//	package main
//
//	import (
//		_ "contextdrop.dev/context-drop/legacy/extensions/example"
//
//		"contextdrop.dev/context-drop/legacy/services/server"
//	)
//
//	func main() {
//		server.Main()
//	}
package server

import "contextdrop.dev/context-drop/legacy/services/server/boot"

// Main runs the Context Drop HTTP server CLI entrypoint.
// Extensions compiled into the binary register themselves via init() before Main runs.
func Main() {
	boot.Main()
}
