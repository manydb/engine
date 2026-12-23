package config

import (
	"errors"
	"fmt"
	"os"
	"reflect"
	"regexp"
	"strings"

	"github.com/BurntSushi/toml"
)

// RenameInSchedules gives the [[schedule]] entries of the config file at path that run on the connection from its new name.
func RenameInSchedules(path, from, to string) error {
	if _, err := os.Stat(path); errors.Is(err, os.ErrNotExist) {
		return nil
	}
	unlock, err := lockSettings(path)
	if err != nil {
		return err
	}
	defer unlock()
	return renameIn(path, "schedule", from, to)
}

// RenameInBoard gives the board file at path its connection's new name when it runs on from.
func RenameInBoard(path, from, to string) error { return renameIn(path, "", from, to) }

var (
	tomlHeadRe = regexp.MustCompile(`^\s*\[+\s*([^\[\]]+?)\s*\]+\s*(#.*)?$`)
	tomlConnRe = regexp.MustCompile(`^(\s*(?:connection|"connection"|'connection')\s*=\s*)("(?:[^"\\]|\\.)*"|'[^']*')(\s*(?:#.*)?)$`)
)

// renameIn changes connection = "from" in the tables named table ("" = the top of the file). Only the lines that name it
// change, so comments and layout stay. The result is read back: a file written in a way this does not follow (inline
// tables, say) is left as it is, and the error says so.
func renameIn(path, table, from, to string) error {
	raw, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	want := map[string]any{}
	if _, err := toml.Decode(string(raw), &want); err != nil {
		return fmt.Errorf("%s: %w", path, err)
	}
	entries := []map[string]any{want}
	if table != "" {
		entries, _ = want[table].([]map[string]any)
		inline, _ := want[table].([]any)
		for _, e := range inline {
			if m, ok := e.(map[string]any); ok {
				entries = append(entries, m)
			}
		}
	}
	found := false
	for _, e := range entries {
		if e["connection"] == from {
			e["connection"], found = to, true
		}
	}
	if !found {
		return nil
	}
	lines, at := strings.SplitAfter(string(raw), "\n"), ""
	for i, l := range lines {
		text := strings.TrimRight(l, "\r\n")
		if m := tomlHeadRe.FindStringSubmatch(text); m != nil {
			at = strings.Trim(m[1], `"'`)
			continue
		}
		m := tomlConnRe.FindStringSubmatch(text)
		if m == nil || at != table {
			continue
		}
		var v struct{ V string }
		if _, err := toml.Decode("V = "+m[2], &v); err == nil && v.V == from {
			var q strings.Builder
			if err := toml.NewEncoder(&q).Encode(map[string]string{"V": to}); err != nil {
				return err
			}
			lines[i] = m[1] + strings.TrimSpace(strings.TrimPrefix(q.String(), "V = ")) + m[3] + l[len(text):]
		}
	}
	out, got := strings.Join(lines, ""), map[string]any{}
	if _, err := toml.Decode(out, &got); err != nil || !reflect.DeepEqual(got, want) {
		return fmt.Errorf("%s still names the connection %s: change it there", path, from)
	}
	return WriteFileAtomic(path, []byte(out))
}
