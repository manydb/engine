package postgres

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"manydb/internal/db"
)

func (s *session) Schemas(ctx context.Context) ([]string, error) {
	return s.strings(ctx, `SELECT nspname::text FROM pg_namespace WHERE NOT `+systemSchema+` ORDER BY 1`)
}

// systemSchema: PostgreSQL keeps every name with pg_ for itself. crdb_internal is asked for on any connection, because
// CockroachDB is also opened with the postgres driver.
const systemSchema = `(nspname ~ '^pg_' OR nspname IN ('information_schema', 'crdb_internal'))`

// SystemSchemas implements db.SystemSchemaLister.
func (s *session) SystemSchemas(ctx context.Context) ([]string, error) {
	return s.strings(ctx, `SELECT nspname::text FROM pg_namespace WHERE nspname !~ '^pg_(toast|temp)' AND `+systemSchema+` ORDER BY 1`)
}

var kindOf = map[string]db.Kind{"table": db.KindTable, "view": db.KindView, "matview": db.KindMatView,
	"function": db.KindFunction, "procedure": db.KindProcedure, "sequence": db.KindSequence, "type": db.KindType}

func (s *session) Objects(ctx context.Context, schema string) ([]db.Object, error) {
	if schema == "" {
		schema = s.CurrentSchema()
	}
	var out []db.Object
	err := s.query(ctx, `SELECT k, name, detail FROM (
		SELECT CASE c.relkind WHEN 'v' THEN 'view' WHEN 'm' THEN 'matview' WHEN 'S' THEN 'sequence' ELSE 'table' END AS k, c.relname::text AS name,
			-- catalog estimate (pages as of the last VACUUM/ANALYZE): pg_total_relation_size stats every
			-- file of every relation and makes the sidebar crawl on schemas with thousands of tables
			CASE WHEN c.relkind IN ('r','p','m') AND c.relpages > 0
				THEN pg_size_pretty(c.relpages::bigint * current_setting('block_size')::bigint) ELSE '' END AS detail
		FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace
		WHERE n.nspname = $1 AND c.relkind IN ('r','p','v','m','S','f')
		  AND NOT EXISTS (SELECT 1 FROM pg_depend d WHERE d.classid = 'pg_class'::regclass AND d.objid = c.oid AND d.deptype = 'e')
		UNION ALL
		SELECT CASE p.prokind WHEN 'p' THEN 'procedure' ELSE 'function' END, p.proname::text, '(' || pg_get_function_identity_arguments(p.oid) || ')'
		FROM pg_proc p JOIN pg_namespace n ON n.oid = p.pronamespace
		WHERE n.nspname = $1 AND p.prokind IN ('f','p')
		  AND NOT EXISTS (SELECT 1 FROM pg_depend d WHERE d.classid = 'pg_proc'::regclass AND d.objid = p.oid AND d.deptype = 'e')
		UNION ALL
		SELECT 'type', t.typname::text, CASE t.typtype WHEN 'e' THEN 'enum' WHEN 'd' THEN 'domain' ELSE 'composite' END
		FROM pg_type t JOIN pg_namespace n ON n.oid = t.typnamespace
		WHERE n.nspname = $1 AND (t.typtype IN ('e','d') OR (t.typtype = 'c' AND EXISTS (SELECT 1 FROM pg_class c WHERE c.oid = t.typrelid AND c.relkind = 'c')))
	) o ORDER BY CASE k WHEN 'table' THEN 1 WHEN 'view' THEN 2 WHEN 'matview' THEN 3 WHEN 'function' THEN 4 WHEN 'procedure' THEN 5 WHEN 'sequence' THEN 6 ELSE 7 END, name, detail`,
		[]any{schema}, func(r pgx.Rows) error {
			var k, name, detail string
			if err := r.Scan(&k, &name, &detail); err != nil {
				return err
			}
			o := db.Object{ObjRef: db.ObjRef{Schema: schema, Name: name, Kind: kindOf[k]}, Detail: detail}
			if o.Kind == db.KindFunction || o.Kind == db.KindProcedure {
				o.Args = detail
			}
			out = append(out, o)
			return nil
		})
	if err != nil {
		return nil, fmt.Errorf("list objects: %w", err)
	}
	return out, nil
}

