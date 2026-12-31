package agentapi

import (
	"cmp"
	"time"
)

// Narrow applies read options to a whole transcript: the current context run
// unless All, then only entries after the cursor, then the last N messages
// with the tool calls among and after them.
func Narrow(agent Agent, entries []Entry, opts ReadOptions) ReadResult {
	starts := []int{0}
	for i, e := range entries {
		if e.Type == "compacted" && i > 0 {
			starts = append(starts, i)
		}
	}
	res := ReadResult{Agent: agent, Runs: len(starts), Run: len(starts)}
	if !opts.All {
		entries = entries[starts[len(starts)-1]:]
	} else {
		res.Run = 1
	}
	if len(entries) > 0 {
		res.Cursor = entries[len(entries)-1].Time
	}
	if opts.After != "" {
		after, err := time.Parse(time.RFC3339Nano, opts.After)
		var kept []Entry
		for _, e := range entries {
			t, terr := time.Parse(time.RFC3339Nano, e.Time)
			if err != nil || terr != nil || t.After(after) {
				kept = append(kept, e)
			}
		}
		entries = kept
	}
	entries = KeepLast(entries, opts.Last, func(e Entry) bool { return e.Type != "tool" && e.Type != "compacted" })
	if opts.Tools > 0 {
		entries = CollapseTools(entries, opts.Tools)
	}
	if entries == nil {
		entries = []Entry{}
	}
	res.Entries = entries
	if res.Cursor == "" {
		res.Cursor = opts.After
	}
	return res
}

// ToolsShown is how many of a run of tool calls a reader is shown: what the agent is doing now, without
// the hundreds of calls a busy agent makes between two messages.
const ToolsShown = 4

// CollapseTools keeps the last keep calls of each run of tool calls and counts the rest in the first kept
// call's Earlier, with the run's start in its Since. Collapsing an already collapsed list changes nothing.
func CollapseTools(entries []Entry, keep int) []Entry {
	out := make([]Entry, 0, len(entries))
	for i := 0; i < len(entries); {
		if entries[i].Type != "tool" {
			out = append(out, entries[i])
			i++
			continue
		}
		j := i
		for j < len(entries) && entries[j].Type == "tool" {
			j++
		}
		run := entries[i:j]
		if hidden := len(run) - keep; hidden > 0 {
			earlier, since := hidden+run[0].Earlier, cmp.Or(run[0].Since, run[0].Time)
			run = append([]Entry(nil), run[hidden:]...)
			run[0].Earlier, run[0].Since = run[0].Earlier+earlier, since
		}
		out = append(out, run...)
		i = j
	}
	return out
}

// KeepLast keeps the last n items that counts reports true for, with every item among and after them,
// so the last n messages of a transcript keep the tool calls between them and the ones in progress.
// n <= 0 keeps everything.
func KeepLast[T any](items []T, n int, counts func(T) bool) []T {
	if n <= 0 {
		return items
	}
	for i := len(items) - 1; i >= 0; i-- {
		if counts(items[i]) {
			if n--; n == 0 {
				return items[i:]
			}
		}
	}
	return items
}
