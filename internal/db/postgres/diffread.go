package postgres

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"manydb/internal/db"
)

// What a schema diff reads besides columns, indexes, foreign keys and partitions.

// Checks reads the CHECK constraints that are the table's own: those of a table it is a partition of or inherits from follow it.
func (s *session) Checks(ctx context.Context, ref db.ObjRef) ([]db.Check, error) {
	if !s.counts { // Redshift has none, the other relatives are not tried
		return nil, nil
	}
	ref = s.ref(ref)
	own := " AND k.coninhcount = 0"
	if s.crdb { // the second comes with its hash-sharded index
		own = " AND k.conname NOT LIKE 'check_crdb_internal_%'"
	}
	var out []db.Check
	err := s.query(ctx, `SELECT k.conname::text, pg_get_constraintdef(k.oid) FROM pg_constraint k JOIN pg_class c ON c.oid = k.conrelid JOIN pg_namespace n ON n.oid = c.relnamespace
		WHERE k.contype = 'c' AND n.nspname = $1 AND c.relname = $2`+own+` ORDER BY k.conname`, []any{ref.Schema, ref.Name}, func(r pgx.Rows) error {
		var c db.Check
		err := r.Scan(&c.Name, &c.Def)
		out = append(out, c)
		return err
	})
	if err != nil {
		return nil, fmt.Errorf("CHECK constraints of %s: %w", ref.Name, err)
	}
	return out, nil
}

// Qualified implements db.Qualifier.
func (s *session) Qualified(ctx context.Context, f func(db.Session) error) error {
	if !s.counts { // a relative lacks parts of the catalog, and a refused query would end the transaction
		return f(s)
	}
	return s.fullNames(ctx, func(s *session) error { return f(s) })
}

const notExtension = ` AND NOT EXISTS (SELECT 1 FROM pg_depend x WHERE x.classid = %[1]s.tableoid AND x.objid = %[1]s.oid AND x.deptype = 'e')`

