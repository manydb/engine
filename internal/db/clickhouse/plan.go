package clickhouse

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	ch "github.com/ClickHouse/clickhouse-go/v2"

	"manydb/internal/db"
)

func (s *session) PlanAdmin(op db.AdminOp, ref db.ObjRef, opts map[string]string) ([]db.Statement, error) {
	name := dialect.QualifiedName(ref)
	newName := func() (string, error) {
		n := opts["new_name"]
		if n == "" {
			return "", errors.New("new_name is required")
		}
		return dialect.Quote(n), nil
	}
	var texts []string
	switch op {
	case db.OpDropObject:
		texts = []string{"DROP " + s.kindWord(ref) + " " + name}
	case db.OpTruncate:
		texts = []string{"TRUNCATE TABLE " + name}
	case db.OpClone:
		n, err := newName()
		if err != nil {
			return nil, err
		}
		texts = []string{"CREATE TABLE " + n + " AS " + name}
		if opts["with_data"] == "true" {
			texts = append(texts, "INSERT INTO "+n+" SELECT * FROM "+name)
		}
	case db.OpRenameObject:
		n, err := newName()
		if err != nil {
			return nil, err
		}
		word := "TABLE" // views too
		if s.kindWord(ref) == "DICTIONARY" {
			word = "DICTIONARY"
		}
		texts = []string{"RENAME " + word + " " + name + " TO " + n}
	case db.OpCreateDatabase:
		texts = []string{"CREATE DATABASE " + dialect.Quote(ref.Name)}
	case db.OpDropDatabase:
		texts = []string{"DROP DATABASE " + dialect.Quote(ref.Name)}
	case db.OpRenameDatabase: // only Atomic databases support this; the server says so otherwise
		n, err := newName()
		if err != nil {
			return nil, err
		}
		texts = []string{"RENAME DATABASE " + dialect.Quote(ref.Name) + " TO " + n}
	case db.OpCreateSchema, db.OpDropSchema:
		return nil, fmt.Errorf("clickhouse has no schemas: a schema is a database, use create / drop database")
	default:
		return nil, fmt.Errorf("clickhouse does not support %q", op)
	}
	return stmts(texts...), nil
}

