package config

import (
	"fmt"
	"os"
	"regexp"
	"slices"
	"strings"
)

// tomlLine is a `key = value` or a table header of config.toml; a header has no value.
type tomlLine struct {
	n          int
	key, value string // "general.prefix"; "tag" for [[tag]]
}

var (
	tomlHeader = regexp.MustCompile(`^\s*\[\[?\s*([^\[\]]+?)\s*\]\]?\s*(#.*)?$`)
	tomlPair   = regexp.MustCompile(`^\s*([\w."'-]+)\s*=\s*(.*)$`)
	unquote    = strings.NewReplacer(`"`, "", "'", "")
	namedKey   = regexp.MustCompile(`[a-z_]+(?:\.[\w-]+)+`)
	keysEntry  = regexp.MustCompile(`^\[keys\] (\S+?)(?::| and (\S+) are both)`)
	namedTable = regexp.MustCompile(`^(?:duplicate )?(?:\[\[)?([a-z_.]+?)(?:\]\])? (?:name )?"([^"]*)"`)
)

// tomlLines lists the settings of a TOML text with their lines. The decoder gives a line only for its own errors.
// shortcut: it reads line by line, so a setting inside an inline table has no line of its own.
func tomlLines(text string) []tomlLine {
	var out []tomlLine
	table, multi := "", ""
	for i, l := range strings.Split(text, "\n") {
		if multi != "" { // inside a string of several lines
			if strings.Contains(l, multi) {
				multi = ""
			}
			continue
		}
		if m := tomlHeader.FindStringSubmatch(l); m != nil {
			table = unquote.Replace(m[1])
			out = append(out, tomlLine{i + 1, table, ""})
		} else if m := tomlPair.FindStringSubmatch(l); m != nil {
			key := unquote.Replace(m[1])
			if table != "" {
				key = table + "." + key
			}
			out = append(out, tomlLine{i + 1, key, m[2]})
			for _, q := range []string{`"""`, "'''"} {
				if strings.Count(m[2], q) == 1 {
					multi = q
				}
			}
		}
	}
	return out
}

// lineOf is the line of the setting that msg (an error of validate) is about, 0 when it cannot be told.
func lineOf(text, msg string) int {
	lines := tomlLines(text)
	find := func(key string) int {
		if i := slices.IndexFunc(lines, func(l tomlLine) bool { return l.key == key }); i >= 0 {
			return lines[i].n
		}
		return 0
	}
	if m := namedTable.FindStringSubmatch(msg); m != nil { // [[tag]] and [[mcp.token]]: the last one of that name, which is the double one
		for _, l := range slices.Backward(lines) {
			if l.key == m[1]+".name" && strings.Contains(l.value, m[2]) {
				return l.n
			}
		}
	}
	if strings.HasPrefix(msg, "[[tag]] needs a name") {
		for i, l := range lines {
			if l.key != "tag" {
				continue
			}
			named := false
			for _, o := range lines[i+1:] {
				if !strings.HasPrefix(o.key, "tag.") {
					break
				}
				named = named || o.key == "tag.name" && unquote.Replace(o.value) != ""
			}
			if !named {
				return l.n
			}
		}
	}
	var keys []string
	if m := keysEntry.FindStringSubmatch(msg); m != nil {
		keys = append(keys, "keys."+m[1], "keys."+m[2])
	}
	if a, ok := strings.CutPrefix(msg, "[keys] unknown action "); ok {
		keys = append(keys, "keys."+unquote.Replace(a))
	}
	if strings.HasPrefix(msg, "prefix:") {
		keys = append(keys, "general.prefix")
	}
	keys = append(keys, namedKey.FindAllString(msg, -1)...)
	if a, ok := strings.CutPrefix(msg, "unknown setting "); ok {
		keys = append(keys, unquote.Replace(a))
	}
	for _, k := range keys {
		if n := find(k); n > 0 {
			return n
		}
	}
	return 0
}

// locate puts the file, and the line when it can be told, in front of an error about one of the file's settings.
func locate(path string, err error) error {
	if b, rerr := os.ReadFile(path); rerr == nil {
		if n := lineOf(string(b), err.Error()); n > 0 {
			return fmt.Errorf("%s: line %d: %w", path, n, err)
		}
	}
	return fmt.Errorf("%s: %w", path, err)
}