func (s *session) columns(ctx context.Context, ref db.ObjRef) ([]db.Column, error) {
	ref = s.ref(ref)
	var out []db.Column
	hidden := map[string]bool{}
	var values map[string]crdbValue
	if s.crdb {
		var err error
		if values, err = s.crdbValues(ctx, ref); err != nil {
			return nil, fmt.Errorf("list columns of %s: %w", ref.Name, err)
		}
		if hidden, err = s.crdbHidden(ctx, ref); err != nil {
			return nil, fmt.Errorf("list columns of %s: %w", ref.Name, err)
		}
	}
	uses := ""
	if s.counts && !s.crdb { // the default can call another sequence than the one that the column owns
		uses = ` AND EXISTS (SELECT 1 FROM pg_depend u WHERE u.classid = 'pg_attrdef'::regclass AND u.objid = d.oid AND u.refclassid = 'pg_class'::regclass
			AND u.refobjid = pg_get_serial_sequence(format('%I.%I', n.nspname, c.relname), a.attname)::regclass)`
	}
	err := s.query(ctx, `SELECT a.attname::text, format_type(a.atttypid, a.atttypmod), NOT a.attnotnull,
			coalesce(pg_get_expr(d.adbin, d.adrelid), ''), a.attidentity::text, a.attgenerated::text,
			CASE WHEN c.relkind IN ('r','p','f') THEN pg_get_serial_sequence(format('%I.%I', n.nspname, c.relname), a.attname) IS NOT NULL`+uses+` ELSE false END,
			EXISTS (SELECT 1 FROM pg_constraint k WHERE k.conrelid = c.oid AND k.contype = 'p' AND a.attnum = ANY (k.conkey)),
			EXISTS (SELECT 1 FROM pg_type t WHERE t.oid = a.atttypid AND t.typtype = 'c')
		FROM pg_attribute a JOIN pg_class c ON c.oid = a.attrelid JOIN pg_namespace n ON n.oid = c.relnamespace
		LEFT JOIN pg_attrdef d ON d.adrelid = a.attrelid AND d.adnum = a.attnum
		WHERE n.nspname = $1 AND c.relname = $2 AND a.attnum > 0 AND NOT a.attisdropped ORDER BY a.attnum`,
		[]any{ref.Schema, ref.Name}, func(r pgx.Rows) error {
			var c db.Column
			var def, ident, gen string
			var owned bool // the default's sequence belongs to the column (serial), not one the user created
			if err := r.Scan(&c.Name, &c.Type, &c.Nullable, &def, &ident, &gen, &owned, &c.PK, &c.Composite); err != nil {
				return err
			}
			if v, ok := values[c.Name]; ok {
				c.Bind, c.BindKey, c.NoList, c.Composite = v.bind, v.key, v.noList, c.Composite || v.composite
			}
			switch {
			case gen == "s":
				c.Extra = "GENERATED ALWAYS AS (" + def + ") STORED"
			case gen == "v": // CockroachDB, PostgreSQL 18
				c.Extra = "GENERATED ALWAYS AS (" + def + ") VIRTUAL"
			case ident == "a":
				c.Extra = "GENERATED ALWAYS AS IDENTITY"
			case ident == "d":
				c.Extra = "GENERATED BY DEFAULT AS IDENTITY"
			default:
				c.Default, c.HasDef = def, def != ""
				if owned && strings.HasPrefix(def, "nextval(") {
					c.Extra = "serial"
				}
			}
			own := false
			if own, c.Invisible = hidden[c.Name]; !own {
				out = append(out, c)
			}
			return nil
		})
	if err != nil {
		return nil, fmt.Errorf("list columns of %s: %w", ref.Name, err)
	}
	isSerial := func(c db.Column) bool { return c.Extra == "serial" }
	if s.crdb && slices.ContainsFunc(out, isSerial) { // pg_get_serial_sequence also answers for a sequence that the default calls and the column does not own
		own, err := s.strings(ctx, `SELECT a.attname::text FROM pg_depend d JOIN pg_attribute a ON a.attrelid = d.refobjid AND a.attnum = d.refobjsubid
			WHERE d.classid = 'pg_class'::regclass AND d.refclassid = 'pg_class'::regclass AND d.refobjid = $1::regclass AND d.deptype = 'a'
			AND d.objid = pg_get_serial_sequence($2::text, a.attname)::regclass`, qname(ref.Schema, ref.Name), qname(ref.Schema, ref.Name))
		if err != nil {
			return nil, fmt.Errorf("sequences of %s: %w", ref.Name, err)
		}
		for i := range out {
			if isSerial(out[i]) && !slices.Contains(own, out[i].Name) {
				out[i].Extra = ""
			}
		}
	}
	return out, nil
}

func (s *session) Columns(ctx context.Context, ref db.ObjRef) ([]db.Column, error) {
	cols, err := s.columns(ctx, ref)
	if err != nil {
		return nil, err
	}
	fks, err := s.ForeignKeys(ctx, ref)
	if err != nil {
		return nil, err
	}
	for i := range cols {
		if cols[i].Invisible { // here the driver goes by the flag alone
			cols[i].Extra = strings.TrimSpace(cols[i].Extra + " " + db.NotVisible)
		}
	}
	for i := range fks {
		for _, name := range fks[i].Columns {
			for j := range cols {
				if cols[j].Name == name {
					cols[j].FK = &fks[i]
				}
			}
		}
	}
	return cols, nil
}

func (s *session) Indexes(ctx context.Context, ref db.ObjRef) ([]db.Index, error) {
	ref = s.ref(ref)
	var out []db.Index
	con := `coalesce((SELECT pg_get_constraintdef(con.oid) FROM pg_constraint con WHERE con.conindid = i.indexrelid AND con.conrelid = i.indrelid AND con.contype IN ('p', 'u', 'x')), '')`
	if s.crdb { // every unique index is one there, and there are no others
		con = `''`
	}
	err := s.query(ctx, `SELECT ic.relname::text, i.indisunique, i.indisprimary, am.amname::text, coalesce(pg_get_expr(i.indpred, i.indrelid), ''),
			(SELECT coalesce(array_agg(CASE WHEN i.indkey[k - 1] <> 0
				THEN (SELECT a.attname::text FROM pg_attribute a WHERE a.attrelid = i.indrelid AND a.attnum = i.indkey[k - 1])
				ELSE pg_get_indexdef(i.indexrelid, k, true) END ORDER BY k), '{}')::text[] FROM generate_series(1, i.indnkeyatts::int) k),
			coalesce(pg_get_indexdef(i.indexrelid), ''),
			ARRAY(SELECT i.indkey[k - 1] <> 0 FROM generate_series(1, i.indnkeyatts::int) k), `+con+`
		FROM pg_index i JOIN pg_class ic ON ic.oid = i.indexrelid JOIN pg_class c ON c.oid = i.indrelid
		JOIN pg_namespace n ON n.oid = c.relnamespace JOIN pg_am am ON am.oid = ic.relam
		WHERE n.nspname = $1 AND c.relname = $2 ORDER BY i.indisprimary DESC, ic.relname`,
		[]any{ref.Schema, ref.Name}, func(r pgx.Rows) error {
			var ix db.Index
			var def string
			var isCol []bool
			if err := r.Scan(&ix.Name, &ix.Unique, &ix.Primary, &ix.Algorithm, &ix.Condition, &ix.Columns, &def, &isCol, &ix.Constraint); err != nil {
				return err
			}
			if s.crdb {
				ix.Algorithm = crdbAlgo(ix.Algorithm)
				crdbIndexDetails(&ix, isCol, def)
			} else {
				indexDetails(&ix, isCol, def)
			}
			out = append(out, ix)
			return nil
		})
	if err != nil {
		return nil, fmt.Errorf("list indexes of %s: %w", ref.Name, err)
	}
	return out, nil
}

