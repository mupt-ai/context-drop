// Package server provides the public entrypoint for running a Context Drop org server.
//
// External Go modules can build a custom server binary with compiled-in extensions
// by blank-importing each extension package alongside server.Main:
//
//	package main
//
//	import (
//		_ "contextdrop.dev/context-drop/extensions/example"
//
//		"contextdrop.dev/context-drop/server"
//	)
//
//	func main() {
//		server.Main()
//	}
package server

import "contextdrop.dev/context-drop/internal/servermain"

// Main runs the Context Drop HTTP server CLI entrypoint.
// Extensions compiled into the binary register themselves via init() before Main runs.
func Main() {
	servermain.Main(nil)
}

// MainWithSignup runs Main with a callback for new dashboard accounts.
// The callback must not block sign-in.
func MainWithSignup(onSignup func(email string)) {
	servermain.Main(onSignup)
}