// restQueries answer table, name and definition of each object, see db.SchemaObject. A function that came with a range type is none.
var restQueries = []struct{ kind, sql, crdb string }{
	{"views", `SELECT '', c.relname::text, pg_get_viewdef(c.oid) || coalesce(' WITH ' || array_to_string(c.reloptions, ', '), '') FROM pg_class c WHERE c.relkind = 'v' AND c.relnamespace = $1::regnamespace` + fmt.Sprintf(notExtension, "c"),
		`SELECT '', c.relname::text, pg_get_viewdef(c.oid) FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace WHERE c.relkind = 'v' AND n.nspname = $1`},
	{"materialized views", `SELECT '', c.relname::text, pg_get_viewdef(c.oid) || coalesce((SELECT string_agg(pg_get_indexdef(i.indexrelid), '; ' ORDER BY i.indexrelid::regclass::text) FROM pg_index i WHERE i.indrelid = c.oid), '') FROM pg_class c WHERE c.relkind = 'm' AND c.relnamespace = $1::regnamespace` + fmt.Sprintf(notExtension, "c"),
		`SELECT '', c.relname::text, pg_get_viewdef(c.oid) FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace WHERE c.relkind = 'm' AND n.nspname = $1`},
	{"functions and procedures", `SELECT '', p.proname || '(' || pg_get_function_identity_arguments(p.oid) || ')', CASE WHEN p.prokind = 'a' THEN 'aggregate ' || (SELECT a.aggtransfn::regproc::text || ' ' || a.aggfinalfn::regproc::text || ' ' || coalesce(a.agginitval, '') FROM pg_aggregate a WHERE a.aggfnoid = p.oid) ELSE pg_get_functiondef(p.oid) END
			FROM pg_proc p WHERE p.pronamespace = $1::regnamespace AND NOT EXISTS (SELECT 1 FROM pg_depend x WHERE x.classid = 'pg_proc'::regclass AND x.objid = p.oid AND x.refclassid = 'pg_type'::regclass AND x.deptype = 'i')` + fmt.Sprintf(notExtension, "p"),
		`SELECT '', p.proname || '(' || pg_get_function_identity_arguments(p.oid) || ')', pg_get_functiondef(p.oid) FROM pg_proc p JOIN pg_namespace n ON n.oid = p.pronamespace WHERE n.nspname = $1`},
	{"triggers", `SELECT c.relname::text, t.tgname::text, pg_get_triggerdef(t.oid) || CASE t.tgenabled WHEN 'O' THEN '' ELSE ' ' || t.tgenabled::text END FROM pg_trigger t JOIN pg_class c ON c.oid = t.tgrelid
			WHERE NOT t.tgisinternal AND c.relnamespace = $1::regnamespace AND coalesce(to_jsonb(t)->>'tgparentid', '0') = '0'`,
		`SELECT c.relname::text, t.tgname::text, pg_get_triggerdef(t.oid) FROM pg_trigger t JOIN pg_class c ON c.oid = t.tgrelid JOIN pg_namespace n ON n.oid = c.relnamespace WHERE NOT t.tgisinternal AND n.nspname = $1`},
	{"rules", `SELECT tablename::text, rulename::text, definition FROM pg_rules WHERE schemaname = $1 AND rulename <> '_RETURN'`, ""},
	{"collations", `SELECT '', l.collname::text, concat_ws(' ', to_jsonb(l)->>'collprovider', to_jsonb(l)->>'collcollate', to_jsonb(l)->>'collctype', coalesce(to_jsonb(l)->>'colliculocale', to_jsonb(l)->>'colllocale'), to_jsonb(l)->>'collisdeterministic') FROM pg_collation l WHERE l.collnamespace = $1::regnamespace` + fmt.Sprintf(notExtension, "l"), ""},
	{"sequences", `SELECT '', c.relname::text, 'CREATE SEQUENCE ' || c.oid::regclass || ' AS ' || format_type(q.seqtypid, NULL) || ' INCREMENT BY ' || q.seqincrement || ' MINVALUE ' || q.seqmin || ' MAXVALUE ' || q.seqmax || ' START WITH ' || q.seqstart || ' CACHE ' || q.seqcache || CASE WHEN q.seqcycle THEN ' CYCLE' ELSE '' END
			FROM pg_sequence q JOIN pg_class c ON c.oid = q.seqrelid WHERE c.relnamespace = $1::regnamespace AND NOT EXISTS (SELECT 1 FROM pg_depend d WHERE d.classid = 'pg_class'::regclass AND d.objid = c.oid AND d.deptype IN ('a', 'i', 'e'))`,
		`SELECT '', c.relname::text, 'CREATE SEQUENCE ' || quote_ident(n.nspname) || '.' || quote_ident(c.relname) || ' INCREMENT BY ' || q.seqincrement || ' MINVALUE ' || q.seqmin || ' MAXVALUE ' || q.seqmax || ' START WITH ' || q.seqstart || ' CACHE ' || ` + crdbCache + ` FROM pg_sequence q JOIN pg_class c ON c.oid = q.seqrelid JOIN pg_namespace n ON n.oid = c.relnamespace WHERE n.nspname = $1
			AND NOT EXISTS (SELECT 1 FROM pg_depend d WHERE d.classid = 'pg_class'::regclass AND d.objid = c.oid AND d.deptype IN ('a', 'i'))`},
}

// crdbCache stands for the cache of sequence q on CockroachDB, where pg_sequence says 1 for each: readCaches puts it in.
const crdbCache = `'OF ' || q.seqrelid::int8::text`

var (
	cacheOfRe   = regexp.MustCompile(`CACHE OF (\d+)$`)
	cacheKindRe = regexp.MustCompile(`(?:PER (?:NODE|SESSION) )?CACHE \d+$`)
)

