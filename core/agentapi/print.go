package agentapi

import (
	"fmt"
	"io"
	"time"
)

// WriteEntries prints a transcript: each prompt and reply in full, and each run of tool calls between them
// as its last few calls, one line each, with times in loc.
func WriteEntries(w io.Writer, entries []Entry, loc *time.Location) {
	WriteStyledEntries(w, entries, loc, EntryStyle{})
}

// EntryStyle colors parts of a transcript; a part with no function is plain.
type EntryStyle struct {
	// Head makes the line over an entry, from what it is and what follows that, such as its time.
	Head        func(kind, rest string) string
	Dim, Failed func(string) string
}

// WriteStyledEntries is WriteEntries with style.
func WriteStyledEntries(w io.Writer, entries []Entry, loc *time.Location, style EntryStyle) {
	plain := func(s string) string { return s }
	if style.Head == nil {
		style.Head = func(kind, rest string) string { return "── " + kind + rest }
	}
	if style.Dim == nil {
		style.Dim = plain
	}
	if style.Failed == nil {
		style.Failed = plain
	}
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
			writeTools(w, entries[i:j], loc, style)
			i = j
			continue
		}
		switch e.Type {
		case "compacted":
			fmt.Fprintf(w, "%s\n%s\n", style.Head("compacted", " ("+e.Trigger+")"+entryStamp(e, loc)), style.Dim("The conversation was compacted; what came before was summarized."))
		default:
			fmt.Fprintf(w, "%s\n%s\n", style.Head(e.Type, entryStamp(e, loc)), e.Text)
		}
		i++
	}
}

// writeTools prints a collapsed run of tool calls: how many there were, then the last few.
func writeTools(w io.Writer, tools []Entry, loc *time.Location, style EntryStyle) {
	calls := "1 tool call"
	if n := len(tools) + tools[0].Earlier; n > 1 {
		calls = fmt.Sprintf("%d tool calls", n)
	}
	start := tools[0]
	if start.Since != "" {
		start.Time = start.Since
	}
	fmt.Fprintln(w, style.Head(calls, entryStamp(start, loc)))
	if tools[0].Earlier > 0 {
		fmt.Fprintln(w, style.Dim(fmt.Sprintf("  … %d earlier", tools[0].Earlier)))
	}
	for _, e := range tools {
		line := "  " + e.Name
		if t, ok := entryTime(e, loc); ok {
			line = "  " + style.Dim(t.Format("15:04")) + " " + e.Name
		}
		if e.Input != "" {
			line += ": " + e.Input
		}
		switch {
		case e.Failed && e.Result != "":
			line += "  " + style.Failed("✗ "+e.Result)
		case e.Failed:
			line += "  " + style.Failed("✗ failed")
		case e.Result != "":
			line += style.Dim("  → " + e.Result)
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
