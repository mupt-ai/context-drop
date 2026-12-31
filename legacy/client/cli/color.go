package cli

import (
	"cmp"
	"fmt"
	"io"
	"os"
	"regexp"
	"strings"

	"contextdrop.dev/context-drop/legacy/agentapi"
	"contextdrop.dev/context-drop/legacy/client/agents"
	"github.com/spf13/cobra"
	"golang.org/x/term"
)

// Color is for a person at a terminal. Piped output, which agents and scripts read, is the same text with
// none of it: every helper here writes its plain form there.

// colorful reports whether what is written to w is seen in color. A seam for tests.
var colorful = func(w io.Writer) bool {
	f, ok := w.(*os.File)
	return ok && os.Getenv("NO_COLOR") == "" && os.Getenv("TERM") != "dumb" && term.IsTerminal(int(f.Fd()))
}

// painter colors text for one writer, or leaves it as it is.
type painter bool

func paintFor(w io.Writer) painter { return painter(colorful(w)) }

func (p painter) in(code, text string) string {
	if !p || text == "" {
		return text
	}
	return code + text + ansiReset
}

func (p painter) bold(s string) string    { return p.in(ansiBold, s) }
func (p painter) dim(s string) string     { return p.in(ansiGray, s) }
func (p painter) accent(s string) string  { return p.in(ansiMint, s) }
func (p painter) cyan(s string) string    { return p.in(ansiCyan, s) }
func (p painter) red(s string) string     { return p.in(ansiRed, s) }
func (p painter) heading(s string) string { return p.in(ansiBold+ansiGray, s) }

// title heads a part of help; plain help ends it with a colon.
func (p painter) title(s string) string {
	if !p {
		return s + ":"
	}
	return p.bold(s)
}

// status is an agent's or a machine's status with a mark, so the ones that need someone stand out.
func (p painter) status(s string) string {
	if !p || s == "" {
		return s
	}
	switch s {
	case agentapi.StatusBlocked:
		return p.in(ansiYellow, "●") + " " + p.bold(s)
	case agentapi.StatusWorking:
		return p.cyan("●") + " " + s
	case agentapi.StatusIdle, "online":
		return p.in(ansiGreen, "●") + " " + s
	}
	return p.dim("○ " + s)
}

// plain takes out of texts what a terminal would act on. Every one that comes from someone else goes through it before
// it is printed: a message could otherwise clear the screen, or write the clipboard.
func plain(texts ...*string) {
	for _, s := range texts {
		*s = agents.PlainText(*s)
	}
}

// sayDone, sayFailed, and sayWarning print one line on how something went, with a mark in color.
func sayDone(w io.Writer, format string, args ...any) {
	sayMarked(w, ansiGreen, "✓", fmt.Sprintf(format, args...))
}

func sayFailed(w io.Writer, format string, args ...any) {
	sayMarked(w, ansiRed, "✗", fmt.Sprintf(format, args...))
}

func sayWarning(w io.Writer, format string, args ...any) {
	text := fmt.Sprintf(format, args...)
	plain(&text)
	if paintFor(w) {
		sayMarked(w, ansiYellow, "!", text)
		return
	}
	fmt.Fprintln(w, "warning: "+text)
}

func sayMarked(w io.Writer, code, mark, text string) {
	plain(&text)
	if p := paintFor(w); p {
		text = p.in(code, mark) + " " + text
	}
	fmt.Fprintln(w, text)
}

// sayStep prints a line that has its ✓ or ✗ already, plain output included, with the mark in color.
func sayStep(w io.Writer, line string) {
	plain(&line)
	p := paintFor(w)
	for mark, code := range map[string]string{"✓": ansiGreen, "✗": ansiRed} {
		if rest, ok := strings.CutPrefix(line, mark); ok {
			line = p.in(code, mark) + rest
			break
		}
	}
	fmt.Fprintln(w, line)
}

// PrintError prints the error a command ended with.
func PrintError(w io.Writer, err error) { sayFailed(w, "%s", err) }

// entryStyle colors a transcript for w.
func entryStyle(w io.Writer) agentapi.EntryStyle {
	p := paintFor(w)
	if !p {
		return agentapi.EntryStyle{}
	}
	return agentapi.EntryStyle{Head: p.entryHead, Dim: p.dim, Failed: p.red}
}

