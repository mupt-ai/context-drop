package agents

import (
	"bufio"
	"context"
	"fmt"
	"os"
	"os/exec"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

// The boxes below are what the programs drew (agy 1.6.1, Muse Code 1.5.4, Pi 1.5.2), with their lines cut
// to 30 columns: as tmux gives them, and where it differs, as Rex or herdr does.
func box(top, bottom string, rows ...string) string {
	return "some reply\n" + top + "\n" + strings.Join(rows, "\n") + "\n" + bottom + "\nstatus line\n\n"
}

func TestReadBox(t *testing.T) {
	line := strings.Repeat("─", 30)
	agy := func(rows ...string) string { return box("\x1b[38;5;238m"+line, "\x1b[38;5;238m"+line, rows...) }
	agyRGB := func(rows ...string) string {
		rule := "\x1b[0m\x1b[38;2;60;64;67m" + line + "\x1b[0m\r"
		return box(rule, rule, rows...)
	}
	const museStatus = "\n\x1b[0m\x1b[38;2;103;108;116m  \x1b[38;2;90;160;255mmodel\x1b[38;2;138;144;152m · ~/work\x1b[39m"
	muse := func(rows ...string) string {
		return box("\x1b[2m\x1b[38;2;103;108;116m── \x1b[0m\x1b[38;2;138;144;152mVoice input\x1b[2m\x1b[38;2;103;108;116m "+strings.Repeat("─", 15), "\x1b[2m\x1b[38;2;103;108;116m"+line+museStatus, rows...)
	}
	museBare := func(rows ...string) string {
		return box("\x1b[2m── \x1b[0mVoice input\x1b[2m "+strings.Repeat("─", 15), "\x1b[2m"+line+"\n\x1b[0m  model · ~/work", rows...)
	}
	const museHint = "Type @ to search and insert workspace file paths"
	pi := func(rows ...string) string {
		return box("\x1b[38;2;222;84;193m"+line, "\x1b[38;2;222;84;193m"+line, rows...)
	}
	const hint = "Accept-edits mode: file edits auto-approved (shift+tab to cycle)"
	for name, tc := range map[string]struct {
		agent, screen string
		want          boxState
	}{
		"agy empty":                 {Antigravity, agy("\x1b[38;5;111m>\x1b[39m"), boxEmpty},
		"agy hint":                  {Antigravity, agy("\x1b[38;5;111m>\x1b[39m \x1b[38;5;109m" + hint + "\x1b[39m"), boxEmpty},
		"agy hint in rex":           {Antigravity, agyRGB("\x1b[0m\x1b[38;2;138;180;248m>\x1b[0m\x1b[1C\x1b[0m\x1b[38;2;154;160;166mAccept-edits\x1b[1Cmode:\x1b[1Cfile\x1b[0m\r"), boxEmpty},
		"agy hint, 16 colors":       {Antigravity, box("\x1b[90m"+line, "\x1b[90m"+line, "\x1b[94m>\x1b[39m \x1b[90m"+hint+"\x1b[39m"), boxEmpty},
		"agy hint, no colors":       {Antigravity, box(line, line, "> "+hint), boxUnread},
		"agy draft":                 {Antigravity, agy("\x1b[38;5;111m>\x1b[39m this is my half written draft"), boxDraft},
		"agy draft in rex":          {Antigravity, agyRGB("\x1b[0m\x1b[38;2;138;180;248m>\x1b[0m\x1b[1Cmy\x1b[1Cdraft\r"), boxDraft},
		"agy long draft":            {Antigravity, agy("\x1b[38;5;111m>\x1b[39m \x1b[38;5;109m↑ 26 more lines\x1b[39m", "  row 26"), boxDraft},
		"agy command":               {Antigravity, agy("\x1b[38;5;111m>\x1b[39m \x1b[38;5;111m/plan\x1b[39m"), boxDraft},
		"agy paragraphs":            {Antigravity, agy("\x1b[38;5;111m>\x1b[39m line one", "", "  line three"), boxDraft},
		"agy pasted text":           {Antigravity, agy("\x1b[38;5;111m>\x1b[39m [Pasted text #1 +40 lines]"), boxDraft},
		"agy tasks below, empty":    {Antigravity, agy("\x1b[38;5;111m>\x1b[39m", "\x1b[38;5;238m"+line, "  \x1b[38;5;221m● \x1b[39m[12:01:07] \x1b[38;5;111msleep 60\x1b[39m"), boxEmpty},
		"agy tasks below, draft":    {Antigravity, agy("\x1b[38;5;111m>\x1b[39m my draft", "\x1b[38;5;238m"+line, "  \x1b[38;5;221m● \x1b[39m[12:01:07] \x1b[38;5;111msleep 60\x1b[39m"), boxDraft},
		"agy shell mode":            {Antigravity, agy("\x1b[1m\x1b[38;5;111m!\x1b[0m"), boxDraft},
		"agy line drawn in a draft": {Antigravity, agy("\x1b[38;5;111m>\x1b[39m above", "  "+strings.Repeat("─", 12), "  below"), boxDraft},
		"agy earlier prompt above": {Antigravity, "\x1b[38;5;238m" + strings.Repeat("─", 20) + "\n\x1b[38;5;111m>\x1b[39m earlier prompt\n  its reply\n" +
			agy("\x1b[38;5;111m>\x1b[39m"), boxEmpty},
		"muse empty":                          {Muse, muse("\x1b[0m\x1b[38;2;90;160;255m❯ \x1b[39m"), boxEmpty},
		"muse draft":                          {Muse, muse("\x1b[0m\x1b[38;2;90;160;255m❯ \x1b[38;2;204;211;219mhi\x1b[39m"), boxDraft},
		"muse long draft":                     {Muse, muse("\x1b[0m\x1b[38;2;103;108;116m  \x1b[38;2;204;211;219mline 23\x1b[39m", "\x1b[38;2;103;108;116m  \x1b[38;2;204;211;219m}\x1b[39m"), boxDraft},
		"muse long draft, one character left": {Muse, muse("", "\x1b[0m\x1b[38;2;103;108;116m  \x1b[38;2;204;211;219m}\x1b[39m"), boxDraft},
		"muse command":                        {Muse, muse("\x1b[0m\x1b[38;2;90;160;255m❯ /plan\x1b[39m"), boxDraft},
		"muse hint":                           {Muse, muse("\x1b[0m\x1b[38;2;90;160;255m❯ \x1b[38;2;103;108;116m" + museHint + "\x1b[39m"), boxEmpty},
		"muse hint in rex":                    {Muse, muse("\x1b[0m\x1b[38;2;90;160;255m❯ \x1b[0m\x1b[38;2;103;108;116m" + museHint + "\x1b[0m"), boxEmpty},
		"muse hint, no colors":                {Muse, museBare("\x1b[0m❯ \x1b[2m" + museHint + "\x1b[0m"), boxEmpty},
		"muse draft, no colors":               {Muse, museBare("\x1b[0m❯ hello"), boxDraft},
		"muse long draft, no colors":          {Muse, museBare("  \x1b[0mline 23", "\x1b[2m  \x1b[0mline 24"), boxDraft},
		"muse file list open":                 {Muse, muse("\x1b[0m\x1b[38;2;90;160;255m❯ \x1b[38;2;204;211;219m@\x1b[39m", "\x1b[38;2;103;108;116m  README.md  File"), boxDraft},
		"muse shell mode":                     {Muse, muse("\x1b[0m\x1b[38;2;243;139;168m! \x1b[39m"), boxDraft},
		"pi empty":                            {Pi, pi("\x1b[7m\x1b[39m \x1b[0m"), boxEmpty},
		"pi draft":                            {Pi, pi("\x1b[39mh\x1b[7m \x1b[0m"), boxDraft},
		"pi cursor home":                      {Pi, pi("\x1b[7m\x1b[39mm\x1b[0my draft text"), boxDraft},
		"a shell":                             {Antigravity, "$ ls\nREADME.md\n$ ", boxNone},
		"agy question": {Antigravity, "\x1b[38;5;238m" + strings.Repeat("─", 20) + "\n\x1b[1m\x1b[38;5;111m> the prompt\x1b[0m\n\x1b[38;5;238m" + line +
			"\n\n\x1b[1m\x1b[39mQuestion 1/1: Tea or coffee?\x1b[0m\n\n\x1b[38;5;111m> 1. Tea\x1b[39m\n  2. Coffee\n", boxNone},
		"a menu, no box": {Antigravity, "some reply\n" + strings.Repeat("─", 30) + "\n> Yes\n  No\n", boxNone},
		"nothing":        {Muse, "", boxNone},
	} {
		if got := readBox(tc.agent, tc.screen); got != tc.want {
			t.Errorf("%s: read as %d, want %d", name, got, tc.want)
		}
	}
}

func TestTextStyle(t *testing.T) {
	for _, tc := range []struct{ was, args, want string }{
		{"31", "", ""}, {"31", "0", ""}, {"31", "39", ""}, {"31", "1", "31"}, {"", "1;91", "91"},
		{"", "38;5;109", "38;5;109"}, {"", "38;2;1;0;3", "38;2;1;0;3"}, {"", "38:2::1:0:3", "38;2;1;0;3"},
		{"31", "48;5;0", "31"}, {"31", "48;2;0;0;39;1", "31"}, {"", "38;5;0;48;5;30", "38;5;0"}, {"31", "38;5", "38;5"},
	} {
		if got := (textStyle{color: tc.was}).after(tc.args).color; got != tc.want {
			t.Errorf("after ESC[%sm on %q: %q, want %q", tc.args, tc.was, got, tc.want)
		}
	}
	for args, want := range map[string]bool{"2": true, "2;31": true, "1": false, "38;5;2": false, "48;2;2;2;2": false} {
		if got := (textStyle{}).after(args).dim; got != want {
			t.Errorf("after ESC[%sm: dim %v, want %v", args, got, want)
		}
	}
	for _, args := range []string{"", "0", "22"} {
		if (textStyle{dim: true}).after(args).dim {
			t.Errorf("still dim after ESC[%sm", args)
		}
	}
}

// drafting is a tmux whose pane shows a Pi input box that holds draft, and which keeps what is typed.
type drafting struct {
	*fakeHost
	mu    sync.Mutex
	draft func(look int) string // what the box holds at each look
	looks int
	typed []string
}

func newDrafting(t *testing.T, draft func(look int) string) *drafting {
	pause, every, limit := submitPause, holdEvery, holdFor
	t.Cleanup(func() { submitPause, holdEvery, holdFor = pause, every, limit })
	submitPause, holdEvery, holdFor = time.Millisecond, 5*time.Millisecond, 100*time.Millisecond
	d := &drafting{fakeHost: newFakeHost(t), draft: draft}
	d.respond = func(args []string) ([]byte, error) {
		d.mu.Lock()
		defer d.mu.Unlock()
		switch args[1] {
		case "capture-pane":
			d.looks++
			line := strings.Repeat("─", 30)
			return []byte(line + "\n" + d.draft(d.looks) + "\n" + line + "\n"), nil
		case "load-buffer":
			d.typed = append(d.typed, d.stdin[len(d.stdin)-1])
		case "send-keys":
			d.typed = append(d.typed, args[len(args)-1])
		}
		return nil, nil
	}
	return d
}

func (d *drafting) send(ctx context.Context, text string, opts SendOptions) error {
	return typeMessage(ctx, d.env(), Session{ID: "pi-1", Agent: Pi, Location: &Location{Mux: MuxTmux, Pane: "%1"}}, text, opts)
}

func (d *drafting) lineIsEmpty(t *testing.T) {
	t.Helper()
	if left, _ := os.ReadDir(d.env().ContextDropHome() + "/typing"); len(left) != 1 || left[0].Name() != "lock" {
		t.Errorf("the line for the pane still has %v", left)
	}
}

func TestMessageWaitsForADraftToClear(t *testing.T) {
	d := newDrafting(t, func(look int) string {
		if look < 4 {
			return "half a prompt"
		}
		return ""
	})
	if err := d.send(t.Context(), "hello", SendOptions{}); err != nil {
		t.Fatal(err)
	}
	if want := []string{"hello", "Enter"}; !slices.Equal(d.typed, want) {
		t.Errorf("typed %q, want %q", d.typed, want)
	}
	if d.looks != 5 { // the empty box is seen twice: when it cleared, and right before the paste
		t.Errorf("looked %d times", d.looks)
	}
	d.lineIsEmpty(t)
}

func TestMessageIsNotTypedOverADraftThatStays(t *testing.T) {
	d := newDrafting(t, func(int) string { return "half a prompt" })
	err := d.send(t.Context(), "hello", SendOptions{})
	if err == nil || !strings.Contains(err.Error(), "unsent text in its input box") || !strings.Contains(err.Error(), "nothing was typed") {
		t.Errorf("error %v, want that the box has unsent text and nothing was typed", err)
	}
	if len(d.typed) != 0 {
		t.Errorf("typed %q", d.typed)
	}
	d.lineIsEmpty(t)

	// The wait counts from when the send began, and a send that used it up still looks once.
	d.looks = 0
	if err := d.send(t.Context(), "hello", SendOptions{Began: time.Now().Add(-time.Minute)}); err == nil || d.looks != 1 {
		t.Errorf("a send that began a minute ago: %v after %d looks, want refused after one", err, d.looks)
	}
	d.draft = func(int) string { return "" }
	if err := d.send(t.Context(), "hello", SendOptions{Began: time.Now().Add(-time.Minute)}); err != nil {
		t.Errorf("a late send to an empty box: %v", err)
	}
}

// Text that turns up between seeing the box empty and pasting is seen.
func TestTheBoxIsReadAgainRightBeforeThePaste(t *testing.T) {
	d := newDrafting(t, func(look int) string {
		if look == 2 {
			return "just started"
		}
		return ""
	})
	if err := d.send(t.Context(), "hello", SendOptions{}); err != nil {
		t.Fatal(err)
	}
	if d.looks != 4 || len(d.typed) != 2 {
		t.Errorf("typed %q after %d looks, want the message after four", d.typed, d.looks)
	}
}

// A box that goes away while a message waits may have given way to a permission prompt, which the message
// would answer. It may wait for a draft to clear, or for the message before it, which can bring one up.
func TestAMessageDoesNotAnswerAPromptThatTookTheBoxsPlace(t *testing.T) {
	prompt := []byte("Allow this command?\n> Yes\n  No\n")
	t.Run("after a draft", func(t *testing.T) {
		d := newDrafting(t, func(int) string { return "half a prompt" })
		inner := d.respond
		d.respond = func(args []string) ([]byte, error) {
			out, err := inner(args)
			if args[1] == "capture-pane" && d.looks > 1 {
				return prompt, nil
			}
			return out, err
		}
		err := d.send(t.Context(), "hello", SendOptions{})
		if err == nil || !strings.Contains(err.Error(), "permission prompt") || len(d.typed) != 0 {
			t.Errorf("typed %q (%v), want nothing typed", d.typed, err)
		}
	})
	t.Run("after another message", func(t *testing.T) {
		d := newDrafting(t, func(int) string { return "" })
		holdFor = 300 * time.Millisecond
		inner := d.respond
		d.respond = func(args []string) ([]byte, error) {
			out, err := inner(args)
			d.mu.Lock()
			defer d.mu.Unlock()
			if args[1] == "capture-pane" && slices.Contains(d.typed, "Enter") {
				return prompt, nil
			}
			return out, err
		}
		_, before := queueForPane(d.env(), Location{Mux: MuxTmux, Pane: "%1"})
		second := make(chan error)
		go func() { second <- d.send(t.Context(), "second", SendOptions{}) }()
		for looked := 0; looked == 0; time.Sleep(time.Millisecond) {
			d.mu.Lock()
			looked = d.looks
			d.mu.Unlock()
		}
		d.mu.Lock()
		d.typed = append(d.typed, "first", "Enter")
		d.mu.Unlock()
		before()
		if err := <-second; err == nil || !strings.Contains(err.Error(), "permission prompt") || !slices.Equal(d.typed, []string{"first", "Enter"}) {
			t.Errorf("typed %q (%v), want only the first message", d.typed, err)
		}
	})
}

func TestAnUnreadableBoxHoldsNothingUp(t *testing.T) {
	d := newDrafting(t, func(int) string { return "" })
	inner := d.respond
	d.respond = func(args []string) ([]byte, error) {
		if args[1] == "capture-pane" {
			return nil, fmt.Errorf("no such command")
		}
		return inner(args)
	}
	// Nor does it once the message has waited for another.
	_, before := queueForPane(d.env(), Location{Mux: MuxTmux, Pane: "%1"})
	time.AfterFunc(20*time.Millisecond, before)
	for _, text := range []string{"hello", "again"} {
		if err := d.send(t.Context(), text, SendOptions{}); err != nil {
			t.Errorf("%s: %v", text, err)
		}
	}
	if want := []string{"hello", "Enter", "again", "Enter"}; !slices.Equal(d.typed, want) {
		t.Errorf("typed %q, want %q", d.typed, want)
	}
}

// A sender that gives up while the message waits is told so and nothing is typed; one that gives up once
// it is pasted does not leave it in the box without its Enter.
func TestGivingUpNeverLeavesHalfAMessage(t *testing.T) {
	d := newDrafting(t, func(int) string { return "half a prompt" })
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Millisecond)
	defer cancel()
	if err := d.send(ctx, "hello", SendOptions{}); err == nil || len(d.typed) != 0 {
		t.Errorf("typed %q (%v) for a sender that had given up", d.typed, err)
	}
	d.lineIsEmpty(t)

	d = newDrafting(t, func(int) string { return "" })
	ctx, cancel = context.WithCancel(t.Context())
	env := d.env()
	run := env.Run
	env.Run = func(ctx context.Context, stdin []byte, name string, args ...string) ([]byte, error) {
		out, err := run(ctx, stdin, name, args...)
		if args[0] == "load-buffer" {
			cancel()
		}
		if ctx.Err() != nil {
			return nil, ctx.Err() // a command dies with its context
		}
		return out, err
	}
	s := Session{ID: "pi-1", Agent: Pi, Location: &Location{Mux: MuxTmux, Pane: "%1"}}
	if err := typeMessage(ctx, env, s, "hello", SendOptions{}); err != nil || !slices.Equal(d.typed, []string{"hello", "Enter"}) {
		t.Errorf("typed %q (%v), want the message and its Enter", d.typed, err)
	}
}

