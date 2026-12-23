package cli

// harnessMarks are each harness's own mark and color, so a list of them reads at a glance.
var harnessMarks = map[string]string{
	"claude":   "\x1b[38;5;173m✻" + ansiReset,
	"codex":    "\x1b[38;5;255m◎" + ansiReset,
	"pi":       "\x1b[38;5;141mπ" + ansiReset,
	"opencode": "\x1b[38;5;215m▣" + ansiReset,
	"muse":     "\x1b[38;5;75m◈" + ansiReset,
	"agy":      "\x1b[38;5;111m▲" + ansiReset,
}
