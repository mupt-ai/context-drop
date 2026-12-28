// Package contextdrop holds what the module ships beside its code.
package contextdrop

import _ "embed"

// InstallScript is install.sh, the installer people pipe into bash. Servers serve it at /install.sh.
//
//go:embed client/install.sh
var InstallScript []byte