// readCaches writes the cache behind each of defs that ends in a crdbCache as the server does, PER NODE or PER SESSION. Only SHOW CREATE
// has that, and refuses it, which would end the transaction, to a user without a privilege on the sequence: then the number stands alone.
func (s *session) readCaches(ctx context.Context, defs []string) error {
	at, oids := map[int64]int{}, []int64{}
	for i, def := range defs {
		if m := cacheOfRe.FindStringSubmatch(def); m != nil {
			oid, _ := strconv.ParseInt(m[1], 10, 64)
			at[oid], oids = i, append(oids, oid)
		}
	}
	if len(oids) == 0 {
		return nil
	}
	show := map[int]string{}
	put := func(i int, cache string) { defs[i] = cacheOfRe.ReplaceAllString(defs[i], cache) }
	err := s.query(ctx, `SELECT c.oid::int8, quote_ident(n.nspname) || '.' || quote_ident(c.relname), q.cache_size::int8, has_sequence_privilege(c.oid, 'USAGE, SELECT, UPDATE')
		FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace JOIN pg_sequences q ON q.schemaname = n.nspname AND q.sequencename = c.relname WHERE c.oid::int8 = ANY ($1)`, []any{oids}, func(r pgx.Rows) error {
		var oid, size int64
		var name string
		var may bool
		err := r.Scan(&oid, &name, &size, &may)
		if put(at[oid], fmt.Sprint("CACHE ", size)); may && size > 1 {
			show[at[oid]] = name
		}
		return err
	})
	for i, name := range show {
		var opts string
		if err == nil {
			opts, err = s.cloneSeqOptions(ctx, name)
		}
		if kind := cacheKindRe.FindString(opts); kind != "" {
			defs[i] = cacheKindRe.ReplaceAllString(defs[i], kind)
		}
	}
	return err
}

// OwnSequences implements db.SequenceOwner.
func (s *session) OwnSequences(ctx context.Context, ref db.ObjRef) (out []db.OwnSequence, err error) {
	if !s.counts {
		return nil, nil
	}
	ref = s.ref(ref)
	as := `'AS ' || format_type(q.seqtypid, NULL) || ' ' || `
	if s.crdb { // as in restQueries
		as = ""
	}
	cache := "q.seqcache"
	if s.crdb {
		cache = crdbCache
	}
	err = s.query(ctx, `SELECT a.attname::text, c.relname::text, `+as+`'INCREMENT BY ' || q.seqincrement || ' MINVALUE ' || q.seqmin || ' MAXVALUE ' || q.seqmax || ' START WITH ' || q.seqstart || ' CACHE ' || `+cache+` || CASE WHEN q.seqcycle THEN ' CYCLE' ELSE '' END, d.deptype = 'i' OR a.attidentity <> ''
		FROM pg_depend d JOIN pg_class c ON c.oid = d.objid JOIN pg_sequence q ON q.seqrelid = c.oid JOIN pg_class t ON t.oid = d.refobjid AND t.relnamespace = c.relnamespace JOIN pg_namespace n ON n.oid = t.relnamespace
		JOIN pg_attribute a ON a.attrelid = t.oid AND a.attnum = d.refobjsubid
		WHERE d.classid = 'pg_class'::regclass AND d.refclassid = 'pg_class'::regclass AND d.refobjsubid > 0 AND d.deptype IN ('a', 'i') AND n.nspname = $1 AND t.relname = $2 ORDER BY a.attnum, c.relname`, []any{ref.Schema, ref.Name}, func(r pgx.Rows) error {
		var q db.OwnSequence
		err := r.Scan(&q.Column, &q.Name, &q.Options, &q.Identity)
		out = append(out, q)
		return err
	})
	if err == nil && s.crdb {
		opts := make([]string, len(out))
		for i, q := range out {
			opts[i] = q.Options
		}
		err = s.readCaches(ctx, opts)
		for i := range out {
			out[i].Options = opts[i]
		}
	}
	if err != nil {
		return nil, fmt.Errorf("sequences of %s: %w", ref.Name, err)
	}
	return out, nil
}

// neverRead are the objects that no query above asks for.
var neverRead = []string{"owners and grants", "comments on anything but tables and columns", "operators, casts and text search objects", "publications and tablespaces"}

