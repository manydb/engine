package postgres

import (
	"cmp"
	"context"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/jackc/pgx/v5"

	"manydb/internal/db"
)

// What a schema diff compares and plans of a table besides its columns, keys and indexes.

// seqOptions are the options of sequence q that are not those of a new one. One that counts down shows its limits always.
const seqOptions = `concat_ws(' ', CASE WHEN q.seqincrement <> 1 THEN 'INCREMENT BY ' || q.seqincrement END, CASE WHEN q.seqstart <> 1 THEN 'START WITH ' || q.seqstart END, CASE WHEN q.seqmin <> 1 THEN 'MINVALUE ' || q.seqmin END,
	CASE WHEN q.seqincrement < 0 OR q.seqmax NOT IN (32767, 2147483647, 9223372036854775807) THEN 'MAXVALUE ' || q.seqmax END, CASE WHEN q.seqcache <> 1 THEN 'CACHE ' || q.seqcache END, CASE WHEN q.seqcycle THEN 'CYCLE' END)`

const settingsHead = `WITH c AS (SELECT c.*, c.oid AS id FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace WHERE n.nspname = $1 AND c.relname = $2)`

// settingsBoth is what PostgreSQL and CockroachDB answer, settingsOwn what only the first has. A partition's identity is its table's. CockroachDB says NULL
// for relispartition.
const (
	settingsBoth = `
	SELECT 'COMMENT', obj_description(id, 'pg_class') FROM c WHERE obj_description(id, 'pg_class') IS NOT NULL
	UNION ALL SELECT 'WITH ' || split_part(o, '=', 1), substr(o, strpos(o, '=') + 1) FROM c, unnest(c.reloptions) o WHERE c.relkind <> 'f' AND o NOT LIKE 'schema_locked=%'
	UNION ALL SELECT 'ROW SECURITY', 'on' FROM c WHERE relrowsecurity
	UNION ALL SELECT 'FORCED ROW SECURITY', 'on' FROM c WHERE relforcerowsecurity
	UNION ALL SELECT 'POLICY ' || p.polname, concat('AS ', CASE WHEN p.polpermissive THEN 'PERMISSIVE' ELSE 'RESTRICTIVE' END, ' FOR ', CASE p.polcmd WHEN 'r' THEN 'SELECT' WHEN 'a' THEN 'INSERT' WHEN 'w' THEN 'UPDATE' WHEN 'd' THEN 'DELETE' ELSE 'ALL' END,
			' TO ', CASE WHEN 0 = ANY (p.polroles) THEN 'PUBLIC' ELSE (SELECT string_agg(quote_ident(r.rolname), ', ' ORDER BY r.rolname) FROM pg_roles r WHERE r.oid = ANY (p.polroles)) END,
			' USING (' || pg_get_expr(p.polqual, p.polrelid) || ')', ' WITH CHECK (' || pg_get_expr(p.polwithcheck, p.polrelid) || ')') FROM c JOIN pg_policy p ON p.polrelid = c.id
	UNION ALL SELECT 'SEQUENCE ' || a.attname, ` + seqOptions + ` FROM c JOIN pg_depend d ON d.refobjid = c.id AND d.refobjsubid > 0 AND d.classid = 'pg_class'::regclass AND d.deptype IN ('a', 'i')
		JOIN pg_sequence q ON q.seqrelid = d.objid JOIN pg_attribute a ON a.attrelid = c.id AND a.attnum = d.refobjsubid WHERE c.relispartition IS NOT TRUE`
	settingsOwn = `
	UNION ALL SELECT 'UNLOGGED', 'on' FROM c WHERE relpersistence = 'u'
	UNION ALL SELECT 'WITH toast.' || split_part(o, '=', 1), substr(o, strpos(o, '=') + 1) FROM c JOIN pg_class t ON t.oid = c.reltoastrelid, unnest(t.reloptions) o
	UNION ALL SELECT 'REPLICA IDENTITY', CASE relreplident WHEN 'f' THEN 'FULL' WHEN 'n' THEN 'NOTHING' ELSE coalesce((SELECT CASE WHEN i.indisprimary THEN '` + keyIdentity + `' ELSE 'USING INDEX ' || x.relname END FROM pg_index i JOIN pg_class x ON x.oid = i.indexrelid WHERE i.indrelid = c.id AND i.indisreplident), 'NOTHING') END FROM c WHERE relreplident <> 'd' AND relkind <> 'f'
	UNION ALL SELECT 'ACCESS METHOD', a.amname FROM c JOIN pg_am a ON a.oid = c.relam WHERE a.amname <> 'heap'
	UNION ALL SELECT 'SERVER', s.srvname FROM c JOIN pg_foreign_table f ON f.ftrelid = c.id JOIN pg_foreign_server s ON s.oid = f.ftserver
	UNION ALL SELECT split_part(o, '=', 1) || ' ' || a.attname, substr(o, strpos(o, '=') + 1) FROM c JOIN pg_attribute a ON a.attrelid = c.id AND NOT a.attisdropped, unnest(a.attoptions) o WHERE o LIKE 'n_distinct%'
	UNION ALL SELECT 'STATISTICS ' || a.attname, a.attstattarget::text FROM c JOIN pg_attribute a ON a.attrelid = c.id AND a.attnum > 0 AND a.attstattarget >= 0 AND NOT a.attisdropped
	UNION ALL SELECT 'EXTENDED STATISTICS ' || e.stxname, trim(substr(split_part(pg_get_statisticsobjdef(e.oid), ' FROM ' || c.id::regclass, 1), length('CREATE STATISTICS ' || quote_ident(n.nspname) || '.' || quote_ident(e.stxname)) + 1))
		FROM c JOIN pg_statistic_ext e ON e.stxrelid = c.id AND e.stxnamespace = c.relnamespace JOIN pg_namespace n ON n.oid = e.stxnamespace`
)

