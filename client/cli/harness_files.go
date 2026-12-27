package cli

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

func fileHas(path, content string) bool {
	data, err := os.ReadFile(path)
	return err == nil && string(data) == content
}

// hasKey reports whether the JSON file's object at outer has key.
func hasKey(path, outer, key string) bool {
	data, err := os.ReadFile(path)
	if err != nil {
		return false
	}
	var root map[string]json.RawMessage
	if json.Unmarshal(data, &root) != nil {
		return false
	}
	var inner map[string]json.RawMessage
	if json.Unmarshal(root[outer], &inner) != nil {
		return false
	}
	_, ok := inner[key]
	return ok
}

// allowsAll reports whether a settings file allows every one of rules.
func allowsAll(settings string, rules []string) bool {
	for _, rule := range rules {
		if !allows(settings, rule) {
			return false
		}
	}
	return true
}

// allowAll adds each of rules that a settings file does not allow yet.
func allowAll(settings string, rules []string) error {
	for _, rule := range rules {
		if err := allow(settings, rule); err != nil {
			return err
		}
	}
	return nil
}

// allows reports whether a settings file's permissions.allow holds rule. Claude Code and Antigravity
// both keep their allow lists there.
func allows(settings, rule string) bool {
	data, err := os.ReadFile(settings)
	if err != nil {
		return false
	}
	var s struct {
		Permissions struct {
			Allow []string `json:"allow"`
		} `json:"permissions"`
	}
	if json.Unmarshal(data, &s) != nil {
		return false
	}
	return slices.Contains(s.Permissions.Allow, rule)
}

// allow adds rule to a settings file's permissions.allow, keeping the rest of the file as it was.
func allow(settings, rule string) error {
	return editJSON(settings, func(root *jsonObject) error {
		perms, err := root.object("permissions")
		if err != nil {
			return err
		}
		var list []json.RawMessage
		if raw, ok := perms.get("allow"); ok {
			if err := json.Unmarshal(raw, &list); err != nil {
				return fmt.Errorf("permissions.allow is not a list")
			}
		}
		for _, raw := range list {
			var have string
			if json.Unmarshal(raw, &have) == nil && have == rule {
				return nil
			}
		}
		encoded, _ := json.Marshal(rule)
		perms.set("allow", mustJSON(append(list, encoded)))
		root.set("permissions", perms.encode())
		return nil
	})
}

// A harness's session-start hooks, as Claude Code's settings.json and Codex's hooks.json both hold
// them: {"hooks": {"SessionStart": [{"hooks": [{"type": "command", "command": …}]}]}}.
type hookGroup struct {
	Hooks []struct {
		Command string `json:"command"`
	} `json:"hooks"`
}

// isBriefingHook reports whether a hook command is Context Drop's, whichever binary it names.
func isBriefingHook(command string) bool {
	return (strings.Contains(command, "cdrop") || strings.Contains(command, "context-drop")) && strings.HasSuffix(command, " briefing --hook")
}

// hasBriefingHook reports whether the file's session-start hooks run this binary's briefing.
func hasBriefingHook(path, exe string) bool {
	data, err := os.ReadFile(path)
	if err != nil {
		return false
	}
	var root struct {
		Hooks struct {
			SessionStart []hookGroup `json:"SessionStart"`
		} `json:"hooks"`
	}
	if json.Unmarshal(data, &root) != nil {
		return false
	}
	for _, g := range root.Hooks.SessionStart {
		for _, h := range g.Hooks {
			if h.Command == briefingCommand(exe) {
				return true
			}
		}
	}
	return false
}

// addBriefingHook adds the briefing to the file's session-start hooks, in place of one that names a
// binary that has moved, keeping the rest of the file as it was. It runs however the session starts
// (new, resumed, cleared, compacted), since each leaves the session without a current list.
func addBriefingHook(path, exe string) error {
	return editJSON(path, func(root *jsonObject) error {
		hooks, err := root.object("hooks")
		if err != nil {
			return err
		}
		var groups, kept []json.RawMessage
		if raw, ok := hooks.get("SessionStart"); ok {
			if err := json.Unmarshal(raw, &groups); err != nil {
				return fmt.Errorf("hooks.SessionStart is not a list")
			}
		}
		for _, raw := range groups {
			var g hookGroup
			if json.Unmarshal(raw, &g) == nil && len(g.Hooks) == 1 && isBriefingHook(g.Hooks[0].Command) {
				continue
			}
			kept = append(kept, raw)
		}
		kept = append(kept, mustJSON(map[string]any{"hooks": []map[string]any{{"type": "command", "command": briefingCommand(exe), "timeout": 10}}}))
		hooks.set("SessionStart", mustJSON(kept))
		root.set("hooks", hooks.encode())
		return nil
	})
}

// A block of text Context Drop keeps in a person's instructions file, between two marker lines; the
// rest of the file is theirs.
const (
	blockStart = "<!-- context-drop:start (written by `context-drop setup agents`; edit outside these two lines) -->"
	blockEnd   = "<!-- context-drop:end -->"
)

