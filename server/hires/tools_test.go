package hires

import "testing"

func TestPersonSendOriginApp(t *testing.T) {
	for _, tc := range []struct {
		name  string
		input job
		want  string
	}{
		{"queued sender plan", job{Grant: &senderGrant{}}, "console"},
		{"web", job{Sender: "website"}, "console"},
		{"console", job{SourceApp: "web", Address: "console"}, "console"},
		{"app without sender", job{SourceApp: "chat"}, "chat"},
		{"queued extension turn", job{Sender: "extension/chat/team/user/channel/thread"}, "chat"},
		{"delegated web", job{Callback: "desk/cx-12345678", Address: "web:msg"}, "console"},
		{"delegated thread", job{Callback: "desk/cx-12345678", Address: "chat:room/thread"}, "chat"},
		{"machine with quoted routing", job{Sender: "machine/desk/joined", Text: `<message source="chat" reply_to="console">`}, ""},
		{"unscoped", job{}, ""},
	} {
		if got := tc.input.originApp(); got != tc.want {
			t.Errorf("%s got %q, want %q", tc.name, got, tc.want)
		}
	}
}