// indexDetails adds what CREATE INDEX says beyond the columns: DESC, COLLATE and operator classes behind each column
// (Columns entries read by db.KeyPart), and INCLUDE, NULLS NOT DISTINCT and WITH as Options.
func indexDetails(ix *db.Index, isCol []bool, def string) {
	quote := false
	at := strings.IndexFunc(def, func(r rune) bool { // the first bracket that is not part of a name
		if r == '"' {
			quote = !quote
		}
		return r == '(' && !quote
	})
	if at < 0 {
		return
	}
	keys, rest := cutBracket(def[at+1:])
	parts := db.SplitKeys(keys, func(string) bool { return false })
	if len(parts) != len(ix.Columns) || len(isCol) != len(parts) {
		return
	}
	for i, p := range parts {
		if !isCol[i] {
			ix.Columns[i] = p
			continue
		}
		name := ix.Columns[i]
		tail, ok := strings.CutPrefix(p, ident(name))
		if !ok {
			tail, ok = strings.CutPrefix(p, name) // the server quotes only where it must
		}
		if ok {
			ix.Columns[i] = name + tail
		}
	}
	if ix.Condition != "" {
		if i := strings.LastIndex(rest, "WHERE "+ix.Condition); i >= 0 {
			rest = rest[:i]
		}
	}
	ix.Options = strings.TrimSpace(rest)
}

var trigRe = regexp.MustCompile(`^CREATE (?:CONSTRAINT )?TRIGGER (?:"(?:[^"]|"")*"|\S+) (BEFORE|AFTER|INSTEAD OF) ((?:"(?:[^"]|"")*"|[^"])+?) ON (?:(?:"(?:[^"]|"")*"|[^". ]+)\.)?(?:"(?:[^"]|"")*"|[^". ]+) `)

// parseTrigger splits pg_get_triggerdef output into timing, event and what follows the table.
func parseTrigger(name, def string) db.Trigger {
	t := db.Trigger{Name: name, Statement: def}
	if m := trigRe.FindStringSubmatch(def); m != nil {
		t.Timing, t.Event = m[1], m[2]
	}
	if loc := trigRe.FindStringIndex(def); loc != nil { // all that follows the table: FROM, DEFERRABLE, REFERENCING, FOR EACH, WHEN, EXECUTE
		t.Constraint = strings.HasPrefix(def, "CREATE CONSTRAINT ")
		t.Statement = def[loc[1]:]
	}
	return t
}

func (s *session) Triggers(ctx context.Context, ref db.ObjRef) ([]db.Trigger, error) {
	ref = s.ref(ref)
	var out []db.Trigger
	err := s.fullNames(ctx, func(s *session) error {
		out = nil
		return s.query(ctx, `SELECT t.tgname::text, pg_get_triggerdef(t.oid), t.tgenabled::text
		FROM pg_trigger t JOIN pg_class c ON c.oid = t.tgrelid JOIN pg_namespace n ON n.oid = c.relnamespace
		WHERE n.nspname = $1 AND c.relname = $2 AND NOT t.tgisinternal ORDER BY t.tgname`,
			[]any{ref.Schema, ref.Name}, func(r pgx.Rows) error {
				var name, def, on string
				if err := r.Scan(&name, &def, &on); err != nil {
					return err
				}
				t := parseTrigger(name, def)
				t.State = map[string]string{"D": "DISABLE", "R": "ENABLE REPLICA", "A": "ENABLE ALWAYS"}[on]
				out = append(out, t)
				return nil
			})
	})
	if err != nil {
		return nil, fmt.Errorf("list triggers of %s: %w", ref.Name, err)
	}
	return out, nil
}

var fkActions = map[string]string{"a": "NO ACTION", "r": "RESTRICT", "c": "CASCADE", "n": "SET NULL", "d": "SET DEFAULT"}

func (s *session) ForeignKeys(ctx context.Context, ref db.ObjRef) ([]db.ForeignKey, error) {
	ref = s.ref(ref)
	var out []db.ForeignKey
	setCols := `coalesce(row_to_json(con)->>'confdelsetcols', '')` // read as JSON: the column is there from PostgreSQL 15 on
	if s.crdb {
		setCols = `''`
	}
	err := s.query(ctx, `SELECT con.conname::text,
			(SELECT array_agg(a.attname::text ORDER BY k.ord) FROM unnest(con.conkey) WITH ORDINALITY k(attnum, ord) JOIN pg_attribute a ON a.attrelid = con.conrelid AND a.attnum = k.attnum)::text[],
			rn.nspname::text, rc.relname::text,
			(SELECT array_agg(a.attname::text ORDER BY k.ord) FROM unnest(con.confkey) WITH ORDINALITY k(attnum, ord) JOIN pg_attribute a ON a.attrelid = con.confrelid AND a.attnum = k.attnum)::text[],
			con.confupdtype::text, con.confdeltype::text, con.confmatchtype = 'f', con.condeferrable, con.condeferred, con.convalidated,
			con.conkey::int[], `+setCols+`
		FROM pg_constraint con JOIN pg_class c ON c.oid = con.conrelid JOIN pg_namespace n ON n.oid = c.relnamespace
		JOIN pg_class rc ON rc.oid = con.confrelid JOIN pg_namespace rn ON rn.oid = rc.relnamespace
		WHERE con.contype = 'f' AND n.nspname = $1 AND c.relname = $2 ORDER BY con.conname`,
		[]any{ref.Schema, ref.Name}, func(r pgx.Rows) error {
			var fk db.ForeignKey
			var upd, del string
			var full, deferrable, deferred, valid bool
			var key, set []int
			var setText string
			if err := r.Scan(&fk.Name, &fk.Columns, &fk.RefSchema, &fk.RefTable, &fk.RefColumns, &upd, &del, &full, &deferrable, &deferred, &valid, &key, &setText); err != nil {
				return err
			}
			if setText != "" {
				if err := json.Unmarshal([]byte(setText), &set); err != nil {
					return err
				}
			}
			var at []string // SET NULL (b): the places of these columns in the key, which a rename does not change
			for i, k := range key {
				if slices.Contains(set, k) {
					at = append(at, strconv.Itoa(i+1))
				}
			}
			var opts []string // in the order the grammar wants them
			for _, o := range []struct {
				on   bool
				text string
			}{{full, "MATCH FULL"}, {len(at) > 0, "ON DELETE COLUMNS " + strings.Join(at, ",")}, {deferrable, "DEFERRABLE"}, {deferred, "INITIALLY DEFERRED"}, {!valid && !s.crdb, "NOT VALID"}} {
				if o.on {
					opts = append(opts, o.text)
				}
			}
			fk.Options = strings.Join(opts, " ")
			fk.OnUpdate, fk.OnDelete = fkActions[upd], fkActions[del]
			out = append(out, fk)
			return nil
		})
	if err != nil {
		return nil, fmt.Errorf("list foreign keys of %s: %w", ref.Name, err)
	}
	return out, nil
}