// major is the version of a PostgreSQL server, 0 when it is not known.
func (s *session) major() int {
	n, _ := strconv.Atoi(regexp.MustCompile(`^\d+`).FindString(s.version))
	return n
}

func (s *session) settingsEngine() string {
	if s.crdb {
		return "cockroach"
	}
	return "postgres"
}

// ownSettings is t without what only the other of PostgreSQL and CockroachDB has, for a new table that is read there.
func (s *session) ownSettings(t *db.TableSettings) *db.TableSettings {
	if t == nil || t.Engine == s.settingsEngine() {
		return t
	}
	is := maps.Clone(t.Is)
	maps.DeleteFunc(is, func(k, _ string) bool { return k != "COMMENT" && !strings.HasPrefix(k, "SEQUENCE ") })
	return &db.TableSettings{Engine: s.settingsEngine(), Is: is}
}

// TableSettings implements db.TableSettler.
func (s *session) TableSettings(ctx context.Context, ref db.ObjRef) (out *db.TableSettings, err error) {
	if !s.counts {
		return nil, nil
	}
	ref = s.ref(ref)
	text := settingsHead + settingsBoth
	if s.crdb {
		text = strings.NewReplacer("q.seqcache <> 1", "true", "q.seqcache", crdbCache).Replace(text)
	} else {
		text += settingsOwn
	}
	err = s.fullNames(ctx, func(s *session) error {
		out = &db.TableSettings{Engine: s.settingsEngine(), Is: map[string]string{}}
		err := s.query(ctx, text, []any{ref.Schema, ref.Name}, func(r pgx.Rows) error {
			var key, val string
			err := r.Scan(&key, &val)
			if val != "" {
				out.Is[key] = val
			}
			return err
		})
		if err != nil || !s.crdb {
			return err
		}
		keys := slices.DeleteFunc(slices.Collect(maps.Keys(out.Is)), func(k string) bool { return !strings.HasPrefix(k, "SEQUENCE ") })
		opts := make([]string, len(keys))
		for i, k := range keys {
			opts[i] = out.Is[k]
		}
		err = s.readCaches(ctx, opts)
		for i, k := range keys {
			if out.Is[k] = strings.TrimSpace(strings.TrimSuffix(opts[i], "CACHE 1")); out.Is[k] == "" {
				delete(out.Is, k)
			}
		}
		return err
	})
	if err != nil {
		return nil, fmt.Errorf("settings of %s: %w", ref.Name, err)
	}
	return out, nil
}

// settingsOf are those of t that count for a plan, none when they were not read.
func settingsOf(t *db.TableDef) map[string]string {
	if t == nil || t.Settings == nil {
		return nil
	}
	return t.Settings.Is
}

