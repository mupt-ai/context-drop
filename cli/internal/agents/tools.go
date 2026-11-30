package agents

import (
	"encoding/json"
	"regexp"
	"strings"
	"time"
)

// Tool is one tool call an agent made, summarized to a line or two so a reader sees what the agent did
// without the full input or output.
type Tool struct {
	Name string `json:"name"`
	// Input is the command, path, pattern, or query it ran on, or else its arguments as compact JSON.
	Input string `json:"input,omitempty"`
	// Result is the start of its output, when the transcript has it. A file tool's output is the file,
	// so only its failure is kept.
	Result string `json:"result,omitempty"`
	Failed bool   `json:"failed,omitempty"`

	fileTool bool
}

const (
	toolInputMax  = 120
	toolResultMax = 120
)

// toolInputKeys are the arguments that say what a call is about, most telling first. A search's pattern
// comes before its path, so a search scoped to a path still shows its matches.
var toolInputKeys = []string{"command", "cmd", "CommandLine", "pattern", "query", "file_path", "filePath", "path", "url", "skill", "description", "prompt", "message"}

var fileInputKeys = map[string]bool{"file_path": true, "filePath": true, "path": true}

// newTool summarizes a call from its name and input: an object, a JSON object as a string, or free text
// (such as a Codex patch).
func newTool(name string, input any) *Tool {
	t := &Tool{Name: name}
	if s, ok := input.(string); ok {
		var parsed map[string]any
		if json.Unmarshal([]byte(s), &parsed) == nil {
			input = parsed
		} else {
			t.Input, t.fileTool = textInput(s)
			return t
		}
	}
	args, _ := input.(map[string]any)
	if len(args) == 0 {
		return t
	}
	for _, key := range toolInputKeys {
		if v, ok := args[key].(string); ok && strings.TrimSpace(v) != "" {
			t.Input = summary(v, toolInputMax)
			t.fileTool = fileInputKeys[key]
			return t
		}
	}
	var data strings.Builder
	enc := json.NewEncoder(&data)
	enc.SetEscapeHTML(false) // keep code readable: => not \u003e
	if enc.Encode(args) == nil {
		t.Input = summary(data.String(), toolInputMax)
	}
	return t
}

// textInput summarizes free-text input; a patch is summarized by the files it touches.
func textInput(s string) (string, bool) {
	var files []string
	for _, line := range strings.Split(s, "\n") {
		for _, op := range []string{"Add", "Update", "Delete"} {
			if path, ok := strings.CutPrefix(line, "*** "+op+" File: "); ok {
				files = append(files, op+" "+strings.TrimSpace(path))
			}
		}
	}
	if len(files) > 0 {
		return oneLine(strings.Join(files, ", "), toolInputMax), true
	}
	return summary(s, toolInputMax), false
}

// setResult records a call's output: its first two lines, unless it looks like it holds secrets.
func (t *Tool) setResult(output string, failed bool) {
	t.Failed = failed
	if t.fileTool && !failed {
		return
	}
	if len(output) > 8<<10 {
		output = output[:8<<10]
	}
	if output = strings.TrimSpace(output); output == "" || secretDump(output) {
		return
	}
	var lines []string
	for _, line := range strings.Split(output, "\n") {
		if line = strings.TrimSpace(line); line != "" {
			lines = append(lines, line)
			if len(lines) == 2 {
				break
			}
		}
	}
	t.Result = summary(strings.Join(lines, " ⏎ "), toolResultMax)
}

// appendTool appends a tool message, remembering the call's ID so its result can be attached when it
// appears later in the transcript.
func appendTool(msgs []Message, pending map[string]int, id string, tool *Tool, t time.Time) []Message {
	if id != "" {
		pending[id] = len(msgs)
	}
	return append(msgs, Message{Role: "tool", Time: t, Tool: tool})
}

// attachResult records the output of the call with this ID, if the call is in msgs.
func attachResult(msgs []Message, pending map[string]int, id, output string, failed bool) {
	if i, ok := pending[id]; ok && msgs[i].Tool != nil {
		msgs[i].Tool.setResult(output, failed)
	}
}

// contentMessages appends a list of content blocks in order: runs of text blocks as one message of role,
// and each tool call (Claude Code's tool_use, Pi's toolCall, OpenCode's tool) as a tool message.
func contentMessages(msgs []Message, pending map[string]int, role string, content any, t time.Time) []Message {
	blocks, ok := content.([]any)
	if !ok {
		return appendMessage(msgs, role, blockText(content, "text"), t)
	}
	var text []string
	flush := func() {
		msgs = appendMessage(msgs, role, strings.Join(text, "\n"), t)
		text = nil
	}
	for _, item := range blocks {
		b, _ := item.(map[string]any)
		switch str(b, "type") {
		case "text":
			text = append(text, str(b, "text"))
		case "tool_use":
			flush()
			msgs = appendTool(msgs, pending, str(b, "id"), newTool(str(b, "name"), b["input"]), t)
		case "toolCall":
			flush()
			msgs = appendTool(msgs, pending, str(b, "id"), newTool(str(b, "name"), b["arguments"]), t)
		case "tool":
			flush()
			msgs = appendTool(msgs, pending, "", openCodeTool(b), t)
		}
	}
	flush()
	return msgs
}

var (
	envLine    = regexp.MustCompile(`(?m)^\s*(export\s+)?[A-Z][A-Z0-9_]*=`)
	secretPair = regexp.MustCompile(`(?i)([A-Za-z0-9_.-]*(?:token|secret|passw(?:or)?d|pwd|api[_-]?key|access[_-]?key|private[_-]?key|credentials?|authorization|cookie)["']?\s*[=:]\s*)("[^"]*"|'[^']*'|[^\s,;&]+)`)
	bearer     = regexp.MustCompile(`(?i)\b(bearer|basic)\s+[A-Za-z0-9._~+/=-]{8,}`)
	keyPrefix  = regexp.MustCompile(`\b(sk-[A-Za-z0-9_-]{16,}|gh[pousr]_[A-Za-z0-9]{20,}|github_pat_[A-Za-z0-9_]{20,}|xox[abposr]-[A-Za-z0-9-]{10,}|AKIA[0-9A-Z]{16}|AIza[0-9A-Za-z_-]{30,}|glpat-[A-Za-z0-9_-]{16,})`)
	blob       = regexp.MustCompile(`[A-Za-z0-9+=_-]{48,}`)
	urlLogin   = regexp.MustCompile(`://[^/\s:@]+:[^/\s@]+@`)
)

// secretDump reports output that is mostly secrets: an environment dump or a private key.
func secretDump(s string) bool {
	return len(envLine.FindAllStringIndex(s, 3)) >= 3 || strings.Contains(s, "PRIVATE KEY-----")
}

// summary is s on one line of at most max runes, with what looks like a credential blanked. It is
// redacted before it is cut, so a cut cannot leave part of a secret too short to recognize.
func summary(s string, max int) string {
	return oneLine(redact(oneLine(s, 1000)), max)
}

// redact blanks values that look like credentials, logins in URLs, and long opaque strings.
func redact(s string) string {
	s = secretPair.ReplaceAllString(s, "${1}…")
	s = bearer.ReplaceAllString(s, "${1} …")
	s = keyPrefix.ReplaceAllString(s, "…")
	s = urlLogin.ReplaceAllString(s, "://…@")
	return blob.ReplaceAllString(s, "…")
}