// notFound turns an empty result into an error.
func notFound(what string, err error) error {
	if err != nil {
		return fmt.Errorf("%s: %w", what, err)
	}
	return fmt.Errorf("%s: not found", what)
}

// fullNames runs f, on CockroachDB perhaps more than once, on a session that sees no schema but pg_catalog, as pg_dump
// does: the server leaves the schema out of every name its search_path finds (pg_get_expr, pg_get_viewdef, format_type,
// regclass, ...), and such a text would mean something else wherever another schema is shown.
func (s *session) fullNames(ctx context.Context, f func(*session) error) error {
	if s.held != nil { // f runs in fullNames already, or in a dump, whose transaction and path are its own
		return f(s)
	}
	read := func(c *conn) error {
		if _, err := c.Exec(ctx, "BEGIN READ ONLY; SET LOCAL search_path TO pg_catalog"); err != nil {
			c.bad = true
			return notSent{err}
		}
		defer func() {
			rctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
			if _, err := c.Exec(rctx, "ROLLBACK"); err != nil {
				c.bad = true
			}
		}()
		return f(&session{c: s.c, caps: s.caps, counts: s.counts, crdb: s.crdb, held: c, dbName: s.CurrentDatabase(), schema: s.CurrentSchema(), cols: map[string][]string{}})
	}
	return s.readAgain(ctx, new(bool), read)
}

// DDL writes every name with its schema: the text is copied, exported and run where another schema may be the shown one.
func (s *session) DDL(ctx context.Context, ref db.ObjRef) (ddl string, err error) {
	ref = s.ref(ref)
	err = s.fullNames(ctx, func(s *session) error { ddl, err = s.ddl(ctx, ref); return err })
	return ddl, err
}

func (s *session) ddl(ctx context.Context, ref db.ObjRef) (string, error) {
	qn := db.PG.QualifiedName(ref)
	switch ref.Kind {
	case db.KindView, db.KindMatView:
		cols := ""
		defs, err := s.strings(ctx, `SELECT pg_get_viewdef(c.oid, true) FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace
			WHERE n.nspname = $1 AND c.relname = $2`, ref.Schema, ref.Name)
		if s.crdb && err == nil && len(defs) > 0 {
			cols, defs[0], err = s.crdbViewDef(ctx, ref, qn)
		}
		if err != nil || len(defs) == 0 {
			return "", notFound("view definition of "+ref.Name, err)
		}
		def := strings.TrimSuffix(strings.TrimSpace(defs[0]), ";")
		if ref.Kind == db.KindView {
			// CREATE OR REPLACE takes the options away that it does not name, security_invoker and check_option among them
			opts, err := s.strings(ctx, `SELECT o FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace, unnest(c.reloptions) o
				WHERE n.nspname = $1 AND c.relname = $2`, ref.Schema, ref.Name)
			if err != nil {
				return "", fmt.Errorf("options of view %s: %w", ref.Name, err)
			}
			with := ""
			if len(opts) > 0 {
				with = " WITH (" + strings.Join(opts, ", ") + ")"
			}
			return "CREATE OR REPLACE VIEW " + qn + cols + with + " AS\n" + def + ";", nil
		}
		idx, err := s.indexDefs(ctx, ref)
		if err != nil {
			return "", err
		}
		return strings.Join(append([]string{"CREATE MATERIALIZED VIEW " + qn + cols + " AS\n" + def + ";"}, idx...), "\n"), nil
	case db.KindFunction, db.KindProcedure:
		defs, err := s.strings(ctx, `SELECT pg_get_functiondef(p.oid) FROM pg_proc p JOIN pg_namespace n ON n.oid = p.pronamespace
			WHERE n.nspname = $1 AND p.proname = $2 AND p.prokind IN ('f','p')
			  AND ($3 = '' OR '(' || pg_get_function_identity_arguments(p.oid) || ')' = $3) ORDER BY p.oid`, ref.Schema, ref.Name, ref.Args)
		if err != nil || len(defs) == 0 {
			return "", notFound("function definition of "+ref.Name, err)
		}
		for i, d := range defs {
			defs[i] = strings.TrimSpace(d) + ";"
		}
		return strings.Join(defs, "\n\n"), nil
	case db.KindSequence:
		return s.sequenceDDL(ctx, ref, qn)
	case db.KindType:
		return s.typeDDL(ctx, ref, qn)
	}
	return s.tableDDL(ctx, ref, qn)
}