func block(text string) string { return blockStart + "\n" + text + "\n" + blockEnd + "\n" }

func fileHasBlock(path, text string) bool {
	data, err := os.ReadFile(path)
	return err == nil && strings.Contains(string(data), block(text))
}

// writeBlock puts the block in the file, in place of an earlier one, or at its end.
func writeBlock(path, text string) error {
	data, err := os.ReadFile(path)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	s := string(data)
	mode := os.FileMode(0o644)
	if info, err := os.Stat(path); err == nil {
		mode = info.Mode().Perm()
	}
	if i := strings.Index(s, blockStart); i >= 0 {
		if j := strings.Index(s[i:], blockEnd); j >= 0 {
			rest := strings.TrimPrefix(s[i+j+len(blockEnd):], "\n")
			return writeFile(path, []byte(s[:i]+block(text)+rest), mode)
		}
	}
	if s != "" && !strings.HasSuffix(s, "\n") {
		s += "\n"
	}
	if s != "" {
		s += "\n"
	}
	return writeFile(path, []byte(s+block(text)), mode)
}

// editJSON rewrites a JSON object file through edit, keeping its keys in order. A missing file starts
// empty.
func editJSON(path string, edit func(*jsonObject) error) error {
	data, err := os.ReadFile(path)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	root := &jsonObject{vals: map[string]json.RawMessage{}}
	if len(bytes.TrimSpace(data)) > 0 {
		if root, err = parseObject(data); err != nil {
			return fmt.Errorf("%s: %w", shortPath(path), err)
		}
	}
	if err := edit(root); err != nil {
		return fmt.Errorf("%s: %w", shortPath(path), err)
	}
	var out bytes.Buffer
	if err := json.Indent(&out, root.encode(), "", "  "); err != nil {
		return err
	}
	out.WriteByte('\n')
	mode := os.FileMode(0o644)
	if info, err := os.Stat(path); err == nil {
		mode = info.Mode().Perm()
	}
	return writeFile(path, out.Bytes(), mode)
}

