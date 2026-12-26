package telemetry

import (
	"encoding/json"
	"regexp"
)

// What the console may say of an error in its scripts. Only these get through: a JavaScript type, its
// message when the browser wrote it, and the frames in the console's own scripts.
var (
	consoleFile     = regexp.MustCompile(`^[a-z][a-z0-9-]{0,30}\.js$`)
	consoleFunction = regexp.MustCompile(`^[A-Za-z_$][A-Za-z0-9_$.<>]{0,79}$`)
	// browserErrors are the errors the browser itself throws, whose messages it writes. The console
	// throws plain Errors with what the server said, which may name anything, so theirs never go.
	browserErrors = map[string]bool{"TypeError": true, "ReferenceError": true, "RangeError": true, "SyntaxError": true,
		"URIError": true, "EvalError": true, "DOMException": true, "NotFoundError": true, "InvalidStateError": true,
		"HierarchyRequestError": true, "InvalidCharacterError": true, "QuotaExceededError": true}
)

const maxConsoleFrames = 30

// ConsoleError reports an error the console's scripts hit, as the page sent it: raw is untrusted, so
// what goes to Sentry is rebuilt from the fields above alone.
func (c *Client) ConsoleError(raw []byte) {
	if !c.Errors() {
		return
	}
	var in struct {
		Type    string `json:"type"`
		Message string `json:"message"`
		Frames  []struct {
			Function string `json:"function"`
			File     string `json:"file"`
			Line     int    `json:"line"`
			Col      int    `json:"col"`
		} `json:"frames"`
	}
	if json.Unmarshal(raw, &in) != nil {
		return
	}
	e := Exception{Platform: "javascript", Logger: "console", Type: "Error", Mechanism: "onerror"}
	if browserErrors[in.Type] {
		e.Type, e.Value = in.Type, in.Message
	}
	for _, f := range in.Frames {
		if len(e.Frames) == maxConsoleFrames {
			break
		}
		if !consoleFile.MatchString(f.File) || f.Line < 0 || f.Line > 1e6 || f.Col < 0 || f.Col > 1e6 {
			continue
		}
		fn := f.Function
		if !consoleFunction.MatchString(fn) {
			fn = ""
		}
		e.Frames = append(e.Frames, Frame{Function: fn, File: f.File, Line: f.Line, Col: f.Col, InApp: true})
	}
	c.Report(e)
}