// TablePartition reads how a table is partitioned, which table it is a partition of, and which ones it inherits from.
func (s *session) TablePartition(ctx context.Context, ref db.ObjRef) (db.Partition, error) {
	var p db.Partition
	if s.crdb {
		return p, nil
	}
	var schemas, parents []string
	ref = s.ref(ref)
	err := s.query(ctx, `SELECT coalesce(pg_get_partkeydef(c.oid), ''), coalesce(pn.nspname::text, ''), coalesce(pc.relname::text, ''),
			CASE WHEN c.relispartition THEN coalesce(pg_get_expr(c.relpartbound, c.oid), '') ELSE '' END, c.relkind = 'f',
			ARRAY(SELECT ic.relname::text FROM pg_index i JOIN pg_class ic ON ic.oid = i.indexrelid WHERE i.indrelid = c.oid AND ic.relispartition),
			ARRAY(SELECT k.conname::text FROM pg_constraint k WHERE k.conrelid = c.oid AND k.contype = 'f' AND k.conparentid <> 0),
			(SELECT count(*) FROM pg_inherits i JOIN pg_class ch ON ch.oid = i.inhrelid WHERE i.inhparent = c.oid AND ch.relispartition AND ch.relnamespace <> c.relnamespace),
			ARRAY(SELECT hn.nspname::text FROM pg_inherits i JOIN pg_class hc ON hc.oid = i.inhparent JOIN pg_namespace hn ON hn.oid = hc.relnamespace WHERE i.inhrelid = c.oid AND NOT c.relispartition ORDER BY i.inhseqno),
			ARRAY(SELECT hc.relname::text FROM pg_inherits i JOIN pg_class hc ON hc.oid = i.inhparent WHERE i.inhrelid = c.oid AND NOT c.relispartition ORDER BY i.inhseqno),
			ARRAY(SELECT a.attname::text FROM pg_attribute a WHERE a.attrelid = c.oid AND a.attnum > 0 AND NOT a.attisdropped AND a.attinhcount > 0 AND NOT a.attislocal AND NOT c.relispartition ORDER BY a.attnum)
		FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace
		LEFT JOIN pg_inherits h ON h.inhrelid = c.oid AND c.relispartition LEFT JOIN pg_class pc ON pc.oid = h.inhparent LEFT JOIN pg_namespace pn ON pn.oid = pc.relnamespace
		WHERE n.nspname = $1 AND c.relname = $2`, []any{ref.Schema, ref.Name}, func(r pgx.Rows) error {
		return r.Scan(&p.By, &p.ParentSchema, &p.Parent, &p.Bound, &p.Foreign, &p.Indexes, &p.ForeignKeys, &p.Outside, &schemas, &parents, &p.Inherited)
	})
	if pe := (*pgconn.PgError)(nil); errors.As(err, &pe) && (pe.Code == "42703" || pe.Code == "42883" || pe.Code == "42P01") { // a relative without that catalog
		return db.Partition{}, nil
	}
	if err != nil {
		return p, fmt.Errorf("partitions of %s: %w", ref.Name, err)
	}
	for i, name := range parents {
		p.Inherits = append(p.Inherits, db.ObjRef{Schema: schemas[i], Name: name, Kind: db.KindTable})
	}
	return p, nil
}

// ColumnDetails reads the collation, storage, compression and comment of every column. to_jsonb: no compression before PostgreSQL 14.
func (s *session) ColumnDetails(ctx context.Context, ref db.ObjRef) (map[string]db.ColumnProps, error) {
	ref, out := s.ref(ref), map[string]db.ColumnProps{}
	word := func(col string) string {
		return `CASE ` + col + ` WHEN 'p' THEN 'PLAIN' WHEN 'e' THEN 'EXTERNAL' WHEN 'x' THEN 'EXTENDED' WHEN 'm' THEN 'MAIN' ELSE '' END`
	}
	props := word("a.attstorage") + ", " + word("t.typstorage") + `, CASE to_jsonb(a)->>'attcompression' WHEN 'p' THEN 'pglz' WHEN 'l' THEN 'lz4' ELSE '' END, coalesce(col_description(c.oid, a.attnum), '')`
	coll := `quote_ident(ln.nspname) || '.' || quote_ident(l.collname)`
	if s.crdb { // no schemas for collations, and no statement for the rest in crdbAlter
		props, coll = `'', '', '', ''`, `quote_ident(l.collname)`
	}
	err := s.query(ctx, `SELECT a.attname::text, CASE WHEN a.attcollation <> t.typcollation THEN coalesce(`+coll+`, '') ELSE '' END, `+props+`
		FROM pg_attribute a JOIN pg_class c ON c.oid = a.attrelid JOIN pg_namespace n ON n.oid = c.relnamespace JOIN pg_type t ON t.oid = a.atttypid
		LEFT JOIN pg_collation l ON l.oid = a.attcollation LEFT JOIN pg_namespace ln ON ln.oid = l.collnamespace
		WHERE n.nspname = $1 AND c.relname = $2 AND a.attnum > 0 AND NOT a.attisdropped`, []any{ref.Schema, ref.Name}, func(r pgx.Rows) error {
		var name string
		var p db.ColumnProps
		err := r.Scan(&name, &p.Collation, &p.Storage, &p.TypeStorage, &p.Compression, &p.Comment)
		out[name] = p
		return err
	})
	if pe := (*pgconn.PgError)(nil); errors.As(err, &pe) && (pe.Code == "42703" || pe.Code == "42883" || pe.Code == "42P01") { // a relative without that catalog
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("column details of %s: %w", ref.Name, err)
	}
	if s.crdb {
		types, _, err := s.crdbTypes(ctx, ref)
		if err != nil {
			return nil, err
		}
		for name, p := range out {
			p.Type, _, _ = strings.Cut(types[name], " COLLATE ")
			out[name] = p
		}
	}
	return out, nil
}

