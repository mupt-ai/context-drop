package console_test

import (
	"strings"
	"testing"

	"contextdrop.dev/context-drop/modkit"
	"contextdrop.dev/context-drop/mods/console"
)

func TestStaticDefinition(t *testing.T) {
	d, err := modkit.Define(console.Mod())
	if err != nil {
		t.Fatal(err)
	}
	if len(d.Routes) != 3 || len(d.Methods)+len(d.Permissions)+len(d.Requires) != 0 {
		t.Fatalf("expected three static routes only: %+v", d.Manifest())
	}
	for _, route := range d.Routes {
		if route.Method != "GET" || !strings.HasPrefix(route.Path, "/") {
			t.Fatalf("unexpected route %v", route.Path)
		}
	}
}
