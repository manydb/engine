package postgres

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"manydb/internal/db"
)

// words are bare SQL keywords (attributes, privileges) that cannot be quoted, so only these are allowed.
var words = func() map[string]bool {
	m := map[string]bool{}
	for _, w := range strings.Fields(`SUPERUSER NOSUPERUSER CREATEDB NOCREATEDB CREATEROLE NOCREATEROLE INHERIT NOINHERIT
		LOGIN NOLOGIN REPLICATION NOREPLICATION BYPASSRLS NOBYPASSRLS
		SELECT INSERT UPDATE DELETE TRUNCATE REFERENCES TRIGGER USAGE CREATE CONNECT TEMPORARY EXECUTE ALL`) {
		m[w] = true
	}
	m["ALL PRIVILEGES"] = true
	return m
}()

// eLit is an E” string, which reads the same whether or not standard_conforming_strings is on.
func eLit(s string) string {
	return "E'" + strings.NewReplacer(`\`, `\\`, `'`, `''`).Replace(s) + "'"
}

func keywords(in []string, sep string) (string, error) {
	out := make([]string, 0, len(in))
	for _, w := range in {
		w = strings.ToUpper(strings.TrimSpace(w))
		if !words[w] {
			return "", fmt.Errorf("bad keyword %q", w)
		}
		out = append(out, w)
	}
	return strings.Join(out, sep), nil
}

// shortcut: sequence and schema privileges are not listed (tables, views and foreign tables only).
func (s *session) Users(ctx context.Context) ([]db.User, error) {
	var out []db.User
	idx := map[string]int{}
	err := s.query(ctx, `SELECT rolname::text, rolsuper, rolcreaterole, rolcreatedb, rolcanlogin, rolreplication, rolbypassrls, rolconnlimit
		FROM pg_roles WHERE rolname !~ '^pg_' ORDER BY 1`, nil, func(r pgx.Rows) error {
		var u db.User
		var f [6]bool
		var lim int32
		if err := r.Scan(&u.Name, &f[0], &f[1], &f[2], &f[3], &f[4], &f[5], &lim); err != nil {
			return err
		}
		if lim >= 0 {
			u.Limits = map[string]int{"CONNECTION_LIMIT": int(lim)}
		}
		for i, n := range []string{"SUPERUSER", "CREATEROLE", "CREATEDB", "LOGIN", "REPLICATION", "BYPASSRLS"} {
			if f[i] {
				u.Attrs = append(u.Attrs, n)
			}
		}
		idx[u.Name] = len(out)
		out = append(out, u)
		return nil
	})
	if err != nil {
		return nil, err
	}
	if s.crdb { // no aclexplode, and no column-level privileges to list
		err = s.crdbGrants(ctx, func(who, obj, privs string) {
			if i, ok := idx[who]; ok {
				out[i].Grants = append(out[i].Grants, db.Grant{Object: obj, Privs: strings.Split(privs, ",")})
			}
		})
		return out, err
	}
	// Read the ACLs straight from pg_class/pg_attribute: the information_schema views replan a correlated
	// NOT EXISTS per row and take ~10 s on a stock cluster. System schemas are left out.
	err = s.query(ctx, `SELECT r.rolname::text, n.nspname::text, c.relname::text, string_agg(DISTINCT a.privilege_type, ',' ORDER BY a.privilege_type)
		FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace
		CROSS JOIN LATERAL aclexplode(coalesce(c.relacl, acldefault('r', c.relowner))) a
		JOIN pg_roles r ON r.oid = a.grantee
		WHERE c.relkind IN ('r','v','f','p') AND n.nspname <> 'information_schema' AND n.nspname !~ '^pg_'
		GROUP BY 1, 2, 3 ORDER BY 1, 2, 3`, nil, func(r pgx.Rows) error {
		var who, schema, table, privs string
		if err := r.Scan(&who, &schema, &table, &privs); err != nil {
			return err
		}
		obj := db.ObjectText("postgres", schema, table)
		if i, ok := idx[who]; ok {
			out[i].Grants = append(out[i].Grants, db.Grant{Object: obj, Privs: strings.Split(privs, ",")})
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	// Column grants only: attacl holds just the explicit column-level ACL entries.
	err = s.query(ctx, `SELECT r.rolname::text, n.nspname::text, c.relname::text, a.privilege_type, array_agg(att.attname::text ORDER BY att.attname)
		FROM pg_attribute att JOIN pg_class c ON c.oid = att.attrelid JOIN pg_namespace n ON n.oid = c.relnamespace
		CROSS JOIN LATERAL aclexplode(att.attacl) a
		JOIN pg_roles r ON r.oid = a.grantee
		WHERE att.attacl IS NOT NULL AND att.attnum > 0 AND NOT att.attisdropped
			AND c.relkind IN ('r','v','f','p') AND n.nspname <> 'information_schema' AND n.nspname !~ '^pg_'
		GROUP BY 1, 2, 3, 4 ORDER BY 1, 2, 3, 4`, nil, func(r pgx.Rows) error {
		var who, schema, table, priv string
		var cols []string
		if err := r.Scan(&who, &schema, &table, &priv, &cols); err != nil {
			return err
		}
		obj := db.ObjectText("postgres", schema, table)
		if i, ok := idx[who]; ok {
			out[i].Grants = append(out[i].Grants, db.Grant{Object: obj, Privs: []string{priv}, Columns: cols})
		}
		return nil
	})
	return out, err
}

// revokeOn is how REVOKE spells the object types of pg_identify_object.
var revokeOn = map[string]string{"table": "TABLE", "view": "TABLE", "materialized view": "TABLE", "foreign table": "TABLE", "sequence": "SEQUENCE", "schema": "SCHEMA",
	"function": "FUNCTION", "aggregate": "FUNCTION", "procedure": "PROCEDURE", "type": "TYPE", "domain": "TYPE", "database": "DATABASE", "tablespace": "TABLESPACE",
	"language": "LANGUAGE", "foreign-data wrapper": "FOREIGN DATA WRAPPER", "server": "FOREIGN SERVER"}

// freeRole plans what has to go before a role can be dropped: its rights in this database. What cannot be taken back without
// a decision (objects it owns, default privileges, policies, anything in another database) is an error that names it.
func (s *session) freeRole(name string) ([]db.Statement, error) {
	if s.crdb || s.p() == nil {
		return nil, nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	var out []db.Statement
	var owned, other, elsewhere []string
	err := s.query(ctx, `SELECT DISTINCT d.deptype::text, coalesce(i.type, ''), coalesce(i.identity, ''), coalesce(e.datname::text, ''), CASE WHEN e.datname IS NOT NULL THEN count(*) OVER (PARTITION BY e.datname) ELSE 0 END
		FROM (SELECT * FROM pg_shdepend WHERE refclassid = 'pg_authid'::regclass AND refobjid = (SELECT oid FROM pg_roles WHERE rolname = $1)) d
		LEFT JOIN pg_database e ON e.oid = d.dbid AND e.datname <> current_database()
		LEFT JOIN LATERAL pg_identify_object(d.classid, d.objid, 0) i ON e.oid IS NULL
		ORDER BY 4, 2, 3, 1`, []any{name}, func(r pgx.Rows) error {
		var dep, typ, id, in string
		var n int64
		if err := r.Scan(&dep, &typ, &id, &in, &n); err != nil {
			return err
		}
		what := strings.TrimSpace(typ + " " + id)
		switch {
		case in != "":
			if e := fmt.Sprintf("%s (%d)", in, n); !slices.Contains(elsewhere, e) {
				elsewhere = append(elsewhere, e)
			}
		case dep == "o":
			owned = append(owned, what)
		case dep == "a" && revokeOn[typ] != "":
			out = append(out, stmt("REVOKE ALL PRIVILEGES ON "+revokeOn[typ]+" "+id+" FROM "+ident(name)))
		default:
			other = append(other, what)
		}
		return nil
	})
	if err != nil {
		if ctx.Err() != nil {
			return nil, fmt.Errorf("what %s has: %w", name, err)
		}
		return nil, nil // a relative without that catalog: its server says what is in the way
	}
	var why []string
	add := func(text string, names []string) {
		if n := len(names); n > 10 {
			names = append(slices.Clone(names[:10]), fmt.Sprintf("%d more", n-10))
		}
		if len(names) > 0 {
			why = append(why, text+": "+strings.Join(names, ", "))
		}
	}
	role := ident(name)
	add("it owns (REASSIGN OWNED BY "+role+" TO another role hands them over)", owned)
	add("it is named in (DROP OWNED BY "+role+" takes it out, and drops everything the role owns)", other)
	add("it has rights or objects in other databases (use Revoke, REASSIGN OWNED or DROP OWNED there)", elsewhere)
	if len(why) > 0 {
		return nil, fmt.Errorf("role %s cannot be dropped yet: %s", role, strings.Join(why, "; "))
	}
	return out, nil
}

func (s *session) PlanUser(c db.UserChange) ([]db.Statement, error) {
	q := db.PG.Quote
	if c.User.Name == "" {
		return nil, fmt.Errorf("user needs a name")
	}
	role := q(c.User.Name)
	// build renders the statement with the password literal swapped, so Display never shows it.
	one := func(f func(pw string) string) []db.Statement {
		return []db.Statement{{Text: f(eLit(c.Password)), Display: f("'********'")}}
	}
	switch c.Kind {
	case "create", "attrs":
		attrs, err := keywords(c.User.Attrs, " ")
		if err != nil {
			return nil, err
		}
		verb := "CREATE ROLE "
		if c.Kind == "attrs" {
			verb = "ALTER ROLE "
		}
		return one(func(pw string) string {
			t := verb + role
			if attrs != "" {
				t += " WITH " + attrs
			}
			if c.Kind == "create" && c.Password != "" {
				t += " PASSWORD " + pw
			}
			return t
		}), nil
	case "limits":
		n, ok := c.User.Limits["CONNECTION_LIMIT"]
		if !ok || n < -1 {
			return nil, fmt.Errorf("limits needs CONNECTION_LIMIT (-1 for none)")
		}
		return []db.Statement{{Text: fmt.Sprintf("ALTER ROLE %s CONNECTION LIMIT %d", role, n)}}, nil
	case "drop":
		out, err := s.freeRole(c.User.Name)
		if err != nil {
			return nil, err
		}
		return append(out, db.Statement{Text: "DROP ROLE " + role}), nil
	case "password":
		if c.Password == "" {
			return nil, fmt.Errorf("password required")
		}
		return one(func(pw string) string { return "ALTER ROLE " + role + " PASSWORD " + pw }), nil
	case "grant", "revoke":
		privs, err := keywords(c.Grant.Privs, ", ")
		if err != nil || privs == "" {
			return nil, fmt.Errorf("grant needs privileges")
		}
		schema, table := db.ParseObject("postgres", c.Grant.Object)
		if schema == "" {
			schema = "public"
		}
		obj := q(schema) + "." + q(table)
		if len(c.Grant.Columns) > 0 { // GRANT SELECT (a, b), UPDATE (a, b) ON ...
			cols := "(" + quoteList(c.Grant.Columns) + ")"
			privs = strings.ReplaceAll(privs, ", ", " "+cols+", ") + " " + cols
		}
		if c.Kind == "grant" {
			return []db.Statement{{Text: fmt.Sprintf("GRANT %s ON TABLE %s TO %s", privs, obj, role)}}, nil
		}
		return []db.Statement{{Text: fmt.Sprintf("REVOKE %s ON TABLE %s FROM %s", privs, obj, role)}}, nil
	}
	return nil, fmt.Errorf("unknown user change %q", c.Kind)
}

var _ db.UserAdmin = (*session)(nil)