func (s *session) indexDefs(ctx context.Context, ref db.ObjRef) ([]string, error) {
	defs, err := s.strings(ctx, `SELECT pg_get_indexdef(i.indexrelid) || ';' FROM pg_index i JOIN pg_class c ON c.oid = i.indrelid
		JOIN pg_namespace n ON n.oid = c.relnamespace
		WHERE n.nspname = $1 AND c.relname = $2 AND NOT i.indisprimary
		  AND NOT EXISTS (SELECT 1 FROM pg_constraint k WHERE k.conindid = i.indexrelid AND k.contype IN ('u','x','p'))
		ORDER BY 1`, ref.Schema, ref.Name)
	if err != nil {
		return nil, fmt.Errorf("index definitions: %w", err)
	}
	return defs, nil
}

func (s *session) tableDDL(ctx context.Context, ref db.ObjRef, qn string) (string, error) {
	x, err := s.tableExtras(ctx, ref, qn)
	if err != nil {
		return "", err
	}
	cols, err := s.columns(ctx, ref)
	if err != nil {
		return "", err
	}
	var parts, pre, post []string
	coll := map[string]string{}
	if !s.crdb {
		if coll, err = s.collations(ctx, qn); err != nil {
			return "", err
		}
	}
	var types, options map[string]string
	if s.crdb {
		if types, options, err = s.crdbTypes(ctx, ref); err != nil {
			return "", err
		}
	}
	for _, c := range cols {
		c.Type = cmp.Or(types[c.Name], c.Type)
		if identityOf(&c) != "" {
			c.Extra += options[c.Name]
		}
		c.Type += x.colOpts[c.Name]
		if coll[c.Name] != "" {
			c.Type += " COLLATE " + coll[c.Name]
		}
		identity := strings.HasSuffix(c.Extra, "AS IDENTITY")
		if identity { // how the server numbers the rows
			seq, err := s.strings(ctx, `SELECT pg_get_serial_sequence($1, $2)`, qn, c.Name)
			if err != nil {
				return "", err
			}
			for _, sq := range seq {
				_, opts, err := s.sequenceOptions(ctx, sq)
				if err != nil {
					return "", err
				}
				if opts != "" {
					c.Extra += " (" + opts + ")"
				}
			}
		}
		parts = append(parts, "  "+columnSQL(c))
		if c.Extra != "serial" {
			continue
		}
		// the serial's own sequence: created first (dropping the table drops it), owned by the column after, like pg_dump
		seq, err := s.strings(ctx, `SELECT pg_get_serial_sequence($1, $2)`, qn, c.Name)
		if err != nil {
			return "", err
		}
		for _, sq := range seq {
			typ, opts, err := s.sequenceOptions(ctx, sq)
			if err != nil {
				return "", err
			}
			if typ != "" && typ != "bigint" {
				opts = strings.TrimSpace("AS " + typ + " " + opts)
			}
			pre = append(pre, strings.TrimSpace("CREATE SEQUENCE IF NOT EXISTS "+sq+" "+opts)+";")
			post = append(post, "ALTER SEQUENCE "+sq+" OWNED BY "+qn+"."+ident(c.Name)+";")
		}
	}
	cons, err := s.strings(ctx, `SELECT 'CONSTRAINT ' || quote_ident(con.conname) || ' ' || pg_get_constraintdef(con.oid)
		FROM pg_constraint con JOIN pg_class c ON c.oid = con.conrelid JOIN pg_namespace n ON n.oid = c.relnamespace
		WHERE n.nspname = $1 AND c.relname = $2 AND con.contype IN ('p','u','c','x','f')
		ORDER BY CASE con.contype WHEN 'p' THEN 0 WHEN 'u' THEN 1 WHEN 'c' THEN 2 WHEN 'x' THEN 3 ELSE 4 END, con.conname`, ref.Schema, ref.Name)
	if err != nil {
		return "", fmt.Errorf("constraint definitions: %w", err)
	}
	for _, c := range cons {
		if s.crdb && strings.HasPrefix(c, "CONSTRAINT check_crdb_internal_") { // it comes with its hash-sharded index
			continue
		}
		if m := crdbRowidKey.FindStringSubmatch(c); s.crdb && m != nil && crdbNoKey(&db.TableDef{Columns: cols}, m[1:]) {
			continue
		}
		parts = append(parts, "  "+c)
	}
	ddl := "CREATE " + x.kind + " " + qn + " (\n" + strings.Join(parts, ",\n") + "\n)" + x.inherits
	partBy, err := s.strings(ctx, `SELECT pg_get_partkeydef(c.oid) FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace
		WHERE n.nspname = $1 AND c.relname = $2 AND c.relkind = 'p'`, ref.Schema, ref.Name)
	if err != nil {
		return "", err
	}
	if len(partBy) > 0 {
		ddl += " PARTITION BY " + partBy[0]
	}
	ddl += x.tail
	if x.attach != "" { // made as a table of its own and then attached, as pg_dump does: its defaults and checks may differ from the parent's
		post = append(post, x.attach)
	}
	idx, err := s.indexDefs(ctx, ref)
	if err != nil {
		return "", err
	}
	notes, err := s.comments(ctx, qn)
	if err != nil {
		return "", err
	}
	return strings.Join(slices.Concat(pre, []string{ddl + ";"}, idx, post, notes, x.left), "\n"), nil
}

// tableExtras is what sets a table apart from a plain one, for its create script.
type tableExtras struct {
	kind     string            // TABLE, UNLOGGED TABLE, FOREIGN TABLE
	colOpts  map[string]string // the options of a foreign table's columns
	inherits string
	tail     string   // WITH (...) or SERVER ... OPTIONS (...)
	attach   string   // the statement that makes it a partition
	left     []string // a comment that names what the script does not hold
}

