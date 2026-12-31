package hires

import (
	"encoding/json"
	"errors"
	"regexp"
	"strconv"
	"strings"

	"contextdrop.dev/context-drop/modkit"
	"contextdrop.dev/context-drop/mods/hires/api"
)

var destinations = map[string]*regexp.Regexp{
	"slack":  regexp.MustCompile(`^[CDG][A-Z0-9]{0,31}$`),
	"github": regexp.MustCompile(`^[A-Za-z0-9-]+/[A-Za-z0-9_.-]+#[1-9][0-9]*$`),
	"linear": uuid,
}

// ProviderTool is the full list of provider operations a hire can request.
// The organization must also grant the worker the exact method in relay policy.
func ProviderTool(name string) bool {
	return providerRead(name) || name == "github.reply_to" || name == "linear.reply_to" || name == "slack.reply_to"
}

func providerRead(name string) bool {
	switch name {
	case "github.read_pr", "github.read_issue", "github.watch_pr", "linear.details", "slack.history":
		return true
	}
	return false
}

// providerInput binds an operation to one installation account and resource.
// The model cannot supply provider flags, paths, reply threads or cursors.
func providerInput(method, target, text string) (map[string]any, bool) {
	provider, local, _ := strings.Cut(method, ".")
	account, resource, ok := strings.Cut(target, "/")
	if !ProviderTool(method) || !ok || !label(target) || account == "" || strings.Contains(account, "*") {
		return nil, false
	}
	in := map[string]any{"account": account}
	if local == "reply_to" {
		dest, event, _ := strings.Cut(resource, "@")
		id, err := strconv.ParseInt(event, 10, 64)
		if err != nil || id < 1 || strconv.FormatInt(id, 10) != event {
			return nil, false
		}
		resource = dest
		in["id"], in["text"] = id, text
	}
	in["target"] = resource
	return in, destinations[provider].MatchString(resource)
}

func providerCall(c modkit.Context, in api.ToolInput) (api.Observation, error) {
	var zero api.Observation
	input, ok := providerInput(in.Method, in.Target, in.Text)
	if !ok {
		return zero, invalid("unsupported provider grant")
	}
	raw, err := modkit.Invoke[json.RawMessage](c, in.Method, input)
	// Only known reads may clear the uncertain reservation on failure.
	// Provider diagnostics can contain private data or untrusted instructions.
	if providerRead(in.Method) {
		if cause := c.Err(); cause != nil {
			return zero, cause
		}
		var e *modkit.Error
		if errors.As(err, &e) {
			switch e.Code {
			case "busy", "unavailable", "timeout":
				return api.Observation{Status: "read_failed", Text: "Read temporarily unavailable."}, nil
			}
		}
	}
	if err != nil {
		return zero, err
	}
	if len(raw) > 65536 {
		if providerRead(in.Method) {
			return api.Observation{Status: "read_failed", Text: "Read exceeded 64 KiB."}, nil
		}
		return zero, invalid("provider result exceeds 64 KiB")
	}
	if strings.HasSuffix(in.Method, ".reply_to") {
		var receipt struct {
			ID string `json:"id"`
		}
		if json.Unmarshal(raw, &receipt) != nil || !label(receipt.ID) {
			return zero, invalid("missing provider receipt")
		}
		return api.Observation{Status: "sent", Text: receipt.ID}, nil
	}
	return api.Observation{Status: "read", Text: string(raw)}, nil
}
