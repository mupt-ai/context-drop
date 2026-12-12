package pool

import (
	"context"
	"fmt"
	"log/slog"
	"time"

	"contextdrop.dev/context-drop/internal/agents"
)

// WatchBlocked runs alongside the daemon. Observe completed scans, including
// unshared local launches, without holding up discovery or the org connection.
func (c *Scans) WatchBlocked(ctx context.Context, client Client, log *slog.Logger) {
	tick := time.NewTicker(time.Second)
	defer tick.Stop()
	var last *scan
	// A zero time marks a delivered alert. Back off after a failed send.
	attempts := map[string]time.Time{}
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
			c.mu.Lock()
			s := c.last
			c.mu.Unlock()
			if s != nil && s != last {
				last = s
				s.notifyBlocked(ctx, client, attempts, log)
			}
		}
	}
}

func (s *scan) notifyBlocked(ctx context.Context, client Client, attempts map[string]time.Time, log *slog.Logger) {
	blocked := map[string]bool{}
	for _, child := range s.idx.Sessions {
		if child.Agent != agents.Codex || child.Subagent || child.Status != agents.StatusBlocked {
			continue
		}
		blocked[child.ID] = true
		if retry, ok := attempts[child.ID]; ok && (retry.IsZero() || s.began.Before(retry)) {
			continue
		}
		starter, err := s.env.StartedFor(ctx, child)
		if err != nil || starter == "" || starter == child.ID || starter == client.Machine+"/"+child.ID {
			continue
		}
		delivery, cancel := context.WithTimeout(ctx, 15*time.Second)
		err = s.alertStarter(delivery, client, child.ID, starter)
		cancel()
		if err != nil {
			attempts[child.ID] = s.began.Add(30 * time.Second)
			log.Warn("could not notify starter of blocked agent", "agent", child.ID, "err", err)
			continue
		}
		attempts[child.ID] = time.Time{}
	}
	for id := range attempts {
		if !blocked[id] {
			delete(attempts, id)
		}
	}
}

func (s *scan) alertStarter(ctx context.Context, client Client, child, starter string) error {
	text := fmt.Sprintf("Codex agent %s/%s is blocked waiting for approval or user input. Ask the user to review the prompt in its terminal.", client.Machine, child)
	if _, _, remote := SplitID(starter); remote {
		out, err := client.Send(ctx, SendRequest{Target: Selector{ID: starter}, Agent: child, Text: text})
		if err != nil {
			return err
		}
		if len(out.Results) != 1 || !out.Results[0].Delivered {
			return fmt.Errorf("message to %s was not delivered", starter)
		}
		return nil
	}
	parent, err := resolve(s.idx, starter)
	if err != nil || parent.Status == agents.StatusBlocked {
		return fmt.Errorf("starter %s unavailable", starter)
	}
	_, err = agents.Send(ctx, s.env, s.providers, s.idx, parent, text, agents.SendOptions{From: "Context Drop"})
	return err
}