func (s *session) tableExtras(ctx context.Context, ref db.ObjRef, qn string) (tableExtras, error) {
	x := tableExtras{kind: "TABLE", colOpts: map[string]string{}}
	if s.crdb {
		return x, nil
	}
	const opts = `(SELECT string_agg(quote_ident(o.option_name) || ' ' || quote_literal(o.option_value), ', ') FROM pg_options_to_table(%s) o)`
	found := false
	err := s.query(ctx, `SELECT c.relkind = 'f', c.relpersistence = 'u', c.relispartition, coalesce(pg_get_expr(c.relpartbound, c.oid), ''),
			coalesce((SELECT string_agg(i.inhparent::regclass::text, ', ' ORDER BY i.inhseqno) FROM pg_inherits i WHERE i.inhrelid = c.oid), ''),
			coalesce(array_to_string(c.reloptions, ', '), ''), coalesce(quote_ident(fs.srvname), ''), coalesce(`+fmt.Sprintf(opts, "ft.ftoptions")+`, ''),
			(SELECT count(*) FROM pg_trigger t WHERE t.tgrelid = c.oid AND NOT t.tgisinternal), (SELECT count(*) FROM pg_policy p WHERE p.polrelid = c.oid), c.relrowsecurity
		FROM pg_class c LEFT JOIN pg_foreign_table ft ON ft.ftrelid = c.oid LEFT JOIN pg_foreign_server fs ON fs.oid = ft.ftserver
		WHERE c.oid = to_regclass($1)`, []any{qn}, func(r pgx.Rows) error {
		var foreign, unlogged, partition, rls bool
		var bound, parents, with, server, options string
		var triggers, policies int
		if err := r.Scan(&foreign, &unlogged, &partition, &bound, &parents, &with, &server, &options, &triggers, &policies, &rls); err != nil {
			return err
		}
		found = true
		switch {
		case foreign:
			x.kind = "FOREIGN TABLE"
		case unlogged:
			x.kind = "UNLOGGED TABLE"
		}
		if partition {
			x.attach = "ALTER TABLE " + parents + " ATTACH PARTITION " + qn + " " + bound + ";"
		} else if parents != "" {
			x.inherits = " INHERITS (" + parents + ")"
		}
		if with != "" {
			x.tail = " WITH (" + with + ")"
		}
		if foreign {
			if x.tail = " SERVER " + server; options != "" {
				x.tail += " OPTIONS (" + options + ")"
			}
		}
		var left []string
		if triggers > 0 {
			left = append(left, fmt.Sprintf("%d trigger(s)", triggers))
		}
		if rls || policies > 0 {
			left = append(left, fmt.Sprintf("row level security (%d policies)", policies))
		}
		if len(left) > 0 {
			x.left = []string{"-- Not in this script: " + strings.Join(left, ", ") + "."}
		}
		return nil
	})
	if err != nil {
		return x, fmt.Errorf("properties of %s: %w", ref.Name, err)
	}
	if !found {
		return x, fmt.Errorf("table %s not found", ref.Name)
	}
	if x.kind != "FOREIGN TABLE" {
		return x, nil
	}
	return x, s.query(ctx, `SELECT a.attname::text, `+fmt.Sprintf(opts, "a.attfdwoptions")+` FROM pg_attribute a WHERE a.attrelid = to_regclass($1) AND a.attfdwoptions IS NOT NULL AND NOT a.attisdropped`,
		[]any{qn}, func(r pgx.Rows) error {
			var col, o string
			if err := r.Scan(&col, &o); err != nil {
				return err
			}
			x.colOpts[col] = " OPTIONS (" + o + ")"
			return nil
		})
}

