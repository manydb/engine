package sqlfmt

import "testing"

func TestNumbersCommentsAndQQuotes(t *testing.T) {
	for _, c := range []struct{ dialect, in, want string }{
		{"postgres", "SELECT 1e-5,1.5E+3 , .5e-2,1e5-2,a-1", "SELECT 1e-5, 1.5E+3, .5e-2, 1e5 - 2, a - 1"},
		{"mysql", "SELECT 5--3 FROM t", "SELECT 5 - - 3 FROM t"}, // two minus signs
		{"mysql", "SELECT 5 -- 3\nFROM t", "SELECT 5 FROM t"},
		{"mariadb", "SELECT 5--3", "SELECT 5 - - 3"},
		{"postgres", "SELECT 5 --3\nFROM t", "SELECT 5 FROM t"},
		{"oracle", "SELECT q'[it's  a]', nQ'{b'c}' FROM dual", "SELECT q'[it's  a]', nQ'{b'c}' FROM dual"},
		{"oracle", "SELECT 'q'  , seq 'x  y' FROM dual", "SELECT 'q', seq 'x  y' FROM dual"},
	} {
		got := Uglify(c.in, c.dialect)
		if got != c.want {
			t.Errorf("%s %q\n got %q\nwant %q", c.dialect, c.in, got, c.want)
		}
		if again := Uglify(got, c.dialect); again != got {
			t.Errorf("%s: formatting twice changed %q to %q", c.dialect, got, again)
		}
		if b := Uglify(Beautify(c.in, Options{Width: 2, Dialect: c.dialect}), c.dialect); b != got {
			t.Errorf("%s: beautify changed the statement: %q, want %q", c.dialect, b, got)
		}
	}
}
