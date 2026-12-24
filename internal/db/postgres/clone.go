package postgres

import (
	"context"
	"fmt"
	"math"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"

	"manydb/internal/db"
)

// cloneTable is LIKE ... INCLUDING ALL, which leaves the clone drawing its numbers from the sequences of the source (on CockroachDB
// from those of an identity column too), plus a sequence of the clone's own, with the same options, for each of them. A sequence that
// does not belong to the source is shared on purpose, and the clone goes on calling it.
func (s *session) cloneTable(ref db.ObjRef, qn, newName string, withData bool) ([]db.Statement, error) {
	nq := qname(ref.Schema, newName)
	like := "CREATE TABLE " + nq + " (LIKE " + qn + " INCLUDING ALL)"
	if s.crdb { // created unlocked, so the defaults can be changed in the same transaction; locked after, like any new table
		like += " WITH (schema_locked = false)"
	}
	out := []db.Statement{stmt(like)}
	var set []db.Statement
	if s.p() != nil { // else a unit test
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		own, after, err := s.cloneSequences(ctx, ref, newName)
		if err != nil {
			return nil, err
		}
		out, set = append(out, own...), after
	}
	if withData {
		ins, err := s.copyRows(ref, qn, nq)
		if err != nil {
			return nil, err
		}
		out = append(append(out, stmt(ins)), set...)
	}
	if s.crdb {
		out = append(out, crdbLock(ref.Schema, newName, true))
	}
	return out, nil
}

// ownedSeq is a sequence that belongs to a column of a table: the one of an identity or a serial, or one given to it with OWNED BY.
type ownedSeq struct {
	name, col             string // name is quoted
	identity              string // ALWAYS, BY DEFAULT or ""
	start, inc, low, high int64
}

// cloneDefault is a column whose default may call a sequence.
type cloneDefault struct{ col, expr, typ string }

var (
	// the second form is that of a name looked up at every call
	nextvalCall = regexp.MustCompile(`(?i)\bnextval\((?:'((?:[^']|'')+)'::regclass|\('((?:[^']|'')+)'::text\)::regclass)\)`)
	intTop      = map[string]int64{"int2": math.MaxInt16, "int4": math.MaxInt32, "int8": math.MaxInt64}
)

