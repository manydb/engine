package tools

import (
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strconv"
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

// docDiff is dataDiff for documents: it compares every field that either side has, as the engine stores it (sameValue), and an
// insert or an update writes a value as the other document holds it. The order of the fields does not count, as an update
// cannot change it. The statements name a document by its primary key, whatever pk matched it, and that key never changes: a
// document matched by another field keeps its own. Most of these engines take nothing back, so the deletes go last: when the
// server refuses a new document, everything is still there. left is told what is masked.
func docDiff(from, to *db.Result, pk []string, dialect string, cols []db.Column, left *Unseen) ([]db.Change, error) {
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
				key = append(key, normal(dialect, v))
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
			id += normal(dialect, v) + "\x01"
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
				if matched && (!ok || !sameValue(dialect, v, d.fields[n])) {
					left.add(&left.Differ, n)
				}
				continue
			}
			if !ok || !sameValue(dialect, v, d.fields[n]) {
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

// sameValue says whether two fields hold the same value with the same type. 1 is not "1", nor is a MongoDB int the double 1.0.
// The driver writes the text of a MongoDB value itself, and the order inside a nested document counts there.
func sameValue(dialect, a, b string) bool {
	return a == b || dialect != "mongo" && normal(dialect, a) == normal(dialect, b)
}

// normal is one text for the JSON of all values that dialect takes for equal: Elasticsearch keeps a document as the client
// wrote it, spaces included, and a DynamoDB set comes in any order. Of a MongoDB value it is what makes a key: 1 is there
// the same _id as NumberLong(1) and 1.0.
func normal(dialect, text string) string {
	text = strings.TrimSpace(text)
	switch {
	case text == "":
	case text[0] == '{':
		d, err := readDocument(text)
		if err != nil {
			return text
		}
		if len(d.names) == 1 {
			v := d.fields[d.names[0]]
			switch n := d.names[0]; {
			case dialect == "mongo" && slices.Contains([]string{"$numberInt", "$numberLong", "$numberDouble", "$numberDecimal"}, n):
				var number string
				if json.Unmarshal([]byte(v), &number) == nil {
					return decimal(number)
				}
			case dialect == "partiql" && slices.Contains([]string{"$ss", "$ns", "$bs"}, n):
				if es, err := elements(dialect, v); err == nil {
					slices.Sort(es)
					return n + "[" + strings.Join(es, ",") + "]"
				}
			}
		}
		if dialect != "mongo" {
			slices.Sort(d.names)
		}
		var out []string
		for _, n := range d.names {
			name, _ := json.Marshal(n)
			out = append(out, string(name)+":"+normal(dialect, d.fields[n]))
		}
		return "{" + strings.Join(out, ",") + "}"
	case text[0] == '[':
		if es, err := elements(dialect, text); err == nil {
			return "[" + strings.Join(es, ",") + "]"
		}
	case text[0] == '"':
		var v string
		if json.Unmarshal([]byte(db.HoldJSON(text)), &v) == nil {
			out, _ := json.Marshal(v)
			return string(out)
		}
	case text[0] == '-' || text[0] >= '0' && text[0] <= '9':
		if dialect != "elasticsearch" {
			return decimal(text)
		}
		if !strings.ContainsAny(text, ".eE") {
			return text
		}
		if f, err := strconv.ParseFloat(text, 64); err == nil { // an update writes a fraction as a double: 1e3 becomes 1000.0, and stays apart from 1000
			return strconv.FormatFloat(f, 'e', -1, 64)
		}
	}
	return text
}

func elements(dialect, text string) (out []string, err error) {
	var vs []json.RawMessage
	err = json.Unmarshal([]byte(text), &vs)
	for _, v := range vs {
		out = append(out, normal(dialect, string(v)))
	}
	return out, err
}

var decimalRe = regexp.MustCompile(`^([+-]?)(\d*)\.?(\d*)(?:[eE]([+-]?\d+))?$`)

// decimal is one text for a number however it is written: 1, 1.0 and 10E-1 are 1e0. No digit is lost, as it would be in a float64.
func decimal(text string) string {
	m := decimalRe.FindStringSubmatch(text)
	if m == nil { // NaN, Infinity
		return text
	}
	exp := 0
	if m[4] != "" {
		var err error
		if exp, err = strconv.Atoi(m[4]); err != nil {
			return text
		}
	}
	digits := strings.TrimLeft(m[2]+m[3], "0")
	if digits == "" {
		return "0"
	}
	short := strings.TrimRight(digits, "0")
	return strings.TrimPrefix(m[1], "+") + short + "e" + strconv.Itoa(exp-len(m[3])+len(digits)-len(short))
}
