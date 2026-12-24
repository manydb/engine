package tools

import (
	"fmt"
	"regexp"
	"slices"
	"strings"

	"manydb/internal/db"
)

var nextvalRe = regexp.MustCompile(`nextval\('((?:[^']|'')+)'::regclass\)`)

// sequenceOf is the name of the sequence, without its schema, that fills a serial column; "" for any other column.
func sequenceOf(c db.Column) string {
	if x, _ := c.Own(); x != "serial" {
		return ""
	}
	if m := nextvalRe.FindStringSubmatch(c.Default); m != nil {
		_, name := db.ParseObject("postgres", strings.ReplaceAll(m[1], "''", "'"))
		return name
	}
	return ""
}

// ownSequences gives the sequences that belong to a column of to the names they have, or get, in from: a serial column's sequence
// keeps its name when the table is renamed, so the name says nothing about the structure. Every default that uses one of them,
// a partition's too, follows. free are the sequences of from that no column owns.
func ownSequences(from, to []db.TableDef, free []string, dialect string) []db.TableDef {
	if dialect != "postgres" {
		return to
	}
	taken := map[string]bool{}
	for _, name := range free {
		taken[name] = true
	}
	for _, t := range from {
		taken[t.Name] = true
		for _, ix := range t.Indexes {
			taken[ix.Name] = true
		}
		for _, c := range t.Columns {
			taken[sequenceOf(c)] = true
		}
	}
	now := map[string]string{} // the call of nextval, as from has it
	for _, t := range to {
		i := slices.IndexFunc(from, func(o db.TableDef) bool { return tableKey(o) == tableKey(t) })
		for _, c := range t.Columns {
			was := sequenceOf(c)
			if was == "" {
				continue
			}
			var oc *db.Column
			if i >= 0 {
				oc = column(&from[i], c.Name)
			}
			switch {
			case oc != nil && sequenceOf(*oc) != "":
				now[was] = nextvalRe.FindString(oc.Default)
			case oc != nil && oc.Default == c.Default: // it is there and only has to become the column's
			default: // the name that the server gives to the sequence of a new serial column
				name := seqName(t.Name, c.Name, 0)
				for n := 1; taken[name]; n++ {
					name = seqName(t.Name, c.Name, n)
				}
				now[was], taken[name] = "nextval("+sqlLit(db.PG.QualifiedName(db.ObjRef{Schema: t.Schema, Name: name}))+"::regclass)", true
			}
		}
	}
	out := slices.Clone(to)
	for i := range out {
		out[i].Columns = slices.Clone(out[i].Columns)
		for k := range out[i].Columns {
			c := &out[i].Columns[k]
			c.Default = nextvalRe.ReplaceAllStringFunc(c.Default, func(call string) string {
				schema, name := db.ParseObject("postgres", strings.ReplaceAll(nextvalRe.FindStringSubmatch(call)[1], "''", "'"))
				if n := now[name]; n != "" && (schema == "" || schema == out[i].Schema) {
					return n
				}
				return call
			})
		}
	}
	return out
}

// seqName is table_column_seq, cut like the server cuts it: the longer of the two loses characters until the whole fits.
func seqName(table, col string, n int) string {
	end := "_seq"
	if n > 0 {
		end += fmt.Sprint(n)
	}
	for len(table)+len(col)+1+len(end) > 63 {
		if len(table) > len(col) {
			table = table[:len(table)-1]
		} else {
			col = col[:len(col)-1]
		}
	}
	return strings.ToValidUTF8(table, "") + "_" + strings.ToValidUTF8(col, "") + end
}

func freeSequences(s Schema) (out []string) {
	for _, o := range s.Objects {
		if o.Kind == "sequences" {
			out = append(out, o.Name)
		}
	}
	return out
}
