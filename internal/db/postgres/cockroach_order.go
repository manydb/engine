package postgres

import (
	"regexp"
	"slices"
	"strings"

	"manydb/internal/db"
)

const crdbIdent = `"(?:[^"]|"")+"`

var (
	crdbDropCon = regexp.MustCompile(`^(ALTER TABLE .+) DROP CONSTRAINT (` + crdbIdent + `)$`)
	crdbDropIx  = regexp.MustCompile(`^DROP INDEX ((?:` + crdbIdent + `\.)?)(` + crdbIdent + `)$`)
	crdbRefs    = regexp.MustCompile(`^ALTER TABLE .* FOREIGN KEY \(.*\) REFERENCES ((?:` + crdbIdent + `\.)?` + crdbIdent + `) \(`)
)

// crdbReplace orders a plan that drops an index or a foreign key and makes it again under the same name: CockroachDB does not
// give a name free before the transaction ends. The old one is renamed, and dropped when the new one is there.
func crdbReplace(body []db.Statement) []db.Statement {
	out := slices.Clone(body)
	for i, st := range body {
		if m := crdbDropCon.FindStringSubmatch(st.Text); m != nil && slices.ContainsFunc(body[i:], func(s db.Statement) bool { return strings.HasPrefix(s.Text, m[1]+" ADD CONSTRAINT "+m[2]+" ") }) {
			old := crdbAside(m[2])
			out[i] = stmt(m[1] + " RENAME CONSTRAINT " + m[2] + " TO " + old)
			out = append(out, stmt(m[1]+" DROP CONSTRAINT IF EXISTS "+old)) // a dropped column may have taken it along
		} else if m := crdbDropIx.FindStringSubmatch(st.Text); m != nil && slices.ContainsFunc(body[i:], func(s db.Statement) bool {
			return strings.HasPrefix(s.Text, "CREATE INDEX "+m[2]+" ") || strings.HasPrefix(s.Text, "CREATE UNIQUE INDEX "+m[2]+" ")
		}) {
			old := crdbAside(m[2])
			out[i] = stmt("ALTER INDEX " + m[1] + m[2] + " RENAME TO " + old)
			out = append(out, stmt("DROP INDEX IF EXISTS "+m[1]+old))
		}
	}
	if len(out) > len(body) { // a rename of the table comes last in the plan: the drops name the table as it is before
		if i := slices.IndexFunc(out[:len(body)], func(s db.Statement) bool {
			return strings.Contains(s.Text, " RENAME TO ") && strings.HasPrefix(s.Text, "ALTER TABLE ")
		}); i >= 0 {
			mv := out[i]
			out = append(slices.Delete(out, i, i+1), mv)
		}
	}
	return out
}

func crdbAside(quoted string) string { return strings.TrimSuffix(quoted, `"`) + `_manydb_old"` }

// crdbReferenced lists the tables that new foreign keys point to: they are locked against that too.
func crdbReferenced(body []db.Statement) []string {
	var out []string
	for _, st := range body {
		if m := crdbRefs.FindStringSubmatch(st.Text); m != nil && !slices.Contains(out, m[1]) {
			out = append(out, m[1])
		}
	}
	return out
}

// crdbIndexDetails is indexDetails for CockroachDB's definition text: it writes ASC, shows the hidden column of a hash-sharded
// index among the columns, and gives no text at all for an index that is still being made.
func crdbIndexDetails(ix *db.Index, isCol []bool, def string) {
	if len(ix.Columns) == len(isCol) && len(isCol) > 1 && crdbShard.MatchString(ix.Columns[0]) {
		ix.Columns, isCol = ix.Columns[1:], isCol[1:]
	}
	indexDetails(ix, isCol, strings.TrimSuffix(def, " WHERE ("+ix.Condition+")"))
	for i, c := range ix.Columns {
		ix.Columns[i] = strings.TrimSuffix(c, " ASC")
	}
}

var crdbShard = regexp.MustCompile(`^crdb_internal_.*_shard_\d+$`)
