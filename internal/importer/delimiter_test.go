package importer

import (
	"strings"
	"testing"

	"manydb/internal/config"
)

func TestLikelyDelimiter(t *testing.T) {
	for _, c := range []struct{ file, used, want string }{
		{"id;v\n1;\"a, b\"\n2;\"say \"\"x\"\"\"\n", "", ";"},
		{"id;v\r\n1;a\r\n2;b", "", ";"},
		{"id;price\n1;1,50\n2;2\n", "", ";"}, // the decimal comma of such a file
		{"id\tv\n1\ta,b\n", "", "\t"},
		{"a|b|c\n1|2|3\n", ",", "|"},
		{"\ufeffid;v\n1;\"two\nlines;\"\n", "", ";"},
		{"id;v\n", "", ";"},
		{"id,v\n1,2\n", ";", ","},
		{"id,v;w\n1,2\n", "", ""},      // the one used is there
		{"id;v\n1;2\n3;4;5\n", "", ""}, // not as often in each line
		{"a;b|c\n1;2|3\n", "", ""},     // two candidates
		{"note\nx; y\n", "", ""},       // one column
		{"\"a;b\"\n\"c;d\"\n", "", ""},
		{"", "", ""},
	} {
		o := Options{Source: "csv", Header: true, CSV: config.CSV{Delimiter: c.used}, Delimiters: &Delimiters{}}
		Preview(strings.NewReader(c.file), o, 10)
		if o.Delimiters.Likely != c.want || (o.Delimiters.Note() != "") != (c.want != "") {
			t.Errorf("%q read with %q: %q, want %q", c.file, c.used, o.Delimiters.Likely, c.want)
		}
	}
	// a file longer than what is looked at: its last line there is cut
	long := Options{Source: "csv", Delimiters: &Delimiters{}}
	if _, _, err := Preview(strings.NewReader(strings.Repeat("some words;more words\n", sniffed/10)), long, 10); err != nil || long.Delimiters.Likely != ";" {
		t.Error(err, long.Delimiters)
	}
	if got := (Delimiters{",", "\t"}).Note(); got != `Read with the delimiter ",", which is not in the first line. The file looks like it is separated by tab.` {
		t.Error(got)
	}
}
