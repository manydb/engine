package mssql

import (
	"cmp"
	"context"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strings"
	"time"

	"manydb/internal/db"
	"manydb/internal/db/sqlbase"
)

// What a schema diff compares and plans of a table besides its columns, keys and indexes:
//
//	COMMENT, COMMENT column      the description (MS_Description)
//	COMPRESSION                  ROW or PAGE of the rows, wherever a clustered index keeps them
//	PRIMARY KEY                  how a new one is made, what stands behind these words: NONCLUSTERED ([a] DESC)
//	REBUILD columns              fill factor and compression of the index behind a primary key or a UNIQUE constraint
//	DISABLED index               a plain index that is not kept up
//
// CLUSTERED index is a part that can only be left out: the table has room for one, and a key that stays has it.

const (
	keyMade     = "PRIMARY KEY"
	keyRebuild  = "REBUILD "
	keyDisabled = "DISABLED "
	keyKind     = "CLUSTERED "
)

func settings(ctx context.Context, s *sqlbase.Session, ref db.ObjRef) (*db.TableSettings, error) {
	res, err := s.Q(ctx, `SELECT 'COMMENT' + COALESCE(' ' + c.name, ''), CAST(e.value AS nvarchar(4000)) FROM sys.extended_properties e LEFT JOIN sys.columns c ON c.object_id = e.major_id AND c.column_id = e.minor_id
			WHERE e.class = 1 AND e.name = 'MS_Description' AND e.major_id = OBJECT_ID(@p1)
		UNION ALL SELECT 'COMPRESSION', CASE WHEN MIN(p.data_compression) = MAX(p.data_compression) THEN MAX(p.data_compression_desc) COLLATE DATABASE_DEFAULT ELSE 'different in its partitions' END
			FROM sys.partitions p WHERE p.object_id = OBJECT_ID(@p1) AND p.index_id IN (0, 1) HAVING MAX(p.data_compression) NOT IN (0, 3)`, oid(ref))
	if err != nil {
		return nil, fmt.Errorf("settings of %s: %w", ref.Name, err)
	}
	out := &db.TableSettings{Engine: "sqlserver", Is: map[string]string{}}
	for _, r := range res.Rows {
		if v := sqlbase.Str(r[1]); v != "" {
			out.Is[sqlbase.Str(r[0])] = v
		}
	}
	res, err = s.Q(ctx, `SELECT i.name, i.is_primary_key, i.is_unique_constraint, i.type, i.is_disabled, i.fill_factor, i.is_padded, i.ignore_dup_key, c.name, ic.is_descending_key,
			(SELECT MAX(p.data_compression_desc) FROM sys.partitions p WHERE p.object_id = i.object_id AND p.index_id = i.index_id AND p.data_compression IN (1, 2))
		FROM sys.indexes i JOIN sys.index_columns ic ON ic.object_id = i.object_id AND ic.index_id = i.index_id AND ic.key_ordinal > 0 JOIN sys.columns c ON c.object_id = ic.object_id AND c.column_id = ic.column_id
		WHERE i.object_id = OBJECT_ID(@p1) AND i.type IN (1, 2) AND i.name IS NOT NULL AND i.is_hypothetical = 0 ORDER BY i.index_id, ic.key_ordinal`, oid(ref))
	if err != nil {
		return nil, fmt.Errorf("index settings of %s: %w", ref.Name, err)
	}
	readKeys(res.Rows, out.Is)
	return out, nil
}

func readKeys(rows [][]any, is map[string]string) {
	for i := 0; i < len(rows); {
		r, name := rows[i], sqlbase.Str(rows[i][0])
		var cols, parts []string
		for ; i < len(rows) && sqlbase.Str(rows[i][0]) == name; i++ {
			part := q(sqlbase.Str(rows[i][8]))
			cols = append(cols, part)
			if sqlbase.Bool(rows[i][9]) {
				part += " DESC"
			}
			parts = append(parts, part)
		}
		primary, plain, clustered := sqlbase.Bool(r[1]), !sqlbase.Bool(r[1]) && !sqlbase.Bool(r[2]), sqlbase.Int(r[3]) == 1
		if plain && !clustered && sqlbase.Bool(r[4]) {
			is[keyDisabled+name] = "on"
		}
		if plain {
			continue // its options are in db.Index
		}
		if w := with(sqlbase.Int(r[5]), sqlbase.Bool(r[6]), clustered, sqlbase.Str(r[10])); len(w) > 0 {
			is[keyRebuild+strings.Join(cols, ", ")] = strings.Join(w, ", ")
		}
		if primary {
			made := map[bool]string{true: "CLUSTERED", false: "NONCLUSTERED"}[clustered] + " (" + strings.Join(parts, ", ") + ")"
			if sqlbase.Bool(r[7]) {
				made += " WITH (IGNORE_DUP_KEY = ON)"
			}
			is[keyMade] = made
		}
	}
}

