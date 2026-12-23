package postgres

import (
	"context"
	"errors"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"manydb/internal/config"
	"manydb/internal/db"
)

// definitionsFor is how long a definition is believed: this session's own DDL drops it at once, someone else's is not seen.
const definitionsFor = 30 * time.Second

const maxDefinitions = 20000 // names remembered

type definitions struct {
	at   time.Time
	defs []*db.Definition
}

// firstUserOID: every object below it came with the server.
const firstUserOID = "16384"

const (
	relationsSQL = `SELECT 'c' || c.oid::text, 'r', c.relname::text, 'view ' || n.nspname::text || '.' || c.relname::text, '', /*text*/pg_catalog.pg_get_viewdef(c.oid)/*text*/
	FROM pg_catalog.pg_class c JOIN pg_catalog.pg_namespace n ON n.oid = c.relnamespace
	WHERE c.relkind = 'v' AND c.oid >= ` + firstUserOID + ` AND c.relname = ANY ($1::text[]::name[])`
	// pg_get_functiondef has the body, the defaults of the parameters and the settings, but does not take an aggregate
	functionsSQL = `SELECT 'p' || p.oid::text, 'f', p.proname::text, 'function ' || n.nspname::text || '.' || p.proname::text, l.lanname::text, /*text*/CASE
		WHEN a.aggfnoid IS NOT NULL THEN a.aggtransfn::pg_catalog.regproc::text || '() ' || a.aggfinalfn::pg_catalog.regproc::text || '() ' || coalesce((
			SELECT string_agg(d.refobjid::pg_catalog.regproc::text || '()', ' ') FROM pg_catalog.pg_depend d
			WHERE d.classid = 'pg_catalog.pg_proc'::regclass AND d.objid = p.oid AND d.refclassid = 'pg_catalog.pg_proc'::regclass), '')
		WHEN l.lanname IN ('c', 'internal') THEN p.prosrc || '()'
		ELSE pg_catalog.pg_get_functiondef(p.oid) END/*text*/
	FROM pg_catalog.pg_proc p JOIN pg_catalog.pg_namespace n ON n.oid = p.pronamespace JOIN pg_catalog.pg_language l ON l.oid = p.prolang
	LEFT JOIN pg_catalog.pg_aggregate a ON a.aggfnoid = p.oid
	WHERE p.oid >= ` + firstUserOID + ` AND p.proname = ANY ($2::text[]::name[])`
	operatorsSQL = `SELECT 'o' || o.oid::text, 'o', o.oprname::text, 'operator ' || n.nspname::text || '.' || o.oprname::text, 'operator', /*text*/o.oprcode::pg_catalog.regproc::text || '()'/*text*/
	FROM pg_catalog.pg_operator o JOIN pg_catalog.pg_namespace n ON n.oid = o.oprnamespace
	WHERE o.oid >= ` + firstUserOID + ` AND o.oprname = ANY ($3::text[]::name[])`
	definitionsSQL = relationsSQL + " UNION ALL " + functionsSQL + " UNION ALL " + operatorsSQL
)

// namesOnlySQL is definitionsSQL without the texts: it says which of the names are objects when one text fails.
var namesOnlySQL = func() string {
	parts := strings.Split(definitionsSQL, "/*text*/")
	for i := 1; i < len(parts); i += 2 {
		parts[i] = "NULL::text"
	}
	return strings.Join(parts, "")
}()

// Definitions reads what views, functions and operators run (see db.DefinitionReader). It asks on a connection of the
// pool, never on a pinned one, whose transaction may have failed or see an old snapshot of the catalog.
func (s *session) Definitions(ctx context.Context, names db.Names) ([]*db.Definition, bool, error) {
	if !s.reads {
		return nil, false, nil
	}
	s.colMu.Lock()
	gen, now := s.defGen, time.Now()
	var out []*db.Definition
	missing := func(kind string, l []string) []string {
		return slices.DeleteFunc(slices.Clone(l), func(n string) bool {
			d, ok := s.defs[kind+n]
			if ok = ok && now.Sub(d.at) < definitionsFor; ok {
				out = append(out, d.defs...)
			}
			return ok
		})
	}
	ask := db.Names{Relations: missing("r", names.Relations), Functions: missing("f", names.Functions), Operators: missing("o", names.Operators)}
	s.colMu.Unlock()
	if len(ask.Relations)+len(ask.Functions)+len(ask.Operators) == 0 {
		return out, true, nil
	}
	got, by, err := s.readDefinitions(ctx, definitionsSQL, ask, "")
	if err != nil {
		var pe *pgconn.PgError
		if ctx.Err() != nil || !errors.As(err, &pe) {
			return nil, true, err
		}
		got, _, nerr := s.readDefinitions(ctx, namesOnlySQL, ask, err.Error())
		if nerr != nil {
			return nil, true, err
		}
		return append(out, got...), true, nil // not remembered
	}
	s.colMu.Lock()
	if s.defGen == gen { // no DDL meanwhile
		if s.defs == nil || len(s.defs) > maxDefinitions {
			s.defs = map[string]definitions{}
		}
		for kind, l := range map[string][]string{"r": ask.Relations, "f": ask.Functions, "o": ask.Operators} {
			for _, n := range l {
				s.defs[kind+n] = definitions{now, by[kind+cutName(n)]}
			}
		}
	}
	s.colMu.Unlock()
	return append(out, got...), true, nil
}

// cutName is n as the server stores it: at most 63 bytes, whole characters.
func cutName(n string) string {
	if len(n) <= 63 {
		return n
	}
	return strings.ToValidUTF8(n[:63], "")
}

func (s *session) readDefinitions(ctx context.Context, sql string, names db.Names, failed string) (defs []*db.Definition, by map[string][]*db.Definition, err error) {
	by = map[string][]*db.Definition{}
	lexer := s.Caps().Lexer()
	list := func(l []string) []string { return append([]string{}, l...) } // nil would be NULL
	err = s.query(ctx, sql, []any{list(names.Relations), list(names.Functions), list(names.Operators)}, func(r pgx.Rows) error {
		var id, kind, name, object, lang string
		var text *string
		if err := r.Scan(&id, &kind, &name, &object, &lang, &text); err != nil {
			return err
		}
		d := &db.Definition{ID: id, Object: object, Unreadable: failed}
		if text != nil {
			how := db.LangOther
			switch lang {
			case "", "c", "internal", "operator":
				how = db.LangQuery
			case "sql", "plpgsql":
				how = db.LangSQL
			}
			d = db.NewDefinition(lexer, id, object, *text, how)
		} else if failed == "" {
			d.Unreadable = "the server gives no text for it"
		}
		defs = append(defs, d)
		by[kind+name] = append(by[kind+name], d)
		return nil
	})
	return defs, by, err
}

// forgetDefinitions drops what Definitions remembers when stmt may have changed it.
func (s *session) forgetDefinitions(stmt string) {
	// the end of a read-only transaction (mcp.ReadOnlyTx) is no change, nor is any ROLLBACK: Definitions sees only what is committed
	if stmt != "ROLLBACK" && db.ChangesObjects("postgres", stmt) {
		s.forgetAllDefinitions()
	}
}

func (s *session) forgetAllDefinitions() {
	s.colMu.Lock()
	s.defs = nil
	s.defGen++
	s.colMu.Unlock()
}

// readsDefinitions are the servers whose catalog definitionsSQL is written for.
func readsDefinitions(driver string) bool {
	return driver == config.Postgres || driver == config.Greenplum
}