// Messages that wait for one pane go in whole, one after the other, in the order they came.
func TestMessagesToOnePaneKeepTheirOrder(t *testing.T) {
	var cleared time.Time
	d := newDrafting(t, func(int) string {
		if time.Now().Before(cleared) {
			return "half a prompt"
		}
		return ""
	})
	holdFor, cleared = 20*time.Second, time.Now().Add(150*time.Millisecond)
	var wg sync.WaitGroup
	var want []string
	for i := range 6 {
		text := fmt.Sprintf("message %d", i)
		want = append(want, text, "Enter")
		wg.Go(func() {
			if err := d.send(t.Context(), text, SendOptions{}); err != nil {
				t.Errorf("%s: %v", text, err)
			}
		})
		// The next comes once this one is in line.
		for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(time.Millisecond) {
			if in, _ := os.ReadDir(d.env().ContextDropHome() + "/typing"); len(in) == i+2 {
				break
			}
		}
	}
	wg.Wait()
	if !slices.Equal(d.typed, want) {
		t.Errorf("typed %q, want %q", d.typed, want)
	}
	d.lineIsEmpty(t)
}

// The line is shared by every process on the machine, and one that dies in it does not hold up the rest.
func TestALineSurvivesAProcessThatDies(t *testing.T) {
	at := Location{Mux: MuxRex, Pane: "block:1"}
	if home := os.Getenv("CONTEXT_DROP_TEST_QUEUE_HOME"); home != "" {
		queueForPane(&Env{Home: home, Getenv: func(string) string { return "" }}, at)
		fmt.Println("in line")
		time.Sleep(time.Minute)
		return
	}
	home := t.TempDir()
	other := exec.Command(os.Args[0], "-test.run=^TestALineSurvivesAProcessThatDies$")
	other.Env = append(os.Environ(), "CONTEXT_DROP_TEST_QUEUE_HOME="+home)
	out, err := other.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := other.Start(); err != nil {
		t.Fatal(err)
	}
	defer other.Process.Kill() //nolint:errcheck
	if said, _ := bufio.NewReader(out).ReadString('\n'); said != "in line\n" {
		t.Fatalf("the other process said %q", said)
	}
	env := &Env{Home: home, Getenv: func(string) string { return "" }}
	first, release := queueForPane(env, at)
	defer release()
	if first() {
		t.Fatal("went ahead of another process's message")
	}
	if elsewhere, done := queueForPane(env, Location{Mux: MuxRex, Pane: "block:10"}); !elsewhere() {
		t.Error("a message to another pane waited")
	} else {
		done()
	}
	_ = other.Process.Kill()
	_ = other.Wait()
	if !first() {
		t.Error("still waiting for a process that died")
	}
}