// SchemaRest implements db.SchemaRester. A kind that the server cannot answer is named, not left out.
func (s *session) SchemaRest(ctx context.Context, schema string) (*db.SchemaRest, error) {
	if !s.counts {
		return nil, nil
	}
	out := &db.SchemaRest{NotCompared: append([]string(nil), neverRead...), CacheKinds: s.crdb}
	if s.crdb {
		out.NotCompared = append(out.NotCompared, "ON UPDATE of columns", "column families, localities and zones", "extended statistics", "the settings of tables but the comment and the identity, against a PostgreSQL schema")
	}
	arg := ident(schema) // for ::regnamespace; the queries that compare a name get the name
	for _, q := range restQueries {
		text := q.sql
		if s.crdb {
			text = q.crdb
		}
		var got []db.SchemaObject
		err := errNoCatalog
		if text != "" {
			a := schema
			if strings.Contains(text, "$1::regnamespace") {
				a = arg
			}
			err = s.fullNames(ctx, func(s *session) error {
				got = nil
				err := s.query(ctx, text+" ORDER BY 1, 2", []any{a}, func(r pgx.Rows) error {
					o := db.SchemaObject{Kind: q.kind, Setting: strings.HasSuffix(q.kind, " settings")}
					var def *string
					err := r.Scan(&o.Table, &o.Name, &def)
					if def != nil {
						o.Def = *def
					}
					got = append(got, o)
					return err
				})
				if err == nil && s.crdb && q.kind == "sequences" {
					defs := make([]string, len(got))
					for i, o := range got {
						defs[i] = o.Def
					}
					err = s.readCaches(ctx, defs)
					for i := range got {
						got[i].Def = defs[i]
					}
				}
				return err
			})
		}
		if noCatalog(err) {
			out.NotCompared = append(out.NotCompared, q.kind)
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("%s of schema %s: %w", q.kind, schema, err)
		}
		out.Objects = append(out.Objects, got...)
	}
	err := s.fullNames(ctx, func(s *session) error { return s.readTypes(ctx, schema, out) })
	return out, err
}

var errNoCatalog = errors.New("not asked")

// noCatalog: the server does not have what the query asks for, or does not show it to this user.
func noCatalog(err error) bool {
	pe := (*pgconn.PgError)(nil)
	return err == errNoCatalog || errors.As(err, &pe) && (strings.HasPrefix(pe.Code, "42") || pe.Code == "0A000")
}

