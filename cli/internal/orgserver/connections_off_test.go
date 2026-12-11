package orgserver

import "testing"

// A server built with extensions that runs none of them, for want of a token key, tells the console so:
// its Connections page would otherwise say there is nothing to connect.
func TestTheConsoleLearnsItsExtensionsAreOff(t *testing.T) {
	l := newLab(t)
	if st := l.state(l.ada); st.ExtensionsOff || len(st.Integrations) != 0 {
		t.Fatalf("a server with no extensions: off = %v, connections = %v", st.ExtensionsOff, st.Integrations)
	}
	l.server.ExtensionsOff = true
	if st := l.state(l.ada); !st.ExtensionsOff {
		t.Fatal("the console was not told the server's extensions are off")
	}
}
