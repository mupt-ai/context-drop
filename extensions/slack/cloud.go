package slack

import (
	"context"
	"encoding/json"
	"regexp"
	"slices"
	"strings"
	"time"

	"contextdrop.dev/context-drop/extensions/sdk"
)

// A cloud thread belongs to its linked author. Never add it to general
// routing, where every participant's replies are delivered.
type cloudThread struct {
	Team, Channel, TS, User, Person, Member, URL string
	Decision, GreenPR                            string
	Started                                      time.Time
}

var issueLink = regexp.MustCompile(`^<?https://github\.com/([A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+)/issues/[0-9]+(?:\|[^>]+)?>?(?:\s|$)`)
var pullLink = regexp.MustCompile(`^https://github\.com/[A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+/pull/[0-9]+$`)

func (t cloudThread) post(ctx context.Context, cl Client, text string) error {
	_, err := cl.Call(ctx, "chat.postMessage", map[string]any{"channel": t.Channel, "thread_ts": t.TS, "text": text, "unfurl_links": false, "unfurl_media": false})
	return err
}

func (e *Ext) cloudMessage(ctx context.Context, cl Client, org string, w Workspace, ev event) bool {
	h, ok := e.host.(sdk.CloudHost)
	if !ok || ev.TS == "" || ev.Channel == "" {
		return false
	}
	text := strings.TrimSpace(ev.Text)
	if ev.ThreadTS != "" && ev.ThreadTS != ev.TS {
		st, err := e.get(org)
		if err != nil {
			return false
		}
		for _, t := range st.Clouds {
			if t.Team != w.TeamID || t.Channel != ev.Channel || t.TS != ev.ThreadTS {
				continue
			}
			if t.User == ev.User && text != "" && time.Since(t.Started) < routeTTL && e.writer(org, ev.User).Person == t.Person {
				if err := h.CloudSteer(ctx, org, t.Person, t.Member, text); err != nil {
					_ = t.post(ctx, cl, "Pi could not receive this reply. Check the session in the console.")
				}
			}
			return true
		}
		return false
	}
	mention := "<@" + w.BotUserID + ">"
	if w.BotUserID == "" || (!strings.HasPrefix(text, mention) && ev.ChannelType != "im") {
		return false
	}
	text = strings.TrimSpace(strings.TrimPrefix(text, mention))
	prompt, ok := strings.CutPrefix(text, "cloud ")
	if !ok {
		return false
	}
	prompt = strings.TrimSpace(prompt)
	t := cloudThread{Team: w.TeamID, Channel: ev.Channel, TS: ev.TS, User: ev.User, Person: e.writer(org, ev.User).Person, Started: time.Now().UTC()}
	if t.Person == "" {
		_ = t.post(ctx, cl, notLinked)
		return true
	}
	match := issueLink.FindStringSubmatch(prompt)
	if match == nil {
		_ = t.post(ctx, cl, "Send cloud followed by a GitHub issue URL and optional instructions.")
		return true
	}
	id, link, err := h.CloudStart(ctx, org, t.Person, match[1], prompt)
	if err != nil {
		_ = t.post(ctx, cl, "Could not start Pi. Check cloud access and repository permissions in the console.")
		return true
	}
	t.Member, t.URL = id, link
	err = e.update(org, func(st *state) error {
		if len(st.Installs) == 0 || st.Installs[0].TeamID != t.Team {
			return ErrNotInstalled
		}
		st.Clouds = slices.DeleteFunc(st.Clouds, func(c cloudThread) bool { return time.Since(c.Started) >= routeTTL })
		st.Clouds = append(st.Clouds, t)
		return nil
	})
	if err != nil {
		_ = t.post(ctx, cl, "<"+link+"|Open Pi session>. Thread updates are unavailable.")
	} else {
		_ = t.post(ctx, cl, "<"+link+"|Open Pi session> · Reply here to steer Pi.")
	}
	return true
}

// Run resumes notification watches after restart. Collect first, so no host
// operations or network calls happen inside the extension state scan.
func (e *Ext) Run(ctx context.Context) {
	h, ok := e.host.(sdk.CloudHost)
	if !ok {
		return
	}
	tick := time.NewTicker(30 * time.Second)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
			pending := map[string][]cloudThread{}
			err := e.host.Each(Name, func(org string, data json.RawMessage) error {
				var st state
				if err := json.Unmarshal(data, &st); err != nil {
					return err
				}
				if len(st.Clouds) > 0 {
					pending[org] = st.Clouds
				}
				return nil
			})
			if err != nil {
				e.host.Log().Warn("reading cloud threads", "error", err)
			}
			for org, threads := range pending {
				for _, t := range threads {
					if ctx.Err() != nil {
						return
					}
					one, cancel := context.WithTimeout(ctx, 20*time.Second)
					e.notifyCloud(one, h, org, t)
					cancel()
				}
			}
		}
	}
}

func (e *Ext) notifyCloud(ctx context.Context, h sdk.CloudHost, org string, t cloudThread) {
	w, tok, err := e.workspace(org)
	if err != nil || w.TeamID != t.Team {
		return
	}
	expired := time.Since(t.Started) >= routeTTL || e.writer(org, t.User).Person != t.Person
	var status sdk.CloudStatus
	if !expired {
		status, err = h.CloudStatus(ctx, org, t.Person, t.Member)
		if err != nil {
			return
		}
	}
	next := t
	var lines []string
	if status.DecisionID != "" && status.DecisionID != t.Decision {
		next.Decision = status.DecisionID
		lines = append(lines, "Pi needs a decision. <"+t.URL+"|Review in the console>")
	}
	if status.Green && status.PRURL != t.GreenPR && pullLink.MatchString(status.PRURL) {
		next.GreenPR = status.PRURL
		lines = append(lines, "Checks passed · <"+status.PRURL+"|Open pull request>")
	}
	if len(lines) == 0 && !expired && !status.Ended {
		return
	}
	// Only one replica may advance this version. Restore on delivery failure.
	replace := func(old, new cloudThread, remove bool) error {
		return e.update(org, func(st *state) error {
			i := slices.Index(st.Clouds, old)
			if i < 0 {
				return errNoChange
			}
			if remove {
				st.Clouds = slices.Delete(st.Clouds, i, i+1)
			} else {
				st.Clouds[i] = new
			}
			return nil
		})
	}
	if len(lines) == 0 {
		_ = replace(t, next, true)
		return
	}
	if replace(t, next, false) != nil {
		return
	}
	if next.post(ctx, Client{Token: tok, Base: e.API}, strings.Join(lines, "\n")) != nil {
		_ = replace(next, t, false)
	}
}
