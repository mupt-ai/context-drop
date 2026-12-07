package cli

// dariLogo is Dari's bridge mark, the bridge alone without its circle, in Braille dots, as in the
// dari CLI (its dariLogoSmall), less the blank cells at its left.
var dariLogo = []string{
	"       ⢀⣤⣶⣿⣿⣿⣿⣷⣦⣄⡀",
	"      ⣴⣿⣿⠉⣿ ⣿ ⣭⠻⣿⣿⣦⡀",
	"    ⢀⣾⣿⠁⣿ ⣿ ⣿ ⣿ ⠈⠻⣿⣿⣦⡀",
	"   ⢠⣿⠋⣿ ⣿ ⣿ ⣿ ⣿   ⠙⣿⣿⣿⣦⣀⣀⣀⣤⣤⣤⣤",
	"⢀⣀⣀⣿⣁⣤⣿⣤⣿⣤⣿⣶⣿⣶⣿⣿⣿⣿⣿⡌⢿⣿⣿⣿⣿⣿⣿⣿⣿⣿",
	"  ⡾⠁                ⠈⢿⣿⣿⣿⣆",
	" ⠘⠁                  ⠈⢿⣿⣿⣿⣷⡀",
}

func markWidth(mark []string) int {
	w := 0
	for _, row := range mark {
		w = max(w, visibleWidth(row))
	}
	return w
}

// harnessMarks are each harness's own mark and color, so a list of them reads at a glance.
var harnessMarks = map[string]string{
	"claude":   "\x1b[38;5;173m✻" + ansiReset,
	"codex":    "\x1b[38;5;255m◎" + ansiReset,
	"pi":       "\x1b[38;5;141mπ" + ansiReset,
	"opencode": "\x1b[38;5;215m▣" + ansiReset,
	"muse":     "\x1b[38;5;75m◈" + ansiReset,
	"agy":      "\x1b[38;5;111m▲" + ansiReset,
}