// kindWord is dropWord for an object on the server: a dictionary is listed among the tables, but is dropped and renamed
// as a dictionary only.
func (s *session) kindWord(ref db.ObjRef) string {
	word := dropWord(ref)
	if word != "TABLE" || s.conn == nil {
		return word
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	rows, err := s.rows(ctx, "SELECT engine FROM system.tables WHERE database = ? AND name = ?", s.dbOf(ref), ref.Name)
	if err == nil && len(rows) == 1 && str(rows[0][0]) == "Dictionary" {
		return "DICTIONARY"
	}
	return word
}

func stmts(texts ...string) []db.Statement {
	out := make([]db.Statement, len(texts))
	for i, t := range texts {
		out[i] = db.Statement{Text: t}
	}
	return out
}

// neverNull are the types that the server refuses inside Nullable( ): they have an empty value of their own.
var neverNull = map[string]bool{"array": true, "map": true, "tuple": true, "nested": true, "lowcardinality": true, "aggregatefunction": true,
	"json": true, "object": true, "dynamic": true, "variant": true,
	"point": true, "ring": true, "linestring": true, "multilinestring": true, "polygon": true, "multipolygon": true}

// effType applies the Nullable flag to the type text.
func effType(c db.Column) string {
	t := c.Type
	isNull := strings.HasPrefix(t, "Nullable(") && strings.HasSuffix(t, ")")
	name, _, _ := strings.Cut(t, "(")
	switch {
	case c.Nullable && !isNull && !neverNull[strings.ToLower(strings.TrimSpace(name))]:
		return "Nullable(" + t + ")"
	case !c.Nullable && isNull:
		return t[len("Nullable(") : len(t)-1]
	}
	return t
}

func colDef(c db.Column) string {
	d := dialect.Quote(c.Name) + " " + effType(c)
	if c.HasDef || c.Default != "" {
		d += " DEFAULT " + c.Default
	}
	return d
}

var errKey = errors.New("ClickHouse sorting key cannot be altered")

func (s *session) PlanTable(old, nw *db.TableDef) ([]db.Statement, error) {
	if len(nw.ForeignKeys) > 0 {
		return nil, errors.New("ClickHouse has no foreign keys")
	}
	if old == nil && nw.Spec != nil {
		return s.createSpec(nw)
	}
	if old == nil {
		return createTable(nw)
	}
	if nw.Exact && old.Spec != nil && nw.Spec != nil {
		return s.planSpec(old, nw)
	}
	if len(nw.Indexes) > 0 || len(old.Indexes) > 0 {
		return nil, errors.New("ClickHouse indexes cannot be edited here")
	}
	if strings.Join(old.PrimaryKey, ",") != strings.Join(nw.PrimaryKey, ",") {
		return nil, errKey
	}
	tbl := dialect.QualifiedName(db.ObjRef{Schema: old.Schema, Name: old.Name})
	alter := "ALTER TABLE " + tbl + " "
	var out []string
	converts := map[int]*db.Conversion{} // by the place in out

	oldByName := map[string]db.Column{}
	for _, c := range old.Columns {
		oldByName[c.Name] = c
	}
	kept := map[string]bool{}
	for _, c := range nw.Columns {
		if c.OrigName != "" {
			kept[c.OrigName] = true
		}
	}
	for _, c := range old.Columns {
		if !kept[c.Name] {
			out = append(out, alter+"DROP COLUMN "+dialect.Quote(c.Name))
		}
	}
	// cur tracks the column order as the statements below will leave it.
	var cur []string
	for _, c := range old.Columns {
		if kept[c.Name] {
			cur = append(cur, c.Name)
		}
	}
	for _, c := range nw.Columns {
		if c.OrigName != "" && c.OrigName != c.Name {
			out = append(out, alter+"RENAME COLUMN "+dialect.Quote(c.OrigName)+" TO "+dialect.Quote(c.Name))
			for i := range cur {
				if cur[i] == c.OrigName {
					cur[i] = c.Name
				}
			}
		}
	}
	for i, c := range nw.Columns {
		pos := ""
		if i == 0 {
			pos = " FIRST"
		} else if i < len(cur) {
			pos = " AFTER " + dialect.Quote(nw.Columns[i-1].Name)
		}
		if c.OrigName == "" {
			out = append(out, alter+"ADD COLUMN "+colDef(c)+pos)
			cur = append(cur[:i], append([]string{c.Name}, cur[i:]...)...)
			continue
		}
		moved := cur[i] != c.Name
		o := oldByName[c.OrigName]
		changed := effType(o) != effType(c) || (o.HasDef || o.Default != "") != (c.HasDef || c.Default != "") || o.Default != c.Default
		if !moved && !changed {
			continue
		}
		if !moved {
			pos = ""
		} else {
			for j := range cur {
				if cur[j] == c.Name {
					cur = append(cur[:j], cur[j+1:]...)
					break
				}
			}
			cur = append(cur[:i], append([]string{c.Name}, cur[i:]...)...)
		}
		if from, to := effType(o), effType(c); from != to && to != "Nullable("+from+")" && !strings.HasPrefix(o.Extra, "ALIAS ") && !strings.HasPrefix(o.Extra, "EPHEMERAL ") { // these two hold no data
			back := o
			back.Name = c.Name
			conv := &db.Conversion{Ref: db.ObjRef{Schema: old.Schema, Name: old.Name}, Column: o.Name, Type: to, Undo: []string{alter + "MODIFY COLUMN " + colDef(back)}}
			if (c.HasDef || c.Default != "") && !o.HasDef && o.Default == "" {
				conv.Undo = append(conv.Undo, alter+"MODIFY COLUMN "+dialect.Quote(c.Name)+" REMOVE DEFAULT")
			}
			converts[len(out)] = conv
		}
		out = append(out, alter+"MODIFY COLUMN "+colDef(c)+pos)
		if !c.HasDef && c.Default == "" && (o.HasDef || o.Default != "") {
			out = append(out, alter+"MODIFY COLUMN "+dialect.Quote(c.Name)+" REMOVE DEFAULT")
		}
	}
	if nw.Name != old.Name {
		out = append(out, "RENAME TABLE "+tbl+" TO "+dialect.QualifiedName(db.ObjRef{Schema: nw.Schema, Name: nw.Name}))
	}
	planned := stmts(out...)
	for i, c := range converts {
		planned[i].Convert = c
	}
	return planned, nil
}

// convertible tries a change of a column's type on the values of the column. ClickHouse changes the definition first and
// converts the data afterwards: when one value does not fit, nobody can read the column any more. _CAST is the function
// that the server converts with, so its error is the one the change would end in; what it changes without one, misfit finds.
func (s *session) convertible(ctx context.Context, c *db.Conversion) error {
	engine, err := s.rows(ctx, "SELECT engine FROM system.tables WHERE database = ? AND name = ?", s.dbOf(c.Ref), c.Ref.Name)
	if err != nil || len(engine) != 1 || !strings.HasSuffix(str(engine[0][0]), "MergeTree") { // the others convert nothing, and reading a Kafka table takes its messages
		return err
	}
	read := func(expr string) error {
		_, err := s.rows(ctx, "SELECT count() FROM "+dialect.QualifiedName(c.Ref)+" WHERE NOT ignore("+expr+")")
		return err
	}
	col := dialect.Quote(c.Column)
	err = read("_CAST(" + col + ", " + dialect.Literal(c.Type) + ")")
	if err == nil {
		err = s.misfit(ctx, c)
	}
	var ex *ch.Exception
	if err == nil || !errors.As(err, &ex) {
		return err
	}
	if ex.Code == codeDenied || ex.Code == codeNoFunction { // this account or this server cannot try it
		return nil
	}
	if ctx.Err() == nil && read(col) != nil { // already unreadable: this may be the change that repairs it
		return nil
	}
	return reason(err, c)
}

// reason leaves out what the server said about a value of a masked column: it quotes the value.
func reason(err error, c *db.Conversion) error {
	if c.Hide {
		return fmt.Errorf("a value of the column does not fit %s (the column is masked, so the server's message is not shown)", c.Type)
	}
	return err
}

const (
	codeNoFunction = 46
	codeDenied     = 497
)

// unconvert gives a column its old type back after its values, one written since convertible looked for example, did
// not fit the new one.
func (s *session) unconvert(err error, c *db.Conversion) error {
	var ex *ch.Exception
	if !errors.As(err, &ex) || ex.Code != codeUnfinished {
		return err // refused: the table was not touched
	}
	err = reason(err, c)
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	for _, text := range c.Undo {
		if _, uerr := s.run(ctx, text); uerr != nil {
			return fmt.Errorf("%w (the column has its new type now and cannot be read, and setting it back failed: %v; run %s)", err, uerr, strings.Join(c.Undo, "; "))
		}
	}
	return fmt.Errorf("%w (manydb gave the column its old type back, so the table can be read)", err)
}

func createTable(t *db.TableDef) ([]db.Statement, error) {
	if len(t.Indexes) > 0 {
		return nil, errors.New("ClickHouse indexes cannot be created here")
	}
	if t.Name == "" || len(t.Columns) == 0 {
		return nil, errors.New("a table needs a name and at least one column")
	}
	defs := make([]string, len(t.Columns))
	pk := t.PrimaryKey
	for i, c := range t.Columns {
		defs[i] = "  " + colDef(c)
		if len(t.PrimaryKey) == 0 && c.PK {
			pk = append(pk, c.Name)
		}
	}
	order := "tuple()"
	if len(pk) > 0 {
		q := make([]string, len(pk))
		for i, c := range pk {
			q[i] = dialect.Quote(c)
		}
		order = "(" + strings.Join(q, ", ") + ")"
	}
	return stmts("CREATE TABLE " + dialect.QualifiedName(db.ObjRef{Schema: t.Schema, Name: t.Name}) +
		" (\n" + strings.Join(defs, ",\n") + "\n) ENGINE = MergeTree ORDER BY " + order), nil
}
