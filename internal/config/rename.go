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

// RenameInTokens changes the names of connections in the lists of the [[mcp.token]] entries of the config file at path:
// each pair is an old and a new name. A name is never taken out: a token with an empty list may use every connection.
func RenameInTokens(path string, names ...[2]string) error {
	if _, err := os.Stat(path); errors.Is(err, os.ErrNotExist) {
		return nil
	}
	unlock, err := lockSettings(path)
	if err != nil {
		return err
	}
	defer unlock()
	raw, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	want := map[string]any{}
	if _, err := toml.Decode(string(raw), &want); err != nil {
		return fmt.Errorf("%s: %w", path, err)
	}
	renamed := func(n string) string {
		for _, p := range names {
			if n == p[0] {
				return p[1]
			}
		}
		return n
	}
	var left []string
	mcp, _ := want["mcp"].(map[string]any)
	for _, e := range tables(mcp["token"]) {
		l, _ := e["connections"].([]any)
		for i, v := range l {
			if n, _ := v.(string); renamed(n) != n {
				l[i], left = renamed(n), append(left, n)
			}
		}
	}
	if len(left) == 0 {
		return nil
	}
	out, got := renameInLists(string(raw), renamed), map[string]any{}
	if _, err := toml.Decode(out, &got); err != nil || !reflect.DeepEqual(got, want) {
		return fmt.Errorf("an [[mcp.token]] in %s still names the connection %s: change it there", path, left[0])
	}
	return WriteFileAtomic(path, []byte(out))
}

// renameInLists passes the names in connections = [...] of every [[mcp.token]] through renamed and leaves the rest of the text.
func renameInLists(text string, renamed func(string) string) string {
	var b strings.Builder
	at := ""
	for text != "" {
		line := strings.SplitAfterN(text, "\n", 2)[0]
		if m := tomlHeadRe.FindStringSubmatch(strings.TrimRight(line, "\r\n")); m != nil {
			at = m[1]
		}
		if head := tomlListRe.FindString(line); head != "" && at == "mcp.token" {
			b.WriteString(head)
			for text = text[len(head):]; text != "" && text[0] != ']'; {
				part := tomlPartRe.FindString(text) // a name, a comment, or what stands between them
				if part == "" {
					part = text[:1]
				}
				text = text[len(part):]
				if v, err := tomlString(part); err == nil && renamed(v) != v {
					part = tomlQuote(renamed(v))
				}
				b.WriteString(part)
			}
			line = strings.SplitAfterN(text, "\n", 2)[0]
		}
		b.WriteString(line)
		text = text[len(line):]
	}
	return b.String()
}

// tomlString reads a quoted string; anything else is an error.
func tomlString(quoted string) (string, error) {
	var v struct{ V string }
	_, err := toml.Decode("V = "+quoted, &v)
	return v.V, err
}

func tomlQuote(s string) string {
	var q strings.Builder
	_ = toml.NewEncoder(&q).Encode(map[string]string{"V": s}) // a string always encodes
	return strings.TrimSpace(strings.TrimPrefix(q.String(), "V = "))
}

// tables are the entries of an array of tables, also when it is written inline.
func tables(v any) []map[string]any {
	entries, _ := v.([]map[string]any)
	inline, _ := v.([]any)
	for _, e := range inline {
		if m, ok := e.(map[string]any); ok {
			entries = append(entries, m)
		}
	}
	return entries
}

// RenameInBoard gives the board file at path its connection's new name when it runs on from.
func RenameInBoard(path, from, to string) error { return renameIn(path, "", from, to) }

var (
	tomlHeadRe = regexp.MustCompile(`^\s*\[+\s*([^\[\]]+?)\s*\]+\s*(#.*)?$`)
	tomlConnRe = regexp.MustCompile(`^(\s*(?:connection|"connection"|'connection')\s*=\s*)("(?:[^"\\]|\\.)*"|'[^']*')(\s*(?:#.*)?)$`)
	tomlListRe = regexp.MustCompile(`^\s*(?:connections|"connections"|'connections')\s*=\s*\[`)
	tomlPartRe = regexp.MustCompile(`^(?:"(?:[^"\\\n]|\\.)*"|'[^'\n]*'|#[^\n]*|[^"'#\]]+)`)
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
		entries = tables(want[table])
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
		if v, err := tomlString(m[2]); err == nil && v == from {
			lines[i] = m[1] + tomlQuote(to) + m[3] + l[len(text):]
		}
	}
	out, got := strings.Join(lines, ""), map[string]any{}
	if _, err := toml.Decode(out, &got); err != nil || !reflect.DeepEqual(got, want) {
		return fmt.Errorf("%s still names the connection %s: change it there", path, from)
	}
	return WriteFileAtomic(path, []byte(out))
}