// cloneSequences plans the sequences of the clone, and what moves them past the rows copied into it.
func (s *session) cloneSequences(ctx context.Context, ref db.ObjRef, newName string) (own, set []db.Statement, err error) {
	rel, nq := qname(ref.Schema, ref.Name), qname(ref.Schema, newName)
	if known, err := s.strings(ctx, `SELECT 'yes' FROM pg_class WHERE relname = 'pg_sequences'`); len(known) == 0 && (err == nil || !s.counts) {
		return nil, nil, nil // a relative without the catalog of PostgreSQL 10
	}
	seqs, err := s.ownedSeqs(ctx, rel)
	if err != nil || len(seqs) == 0 {
		return nil, nil, err
	}
	types := map[string]string{}
	var defs []cloneDefault
	if err := s.query(ctx, `SELECT a.attname::text, coalesce(pg_get_expr(d.adbin, d.adrelid), ''), t.typname::text FROM pg_attribute a JOIN pg_type t ON t.oid = a.atttypid
		LEFT JOIN pg_attrdef d ON d.adrelid = a.attrelid AND d.adnum = a.attnum AND a.attgenerated::text = ''
		WHERE a.attrelid = $1::regclass AND a.attnum > 0 AND NOT a.attisdropped ORDER BY a.attnum`, []any{rel}, func(r pgx.Rows) error {
		var c cloneDefault
		err := r.Scan(&c.col, &c.expr, &c.typ)
		types[c.col] = c.typ
		defs = append(defs, c)
		return err
	}); err != nil {
		return nil, nil, fmt.Errorf("defaults of %s: %w", ref.Name, err)
	}
	var options map[string]string // of the identity columns; PostgreSQL's LIKE copies them
	if s.crdb {
		if _, options, err = s.crdbTypes(ctx, ref); err != nil {
			return nil, nil, err
		}
	}
	taken, err := s.strings(ctx, `SELECT c.relname::text FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace WHERE n.nspname = $1 AND c.relname LIKE '%\_seq%'`, ref.Schema)
	if err != nil {
		return nil, nil, fmt.Errorf("names in %s: %w", ref.Schema, err)
	}
	add := func(to *[]db.Statement, sql string) { *to = append(*to, stmt(sql)) }
	column := func(c string) string { return "ALTER TABLE " + nq + " ALTER COLUMN " + ident(c) }
	made := map[string]string{}          // the clone's sequence for each one of the source
	users := map[string][]cloneDefault{} // and the columns that draw from it
	virtual := map[string]bool{}         // CockroachDB's kind without a value that could be set
	for _, q := range seqs {
		if q.identity == "" {
			continue
		}
		taken = append(taken, s.seqName(newName, q.col, taken)) // the server names it so
		if s.crdb {
			add(&own, column(q.col)+" DROP DEFAULT")
			add(&own, column(q.col)+" ADD GENERATED "+q.identity+" AS IDENTITY"+options[q.col])
		}
		if !strings.Contains(options[q.col], "VIRTUAL") {
			add(&set, q.pastRows("pg_get_serial_sequence("+lit(nq)+", "+lit(q.col)+")", nq, q.col, types[q.col]))
		}
	}
	for _, c := range defs {
		expr := c.expr
		for _, m := range nextvalCall.FindAllStringSubmatch(c.expr, -1) {
			name, err := s.calledSeq(ctx, m)
			if err != nil {
				return nil, nil, err
			}
			i := slices.IndexFunc(seqs, func(q ownedSeq) bool { return q.name == name && q.identity == "" })
			if i < 0 {
				continue
			}
			q := seqs[i]
			if made[q.name] == "" {
				opts, err := s.cloneSeqOptions(ctx, q.name)
				if err != nil {
					return nil, nil, err
				}
				short := s.seqName(newName, q.col, taken)
				taken = append(taken, short)
				made[q.name] = qname(ref.Schema, short)
				add(&own, strings.TrimSpace("CREATE SEQUENCE "+made[q.name]+" "+opts))
				virtual[q.name] = strings.HasSuffix(opts, "VIRTUAL")
			}
			expr = strings.ReplaceAll(expr, m[0], "nextval("+lit(made[q.name])+")")
			users[q.name] = append(users[q.name], cloneDefault{c.col, c.expr, c.typ})
		}
		if expr != c.expr {
			add(&own, column(c.col)+" SET DEFAULT "+expr)
		}
	}
	for _, q := range seqs {
		to, by := made[q.name], users[q.name]
		if to == "" {
			continue
		}
		add(&own, "ALTER SEQUENCE "+to+" OWNED BY "+nq+"."+ident(q.col))
		switch m := nextvalCall.FindString(by[0].expr); {
		case virtual[q.name]:
		case len(by) == 1 && m == by[0].expr && intTop[by[0].typ] > 0:
			add(&set, q.pastRows(lit(to), nq, by[0].col, by[0].typ))
		default: // the values do not tell the number
			add(&set, "SELECT setval("+lit(to)+", last_value, is_called) FROM "+q.name)
		}
	}
	return own, set, nil
}

// calledSeq is the name, as in ownedSeq, of the sequence that m calls, a match of nextvalCall; "" when there is none.
func (s *session) calledSeq(ctx context.Context, m []string) (string, error) {
	name, err := s.strings(ctx, `SELECT quote_ident(n.nspname) || '.' || quote_ident(c.relname) FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace WHERE c.oid = to_regclass($1)`, strings.ReplaceAll(m[1]+m[2], "''", "'"))
	if err != nil {
		return "", fmt.Errorf("sequence of %s: %w", m[0], err)
	}
	return strings.Join(name, ""), nil
}