// withOptions writes the options of its sequence behind each new identity column.
func withOptions(n *db.TableDef, all bool) []db.Column {
	out := slices.Clone(n.Columns)
	for i, c := range out {
		if o := settingsOf(n)["SEQUENCE "+c.Name]; o != "" && (all || c.OrigName == "") && identityOf(&c) != "" {
			out[i].Extra += " (" + o + ")"
		}
	}
	return out
}

const rewrites = "this writes the whole table anew, and nobody can read it meanwhile"

// keyIdentity is the replica identity by the index of the primary key, whose name is not compared.
const keyIdentity = "USING INDEX of the primary key"

// replicaByIndex sets the replica identity that uses an index, once plan has made it: before goes ahead of plan. A dropped index takes
// the identity with it, and a column of the index in use cannot lose its NOT NULL.
func replicaByIndex(o, n *db.TableDef, plan []db.Statement, pk constraint) (before, after []db.Statement, err error) {
	const key = "REPLICA IDENTITY"
	was, is := settingsOf(o)[key], settingsOf(n)[key]
	if o != nil && (o.Settings == nil || n.Settings == nil || !n.Exact || o.Keep[key]) || n.Keep[key] || !strings.HasPrefix(was+is, "USING INDEX ") && !strings.HasPrefix(is, "USING INDEX ") {
		return nil, nil, nil
	}
	tbl := qname(n.Schema, n.Name)
	set := func(to string) []db.Statement {
		return []db.Statement{stmt("ALTER TABLE " + tbl + " REPLICA IDENTITY " + to)}
	}
	if n.Partition.Parent != "" {
		if was != is {
			return nil, nil, db.LeftOut{{Part: key, Why: "its replica identity is " + sides(was, is) + ": the server chooses the names of the indexes that a partition gets from its table; set it by hand with ALTER TABLE … REPLICA IDENTITY"}}
		}
		return nil, nil, nil
	}
	if !strings.HasPrefix(is, "USING INDEX ") {
		return set(cmp.Or(is, "DEFAULT")), nil, nil
	}
	i := slices.IndexFunc(n.Indexes, func(ix db.Index) bool { return is == keyIdentity && ix.Primary || is == "USING INDEX "+ix.Name })
	if i < 0 {
		return nil, nil, db.LeftOut{{Part: key, Why: "its replica identity is " + sides(was, is) + ", and that index is not in the plan: set it by hand with ALTER TABLE … REPLICA IDENTITY"}}
	}
	name := n.Indexes[i].Name
	if n.Indexes[i].Primary {
		if name = defaultKeyName(n.Name); o != nil && len(pkOf(o)) > 0 {
			name = pkName(o, pk)
		}
	}
	gone := func(st db.Statement) bool {
		return st.Text == "DROP INDEX "+qname(n.Schema, name) || st.Text == "ALTER TABLE "+tbl+" DROP CONSTRAINT "+ident(name)
	}
	if was == is && !slices.ContainsFunc(plan, gone) {
		return nil, nil, nil
	}
	if strings.HasPrefix(was, "USING INDEX ") && was != is && slices.ContainsFunc(plan, func(st db.Statement) bool { return strings.HasSuffix(st.Text, " DROP NOT NULL") }) {
		before = set("DEFAULT")
	}
	return before, set("USING INDEX " + ident(name)), nil
}

