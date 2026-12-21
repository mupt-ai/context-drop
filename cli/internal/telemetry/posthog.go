package telemetry

import (
	"encoding/json"
	"net/http"
	"time"
)

// Capture sends a product event to PostHog. distinctID is a pseudonym or a one-time signup ID; with none,
// the event is the org's, and makes no person in PostHog. org is the org's Pseudonym, or empty. props
// are the event's few enumerated values: callers allowlist both the event and every value.
func (c *Client) Capture(event, distinctID, org string, props map[string]string) {
	if !c.Analytics() || event == "" {
		return
	}
	p := map[string]any{
		"$lib":           "context-drop-server",
		"$geoip_disable": true, // the server's address is not the person's, and theirs is never sent
	}
	for k, v := range props {
		p[k] = v
	}
	if event == "console_signed_up" && props["deployment"] == "hosted" {
		p["$process_person_profile"] = false
	}
	if org != "" {
		p["org"] = org
		p["$groups"] = map[string]string{"organization": org}
	}
	if distinctID == "" {
		distinctID = org
		p["$process_person_profile"] = false
	}
	if distinctID == "" {
		return
	}
	body, err := json.Marshal(map[string]any{
		"api_key":     c.cfg.PostHogKey,
		"event":       event,
		"distinct_id": distinctID,
		"properties":  p,
		"timestamp":   time.Now().UTC().Format(time.RFC3339Nano),
	})
	if err != nil {
		return
	}
	c.enqueue(request{url: c.capture, header: http.Header{"Content-Type": {"application/json"}}, body: body})
}
