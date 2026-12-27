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

// Files: a harness's config is a person's file, which Context Drop changes only where it must.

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

// rewriteFile is writeFile for a file that keeps the permissions it has; a new one gets mode.
func rewriteFile(path string, data []byte, mode os.FileMode) error {
	if info, err := os.Stat(path); err == nil {
		mode = info.Mode().Perm()
	}
	return writeFile(path, data, mode)
}

// writeRest writes what is left of a text file once Context Drop's part is out of it. A file with nothing
// left is deleted, unless it is a symlink.
func writeRest(path, rest string) error {
	if rest == "" && !isSymlink(path) {
		return os.Remove(path)
	}
	return rewriteFile(path, []byte(rest), 0o644)
}

func isSymlink(path string) bool {
	info, err := os.Lstat(path)
	return err == nil && info.Mode()&os.ModeSymlink != 0
}

func fileHas(path, content string) bool {
	data, err := os.ReadFile(path)
	return err == nil && string(data) == content
}

func fileMentions(path, text string) bool {
	data, err := os.ReadFile(path)
	return err == nil && strings.Contains(string(data), text)
}

// JSON files, edited so that everything else in them keeps its place.

// jsonObject is a JSON object that keeps its keys' order.
type jsonObject struct {
	keys []string
	vals map[string]json.RawMessage
}

