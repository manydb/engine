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
// cannot change it. The statements name a document by its primary key, whatever pk matched it, and that key never changes: a
// document matched by another field keeps its own. Most of these engines take nothing back, so the deletes go last: when the
// server refuses a new document, everything is still there. left is told what is masked.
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
				key = append(key, v)
			}
			for _, k := range slices.Concat(pk, ids) {
				if maskedIn(k, d.fields[k]) != nil {
					return nil, nil, nil, errMaskedKey(k)
				}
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
	idOf := func(d document) (id string, ok bool) {
		for _, n := range ids {
			v, has := d.fields[n]
			if !has {
				return "", false // the server makes it
			}
			id += v + "\x01"
		}
		return id, true
	}
	holder := map[string]int{} // which document of from has a primary key
	for i, d := range old {
		if id, ok := idOf(d); ok {
			holder[id] = i
		}
	}
	var out []db.Change
	reused := map[int]bool{} // documents of from that become another one of to
	for i, k := range wantKeys {
		d := want[i]
		at, matched := oldAt[k]
		same := matched // the document is there, under its primary key
		if id, ok := idOf(d); ok && !matched {
			at, same = holder[id]
		}
		c, was := db.Change{Kind: db.Insert}, document{}
		if same {
			c.Kind, c.Key, was = db.Update, keyOf(at), old[at]
		}
		hidden := false
		for _, n := range d.names {
			if same && slices.Contains(ids, n) {
				continue
			}
			v, ok := was.fields[n]
			if m := maskedIn(n, d.fields[n]); m != nil {
				hidden = true
				left.add(&left.Columns, m...)
				if matched && (!ok || v != d.fields[n]) {
					left.add(&left.Differ, n)
				}
				continue
			}
			if !ok || v != d.fields[n] {
				c.Set = append(c.Set, db.KeyVal{Col: n, Val: db.DocValue(d.fields[n])})
			}
		}
		for _, n := range was.names {
			if _, ok := d.fields[n]; !ok && !slices.Contains(ids, n) {
				c.Set = append(c.Set, db.KeyVal{Col: n, Val: db.Default})
			}
		}
		if !matched {
			if hidden {
				left.Rows++
				continue
			}
			if same {
				if _, stays := wantAt[oldKeys[at]]; stays {
					return nil, errTaken(pk, ids, d, old[at])
				}
				reused[at] = true
			}
		}
		if c.Kind == db.Insert || len(c.Set) > 0 {
			out = append(out, c)
		}
	}
	for i, k := range oldKeys {
		if _, ok := wantAt[k]; !ok && !reused[i] {
			out = append(out, db.Change{Kind: db.Delete, Key: keyOf(i)})
		}
	}
	return left.settle(out), nil
}

// errTaken refuses a new document whose primary key belongs to another document that stays: neither can get another key.
func errTaken(pk, ids []string, d, holder document) error {
	show := func(d document, names []string) string {
		var out []string
		for _, n := range names {
			out = append(out, n+" "+d.fields[n])
		}
		return strings.Join(out, ", ")
	}
	return fmt.Errorf("the document with %s cannot be added: its %s belongs to the document with %s, which stays; leave the key columns empty to match by %s", show(d, pk), show(d, ids), show(holder, pk), strings.Join(ids, ", "))
}
