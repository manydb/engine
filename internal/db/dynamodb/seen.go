package dynamodb

import (
	"context"
	"reflect"
	"slices"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb/types"

	"manydb/internal/db"
)

// compareLoaded makes st, the planned update or delete c, change the item only while the attributes that c compares still hold what the
// grid loaded. item has them as they are stored now, which gives their types: the text of 5 and '5' is the same. It is nil when the
// item could not be read: then they are named as not checked.
func compareLoaded(st *db.Statement, c db.Change, item map[string]types.AttributeValue, change int) error {
	if item != nil && len(item) == 0 {
		return db.ErrRowGone
	}
	b := &pb{args: st.Args}
	b.text.WriteString(st.Text)
	b.disp.WriteString(st.Shown())
	unseen, seen := slices.Clone(c.Unseen), map[string]types.AttributeValue{}
	var names, changed []string
	for _, s := range c.Seen {
		if item == nil {
			unseen = append(unseen, s.Col)
			continue
		}
		av, has := item[s.Col]
		var now any
		if has {
			now = cell(av)
		}
		if !db.SameShown(now, s.Val) {
			changed = append(changed, s.Col)
			continue
		}
		if len(names) == 0 {
			b.raw("\n ")
		}
		b.raw(" AND " + quote(s.Col))
		switch {
		case !has:
			b.raw(" IS MISSING")
		case now == nil:
			b.raw(" IS NULL")
		default:
			b.raw(" = ")
			b.param(av)
		}
		names, seen[s.Col] = append(names, s.Col), av
	}
	if len(changed) > 0 {
		return &db.StaleError{Ref: c.ObjRef, Key: c.Key, Columns: changed, Change: change}
	}
	*st = b.statement()
	st.Change = change
	st.Display += db.UnseenNote(unseen, "--")
	if len(names) > 0 {
		st.Check = &db.RowCheck{Ref: c.ObjRef, Key: c.Key, Seen: names, Args: []any{seen}, Delete: c.Kind == db.Delete}
	}
	return nil
}

// refusedChange is the error of a planned change whose condition the server found not to hold: the item is gone, or what was compared has
// changed.
func (s *session) refusedChange(ctx context.Context, st db.Statement) error {
	ck := st.Check
	m, err := s.planMeta(ck.Ref.Name)
	if err != nil {
		return db.ErrRowGone
	}
	key := map[string]types.AttributeValue{}
	s.mu.Lock() // guards m.attrs
	for _, kv := range ck.Key {
		if m.isKey(kv.Col) {
			key[kv.Col], _ = coerce(kv.Val, m.attrs[kv.Col], kv.Col) // it was planned with them
		}
	}
	s.mu.Unlock()
	got, err := s.client().GetItem(ctx, &dynamodb.GetItemInput{TableName: aws.String(ck.Ref.Name), Key: key, ConsistentRead: aws.Bool(true)})
	if err != nil || len(got.Item) == 0 {
		return db.ErrRowGone
	}
	was, _ := ck.Args[0].(map[string]types.AttributeValue)
	stale := &db.StaleError{Ref: ck.Ref, Key: ck.Key, Change: st.Change}
	for _, n := range ck.Seen {
		if !reflect.DeepEqual(got.Item[n], was[n]) {
			stale.Columns = append(stale.Columns, n)
		}
	}
	if len(stale.Columns) == 0 { // changed back since
		stale.Columns = ck.Seen
	}
	return stale
}
