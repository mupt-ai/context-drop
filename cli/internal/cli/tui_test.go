package cli

import (
	"io"
	"reflect"
	"testing"
	"time"
)

func TestParseKeysDecodesArrowsAndText(t *testing.T) {
	cases := []struct {
		in   []byte
		want []keyPress
	}{
		{[]byte("\x1b[A"), []keyPress{{name: "up"}}},
		{[]byte("\x1b[B\x1b[C\x1b[D"), []keyPress{{name: "down"}, {name: "right"}, {name: "left"}}},
		{[]byte("\r"), []keyPress{{name: "enter"}}},
		{[]byte{127}, []keyPress{{name: "backspace"}}},
		{[]byte{3}, []keyPress{{name: "ctrl-c"}}},
		{[]byte("\x1b"), []keyPress{{name: "esc"}}},
		{[]byte("ab\r"), []keyPress{{name: "text", text: "a"}, {name: "text", text: "b"}, {name: "enter"}}},
		{[]byte("é"), []keyPress{{name: "text", text: "é"}}},
		// The keys a terminal sends that setup has no use for are dropped whole, not typed in pieces.
		{[]byte("\x1b[3~x\x1bOA\x1b[1;5C"), []keyPress{{name: "text", text: "x"}, {name: "up"}}},
		{[]byte("\t\x15"), []keyPress{{name: "tab"}, {name: "ctrl-u"}}},
	}
	for _, c := range cases {
		if got := parseKeys(c.in); !reflect.DeepEqual(got, c.want) {
			t.Errorf("parseKeys(%q) = %+v, want %+v", c.in, got, c.want)
		}
	}
}

// An enter pressed while setup is busy must not answer the page that comes up next, which nobody has
// read yet: a page takes only the keys pressed once it shows.
func TestAPageIgnoresKeysTypedBeforeItShowed(t *testing.T) {
	keys, keyboard := io.Pipe()
	defer keyboard.Close()
	ui := &tui{in: keys, out: io.Discard, cols: 80, rows: 24, wake: make(chan struct{}, 1)}
	ui.open()
	defer ui.close()
	queued := func() int {
		ui.mu.Lock()
		defer ui.mu.Unlock()
		return len(ui.queue)
	}
	// Impatient enters, typed and read while no page is up.
	io.WriteString(keyboard, "\r\r")
	for deadline := time.Now().Add(5 * time.Second); queued() < 2; time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("the keys were never read")
		}
	}
	p := &choicePage{title: "Which?", options: []option{{label: "The default"}, {label: "The other"}}}
	answered := make(chan nav, 1)
	go func() { answered <- ui.run(p) }()
	select {
	case n := <-answered:
		t.Fatalf("the page was answered (%v, option %d) by keys typed before it showed", n, p.cursor+1)
	case <-time.After(50 * time.Millisecond):
	}
	io.WriteString(keyboard, "2")
	if n := <-answered; n != navNext || p.cursor != 1 {
		t.Fatalf("the page took %v, option %d; want the second option", n, p.cursor+1)
	}
}
