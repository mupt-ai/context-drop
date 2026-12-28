package cli

import (
	"crypto/sha256"
	_ "embed"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// Keep the standalone skill available to offline installs of the single binary.
//
//go:generate cp ../../skills/context-drop/SKILL.md context-drop.md
//go:embed context-drop.md
var cliSkill string

func skillPath(kind, home string) string {
	dir := filepath.Dir(mcpFile(kind, home))
	if kind == "claude" {
		dir = filepath.Dir(claudeSettings(home))
	}
	return filepath.Join(dir, "skills", "context-drop", "SKILL.md")
}

// A checksum identifies our copies across releases without claiming a user's
// pre-existing skill (even an identical copy) or replacing their edits.
func markedSkill(text string) string {
	return fmt.Sprintf("%s\n<!-- cdrop setup: %x -->\n", text, sha256.Sum256([]byte(text)))
}

func managedSkill(path string) bool {
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() {
		return false
	}
	data, err := os.ReadFile(path)
	text, _, ok := strings.Cut(string(data), "\n<!-- cdrop setup: ")
	return err == nil && ok && string(data) == markedSkill(text)
}

func skillStep(kind, home string) harnessStep {
	path := skillPath(kind, home)
	content := markedSkill(cliSkill)
	_, err := os.Lstat(path)
	return harnessStep{Kind: kind, Part: partSkill, What: "cdrop skill in " + shortPath(path),
		Done: err == nil && (!managedSkill(path) || fileHas(path, content)),
		apply: func() error {
			if managedSkill(path) {
				return writeFile(path, []byte(content), 0644)
			}
			if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
				return err
			}
			file, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0644)
			if err != nil {
				return err
			}
			if _, err = file.WriteString(content); err != nil {
				file.Close()
				return err
			}
			return file.Close()
		}}
}

// refreshSkills brings the copies setup installed up to this binary's skill. It leaves a person's own
// or edited skill alone, and installs none where there is none.
func refreshSkills() error {
	home, err := userHome()
	if err != nil {
		return err
	}
	var errs []error
	for _, kind := range harnessKinds {
		if managedSkill(skillPath(kind, home)) {
			if step := skillStep(kind, home); !step.Done {
				errs = append(errs, step.apply())
			}
		}
	}
	return errors.Join(errs...)
}

func (r *removals) skill(kind, home string) {
	path := skillPath(kind, home)
	r.add(kind, "cdrop skill in "+shortPath(path), managedSkill(path), func() error {
		if !managedSkill(path) {
			return nil
		}
		if err := os.Remove(path); err != nil {
			return err
		}
		_ = os.Remove(filepath.Dir(path)) // only if empty
		return nil
	})
}