// comments are the COMMENT ON statements of a table and its columns.
func (s *session) comments(ctx context.Context, qn string) ([]string, error) {
	var out []string
	err := s.query(ctx, `SELECT coalesce(a.attname::text, ''), d.description FROM pg_description d LEFT JOIN pg_attribute a ON a.attrelid = d.objoid AND a.attnum = d.objsubid AND d.objsubid > 0
		WHERE d.objoid = $1::regclass AND d.classoid = 'pg_class'::regclass ORDER BY d.objsubid`, []any{qn}, func(r pgx.Rows) error {
		var col, text string
		if err := r.Scan(&col, &text); err != nil {
			return err
		}
		on := "TABLE " + qn
		if col != "" {
			on = "COLUMN " + qn + "." + ident(col)
		}
		out = append(out, "COMMENT ON "+on+" IS "+lit(text)+";")
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("comments of %s: %w", qn, err)
	}
	return out, nil
}

// sequenceOptions is the type of a sequence, given by its quoted name, and what its definition says beyond the defaults.
func (s *session) sequenceOptions(ctx context.Context, name string) (typ, opts string, err error) {
	known, err := s.strings(ctx, `SELECT 'yes' WHERE to_regclass('pg_catalog.pg_sequences') IS NOT NULL`)
	if err != nil || len(known) == 0 { // before PostgreSQL 10, as in Greenplum 6
		return "", "", err
	}
	var parts []string
	err = s.query(ctx, `SELECT `+sequenceType+`, q.start_value, q.increment_by, q.min_value, q.max_value, q.cache_size, q.cycle FROM pg_sequences q
		JOIN pg_namespace n ON n.nspname = q.schemaname JOIN pg_class c ON c.relnamespace = n.oid AND c.relname = q.sequencename WHERE c.oid = $1::regclass`, []any{name}, func(r pgx.Rows) error {
		var start, inc, lo, hi, cache int64
		var cycle bool
		if err := r.Scan(&typ, &start, &inc, &lo, &hi, &cache, &cycle); err != nil {
			return err
		}
		top := map[string]int64{"smallint": math.MaxInt16, "integer": math.MaxInt32}[typ]
		if top == 0 {
			top = math.MaxInt64
		}
		first, last := int64(1), top
		if inc < 0 {
			first, last = -top-1, -1
		}
		begin := lo
		if inc < 0 {
			begin = hi
		}
		for _, o := range []struct {
			on   bool
			text string
		}{{inc != 1, fmt.Sprintf("INCREMENT BY %d", inc)}, {lo != first, fmt.Sprintf("MINVALUE %d", lo)}, {hi != last, fmt.Sprintf("MAXVALUE %d", hi)},
			{start != begin, fmt.Sprintf("START WITH %d", start)}, {cache != 1, fmt.Sprintf("CACHE %d", cache)}, {cycle, "CYCLE"}} {
			if o.on {
				parts = append(parts, o.text)
			}
		}
		return nil
	})
	if err != nil {
		return "", "", fmt.Errorf("sequence %s: %w", name, err)
	}
	return typ, strings.Join(parts, " "), nil
}

// sequenceType is the name of a sequence's type in pg_sequences: the text of a regtype is its name on PostgreSQL and its number
// on CockroachDB.
const sequenceType = `format_type(data_type::oid, NULL)`

func (s *session) sequenceDDL(ctx context.Context, ref db.ObjRef, qn string) (string, error) {
	var typ string
	var start, inc, lo, hi, cache int64
	var cycle, found bool
	err := s.query(ctx, `SELECT `+sequenceType+`, start_value, increment_by, min_value, max_value, cache_size, cycle
		FROM pg_sequences WHERE schemaname = $1 AND sequencename = $2`, []any{ref.Schema, ref.Name}, func(r pgx.Rows) error {
		found = true
		return r.Scan(&typ, &start, &inc, &lo, &hi, &cache, &cycle)
	})
	if err != nil || !found {
		return "", notFound("sequence definition of "+ref.Name, err)
	}
	cy := "NO CYCLE"
	if cycle {
		cy = "CYCLE"
	}
	return fmt.Sprintf("CREATE SEQUENCE %s AS %s INCREMENT BY %d MINVALUE %d MAXVALUE %d START WITH %d CACHE %d %s;", qn, typ, inc, lo, hi, start, cache, cy), nil
}

// ownCollation is the end of a type in a query: its collation, where that is not the one of the type typ.
func (s *session) ownCollation(coll, typ string) string {
	if s.crdb {
		return ""
	}
	return ` || coalesce((SELECT ' COLLATE ' || quote_ident(ln.nspname) || '.' || quote_ident(l.collname) FROM pg_collation l JOIN pg_namespace ln ON ln.oid = l.collnamespace JOIN pg_type b ON b.oid = ` + typ + ` WHERE l.oid = ` + coll + ` AND ` + coll + ` <> b.typcollation), '')`
}

func (s *session) typeDDL(ctx context.Context, ref db.ObjRef, qn string) (string, error) {
	kind, err := s.strings(ctx, `SELECT t.typtype::text FROM pg_type t JOIN pg_namespace n ON n.oid = t.typnamespace WHERE n.nspname = $1 AND t.typname = $2`, ref.Schema, ref.Name)
	if err != nil || len(kind) == 0 {
		return "", notFound("type definition of "+ref.Name, err)
	}
	switch kind[0] {
	case "e":
		labels, err := s.strings(ctx, `SELECT quote_literal(e.enumlabel) FROM pg_enum e JOIN pg_type t ON t.oid = e.enumtypid JOIN pg_namespace n ON n.oid = t.typnamespace
			WHERE n.nspname = $1 AND t.typname = $2 ORDER BY e.enumsortorder`, ref.Schema, ref.Name)
		return "CREATE TYPE " + qn + " AS ENUM (" + strings.Join(labels, ", ") + ");", err
	case "c":
		attrs, err := s.strings(ctx, `SELECT quote_ident(a.attname) || ' ' || format_type(a.atttypid, a.atttypmod)`+s.ownCollation("a.attcollation", "a.atttypid")+` FROM pg_attribute a JOIN pg_type t ON t.typrelid = a.attrelid
			JOIN pg_namespace n ON n.oid = t.typnamespace WHERE n.nspname = $1 AND t.typname = $2 AND a.attnum > 0 AND NOT a.attisdropped ORDER BY a.attnum`, ref.Schema, ref.Name)
		return "CREATE TYPE " + qn + " AS (" + strings.Join(attrs, ", ") + ");", err
	case "d":
		d, err := s.strings(ctx, `SELECT format_type(t.typbasetype, t.typtypmod)`+s.ownCollation("t.typcollation", "t.typbasetype")+` || CASE WHEN t.typnotnull THEN ' NOT NULL' ELSE '' END
				|| coalesce(' DEFAULT ' || coalesce(pg_get_expr(t.typdefaultbin, 0), t.typdefault), '') || coalesce((SELECT ' ' || string_agg(pg_get_constraintdef(c.oid), ' ' ORDER BY c.conname) FROM pg_constraint c WHERE c.contypid = t.oid), '')
			FROM pg_type t JOIN pg_namespace n ON n.oid = t.typnamespace WHERE n.nspname = $1 AND t.typname = $2`, ref.Schema, ref.Name)
		if err != nil || len(d) == 0 {
			return "", notFound("domain definition of "+ref.Name, err)
		}
		return "CREATE DOMAIN " + qn + " AS " + d[0] + ";", nil
	}
	return "", fmt.Errorf("no DDL for type %s", ref.Name)
}

func (s *session) Script(ctx context.Context, kind db.ScriptKind, ref db.ObjRef) (string, error) {
	ref = s.ref(ref)
	op := map[db.ScriptKind]db.AdminOp{db.ScriptDrop: db.OpDropObject, db.ScriptTruncate: db.OpTruncate}[kind]
	switch kind {
	case db.ScriptCreate:
		return s.DDL(ctx, ref)
	case db.ScriptDrop, db.ScriptTruncate:
		sts, err := s.PlanAdmin(op, ref, nil)
		if err != nil {
			return "", err
		}
		return sts[0].Text + ";", nil
	case db.ScriptSelectTop:
		return "SELECT * FROM " + db.PG.QualifiedName(ref) + " LIMIT 100;", nil
	}
	return "", fmt.Errorf("unknown script kind %q", kind)
}
