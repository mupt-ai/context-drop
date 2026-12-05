package pool

import (
	"fmt"
	"io"
	"time"
)

// WriteEntries prints a transcript: each prompt and reply in full, and each run of tool calls between them
// as its last few calls, one line each, with times in loc.
func WriteEntries(w io.Writer, entries []Entry, loc *time.Location) {
	if len(entries) == 0 {
		fmt.Fprintln(w, "(no messages)")
		return
	}
	entries = CollapseTools(entries, ToolsShown)
	for i := 0; i < len(entries); {
		if i > 0 {
			fmt.Fprintln(w)
		}
		e := entries[i]
		if e.Type == "tool" {
			j := i
			for j < len(entries) && entries[j].Type == "tool" {
				j++
			}
			writeTools(w, entries[i:j], loc)
			i = j
			continue
		}
		switch e.Type {
		case "compacted":
			fmt.Fprintf(w, "── compacted (%s)%s\nThe conversation was compacted; what came before was summarized.\n", e.Trigger, entryStamp(e, loc))
		default:
			fmt.Fprintf(w, "── %s%s\n%s\n", e.Type, entryStamp(e, loc), e.Text)
		}
		i++
	}
}

// writeTools prints a collapsed run of tool calls: how many there were, then the last few.
func writeTools(w io.Writer, tools []Entry, loc *time.Location) {
	calls := "1 tool call"
	if n := len(tools) + tools[0].Earlier; n > 1 {
		calls = fmt.Sprintf("%d tool calls", n)
	}
	start := tools[0]
	if start.Since != "" {
		start.Time = start.Since
	}
	fmt.Fprintf(w, "── %s%s\n", calls, entryStamp(start, loc))
	if tools[0].Earlier > 0 {
		fmt.Fprintf(w, "  … %d earlier\n", tools[0].Earlier)
	}
	for _, e := range tools {
		line := "  " + e.Name
		if t, ok := entryTime(e, loc); ok {
			line = "  " + t.Format("15:04") + " " + e.Name
		}
		if e.Input != "" {
			line += ": " + e.Input
		}
		switch {
		case e.Failed && e.Result != "":
			line += "  ✗ " + e.Result
		case e.Failed:
			line += "  ✗ failed"
		case e.Result != "":
			line += "  → " + e.Result
		}
		fmt.Fprintln(w, line)
	}
}

// entryStamp is " · " and the entry's date and time in loc, or "" when it has none.
func entryStamp(e Entry, loc *time.Location) string {
	if t, ok := entryTime(e, loc); ok {
		return " · " + t.Format("Jan 2 15:04")
	}
	return ""
}

func entryTime(e Entry, loc *time.Location) (time.Time, bool) {
	t, err := time.Parse(time.RFC3339Nano, e.Time)
	if err != nil {
		return time.Time{}, false
	}
	return t.In(loc), true
}