func (s *session) readTypes(ctx context.Context, schema string, out *db.SchemaRest) error {
	usedBy := `coalesce((SELECT pg_describe_object(d.classid, d.objid, d.objsubid) FROM pg_depend d LEFT JOIN pg_class c ON d.classid = 'pg_class'::regclass AND c.oid = d.objid
		WHERE d.refclassid = 'pg_type'::regclass AND d.refobjid IN (t.oid, t.typarray) AND d.deptype = 'n' AND (d.classid IN ('pg_proc'::regclass, 'pg_rewrite'::regclass, 'pg_type'::regclass) OR c.relkind IN ('v', 'm', 'c') OR c.relnamespace <> t.typnamespace) LIMIT 1), '')`
	if s.crdb {
		usedBy = `''`
	}
	type named struct{ name, kind string }
	var others []named
	out.Enums = nil
	err := s.query(ctx, `SELECT t.typname::text, t.typtype::text, ARRAY(SELECT e.enumlabel::text FROM pg_enum e WHERE e.enumtypid = t.oid ORDER BY e.enumsortorder), CASE WHEN t.typtype = 'e' THEN `+usedBy+` ELSE '' END
		FROM pg_type t JOIN pg_namespace n ON n.oid = t.typnamespace
		WHERE n.nspname = $1 AND (t.typtype IN ('e', 'd', 'r') OR (t.typtype = 'c' AND EXISTS (SELECT 1 FROM pg_class c WHERE c.oid = t.typrelid AND c.relkind = 'c')))
			AND NOT EXISTS (SELECT 1 FROM pg_depend x WHERE x.classid = 'pg_type'::regclass AND x.objid = t.oid AND x.deptype = 'e') ORDER BY 1`, []any{schema}, func(r pgx.Rows) error {
		var e db.Enum
		var kind string
		if err := r.Scan(&e.Name, &kind, &e.Values, &e.UsedBy); err != nil {
			return err
		}
		if kind == "e" {
			out.Enums = append(out.Enums, e)
		} else {
			others = append(others, named{e.Name, kind})
		}
		return nil
	})
	if err != nil {
		return fmt.Errorf("types of schema %s: %w", schema, err)
	}
	for _, t := range others {
		def := ""
		if t.kind == "r" {
			var d []string
			if d, err = s.strings(ctx, `SELECT 'AS RANGE (SUBTYPE = ' || format_type(r.rngsubtype, NULL) || CASE WHEN o.opcdefault THEN '' ELSE ', SUBTYPE_OPCLASS = ' || (SELECT quote_ident(x.nspname) FROM pg_namespace x WHERE x.oid = o.opcnamespace) || '.' || quote_ident(o.opcname) END
				|| CASE WHEN r.rngcollation = b.typcollation THEN '' ELSE ', COLLATION = ' || r.rngcollation::regcollation END || CASE WHEN r.rngcanonical = 0 THEN '' ELSE ', CANONICAL = ' || r.rngcanonical::regproc END || CASE WHEN r.rngsubdiff = 0 THEN '' ELSE ', SUBTYPE_DIFF = ' || r.rngsubdiff::regproc END
				|| coalesce(', MULTIRANGE_TYPE_NAME = ' || (SELECT quote_ident(n.nspname) || '.' || quote_ident(m.typname) FROM pg_type m WHERE m.oid = (to_jsonb(r)->>'rngmultitypid')::oid), '') || ')'
				FROM pg_range r JOIN pg_type t ON t.oid = r.rngtypid JOIN pg_type b ON b.oid = r.rngsubtype JOIN pg_opclass o ON o.oid = r.rngsubopc JOIN pg_namespace n ON n.oid = t.typnamespace WHERE n.nspname = $1 AND t.typname = $2`, schema, t.name); len(d) > 0 {
				def = "CREATE TYPE " + qname(schema, t.name) + " " + d[0]
			}
		} else {
			def, err = s.typeDDL(ctx, db.ObjRef{Schema: schema, Name: t.name}, qname(schema, t.name))
			def = strings.TrimSuffix(def, ";")
			if err == nil && t.kind == "d" {
				err = s.readDomain(ctx, schema, t.name, out)
			}
		}
		if err != nil {
			return err
		}
		out.Objects = append(out.Objects, db.SchemaObject{Kind: "types and domains", Name: t.name, Def: def})
	}
	return nil
}

func (s *session) readDomain(ctx context.Context, schema, name string, out *db.SchemaRest) error {
	var d db.Domain
	const from = ` FROM pg_type t JOIN pg_namespace n ON n.oid = t.typnamespace`
	err := s.query(ctx, `SELECT format_type(t.typbasetype, t.typtypmod)`+s.ownCollation("t.typcollation", "t.typbasetype")+`, coalesce(pg_get_expr(t.typdefaultbin, 0), t.typdefault, ''), t.typnotnull,
			EXISTS (SELECT 1 FROM pg_attribute a JOIN pg_class c ON c.oid = a.attrelid WHERE NOT a.attisdropped AND (a.atttypid = t.typarray OR a.atttypid = t.oid AND c.relkind = 'c')) OR EXISTS (SELECT 1 FROM pg_range r WHERE r.rngsubtype = t.oid)`+from+`
			WHERE n.nspname = $1 AND t.typname = $2`, []any{schema, name}, func(r pgx.Rows) error {
		return r.Scan(&d.Base, &d.Default, &d.NotNull, &d.Inside)
	})
	if err == nil {
		err = s.query(ctx, `SELECT k.conname::text, pg_get_constraintdef(k.oid)`+from+` JOIN pg_constraint k ON k.contypid = t.oid AND k.contype = 'c' WHERE n.nspname = $1 AND t.typname = $2 ORDER BY 1`, []any{schema, name}, func(r pgx.Rows) error {
			var c db.Check
			err := r.Scan(&c.Name, &c.Def)
			d.Checks = append(d.Checks, c)
			return err
		})
	}
	if err != nil {
		return fmt.Errorf("domain %s: %w", name, err)
	}
	if out.Domains == nil {
		out.Domains = map[string]db.Domain{}
	}
	out.Domains[name] = d
	return nil
}
