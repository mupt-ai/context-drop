package slack

import (
	"fmt"
	"strings"
	"unicode"
)

// file is a file a Slack message came with, as its event gives it. Only what an agent is told about it is
// read: where Slack keeps the file (url_private and the like) is left out, since it is not for agents.
type file struct {
	ID       string `json:"id"`
	Name     string `json:"name"`
	Title    string `json:"title"`
	Mimetype string `json:"mimetype"`
	Size     int64  `json:"size"`
}

// maxNamedFiles is how many of a message's files an agent is told the names of; the rest are counted.
const maxNamedFiles = 10

// content is what a person said in a message, with a note of the files it came with. Agents are not given
// the files themselves yet: they are told the files were there, so a screenshot sent with "this", or alone,
// is not lost without a word.
func content(ev event) string {
	note := attachments(ev)
	switch {
	case note == "":
		return ev.Text
	case strings.TrimSpace(ev.Text) == "":
		return note
	}
	return ev.Text + "\n\n" + note
}

// attachments says which files a message came with, or "" for none. A message Slack says shared a file,
// with no file in it (one the app may not see), still says it had one.
func attachments(ev event) string {
	if len(ev.Files) == 0 && ev.Subtype != "file_share" {
		return ""
	}
	var named []string
	for i, f := range ev.Files {
		if i == maxNamedFiles {
			named = append(named, fmt.Sprintf("and %d more", len(ev.Files)-i))
			break
		}
		named = append(named, f.describe())
	}
	what := "a file"
	if len(named) > 0 {
		what = strings.Join(named, "; ")
	}
	return "[Attached on Slack: " + what + ". Agents can't open Slack attachments yet: ask them for what you need from it as text.]"
}

// describe is a file's name, type and size, as far as the event gives them.
func (f file) describe() string {
	name := oneLineName(f.Name)
	if name == "" {
		name = oneLineName(f.Title)
	}
	if name == "" {
		name = "a file"
	}
	var about []string
	if t := oneLineName(f.Mimetype); t != "" {
		about = append(about, t)
	}
	if f.Size > 0 {
		about = append(about, byteSize(f.Size))
	}
	if len(about) > 0 {
		name += " (" + strings.Join(about, ", ") + ")"
	}
	return name
}

// oneLineName is a name from Slack on one line, and no longer than a name needs to be.
func oneLineName(s string) string {
	s = strings.Join(strings.FieldsFunc(s, func(r rune) bool { return unicode.IsSpace(r) || unicode.IsControl(r) }), " ")
	if r := []rune(s); len(r) > 100 {
		s = string(r[:100]) + "…"
	}
	return s
}

func byteSize(n int64) string {
	switch {
	case n >= 1<<20:
		return fmt.Sprintf("%.1f MB", float64(n)/(1<<20))
	case n >= 1<<10:
		return fmt.Sprintf("%d KB", n>>10)
	}
	return fmt.Sprintf("%d bytes", n)
}