// planSettings turns the settings of o into those of n: before goes ahead of the other changes of the table, after behind them. o is
// nil for a new table, whose UNLOGGED and WITH are in its CREATE TABLE (see createdWith).
func planSettings(o, n *db.TableDef, crdb bool, major int) (before, after []db.Statement, err error) {
	was, is := settingsOf(o), settingsOf(n)
	if o != nil && (o.Settings == nil || n.Settings == nil || !n.Exact) {
		return nil, nil, nil
	}
	tbl := qname(n.Schema, n.Name)
	alter := "ALTER TABLE " + tbl + " "
	var left db.LeftOut
	add := func(text string) { after = append(after, stmt(text)) }
	names := maps.Clone(is)
	if names == nil {
		names = map[string]string{}
	}
	maps.Copy(names, was)
	for _, key := range slices.Sorted(maps.Keys(names)) {
		a, b := was[key], is[key]
		if a == b || o != nil && o.Keep[key] || n.Keep[key] {
			continue
		}
		no := func(why string) { left = append(left, db.LeftPart{Part: key, Why: why}) }
		kind, name, _ := strings.Cut(key, " ")
		col := func(what string) (string, bool) { // of a column that both have, or that is new
			c, ok := strings.CutPrefix(key, what+" ")
			return c, ok && isColumn(n, c)
		}
		switch {
		case key == "COMMENT":
			text := "NULL"
			if b != "" {
				text = lit(b)
			}
			add("COMMENT ON TABLE " + tbl + " IS " + text)
		case kind == "SEQUENCE":
			i := slices.IndexFunc(n.Columns, func(c db.Column) bool { return c.Name == name })
			if i < 0 {
				continue
			}
			c, id := n.Columns[i], identityOf(&n.Columns[i]) != ""
			restart := ""
			if o == nil {
				if id { // in its definition
					continue
				}
				restart = " RESTART"
			} else if k := slices.IndexFunc(o.Columns, func(x db.Column) bool { return x.Name == name }); k < 0 && id {
				continue
			} else if k < 0 || (identityOf(&o.Columns[k]) != "") != id {
				a = "" // it gets another sequence
			}
			set, limits := sequenceChange(a, b)
			said := ""
			if limits && o != nil {
				said = db.Remark("the server refuses it while the number the sequence is at is outside of the new limits")
			}
			if len(set) == 0 {
				continue
			} else if id {
				add(alter + "ALTER COLUMN " + ident(name) + " SET " + strings.Join(set, " SET ") + said)
			} else if seq := serialSeq(n, &c); seq != "" {
				add("ALTER SEQUENCE " + seq + " " + strings.Join(set, " ") + restart + said)
			}
		case crdb && kind == "WITH" && strings.HasPrefix(name, "ttl"):
			no(fmt.Sprintf("its storage parameter %s is %s, which a schema diff does not change on CockroachDB: a TTL deletes rows and brings a hidden column", name, sides(a, b)))
		case crdb && kind != "WITH":
			what := "its " + strings.ToLower(key)
			if kind == "POLICY" {
				what = "its policy " + ident(name)
			}
			no(fmt.Sprintf("%s is %s, which a schema diff does not change on CockroachDB: the server takes it only outside of a transaction, and a plan that stopped halfway could show rows to everybody; do it by hand", what, sides(a, b)))
		case key == "UNLOGGED":
			if o == nil {
				continue
			}
			if o.Partition.By != "" || n.Partition.By != "" {
				no("it is " + sides(logged(a), logged(b)) + ", which PostgreSQL does not change for a partitioned table (its partitions hold the rows, and each has its own)")
			} else if b == "" {
				add(alter + "SET LOGGED" + db.Remark(rewrites))
			} else {
				add(alter + "SET UNLOGGED" + db.Remark(rewrites+"; after a crash the server empties an unlogged table, and a standby has none of its rows"))
			}
		case kind == "WITH":
			if o == nil {
				continue
			}
			if b == "" {
				add(alter + "RESET (" + name + ")")
			} else {
				said := ""
				if name == "fillfactor" {
					said = db.Remark("the pages that are there stay as they are until the table is written anew, by VACUUM FULL for one")
				}
				add(alter + "SET (" + name + " = " + lit(b) + ")" + said)
			}
		case key == "REPLICA IDENTITY":
			if strings.HasPrefix(a, "USING INDEX ") || strings.HasPrefix(b, "USING INDEX ") { // see replicaByIndex
				continue
			}
			add(alter + "REPLICA IDENTITY " + cmp.Or(b, "DEFAULT"))
		case kind == "STATISTICS":
			if c, ok := col(kind); ok {
				add(alter + "ALTER COLUMN " + ident(c) + " SET STATISTICS " + cmp.Or(b, "-1"))
			}
		case kind == "n_distinct" || kind == "n_distinct_inherited":
			if c, ok := col(kind); ok && b == "" {
				add(alter + "ALTER COLUMN " + ident(c) + " RESET (" + kind + ")")
			} else if ok {
				add(alter + "ALTER COLUMN " + ident(c) + " SET (" + kind + " = " + b + ")")
			}
		case kind == "EXTENDED":
			name = strings.TrimPrefix(key, "EXTENDED STATISTICS ")
			if a != "" {
				before = append(before, stmt("DROP STATISTICS "+qname(n.Schema, name)))
			}
			if b != "" {
				add("CREATE STATISTICS " + qname(n.Schema, name) + " " + b + " FROM " + tbl)
			}
		case kind == "POLICY":
			if a != "" {
				said := ""
				if b != "" {
					said = db.Remark("made again below: run the plan in one transaction")
				}
				before = append(before, stmt("DROP POLICY "+ident(name)+" ON "+tbl+said))
			}
			if b != "" {
				add("CREATE POLICY " + ident(name) + " ON " + tbl + " " + b)
			}
		case key == "ROW SECURITY" && b != "":
			add(alter + "ENABLE ROW LEVEL SECURITY" + db.Remark("from then on everybody but the owner sees and changes only the rows that a policy allows"))
		case key == "ROW SECURITY":
			add(alter + "DISABLE ROW LEVEL SECURITY" + db.Remark("from then on whoever may read the table sees all of its rows"))
		case key == "FORCED ROW SECURITY":
			add(alter + map[bool]string{true: "FORCE", false: "NO FORCE"}[b != ""] + " ROW LEVEL SECURITY")
		case key == "ACCESS METHOD":
			switch {
			case o == nil: // in its definition
			case o.Partition.By != "":
				no("its access method is " + sides(cmp.Or(a, "heap"), cmp.Or(b, "heap")) + ": a partitioned table has no rows of its own, and each partition has its own access method")
			case major > 0 && major < 15:
				no("its access method is " + sides(cmp.Or(a, "heap"), cmp.Or(b, "heap")) + ", which PostgreSQL changes from version 15 on: make a new table and copy the rows")
			default:
				said := rewrites
				if b != "" {
					said += "; the extension that brings " + b + " has to be here"
				}
				add(alter + "SET ACCESS METHOD " + ident(cmp.Or(b, "heap")) + db.Remark(said))
			}
		default: // SERVER, and what a newer server may bring
			no(fmt.Sprintf("its %s is %s, which a schema diff does not change: do it by hand", strings.ToLower(key), sides(a, b)))
		}
	}
	if len(left) > 0 {
		return nil, nil, left
	}
	return before, after, nil
}

