package tools

import (
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"

	"manydb/internal/db"
)

// DiffColumns is what a data diff of two tables matches the rows by and reads: the primary key of from unless the user chose
// one, and the columns that both have. cols is nil for a document engine: a field is part of its document there, whether
// or not the other side has it or a sample showed it, so whole documents are read and compared.
func DiffColumns(dialect string, from, to []db.Column, pk []string) (key, cols []string, err error) {
	if key = pk; len(key) == 0 {
		key = primaryKey(from)
	}
	if db.DocumentJSON(dialect) {
		return key, nil, nil
	}
	for _, c := range from {
		if slices.ContainsFunc(to, func(o db.Column) bool { return o.Name == c.Name }) {
			cols = append(cols, c.Name)
		}
	}
	if len(cols) == 0 {
		return key, nil, errors.New("the tables have no column in common")
	}
	return key, cols, nil
}

func primaryKey(cols []db.Column) (key []string) {
	for _, c := range cols {
		if c.PK {
			key = append(key, c.Name)
		}
	}
	return key
}

// document is one row of a document engine: its fields in their order, each as JSON.
type document struct {
	names  []string
	fields map[string]string
}

func readDocument(text string) (d document, err error) {
	d.fields = map[string]string{}
	dec := json.NewDecoder(strings.NewReader(text))
	if _, err = dec.Token(); err != nil {
		return d, err
	}
	for dec.More() {
		name, err := dec.Token()
		if err != nil {
			return d, err
		}
		var v json.RawMessage
		if err := dec.Decode(&v); err != nil {
			return d, err
		}
		n, ok := name.(string)
		if !ok {
			return d, fmt.Errorf("%v is not a field name", name)
		}
		d.names, d.fields[n] = append(d.names, n), string(v)
	}
	return d, nil
}

// docDiff is dataDiff for documents: it compares every field that either side has, with its type (1 is not "1"), and an
// insert or an update writes a value as the other document holds it. The order of the fields does not count, as an update
// cannot change it. The statements name a document by its primary key, whatever pk matched it. left is told what is masked.
func docDiff(from, to *db.Result, pk []string, cols []db.Column, left *Unseen) ([]db.Change, error) {
	ids := primaryKey(cols)
	if len(ids) == 0 {
		ids = pk
	}
	if len(pk) == 0 {
		return nil, errors.New("no key to match the documents by: name the key columns")
	}
	read := func(r *db.Result) (docs []document, keys []string, at map[string]int, err error) {
		at = map[string]int{}
		for i, text := range r.Docs {
			d, err := readDocument(text)
			if err != nil {
				return nil, nil, nil, fmt.Errorf("a document cannot be read: %w", err)
			}
			var key []string
			for _, k := range pk {
				v, ok := d.fields[k]
				if !ok {
					return nil, nil, nil, fmt.Errorf("a document has no field %q, so it cannot be compared; choose a key that every document has", k)
				}
				if len(maskedIn(k, v)) > 0 {
					return nil, nil, nil, errMaskedKey(k)
				}
				key = append(key, v)
			}
			k := strings.Join(key, "\x01")
			if _, dup := at[k]; dup {
				return nil, nil, nil, errDuplicate
			}
			docs, keys, at[k] = append(docs, d), append(keys, k), i
		}
		return docs, keys, at, nil
	}
	old, oldKeys, oldAt, err := read(from)
	if err != nil {
		return nil, err
	}
	want, wantKeys, wantAt, err := read(to)
	if err != nil {
		return nil, err
	}
	keyOf := func(row int) (kv []db.KeyVal) { // as the grid has it: the drivers find the document by that
		for i, c := range from.Columns {
			if slices.Contains(ids, c.Name) {
				kv = append(kv, db.KeyVal{Col: c.Name, Val: from.Rows[row][i]})
			}
		}
		return kv
	}
	var out []db.Change
	for i, k := range oldKeys { // deletes go first: a new document may take over a unique value of a deleted one
		if _, ok := wantAt[k]; !ok {
			out = append(out, db.Change{Kind: db.Delete, Key: keyOf(i)})
		}
	}
	for i, k := range wantKeys {
		c, d := db.Change{Kind: db.Insert}, want[i]
		was := document{}
		if at, ok := oldAt[k]; ok {
			c.Kind, c.Key, was = db.Update, keyOf(at), old[at]
		}
		hidden := false
		for _, n := range d.names {
			v, ok := was.fields[n]
			if m := maskedIn(n, d.fields[n]); m != nil {
				hidden = true
				left.add(&left.Columns, m...)
				if c.Kind == db.Update && (!ok || v != d.fields[n]) {
					left.add(&left.Differ, n)
				}
				continue
			}
			if !ok || v != d.fields[n] {
				c.Set = append(c.Set, db.KeyVal{Col: n, Val: db.DocValue(d.fields[n])})
			}
		}
		for _, n := range was.names {
			if _, ok := d.fields[n]; !ok {
				c.Set = append(c.Set, db.KeyVal{Col: n, Val: db.Default})
			}
		}
		switch {
		case c.Kind == db.Insert && hidden:
			left.Rows++
		case c.Kind == db.Insert || len(c.Set) > 0:
			out = append(out, c)
		}
	}
	return left.settle(out), nil
}
