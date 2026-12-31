package main

import (
	"encoding/json"
	"fmt"
	"io"
	"sort"
	"strconv"
	"strings"
	"text/tabwriter"
)

func writeJSON(w io.Writer, v any) error {
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	return enc.Encode(v)
}

func truncateRunes(s string, max int) string {
	r := []rune(s)
	if len(r) <= max {
		return s
	}
	return string(r[:max-1]) + "…"
}

// printOutput prints a mod's result: text as is, a list of objects as a table, anything else as JSON.
func printOutput(w io.Writer, out json.RawMessage, raw bool) error {
	if raw {
		_, err := fmt.Fprintln(w, string(out))
		return err
	}
	var s string
	if json.Unmarshal(out, &s) == nil {
		_, err := fmt.Fprintln(w, strings.TrimRight(s, "\n"))
		return err
	}
	var rows []map[string]any
	if json.Unmarshal(out, &rows) == nil && len(rows) > 0 {
		var cols []string
		seen := map[string]bool{}
		var objs []json.RawMessage
		_ = json.Unmarshal(out, &objs) // it is the rows' array, so it decodes
		for _, k := range orderedKeys(objs[0]) {
			cols, seen[k] = append(cols, k), true
		}
		for _, r := range rows {
			extra := []string{}
			for k := range r {
				if !seen[k] {
					extra, seen[k] = append(extra, k), true
				}
			}
			sort.Strings(extra)
			cols = append(cols, extra...)
		}
		names := make([]string, len(cols))
		for i, c := range cols {
			names[i] = strings.ToUpper(c)
		}
		t := tabwriter.NewWriter(w, 0, 4, 2, ' ', 0)
		fmt.Fprintln(t, strings.Join(names, "\t"))
		for _, r := range rows {
			cells := make([]string, len(cols))
			for i, c := range cols {
				cells[i] = cell(r[c])
			}
			fmt.Fprintln(t, strings.Join(cells, "\t"))
		}
		return t.Flush()
	}
	var v any
	if err := json.Unmarshal(out, &v); err != nil {
		_, err := fmt.Fprintln(w, string(out))
		return err
	}
	if v == nil {
		return nil
	}
	return writeJSON(w, v)
}

func cell(v any) string {
	switch x := v.(type) {
	case nil:
		return "-"
	case string:
		return truncateRunes(strings.Join(strings.Fields(x), " "), 70)
	case float64:
		return strconv.FormatFloat(x, 'f', -1, 64)
	default:
		b, _ := json.Marshal(x)
		return truncateRunes(string(b), 70)
	}
}

// orderedKeys returns an object's keys in the order they appear.
func orderedKeys(obj json.RawMessage) []string {
	dec := json.NewDecoder(strings.NewReader(string(obj)))
	if t, err := dec.Token(); err != nil || t != json.Delim('{') {
		return nil
	}
	var keys []string
	for dec.More() {
		t, err := dec.Token()
		if err != nil {
			return keys
		}
		keys = append(keys, t.(string))
		var skip json.RawMessage
		if err := dec.Decode(&skip); err != nil {
			return keys
		}
	}
	return keys
}
