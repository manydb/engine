package tools

import (
	"context"
	"fmt"
	"slices"

	"manydb/internal/config"
	"manydb/internal/db"
)

// ReadTables reads every table of a schema as the structure the planners work on.
func ReadTables(ctx context.Context, sess db.Session, schema string, progress func(done, total int)) ([]db.TableDef, error) {
	if sess.Caps().Schemas { // an unknown schema lists no tables, which would plan a DROP for every one on the other side
		known, err := sess.Schemas(ctx)
		if err != nil {
			return nil, err
		}
		if !slices.Contains(known, schema) {
			if own, err := db.SystemSchemas(ctx, sess); err == nil && slices.Contains(own, schema) {
				return nil, fmt.Errorf("schema %q belongs to the server: it is not compared", schema)
			}
			return nil, fmt.Errorf("schema %q does not exist", schema)
		}
	}
	objs, err := sess.Objects(ctx, schema)
	if err != nil {
		return nil, err
	}
	var out []db.TableDef
	total := 0
	for _, o := range objs {
		if o.Kind == db.KindTable {
			total++
		}
	}
	for _, o := range objs {
		if o.Kind != db.KindTable {
			continue
		}
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if progress != nil {
			progress(len(out), total)
		}
		cols, err := sess.Columns(ctx, o.ObjRef)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", o.Name, err)
		}
		if cd, ok := sess.(db.ColumnDetailer); ok {
			props, err := cd.ColumnDetails(ctx, o.ObjRef)
			if err != nil {
				return nil, fmt.Errorf("%s: %w", o.Name, err)
			}
			for i := range cols {
				if cols[i].Props = props[cols[i].Name]; cols[i].Props.Type != "" {
					cols[i].Type = cols[i].Props.Type
				}
			}
		}
		d := db.TableDef{Schema: schema, Name: o.Name, Columns: cols}
		for _, c := range cols {
			if c.PK {
				d.PrimaryKey = append(d.PrimaryKey, c.Name)
			}
		}
		if sess.Caps().Indexes {
			if d.Indexes, err = sess.Indexes(ctx, o.ObjRef); err != nil {
				return nil, fmt.Errorf("%s indexes: %w", o.Name, err)
			}
			for _, ix := range d.Indexes { // the columns come in table order, the key has its own
				names := slices.Clone(ix.Columns)
				for i, c := range names { // MySQL: a part of a column, or one that goes down
					if base, _ := db.KeyPart(c); column(&d, c) == nil {
						names[i] = base
					}
				}
				if ix.Primary && sameSet(names, d.PrimaryKey) {
					d.PrimaryKey = names
				}
			}
		}
		if sess.Caps().ForeignKeys {
			if d.ForeignKeys, err = sess.ForeignKeys(ctx, o.ObjRef); err != nil {
				return nil, fmt.Errorf("%s foreign keys: %w", o.Name, err)
			}
		}
		if cr, ok := sess.(db.CheckReader); ok {
			if d.Checks, err = cr.Checks(ctx, o.ObjRef); err != nil {
				return nil, fmt.Errorf("%s: %w", o.Name, err)
			}
		}
		if ts, ok := sess.(db.TableSourcer); ok {
			if d.Source, err = ts.TableSource(ctx, o.ObjRef); err != nil {
				return nil, fmt.Errorf("%s: %w", o.Name, err)
			}
		}
		if specer, ok := sess.(db.TableSpecer); ok {
			if d.Spec, err = specer.TableSpec(ctx, o.ObjRef); err != nil {
				return nil, fmt.Errorf("%s: %w", o.Name, err)
			}
		}
		if ts, ok := sess.(db.TableSettler); ok {
			if d.Settings, err = ts.TableSettings(ctx, o.ObjRef); err != nil {
				return nil, fmt.Errorf("%s: %w", o.Name, err)
			}
		}
		if so, ok := sess.(db.SequenceOwner); ok {
			if d.Sequences, err = so.OwnSequences(ctx, o.ObjRef); err != nil {
				return nil, fmt.Errorf("%s: %w", o.Name, err)
			}
		}
		if tp, ok := sess.(db.TablePartitioner); ok {
			if d.Partition, err = tp.TablePartition(ctx, o.ObjRef); err != nil {
				return nil, fmt.Errorf("%s: %w", o.Name, err)
			}
			ownOnly(&d)
		}
		out = append(out, d)
	}
	return out, nil
}

// ownOnly takes out of a partition the indexes, the primary key and the foreign keys that come from its table: they are
// compared there, and follow it.
func ownOnly(d *db.TableDef) {
	p := d.Partition
	d.ForeignKeys = filter(d.ForeignKeys, func(fk db.ForeignKey) bool { return !slices.Contains(p.ForeignKeys, fk.Name) })
	d.Indexes = filter(d.Indexes, func(ix db.Index) bool {
		if !slices.Contains(p.Indexes, ix.Name) {
			return true
		}
		if ix.Primary {
			dropKey(d)
		}
		return false
	})
}

func dropKey(d *db.TableDef) {
	d.PrimaryKey, d.Columns = nil, slices.Clone(d.Columns)
	for i := range d.Columns {
		d.Columns[i].PK = false
	}
}

// SQLFamily groups the drivers that speak one SQL dialect, so a diff never crosses engines.
func SQLFamily(driver string) string {
	switch driver {
	case config.MySQL, config.MariaDB:
		return "mysql"
	case config.Postgres, config.Cockroach:
		return "postgres"
	case config.SQLite, config.LibSQL, config.Turso, config.D1:
		return "sqlite"
	}
	return driver
}
