package server

import (
	"contextdrop.dev/context-drop/modkit"
)

// Bundle adds trusted, compiled Go code to one distribution. Public routes
// must authenticate their own protocols. Grant exact method access separately.
type Bundle struct {
	Definition modkit.Definition
	Migrations []string
	Statements map[string]string
}
