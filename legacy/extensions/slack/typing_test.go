package slack_test

import (
	"context"
	"testing"
	"time"

	"contextdrop.dev/context-drop/legacy/agentapi"
	"contextdrop.dev/context-drop/legacy/extensions/sdk"
)

func TestSlackNativeThreadTypingLifecycle(t *testing.T) {
	o, fs, _, c, ext := slackOrgExt(t)
	ext.TypingTTL = 150 * time.Millisecond

	// 1. Agent opens a thread in #deploys, person replies -> native status set on that thread.
	sent, err := c.Send(t.Context(), agentapi.SendRequest{To: "#deploys", Text: "starting", Agent: "cc-00000001"})
	if err != nil || len(sent.Results) != 1 {
		t.Fatalf("open thread: %+v %v", sent, err)
	}
	rootTS := sent.Results[0].TS
	if rootTS == "" {
		t.Fatal("missing initial post ts")
	}

	// Deliver person reply in thread -> assistant.threads.setStatus called with non-empty status.
	o.slackEvent(t, "ev-thread-1", threadEvent("U0000ALX", "C0000DEP", rootTS, "check it", "1700000010.000000"))
	waitFor(t, "native typing status set", func() bool {
		sc := fs.called("assistant.threads.setStatus")
		return len(sc) >= 1 && sc[0]["channel_id"] == "C0000DEP" && sc[0]["thread_ts"] == rootTS && sc[0]["status"] != ""
	})

	// 2. TTL expiration clears status with status="" without posting any placeholder message.
	postsBefore := len(fs.called("chat.postMessage"))
	waitFor(t, "native typing status cleared on TTL", func() bool {
		sc := fs.called("assistant.threads.setStatus")
		return len(sc) >= 2 && sc[len(sc)-1]["status"] == ""
	})
	if postsAfter := len(fs.called("chat.postMessage")); postsAfter != postsBefore {
		t.Fatalf("typing indicator posted placeholder message: %d -> %d", postsBefore, postsAfter)
	}

	// 3. Top-level DM sets status on incoming ts and explicitly clears it when agent replies at top of DM.
	if _, err := c.Send(t.Context(), agentapi.SendRequest{To: "@alex", Text: "hi alex", Agent: "cc-00000001"}); err != nil {
		t.Fatal(err)
	}
	beforeDM := len(fs.called("assistant.threads.setStatus"))
	o.slackEvent(t, "ev-dm-1", map[string]any{
		"type": "message", "channel": "D0000ALX", "channel_type": "im",
		"user": "U0000ALX", "text": "status?", "ts": "1700000020.000000",
	})
	waitFor(t, "DM native typing set", func() bool {
		sc := fs.called("assistant.threads.setStatus")
		return len(sc) > beforeDM && sc[len(sc)-1]["channel_id"] == "D0000ALX" && sc[len(sc)-1]["thread_ts"] == "1700000020.000000" && sc[len(sc)-1]["status"] != ""
	})
	beforeReply := len(fs.called("assistant.threads.setStatus"))
	if _, err := c.Send(t.Context(), agentapi.SendRequest{To: "slack:D0000ALX", Text: "all good", Agent: "cc-00000001"}); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "DM native typing cleared on top-level reply", func() bool {
		sc := fs.called("assistant.threads.setStatus")
		return len(sc) > beforeReply && sc[len(sc)-1]["channel_id"] == "D0000ALX" && sc[len(sc)-1]["status"] == ""
	})

	// 4. Slow idle receipt does NOT clear active typing, nor does a top-level post in the same channel.
	// Only ReceiptEnded / offline / reply in that thread clears it.
	ext.TypingTTL = 5 * time.Second
	beforeEnd := len(fs.called("assistant.threads.setStatus"))
	o.slackEvent(t, "ev-thread-2", threadEvent("U0000ALX", "C0000DEP", rootTS, "still there?", "1700000030.000000"))
	waitFor(t, "typing set before slow/top-level checks", func() bool {
		return len(fs.called("assistant.threads.setStatus")) > beforeEnd
	})
	afterSet := len(fs.called("assistant.threads.setStatus"))
	ext.Receipts(context.Background(), "acme", []sdk.Receipt{{
		Watch:  sdk.Watch{Message: "C0000DEP/1700000030.000000", Conversation: "C0000DEP/" + rootTS},
		Agent:  "laptop/cc-00000001",
		State:  sdk.ReceiptSlow,
		Status: agentapi.StatusIdle,
	}})
	if _, err := c.Send(t.Context(), agentapi.SendRequest{To: "#deploys", Text: "unrelated top-level update", Agent: "cc-00000001"}); err != nil {
		t.Fatal(err)
	}
	if len(fs.called("assistant.threads.setStatus")) != afterSet {
		t.Fatalf("idle slow receipt or top-level channel post cleared unrelated thread typing: %+v", fs.called("assistant.threads.setStatus")[afterSet:])
	}

	beforeClear := len(fs.called("assistant.threads.setStatus"))
	ext.Receipts(context.Background(), "acme", []sdk.Receipt{{
		Watch: sdk.Watch{Message: "C0000DEP/1700000030.000000", Conversation: "C0000DEP/" + rootTS},
		Agent: "laptop/cc-00000001",
		State: sdk.ReceiptEnded,
	}})
	waitFor(t, "typing cleared on ReceiptEnded", func() bool {
		sc := fs.called("assistant.threads.setStatus")
		return len(sc) > beforeClear && sc[len(sc)-1]["status"] == ""
	})

	// 5. Unsupported workspace/scope degrades silently: delivery succeeds, no placeholder post, no follow-up clear.
	fs.mu.Lock()
	fs.typingError = "missing_scope"
	fs.mu.Unlock()
	postsBeforeErr := len(fs.called("chat.postMessage"))
	statusBeforeErr := len(fs.called("assistant.threads.setStatus"))
	o.slackEvent(t, "ev-dm-2", map[string]any{
		"type": "message", "channel": "D0000ALX", "channel_type": "im",
		"user": "U0000ALX", "text": "fallback check", "ts": "1700000040.000000",
	})
	waitFor(t, "status attempted under missing_scope", func() bool {
		return len(fs.called("assistant.threads.setStatus")) > statusBeforeErr
	})
	if postsAfterErr := len(fs.called("chat.postMessage")); postsAfterErr != postsBeforeErr {
		t.Fatalf("degraded typing posted placeholder message: %d -> %d", postsBeforeErr, postsAfterErr)
	}
}
