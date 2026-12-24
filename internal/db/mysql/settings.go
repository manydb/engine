package mysql

import (
	"cmp"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strings"

	"manydb/internal/db"
)

// What a schema diff compares and plans of a table besides its columns, keys, checks and partitions.

var tableOption = regexp.MustCompile("(`[^`]+`|\\w+)=(\"[^\"]*\"|'[^']*'|\\S*)")

// TableSettings implements db.TableSettler. COLLATE is there always: whether it is the one of the database is for the diff to say.
func (s *session) TableSettings(ctx context.Context, ref db.ObjRef) (*db.TableSettings, error) {
	out := &db.TableSettings{Engine: "mysql", Is: map[string]string{}}
	if s.maria {
		out.Engine = "mariadb"
	}
	var engine, coll, options, comment sql.NullString
	err := s.db().QueryRowContext(ctx, "SELECT ENGINE, TABLE_COLLATION, CREATE_OPTIONS, TABLE_COMMENT FROM information_schema.tables WHERE TABLE_SCHEMA = ? AND TABLE_NAME = ?", s.schemaOf(ref), ref.Name).Scan(&engine, &coll, &options, &comment)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("settings of %s: %w", ref.Name, err)
	}
	for _, m := range tableOption.FindAllStringSubmatch(options.String, -1) {
		out.Is[strings.ToUpper(strings.Trim(m[1], "`"))] = strings.ToUpper(strings.Trim(m[2], `"'`))
	}
	for k, v := range map[string]string{"ENGINE": engine.String, "COLLATE": coll.String, "COMMENT": comment.String} {
		if v != "" {
			out.Is[k] = v
		}
	}
	return out, nil
}

// tableOptions are the options that both servers change in place, with what takes each back. The others are named: an encryption is
// set up on the server, too.
var tableOptions = map[string]string{"ROW_FORMAT": "DEFAULT", "KEY_BLOCK_SIZE": "0", "MAX_ROWS": "0", "MIN_ROWS": "0", "AVG_ROW_LENGTH": "0", "PACK_KEYS": "DEFAULT", "CHECKSUM": "0", "DELAY_KEY_WRITE": "0",
	"STATS_PERSISTENT": "DEFAULT", "STATS_AUTO_RECALC": "DEFAULT", "STATS_SAMPLE_PAGES": "DEFAULT"}

// pageOptions compress the pages of an InnoDB table, with the server that has each. The file system has to know holes in files; where it does
// not, the server says so in a warning and writes the pages as they are.
var pageOptions = map[string]string{"COMPRESSION": "mysql", "PAGE_COMPRESSED": "mariadb", "PAGE_COMPRESSION_LEVEL": "mariadb"}

// pageOption is the option as a statement has it; "" takes it back.
func pageOption(key, v string) string {
	if key == "COMPRESSION" {
		return key + " " + quote(v)
	}
	return key + "=" + cmp.Or(v, "DEFAULT") // MariaDB takes no space here
}

// keepsRows are the engines between which the rows are safe: MEMORY loses them with a restart, BLACKHOLE at once, and CSV and ARCHIVE
// take no keys.
var keepsRows = map[string]bool{"InnoDB": true, "MyISAM": true, "Aria": true}

// elsewhere are the engines whose rows are somewhere else, which the definition of the table says in options that are not read.
var elsewhere = map[string]bool{"FEDERATED": true, "MRG_MyISAM": true, "CONNECT": true, "SPIDER": true, "S3": true}

