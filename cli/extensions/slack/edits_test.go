package slack

import (
	"fmt"
	"testing"
	"time"
)

// The messages noted are the last maxHanded, but one being dealt with is kept however old it is: what comes
// of it is still to be noted.
func TestTheOldestMessagesHandedOverMakeRoomButNotOneBeingDealtWith(t *testing.T) {
	var h handedOver
	note := func(ts string) event { return event{Channel: "C1", TS: ts} }
	h.add(handed{Channel: "C1", TS: "held", Held: time.Now().Add(time.Minute)})
	for n := range maxHanded + 2 {
		ts := fmt.Sprint(n)
		if i := h.add(handed{Channel: "C1", TS: ts}); i != h.at("", note(ts)) {
			t.Fatalf("message %s added at %d, found at %d", ts, i, h.at("", note(ts)))
		}
	}
	if len(h.Messages) != maxHanded || h.at("", note("held")) != 0 {
		t.Fatalf("%d messages kept, the held one at %d", len(h.Messages), h.at("", note("held")))
	}
	if h.at("", note("2")) >= 0 || h.at("", note("3")) != 1 {
		t.Fatal("want the oldest let go of first")
	}
}