// entryHead is the line over a transcript's entry: who or what it is stands out, and when it was does not.
func (p painter) entryHead(kind, rest string) string {
	who := p.dim(kind)
	switch {
	case kind == "user":
		who = p.in(ansiBold+ansiCyan, kind)
	case kind == "assistant":
		who = p.in(ansiBold+ansiMint, kind)
	case kind == "error":
		who = p.in(ansiBold+ansiRed, kind)
	case strings.HasPrefix(kind, "agent "):
		who = p.bold(kind)
	}
	return p.dim("── ") + who + p.dim(rest)
}

var (
	codeSpan = regexp.MustCompile("`([^`\n]+)`")
	// flagLine is a line of pflag's usages: the flag, a gap, and what it does.
	flagLine = regexp.MustCompile(`^(\s*)(\S.*?)(\s{2,})(\S.*)$`)
)

// prose is help text with its `commands` in color.
func (p painter) prose(s string) string {
	if !p {
		return s
	}
	return codeSpan.ReplaceAllString(s, ansiCyan+"$1"+ansiReset)
}

// styleHelp gives root and every command under it help in color at a terminal, and cobra's own elsewhere.
func styleHelp(root *cobra.Command) {
	uncolored := root.HelpFunc()
	root.SetHelpFunc(func(cmd *cobra.Command, args []string) {
		if w := cmd.OutOrStdout(); colorful(w) {
			writeHelp(w, cmd)
			return
		}
		uncolored(cmd, args)
	})
}

func writeHelp(w io.Writer, cmd *cobra.Command) {
	p := paintFor(w)
	var parts []string
	section := func(title string, lines []string) {
		if len(lines) > 0 {
			parts = append(parts, p.bold(title)+"\n"+strings.Join(lines, "\n"))
		}
	}
	if !cmd.HasParent() {
		parts = append(parts, p.accent("◆")+" "+p.bold(cmd.Name())+"  "+p.dim(cmd.Short))
	}
	if long := strings.TrimSpace(cmp.Or(cmd.Long, cmd.Short)); long != "" {
		parts = append(parts, p.prose(long))
	}

	var usage []string
	if cmd.Runnable() {
		path, rest := cmd.CommandPath(), strings.TrimPrefix(cmd.UseLine(), cmd.CommandPath())
		usage = append(usage, "  "+path+p.dim(rest))
	}
	if cmd.HasAvailableSubCommands() {
		usage = append(usage, "  "+cmd.CommandPath()+p.dim(" [command]"))
	}
	section("Usage", usage)
	if len(cmd.Aliases) > 0 {
		section("Aliases", []string{"  " + cmd.NameAndAliases()})
	}
	if cmd.HasExample() {
		section("Examples", []string{strings.TrimRight(cmd.Example, "\n")})
	}

	commands := func(group string) (rows [][2]string) {
		for _, c := range cmd.Commands() {
			if c.IsAvailableCommand() && c.GroupID == group {
				rows = append(rows, [2]string{c.Name(), c.Short})
			}
		}
		return rows
	}
	for _, g := range cmd.Groups() {
		section(strings.TrimSuffix(g.Title, ":"), p.pairs(commands(g.ID), p.accent))
	}
	section("Commands", p.pairs(commands(""), p.accent))
	section("Flags", p.flags(cmd.LocalFlags().FlagUsages()))
	section("Global Flags", p.flags(cmd.InheritedFlags().FlagUsages()))
	if cmd.HasAvailableSubCommands() {
		parts = append(parts, p.dim(fmt.Sprintf("Use \"%s [command] --help\" for more information about a command.", cmd.CommandPath())))
	}
	fmt.Fprintln(w, strings.Join(parts, "\n\n"))
}

// pairs lines up names, in color, with what each is.
func (p painter) pairs(rows [][2]string, color func(string) string) []string {
	width := 0
	for _, r := range rows {
		width = max(width, visibleWidth(r[0]))
	}
	var out []string
	for _, r := range rows {
		out = append(out, "  "+color(padRight(r[0], width))+"  "+r[1])
	}
	return out
}

func (p painter) flags(usages string) []string {
	var out []string
	for _, line := range strings.Split(strings.TrimRight(usages, "\n"), "\n") {
		if line != "" {
			out = append(out, flagLine.ReplaceAllString(line, "${1}"+ansiCyan+"${2}"+ansiReset+"${3}${4}"))
		}
	}
	return out
}