// changeSettings are the parts of an ALTER TABLE that turn the settings of o into those of n.
func changeSettings(o, n *db.TableDef) (out []string, left db.LeftOut) {
	names := maps.Clone(o.Settings.Is)
	maps.Copy(names, n.Settings.Is)
	size := o.Settings.Is["KEY_BLOCK_SIZE"]
	stuck := o.Settings.Engine == "mariadb" && size != "" && n.Settings.Is["KEY_BLOCK_SIZE"] != size // MariaDB leaves it with every index, the primary key too
	for _, key := range slices.Sorted(maps.Keys(names)) {
		a, b := o.Settings.Is[key], n.Settings.Is[key]
		if a == b || o.Keep[key] || n.Keep[key] {
			continue
		}
		back, known := tableOptions[key]
		sides := fmt.Sprintf("%s is %s here and %s in the other schema", key, cmp.Or(a, "not set"), cmp.Or(b, "not set"))
		switch {
		case stuck && (key == "KEY_BLOCK_SIZE" || key == "ROW_FORMAT" || key == "ENGINE"):
			left = append(left, db.LeftPart{Part: key, Why: "its option " + sides + ": MariaDB keeps the KEY_BLOCK_SIZE " + size + " in every index when it changes; make a new table and copy the rows"})
		case key == "COMMENT":
			out = append(out, "COMMENT "+quote(b))
		case key == "COLLATE" && b != "":
			out = append(out, "COLLATE "+b)
		case key == "ENGINE" && keepsRows[a] && keepsRows[b] && (b != "Aria" || o.Settings.Engine == "mariadb"):
			said := "this writes the whole table anew, and nobody can write to it meanwhile"
			if b != "InnoDB" {
				said += "; " + b + " has no transactions and no foreign keys"
			}
			out = append(out, "ENGINE "+b+db.Remark(said))
		case key == "ENGINE":
			left = append(left, db.LeftPart{Part: key, Why: "its storage " + strings.ToLower(key) + strings.TrimPrefix(sides, key) + ": rows or keys could be lost on the way; make a new table and copy the rows"})
		case key == "COMPRESSION" && pageOptions[key] == o.Settings.Engine:
			out = append(out, pageOption(key, b)+db.Remark("only pages written from now on: OPTIMIZE TABLE writes the others"))
		case pageOptions[key] == o.Settings.Engine:
			out = append(out, pageOption(key, b)+db.Remark("this writes the whole table anew"))
		case known && (key == "ROW_FORMAT" || key == "KEY_BLOCK_SIZE"):
			out = append(out, key+" "+cmp.Or(b, back)+db.Remark("this writes the whole table anew"))
		case known:
			out = append(out, key+" "+cmp.Or(b, back))
		default:
			left = append(left, db.LeftPart{Part: key, Why: "its option " + sides + ", which a schema diff does not change: do it by hand"})
		}
	}
	return out, left
}

// blocksFirst takes a KEY_BLOCK_SIZE away before another one or another engine comes: in one ALTER the server writes the old size to
// every index. bare is o without it.
func blocksFirst(o, n *db.TableDef) (set, undo string, bare *db.TableDef) {
	if !n.Exact || o.Settings == nil || n.Settings == nil || o.Settings.Engine != "mysql" || o.Keep["ENGINE"] {
		return "", "", o
	}
	size, now := o.Settings.Is["KEY_BLOCK_SIZE"], n.Settings.Is["KEY_BLOCK_SIZE"]
	if size == "" || size == now || now == "" && o.Settings.Is["ENGINE"] == n.Settings.Is["ENGINE"] {
		return "", "", o
	}
	t := *o
	t.Settings = &db.TableSettings{Engine: o.Settings.Engine, Is: maps.Clone(o.Settings.Is)}
	delete(t.Settings.Is, "KEY_BLOCK_SIZE")
	delete(t.Settings.Is, "ROW_FORMAT")
	return "KEY_BLOCK_SIZE 0,\n  ROW_FORMAT DEFAULT", "KEY_BLOCK_SIZE " + size + ",\n  ROW_FORMAT " + cmp.Or(o.Settings.Is["ROW_FORMAT"], "DEFAULT"), &t
}

// createdWith is what stands behind the columns of a new table.
func createdWith(t *db.TableDef) (string, error) {
	if t.Settings == nil {
		return "", nil
	}
	var out string
	var left db.LeftOut
	for _, key := range slices.Sorted(maps.Keys(t.Settings.Is)) {
		v := t.Settings.Is[key]
		_, known := tableOptions[key]
		switch {
		case key == "ENGINE" && elsewhere[v]:
			return "", fmt.Errorf("its storage engine is %s, whose rows are somewhere else: create it by hand", v)
		case key == "ENGINE" && v == "InnoDB" || t.Keep[key]:
		case key == "COMMENT":
			out += " COMMENT " + quote(v)
		case key == "ENGINE" || key == "COLLATE" || known:
			out += " " + key + " " + v
		case pageOptions[key] == t.Settings.Engine:
			out += " " + pageOption(key, v)
		default:
			left = append(left, db.LeftPart{Part: key, Why: fmt.Sprintf("its option %s is %s in the other schema, and the new table is made without it: do it by hand", key, v)})
		}
	}
	if len(left) > 0 {
		return "", left
	}
	return out, nil
}