func logged(s string) string {
	if s == "" {
		return "logged"
	}
	return "unlogged"
}

func sides(a, b string) string {
	return fmt.Sprintf("%s here and %s in the other schema", cmp.Or(a, "not set"), cmp.Or(b, "not set"))
}

// createdWith is what stands before TABLE and at the end of the CREATE TABLE of t.
func createdWith(t *db.TableDef) (word, tail string) {
	is := settingsOf(t)
	if is["UNLOGGED"] != "" {
		word = "UNLOGGED "
	}
	var with []string
	for _, key := range slices.Sorted(maps.Keys(is)) {
		if name, ok := strings.CutPrefix(key, "WITH "); ok && !t.Keep[key] {
			with = append(with, name+" = "+lit(is[key]))
		}
	}
	if am := is["ACCESS METHOD"]; am != "" && !t.Keep["ACCESS METHOD"] {
		tail = " USING " + ident(am)
	}
	if len(with) > 0 {
		tail += " WITH (" + strings.Join(with, ", ") + ")"
	}
	return word, tail
}

var seqOptionRe = regexp.MustCompile(`(INCREMENT BY|START WITH|MINVALUE|MAXVALUE) (-?\d+)|CYCLE`)

// sequenceChange are the options that turn a sequence with those of was into one with those of is; limits says that its MINVALUE or
// MAXVALUE is among them.
func sequenceChange(was, is string) (out []string, limits bool) {
	read := func(s string) map[string]string {
		m := map[string]string{"INCREMENT BY": "INCREMENT BY 1", "START WITH": "START WITH 1", "MINVALUE": "MINVALUE 1", "MAXVALUE": "NO MAXVALUE", "CYCLE": "NO CYCLE"}
		for _, x := range seqOptionRe.FindAllStringSubmatch(s, -1) {
			m[cmp.Or(x[1], "CYCLE")] = x[0]
		}
		return m
	}
	a, b := read(was), read(is)
	for _, k := range []string{"INCREMENT BY", "MINVALUE", "MAXVALUE", "START WITH", "CACHE", "CYCLE"} {
		if k == "CACHE" {
			out = append(out, db.CacheChange(was, is)...)
		} else if a[k] != b[k] {
			out, limits = append(out, b[k]), limits || strings.HasSuffix(k, "VALUE")
		}
	}
	return out, limits
}