// parseObject reads a JSON object; null is an empty one.
func parseObject(data []byte) (*jsonObject, error) {
	var vals map[string]json.RawMessage
	if err := json.Unmarshal(data, &vals); err != nil {
		return nil, err
	}
	if vals == nil {
		vals = map[string]json.RawMessage{}
	}
	return &jsonObject{keys: orderedKeys(data), vals: vals}, nil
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

func (o *jsonObject) del(k string) {
	delete(o.vals, k)
	o.keys = slices.DeleteFunc(o.keys, func(x string) bool { return x == k })
}

// object returns the nested object at k, empty when k is absent.
func (o *jsonObject) object(k string) (*jsonObject, error) {
	raw, ok := o.get(k)
	if !ok {
		raw = json.RawMessage("null")
	}
	inner, err := parseObject(raw)
	if err != nil {
		return nil, fmt.Errorf("%s is not an object", k)
	}
	return inner, nil
}

// setObject sets the nested object at k, or takes k out when the object has nothing in it.
func (o *jsonObject) setObject(k string, inner *jsonObject) {
	if len(inner.keys) == 0 {
		o.del(k)
		return
	}
	o.set(k, inner.encode())
}

// list returns the list at k, empty when k is absent.
func (o *jsonObject) list(k string) ([]json.RawMessage, error) {
	raw, ok := o.get(k)
	if !ok {
		return nil, nil
	}
	var list []json.RawMessage
	if json.Unmarshal(raw, &list) != nil {
		return nil, fmt.Errorf("%s is not a list", k)
	}
	return list, nil
}

// setList sets the list at k, or takes k out when the list has nothing in it.
func (o *jsonObject) setList(k string, list []json.RawMessage) {
	if len(list) == 0 {
		o.del(k)
		return
	}
	o.set(k, mustJSON(list))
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

// mustJSON encodes a value that always encodes, leaving <, > and & as they are: they are common in the
// commands of a person's own hooks.
func mustJSON(v any) json.RawMessage {
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(v)
	return bytes.TrimSpace(b.Bytes())
}

// readObject reads a JSON object file; a missing or blank one is an empty object.
func readObject(path string) (*jsonObject, error) {
	data, err := os.ReadFile(path)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	if len(bytes.TrimSpace(data)) == 0 {
		return &jsonObject{vals: map[string]json.RawMessage{}}, nil
	}
	root, err := parseObject(data)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", shortPath(path), err)
	}
	return root, nil
}

// editJSON rewrites a JSON object file through edit. A file left with no keys is deleted, unless it is a
// symlink. Any key left, a $schema included, may be the person's, so the file stays.
func editJSON(path string, edit func(*jsonObject) error) error {
	root, err := readObject(path)
	if err != nil {
		return err
	}
	if err := edit(root); err != nil {
		return fmt.Errorf("%s: %w", shortPath(path), err)
	}
	if len(root.keys) == 0 && !isSymlink(path) {
		if err := os.Remove(path); !errors.Is(err, os.ErrNotExist) {
			return err
		}
		return nil
	}
	var out bytes.Buffer
	if err := json.Indent(&out, root.encode(), "", "  "); err != nil {
		return err
	}
	out.WriteByte('\n')
	return rewriteFile(path, out.Bytes(), 0o644)
}

// editObject edits one object of a JSON object file, the one at key. Left empty, it is taken out.
func editObject(path, key string, edit func(*jsonObject) error) error {
	return editJSON(path, func(root *jsonObject) error {
		inner, err := root.object(key)
		if err != nil {
			return err
		}
		if err := edit(inner); err != nil {
			return fmt.Errorf("%s.%w", key, err)
		}
		root.setObject(key, inner)
		return nil
	})
}

// hasKey reports whether the JSON file's object at outer has key.
func hasKey(path, outer, key string) bool {
	root, err := readObject(path)
	if err != nil {
		return false
	}
	inner, err := root.object(outer)
	if err != nil {
		return false
	}
	_, ok := inner.get(key)
	return ok
}

// dropJSONKey takes key out of the JSON file's object at outer.
func dropJSONKey(path, outer, key string) error {
	return editObject(path, outer, func(inner *jsonObject) error {
		inner.del(key)
		return nil
	})
}

// Allow lists: Claude Code and Antigravity both keep the rules for what runs without asking in their
// settings' permissions.allow.

// ruleOf is a rule in an allow list, or "" for an entry that is not text.
func ruleOf(entry json.RawMessage) (rule string) {
	_ = json.Unmarshal(entry, &rule)
	return rule
}

// allowed are the rules in a settings file's allow list.
func allowed(settings string) []string {
	root, err := readObject(settings)
	if err != nil {
		return nil
	}
	perms, err := root.object("permissions")
	if err != nil {
		return nil
	}
	list, _ := perms.list("allow")
	rules := make([]string, len(list))
	for i, entry := range list {
		rules[i] = ruleOf(entry)
	}
	return rules
}

// allowsAll reports whether a settings file allows every one of rules.
func allowsAll(settings string, rules []string) bool {
	have := allowed(settings)
	return !slices.ContainsFunc(rules, func(rule string) bool { return !slices.Contains(have, rule) })
}

// allowsAny reports whether a settings file allows any of rules.
func allowsAny(settings string, rules []string) bool {
	have := allowed(settings)
	return slices.ContainsFunc(rules, func(rule string) bool { return slices.Contains(have, rule) })
}

// allowAll adds each of rules that a settings file does not allow yet.
func allowAll(settings string, rules []string) error {
	return editObject(settings, "permissions", func(perms *jsonObject) error {
		list, err := perms.list("allow")
		if err != nil {
			return err
		}
		for _, rule := range rules {
			if !slices.ContainsFunc(list, func(entry json.RawMessage) bool { return ruleOf(entry) == rule }) {
				list = append(list, mustJSON(rule))
			}
		}
		perms.setList("allow", list)
		return nil
	})
}

// disallowAll takes each of rules out of a settings file's allow list.
func disallowAll(settings string, rules []string) error {
	return editObject(settings, "permissions", func(perms *jsonObject) error {
		list, err := perms.list("allow")
		if err != nil {
			return err
		}
		perms.setList("allow", slices.DeleteFunc(list, func(entry json.RawMessage) bool { return slices.Contains(rules, ruleOf(entry)) }))
		return nil
	})
}

// Session-start hooks, as Claude Code's settings.json and Codex's hooks.json both hold them:
// {"hooks": {"SessionStart": [{"hooks": [{"type": "command", "command": …}]}]}}.

type sessionHook struct {
	Command string `json:"command"`
}

type hookGroup struct {
	Hooks []sessionHook `json:"hooks"`
}

// isBriefingHook reports whether a hook command is Context Drop's, whichever cdrop it names.
func isBriefingHook(command string) bool {
	return strings.Contains(command, "cdrop") && strings.HasSuffix(command, " briefing --hook")
}

// hasBriefingHook reports whether the file's session-start hooks run this binary's briefing.
func hasBriefingHook(path, exe string) bool {
	return hasSessionStartHook(path, func(command string) bool { return command == briefingCommand(exe) })
}

// hasSessionStartHook reports whether one of the file's session-start hooks runs a command that matches.
func hasSessionStartHook(path string, matches func(command string) bool) bool {
	root, err := readObject(path)
	if err != nil {
		return false
	}
	hooks, err := root.object("hooks")
	if err != nil {
		return false
	}
	groups, _ := hooks.list("SessionStart")
	return slices.ContainsFunc(groups, func(raw json.RawMessage) bool {
		var group hookGroup
		_ = json.Unmarshal(raw, &group)
		return slices.ContainsFunc(group.Hooks, func(h sessionHook) bool { return matches(h.Command) })
	})
}

// addBriefingHook adds the briefing to the file's session-start hooks, in place of one that names a
// binary that has moved. It runs however the session starts (new, resumed, cleared, compacted), since
// each leaves the session without a current list.
func addBriefingHook(path, exe string) error {
	return editObject(path, "hooks", func(hooks *jsonObject) error {
		groups, err := withoutBriefing(hooks)
		if err != nil {
			return err
		}
		briefing := map[string]any{"type": "command", "command": briefingCommand(exe), "timeout": 10}
		hooks.setList("SessionStart", append(groups, mustJSON(map[string]any{"hooks": []any{briefing}})))
		return nil
	})
}

// removeBriefingHook takes the briefing out of the file's session-start hooks.
func removeBriefingHook(path string) error {
	return editObject(path, "hooks", func(hooks *jsonObject) error {
		groups, err := withoutBriefing(hooks)
		if err != nil {
			return err
		}
		hooks.setList("SessionStart", groups)
		return nil
	})
}

// withoutBriefing is the groups of session-start hooks with the briefing taken out. A person's own hooks
// stay, also ones that share a group with it.
func withoutBriefing(hooks *jsonObject) ([]json.RawMessage, error) {
	groups, err := hooks.list("SessionStart")
	if err != nil {
		return nil, err
	}
	var kept []json.RawMessage
	for _, raw := range groups {
		group, err := parseObject(raw)
		if err != nil {
			kept = append(kept, raw) // not a group of ours to read
			continue
		}
		all, _ := group.list("hooks")
		theirs := slices.DeleteFunc(slices.Clone(all), func(raw json.RawMessage) bool {
			var hook sessionHook
			return json.Unmarshal(raw, &hook) == nil && isBriefingHook(hook.Command)
		})
		switch {
		case len(theirs) == len(all):
			kept = append(kept, raw)
		case len(theirs) > 0:
			group.setList("hooks", theirs)
			kept = append(kept, group.encode())
		}
	}
	return kept, nil
}

// Blocks: text Context Drop keeps in a person's instructions file, between two marker lines. The rest of
// the file is theirs.

const (
	blockStart = "<!-- context-drop:start" // how the first marker line begins
	blockEnd   = "<!-- context-drop:end -->"
)

func block(text string) string {
	return blockStart + " (written by `cdrop setup agents`; edit outside these two lines) -->\n" + text + "\n" + blockEnd + "\n"
}

// cutBlock splits a file's text around the block in it; found is false when there is none.
func cutBlock(path, text string) (before, after string, found bool, err error) {
	before, rest, found := strings.Cut(text, blockStart)
	if !found {
		return text, "", false, nil
	}
	_, after, closed := strings.Cut(rest, blockEnd)
	if !closed {
		return "", "", false, fmt.Errorf("the closing line of its note (%s) is gone; delete the note from %s yourself", blockEnd, shortPath(path))
	}
	return before, strings.TrimPrefix(after, "\n"), true, nil
}

// writeBlock puts the block in the file, in place of an earlier one, or at its end.
func writeBlock(path, text string) error {
	data, err := os.ReadFile(path)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	before, after, found, err := cutBlock(path, string(data))
	if err != nil {
		return err
	}
	if !found && before != "" {
		before = strings.TrimSuffix(before, "\n") + "\n\n"
	}
	return rewriteFile(path, []byte(before+block(text)+after), 0o644)
}

// removeBlock takes Context Drop's block out of an instructions file, with the blank line writeBlock put
// before it, and deletes a file that held nothing else.
func removeBlock(path string) error {
	data, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	before, after, found, err := cutBlock(path, string(data))
	if err != nil || !found {
		return err
	}
	switch {
	case strings.TrimSpace(before) == "":
		before, after = "", strings.TrimLeft(after, "\n")
	case after == "":
		before = strings.TrimRight(before, "\n") + "\n"
	case strings.HasSuffix(before, "\n\n"):
		before = strings.TrimSuffix(before, "\n")
	}
	return writeRest(path, before+after)
}
