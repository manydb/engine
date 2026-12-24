package db

import (
	"embed"
	"strings"
	"testing"
)

//go:embed testdata/classify/*.txt
var classifyLists embed.FS

// The two sides of the read-only check, held together: what each engine's list calls a read has to pass on a read-only
// connection and in the MCP server's read tool, what it calls a write must not. A line is a statement, or several; ⏎
// stands for a line feed and ␍ for a carriage return. "side effects" are reads by their form that call something the read
// tool refuses by name.
func TestReadAndWriteLists(t *testing.T) {
	lexers := map[string][]string{"cockroach": {"postgres", "postgres+" + LexCockroach}, "mysql": {"mysql", "mysql+" + LexPlain, "mysql+" + LexAnsi}}
	files, err := classifyLists.ReadDir("testdata/classify")
	if err != nil || len(files) == 0 {
		t.Fatal(files, err)
	}
	for _, f := range files {
		name := strings.TrimSuffix(f.Name(), ".txt")
		text, err := classifyLists.ReadFile("testdata/classify/" + f.Name())
		if err != nil {
			t.Fatal(err)
		}
		of := lexers[name]
		if of == nil {
			of = []string{name}
		}
		section, count := "", map[string]int{}
		for _, line := range strings.Split(strings.ReplaceAll(string(text), "\r\n", "\n"), "\n") {
			if s, ok := strings.CutPrefix(line, "== "); ok {
				section = s
				continue
			}
			if strings.TrimSpace(line) == "" {
				continue
			}
			count[section]++
			stmt := strings.NewReplacer("⏎", "\n", "␍", "\r").Replace(line)
			for _, lexer := range of {
				read := true
				for _, st := range Split(lexer, stmt) {
					read = read && IsReadOnly(lexer, st.Text)
				}
				fn := SideEffect(lexer, stmt)
				switch section {
				case "reads":
					if !read || fn != "" {
						t.Errorf("%s: a read is refused (read %v, function %q): %s", lexer, read, fn, line)
					}
				case "writes":
					if read {
						t.Errorf("%s: a write passes: %s", lexer, line)
					}
				case "side effects":
					if fn == "" {
						t.Errorf("%s: no function found: %s", lexer, line)
					}
				default:
					t.Fatalf("%s: section %q", f.Name(), section)
				}
			}
		}
		if count["reads"] == 0 || count["writes"] == 0 {
			t.Errorf("%s: %v", name, count)
		}
	}
}