// pastRows moves the sequence seq, an expression, to the last of its numbers among the rows of a clone. Rows that it can never reach
// do not count; without any other it stays at its start.
func (q ownedSeq) pastRows(seq, nq, col, typ string) string {
	c := ident(col)
	last, reach := "max", fmt.Sprintf("%s >= %d", c, q.start)
	switch top := intTop[typ]; {
	case q.inc < 0:
		if last, reach = "min", fmt.Sprintf("%s <= %d", c, q.start); q.low > -top-1 {
			reach += fmt.Sprintf(" AND %s >= %d", c, q.low)
		}
	case q.high < top:
		reach += fmt.Sprintf(" AND %s <= %d", c, q.high)
	}
	return fmt.Sprintf("SELECT setval(%s, %s(%s)) FROM %s WHERE %s HAVING count(*) > 0", seq, last, c, nq, reach)
}

// ownedSeqs lists the sequences that belong to the columns of a table. pg_get_serial_sequence would not do: on CockroachDB it also
// answers for a sequence that a default calls and the column does not own.
func (s *session) ownedSeqs(ctx context.Context, rel string) ([]ownedSeq, error) {
	var out []ownedSeq
	err := s.query(ctx, `SELECT quote_ident(n.nspname) || '.' || quote_ident(c.relname), a.attname::text, a.attidentity::text, d.deptype::text, q.start_value, q.increment_by, q.min_value, q.max_value
		FROM pg_depend d JOIN pg_class c ON c.oid = d.objid AND c.relkind = 'S' JOIN pg_namespace n ON n.oid = c.relnamespace JOIN pg_attribute a ON a.attrelid = d.refobjid AND a.attnum = d.refobjsubid
		JOIN pg_sequences q ON q.schemaname = n.nspname AND q.sequencename = c.relname
		WHERE d.classid = 'pg_class'::regclass AND d.refclassid = 'pg_class'::regclass AND d.refobjid = $1::regclass AND d.deptype IN ('a', 'i') ORDER BY a.attnum, d.deptype DESC, 1`, []any{rel}, func(r pgx.Rows) error {
		var q ownedSeq
		var kind, dep string
		err := r.Scan(&q.name, &q.col, &kind, &dep, &q.start, &q.inc, &q.low, &q.high)
		if dep == "i" || s.crdb && !slices.ContainsFunc(out, func(o ownedSeq) bool { return o.col == q.col }) { // no matter how CockroachDB ties them
			q.identity = map[string]string{"a": "ALWAYS", "d": "BY DEFAULT"}[kind]
		}
		out = append(out, q)
		return err
	})
	if err != nil {
		return nil, fmt.Errorf("sequences of %s: %w", rel, err)
	}
	return out, nil
}

// seqRef is the quoted name of the sequence that a nextval has as text, or that pg_get_serial_sequence gives.
func seqRef(text string) string {
	schema, name := db.ParseObject("postgres", strings.ReplaceAll(text, "''", "'"))
	return qname(schema, name)
}

// cloneSeqOptions is what follows the name in the CREATE SEQUENCE of a sequence.
func (s *session) cloneSeqOptions(ctx context.Context, name string) (string, error) {
	if s.crdb { // pg_sequences does not have all of them
		create, err := s.strings(ctx, "SELECT create_statement FROM [SHOW CREATE SEQUENCE "+name+"]")
		if err != nil || len(create) != 1 {
			return "", notFound("definition of "+name, err)
		}
		return strings.TrimSuffix(create[0][max(0, strings.LastIndex(create[0], " MINVALUE ")+1):], ";"), nil
	}
	typ, opts, err := s.sequenceOptions(ctx, name)
	if typ != "" && typ != "bigint" {
		opts = strings.TrimSpace("AS " + typ + " " + opts)
	}
	return opts, err
}

// seqName is the name the server would give the sequence of a serial column: cut to the 63 bytes of PostgreSQL's names, and with a
// number behind it when it is taken.
func (s *session) seqName(table, col string, taken []string) string {
	for n := 0; ; n++ {
		t, c, end := table, col, "_seq"
		if n > 0 {
			end += fmt.Sprint(n)
		}
		for !s.crdb && len(t)+len(c)+len(end)+1 > 63 {
			longer := &t
			if len(c) > len(t) {
				longer = &c
			}
			_, size := utf8.DecodeLastRuneInString(*longer)
			*longer = (*longer)[:len(*longer)-size]
		}
		if name := t + "_" + c + end; !slices.Contains(taken, name) {
			return name
		}
	}
}