// with are the options of an index that say how its pages are kept. A fill factor of 100 is that of an index without one, and the pages
// of a clustered index are the table's.
func with(fill int64, padded, clustered bool, compression string) (out []string) {
	if fill > 0 && fill < 100 {
		out = append(out, fmt.Sprintf("FILLFACTOR = %d", fill))
	}
	if padded {
		out = append(out, "PAD_INDEX = ON")
	}
	if compression != "" && !clustered {
		out = append(out, "DATA_COMPRESSION = "+compression)
	}
	return out
}

// keySQL is the primary key of t as the other schema has it, "" when that was not read.
func keySQL(t *db.TableDef) string {
	if t.Settings == nil || t.Settings.Is[keyMade] == "" {
		return ""
	}
	made := t.Settings.Is[keyMade]
	for _, x := range t.Indexes {
		if w := t.Settings.Is[keyRebuild+keyColumns(x)]; x.Primary && w != "" {
			if head, ok := strings.CutSuffix(made, ")"); ok && strings.HasSuffix(made, " WITH (IGNORE_DUP_KEY = ON)") {
				made = head + ", " + w + ")"
			} else {
				made += " WITH (" + w + ")"
			}
		}
	}
	return keyMade + " " + made
}

func keyColumns(x db.Index) string {
	out := make([]string, len(x.Columns))
	for i, c := range x.Columns {
		out[i] = q(strings.TrimSuffix(c, " DESC"))
	}
	return strings.Join(out, ", ")
}

const rewrites = "this writes the whole table anew, and nobody can use it meanwhile"

var (
	clusteredRe = regexp.MustCompile(`^CREATE (?:UNIQUE )?CLUSTERED INDEX `)
	addsKey     = regexp.MustCompile(` ADD (?:CONSTRAINT \[(?:[^\]]|\]\])*\] )?PRIMARY KEY `)
)

