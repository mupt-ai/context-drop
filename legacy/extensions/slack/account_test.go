package slack

import (
	"testing"

	"contextdrop.dev/context-drop/legacy/extensions/sdk"
	"contextdrop.dev/context-drop/legacy/shared/requiretest"
)

func TestChannelReplyAddress(t *testing.T) {
	e := &Ext{}
	for _, tc := range []struct{ channel, kind, want string }{
		{"C0000DEP", "", "slack:C0000DEP"},
		{"G0000WAR", "group", "slack:G0000WAR"},
		{"G0000WAR", "mpim", ""},
		{"G0000WAR", "", ""},
		{"D0000ALX", "im", ""},
	} {
		ev := event{Channel: tc.channel, ChannelType: tc.kind, TS: "10.0"}
		ctx := e.asWriter(t.Context(), "org", "app", "app", "agent", writer{}, "team", ev)
		d, _ := sdk.MessageDetailsOf(ctx)
		requiretest.Equal(t, d.ChannelReplyTo, tc.want)
	}
}
