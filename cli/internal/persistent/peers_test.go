package persistent

import (
	"testing"
	"time"
)

// A message to another persistent agent may be answered once, by that agent, in time.
func TestAMessageToAPersistentAgentIsAnsweredOnceByItInTime(t *testing.T) {
	now := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
	var c persistent
	c.await("r1", "agent-ops/pi-1", now, time.Hour)
	c.await("r2", "agent-ops/pi-1", now, time.Hour)
	if c.answered("r1", "agent-bob/pi-2", now, time.Hour) {
		t.Fatal("another agent answered a message that went to ops")
	}
	if c.answered("", "agent-ops/pi-1", now, time.Hour) {
		t.Fatal("an answer that names no message was taken")
	}
	if !c.answered("r1", "agent-ops/pi-1", now.Add(time.Minute), time.Hour) {
		t.Fatal("the answer was refused")
	}
	if c.answered("r1", "agent-ops/pi-1", now.Add(time.Minute), time.Hour) {
		t.Fatal("the same message was answered twice")
	}
	if c.answered("r2", "agent-ops/pi-1", now.Add(2*time.Hour), time.Hour) {
		t.Fatal("a late answer was taken")
	}
	if len(c.Awaiting) != 0 {
		t.Fatalf("still awaiting %+v", c.Awaiting)
	}
}