// planSettings puts what the settings need behind plan. old is nil for a new table.
func planSettings(s *sqlbase.Session, old, new *db.TableDef, plan []db.Statement) ([]db.Statement, error) {
	was, is := map[string]string{}, new.Settings.Is
	var oldIx []db.Index
	if old != nil {
		was, oldIx = maps.Clone(old.Settings.Is), old.Indexes
	}
	tbl := dialect.QualifiedName(db.ObjRef{Schema: new.Schema, Name: new.Name})
	did := func(text string) bool {
		return slices.ContainsFunc(plan, func(st db.Statement) bool { return strings.Contains(st.Text, text) })
	}
	didKey := slices.ContainsFunc(plan, func(st db.Statement) bool { return addsKey.MatchString(st.Text) })
	drops := func(name string) bool { return did("DROP INDEX "+q(name)+" ON ") || did("DROP CONSTRAINT "+q(name)) }
	var left db.LeftOut
	for i, st := range plan {
		if old == nil || !clusteredRe.MatchString(st.Text) {
			continue
		}
		plan[i].Text += db.Remark(rewrites)
		for _, o := range oldIx {
			if o.Algorithm != "clustered" || !o.Primary && o.Constraint == "" || drops(o.Name) {
				continue
			}
			for _, x := range new.Indexes {
				if strings.Contains(st.Text, "CLUSTERED INDEX "+q(x.Name)+" ON ") {
					left = append(left, db.LeftPart{Part: keyKind + x.Name, Why: fmt.Sprintf("its index %q is planned as NONCLUSTERED, not as the CLUSTERED one that the other schema has: a table has one clustered index, and here that is %q, which stays", x.Name, o.Name)})
				}
			}
		}
	}
	if len(left) > 0 {
		return nil, left
	}
	add := func(text string) { plan = append(plan, db.Statement{Text: text}) }

	keys := maps.Clone(was)
	maps.Copy(keys, is)
	var disabled []string
	for _, key := range slices.Sorted(maps.Keys(keys)) {
		a, b := was[key], is[key]
		if new.Keep[key] || old != nil && old.Keep[key] {
			continue
		}
		cols, rebuild := strings.CutPrefix(key, keyRebuild)
		name, off := strings.CutPrefix(key, keyDisabled)
		switch {
		case key == "COMPRESSION" && a != b:
			if strings.Contains(a+b, " ") || strings.Contains(a+b, "COLUMNSTORE") {
				left = append(left, db.LeftPart{Part: key, Why: fmt.Sprintf("its compression is %s here and %s in the other schema, which a schema diff does not change: do it by hand with ALTER TABLE … REBUILD", cmp.Or(a, "not set"), cmp.Or(b, "not set"))})
				continue
			}
			text := "ALTER TABLE " + tbl + " REBUILD PARTITION = ALL WITH (DATA_COMPRESSION = " + cmp.Or(b, "NONE") + ")"
			if old != nil {
				text += db.Remark(rewrites)
			}
			add(text)
		case rebuild:
			i := slices.IndexFunc(new.Indexes, func(x db.Index) bool { return (x.Primary || x.Constraint != "") && keyColumns(x) == cols })
			if i < 0 {
				continue // it goes
			}
			x := new.Indexes[i]
			if x.Primary && (old == nil || didKey) { // in its definition
				continue
			}
			if old != nil {
				name, err := keyName(s, old, x)
				if err != nil {
					return nil, err
				}
				x.Name = name
			}
			if old == nil || !x.Primary && did(" ADD CONSTRAINT "+q(x.Name)+" ") {
				a = ""
			}
			if a != b {
				add("ALTER INDEX " + q(x.Name) + " ON " + tbl + " REBUILD WITH (" + rebuildWith(a, b) + ")" + db.Remark("this writes the index anew, and nobody can write to the table meanwhile"))
			}
		case off && b != "":
			disabled = append(disabled, name)
		case off && !drops(name) && slices.ContainsFunc(new.Indexes, func(x db.Index) bool { return x.Name == name }):
			add("ALTER INDEX " + q(name) + " ON " + tbl + " REBUILD" + db.Remark("the index was disabled: it is filled again, and is refused when it is unique and rows share a value"))
		}
	}
	if len(left) > 0 {
		return nil, left
	}
	wakes := did("CLUSTERED") || did(" REBUILD ") || did("DROP INDEX") || did(" CONSTRAINT ") || did(keyMade) // the server fills a disabled index again when the table is written anew
	for _, name := range disabled {
		if was[keyDisabled+name] == "" || wakes {
			add("ALTER INDEX " + q(name) + " ON " + tbl + " DISABLE" + db.Remark("no query uses it, and a unique one no longer refuses anything, until it is rebuilt"))
		}
	}

	describe := func(key, col string) {
		a, b := was[key], is[key]
		if a == b {
			return
		}
		do, value := "sp_updateextendedproperty", ", @value = "+n(b)
		if a == "" {
			do = "sp_addextendedproperty"
		} else if b == "" {
			do, value = "sp_dropextendedproperty", ""
		}
		text := "EXEC sys." + do + " @name = N'MS_Description'" + value + ", @level0type = N'SCHEMA', @level0name = " + n(new.Schema) + ", @level1type = N'TABLE', @level1name = " + n(new.Name)
		if col != "" {
			text += ", @level2type = N'COLUMN', @level2name = " + n(col)
		}
		add(text)
	}
	describe("COMMENT", "")
	for _, c := range new.Columns {
		if c.OrigName == "" {
			delete(was, "COMMENT "+c.Name)
		}
		describe("COMMENT "+c.Name, c.Name)
	}
	return plan, nil
}

// keyName is the name that the key x of old has here. A down script knows the table from the other schema, where the server has made up
// another name for a key without one.
func keyName(s *sqlbase.Session, old *db.TableDef, x db.Index) (string, error) {
	is := func(o db.Index) bool {
		return o.Primary == x.Primary && (o.Primary || o.Constraint != "") && keyColumns(o) == keyColumns(x)
	}
	if s.B != nil { // none in unit tests
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		here, err := indexes(ctx, s, db.ObjRef{Schema: cmp.Or(old.Schema, s.CurrentSchema()), Name: old.Name, Kind: db.KindTable})
		if err != nil {
			return "", err
		}
		same := slices.DeleteFunc(here, func(o db.Index) bool { return !is(o) })
		if i := slices.IndexFunc(same, func(o db.Index) bool { return o.Name == x.Name }); i >= 0 || len(same) > 0 {
			return same[max(i, 0)].Name, nil
		}
	}
	if i := slices.IndexFunc(old.Indexes, func(o db.Index) bool { return o.Primary && x.Primary }); i >= 0 {
		return old.Indexes[i].Name, nil
	}
	return x.Name, nil
}

// rebuildWith are the options that turn an index with those of a into one with those of b. The server keeps what is not named.
func rebuildWith(a, b string) string {
	out := []string{}
	if b != "" {
		out = append(out, b)
	}
	for _, x := range [][2]string{{"FILLFACTOR", "100"}, {"PAD_INDEX", "OFF"}, {"DATA_COMPRESSION", "NONE"}} {
		if strings.Contains(a, x[0]) && !strings.Contains(b, x[0]) {
			out = append(out, x[0]+" = "+x[1])
		}
	}
	return strings.Join(out, ", ")
}