// writeFile replaces path in one step, so a harness never reads it half written. A symlinked path (a
// dotfile manager's) is written through to its target, leaving the link in place.
func writeFile(path string, data []byte, mode os.FileMode) error {
	if real, err := filepath.EvalSymlinks(path); err == nil {
		path = real
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+".*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Chmod(mode); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), path)
}

// jsonObject is a JSON object that keeps its keys' order, so editing a person's config file changes only
// what it must.
type jsonObject struct {
	keys []string
	vals map[string]json.RawMessage
}

func (o *jsonObject) get(k string) (json.RawMessage, bool) {
	v, ok := o.vals[k]
	return v, ok
}

func (o *jsonObject) set(k string, v json.RawMessage) {
	if _, ok := o.vals[k]; !ok {
		o.keys = append(o.keys, k)
	}
	o.vals[k] = v
}

// object returns the nested object at k, empty when k is absent.
func (o *jsonObject) object(k string) (*jsonObject, error) {
	raw, ok := o.get(k)
	if !ok || string(bytes.TrimSpace(raw)) == "null" {
		return &jsonObject{vals: map[string]json.RawMessage{}}, nil
	}
	inner, err := parseObject(raw)
	if err != nil {
		return nil, fmt.Errorf("%s is not an object", k)
	}
	return inner, nil
}

func (o *jsonObject) encode() []byte {
	var b bytes.Buffer
	b.WriteByte('{')
	for i, k := range o.keys {
		if i > 0 {
			b.WriteByte(',')
		}
		b.Write(mustJSON(k))
		b.WriteByte(':')
		_ = json.Compact(&b, o.vals[k])
	}
	b.WriteByte('}')
	return b.Bytes()
}

func mustJSON(v any) json.RawMessage {
	enc, _ := json.Marshal(v)
	return enc
}

func fileMentions(path, text string) bool {
	data, err := os.ReadFile(path)
	return err == nil && strings.Contains(string(data), text)
}

// trimJSON rewrites a JSON object file through edit, as editJSON does, and deletes a file that is left
// with nothing in it: setup started it. Any key left, a $schema included, may be the person's, so the
// file stays. A symlinked file (a dotfile manager's) is left in place, empty.
func trimJSON(path string, edit func(*jsonObject) error) error {
	empty := false
	err := editJSON(path, func(root *jsonObject) error {
		if err := edit(root); err != nil {
			return err
		}
		empty = len(root.keys) == 0
		return nil
	})
	if info, statErr := os.Lstat(path); err == nil && empty && statErr == nil && info.Mode()&os.ModeSymlink == 0 {
		return os.Remove(path)
	}
	return err
}

func (o *jsonObject) del(k string) {
	if _, ok := o.vals[k]; ok {
		delete(o.vals, k)
		o.keys = slices.DeleteFunc(o.keys, func(x string) bool { return x == k })
	}
}

// put sets the nested object at k, or takes k out when the object has nothing left in it.
func (o *jsonObject) put(k string, inner *jsonObject) {
	if len(inner.keys) == 0 {
		o.del(k)
		return
	}
	o.set(k, inner.encode())
}

// dropJSONKey takes key out of the JSON file's object at outer.
func dropJSONKey(path, outer, key string) error {
	return trimJSON(path, func(root *jsonObject) error {
		inner, err := root.object(outer)
		if err != nil {
			return err
		}
		inner.del(key)
		root.put(outer, inner)
		return nil
	})
}

// disallowAll takes each of rules out of a settings file's permissions.allow.
func disallowAll(settings string, rules []string) error {
	for _, rule := range rules {
		if err := disallow(settings, rule); err != nil {
			return err
		}
	}
	return nil
}

// anyAllowed reports whether a settings file allows any of rules: an install from before the command was
// named cdrop has only the old rules, and uninstall still takes them out.
func anyAllowed(settings string, rules []string) bool {
	for _, rule := range rules {
		if allows(settings, rule) {
			return true
		}
	}
	return false
}

// disallow takes rule back out of a settings file's permissions.allow.
func disallow(settings, rule string) error {
	return trimJSON(settings, func(root *jsonObject) error {
		perms, err := root.object("permissions")
		if err != nil {
			return err
		}
		var list []json.RawMessage
		if raw, ok := perms.get("allow"); ok {
			if err := json.Unmarshal(raw, &list); err != nil {
				return fmt.Errorf("permissions.allow is not a list")
			}
		}
		list = slices.DeleteFunc(list, func(raw json.RawMessage) bool {
			var have string
			return json.Unmarshal(raw, &have) == nil && have == rule
		})
		if len(list) == 0 {
			perms.del("allow")
		} else {
			perms.set("allow", mustJSON(list))
		}
		root.put("permissions", perms)
		return nil
	})
}

// runsBriefing reports whether the file's session-start hooks run the briefing, whichever binary they name.
func runsBriefing(path string) bool {
	data, err := os.ReadFile(path)
	if err != nil {
		return false
	}
	var root struct {
		Hooks struct {
			SessionStart []hookGroup `json:"SessionStart"`
		} `json:"hooks"`
	}
	if json.Unmarshal(data, &root) != nil {
		return false
	}
	for _, g := range root.Hooks.SessionStart {
		for _, h := range g.Hooks {
			if isBriefingHook(h.Command) {
				return true
			}
		}
	}
	return false
}

// removeBriefingHook takes the briefing out of the file's session-start hooks, and with it whatever it
// was the last thing in. A person's own hooks stay, also ones that share a group with it.
func removeBriefingHook(path string) error {
	return trimJSON(path, func(root *jsonObject) error {
		hooks, err := root.object("hooks")
		if err != nil {
			return err
		}
		var groups, kept []json.RawMessage
		if raw, ok := hooks.get("SessionStart"); ok {
			if err := json.Unmarshal(raw, &groups); err != nil {
				return fmt.Errorf("hooks.SessionStart is not a list")
			}
		}
		for _, raw := range groups {
			group, err := parseObject(raw)
			if err != nil {
				kept = append(kept, raw)
				continue
			}
			var inner []json.RawMessage
			if h, ok := group.get("hooks"); !ok || json.Unmarshal(h, &inner) != nil {
				kept = append(kept, raw)
				continue
			}
			theirs := slices.DeleteFunc(slices.Clone(inner), func(h json.RawMessage) bool {
				var hook struct {
					Command string `json:"command"`
				}
				return json.Unmarshal(h, &hook) == nil && isBriefingHook(hook.Command)
			})
			switch {
			case len(theirs) == len(inner):
				kept = append(kept, raw)
			case len(theirs) > 0:
				group.set("hooks", mustJSON(theirs))
				kept = append(kept, group.encode())
			}
		}
		if len(kept) == 0 {
			hooks.del("SessionStart")
		} else {
			hooks.set("SessionStart", mustJSON(kept))
		}
		root.put("hooks", hooks)
		return nil
	})
}

// removeBlock takes Context Drop's block out of an instructions file, with the blank line writeBlock put
// before it, and deletes a file that held nothing else.
func removeBlock(path string) error {
	data, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	s := string(data)
	i := strings.Index(s, blockStart)
	if i < 0 {
		return nil
	}
	j := strings.Index(s[i:], blockEnd)
	if j < 0 {
		return fmt.Errorf("its closing line (%s) is gone; delete the note from %s yourself", blockEnd, shortPath(path))
	}
	before, after := s[:i], strings.TrimPrefix(s[i+j+len(blockEnd):], "\n")
	switch {
	case strings.TrimSpace(before) == "":
		before, after = "", strings.TrimLeft(after, "\n")
	case after == "":
		before = strings.TrimRight(before, "\n") + "\n"
	case strings.HasSuffix(before, "\n\n"):
		before = strings.TrimSuffix(before, "\n")
	}
	info, err := os.Lstat(path)
	if err != nil {
		return err
	}
	if before+after == "" && info.Mode()&os.ModeSymlink == 0 {
		return os.Remove(path)
	}
	if info, err = os.Stat(path); err != nil {
		return err
	}
	return writeFile(path, []byte(before+after), info.Mode().Perm())
}
