package agents

import "testing"

func TestSenderLineNamesWhoSentAMessage(t *testing.T) {
	for _, c := range []struct {
		opts SendOptions
		want string
	}{
		{SendOptions{}, ""},
		{SendOptions{From: "laptop"}, "[context-drop] From laptop."},
		{SendOptions{From: "laptop", ReplyTo: "laptop/cc-1a2b3c4d"}, `[context-drop] Agent laptop/cc-1a2b3c4d, not your user. Reply only if you have something it needs (an answer, a result, a question), not to acknowledge: cdrop send laptop/cc-1a2b3c4d "..."`},
	} {
		if got := senderLine(c.opts); got != c.want {
			t.Errorf("senderLine(%+v) = %q, want %q", c.opts, got, c.want)
		}
	}
}
