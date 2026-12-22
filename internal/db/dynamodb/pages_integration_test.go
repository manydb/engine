package dynamodb

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/aws/aws-sdk-go-v2/service/dynamodb/types"

	"manydb/internal/db"
	"manydb/internal/export"
)

// Every page read all items before it again: walking a table of n pages cost n*n/2 page reads.
func TestPagesContinueWhereTheLastOneEnded(t *testing.T) {
	s := open(t)
	ctx := context.Background()
	name := tempTable(t, s, true)
	const n = 6000
	var reqs []types.WriteRequest
	for i := range n {
		reqs = append(reqs, types.WriteRequest{PutRequest: &types.PutRequest{Item: map[string]types.AttributeValue{
			"id": &types.AttributeValueMemberS{Value: fmt.Sprintf("p%d", i%50)}, "sk": &types.AttributeValueMemberN{Value: fmt.Sprint(i)}, "g": &types.AttributeValueMemberN{Value: fmt.Sprint(i % 2)}}}})
	}
	if err := s.batchWrite(ctx, name, reqs); err != nil {
		t.Fatal(err)
	}

	// the same server through a proxy that counts the reads
	var scans atomic.Int32
	target, err := url.Parse(s.endpoint)
	if err != nil {
		t.Fatal(err)
	}
	proxy := httputil.NewSingleHostReverseProxy(target)
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.Header.Get("X-Amz-Target"), ".Scan") {
			scans.Add(1)
		}
		proxy.ServeHTTP(w, r)
	})}
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go srv.Serve(l)
	defer srv.Close()
	c := testConn(t)
	c.Options = map[string]string{"region": "us-east-1", "endpoint": "http://" + l.Addr().String()}
	d, err := drv{}.Open(ctx, c, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()

	walk := func(fs db.FilterSet, size int) (seen map[string]bool, rows int) {
		t.Helper()
		seen = map[string]bool{}
		for off := 0; ; off += size {
			r, err := d.Rows(ctx, db.RowQuery{ObjRef: ref(name), Filters: fs, Limit: size, Offset: off})
			if err != nil {
				t.Fatal(err)
			}
			for _, row := range r.Rows {
				seen[db.FormatValue(row[0])+"/"+db.FormatValue(row[1])] = true
			}
			rows += len(r.Rows)
			if len(r.Rows) < size {
				return seen, rows
			}
		}
	}
	scans.Store(0)
	if seen, rows := walk(db.FilterSet{}, 500); len(seen) != n || rows != n {
		t.Errorf("walk: %d rows, %d different", rows, len(seen))
	}
	if got := scans.Load(); got > n/500+3 {
		t.Errorf("%d pages took %d scans", n/500, got)
	}
	if seen, rows := walk(flt("g", "=", "1"), 70); len(seen) != n/2 || rows != n/2 {
		t.Errorf("filtered walk: %d rows, %d different", rows, len(seen))
	}
	// jumping back and forth gives the same page as reading it directly
	fresh := func(off int) string {
		r := rows(t, s, db.RowQuery{ObjRef: ref(name), Limit: 100, Offset: off})
		s.forget()
		return strings.Join(col(r, "sk"), ",")
	}
	for _, off := range []int{1000, 3100, 700, 5950} {
		r, err := d.Rows(ctx, db.RowQuery{ObjRef: ref(name), Limit: 100, Offset: off})
		if err != nil || strings.Join(col(r, "sk"), ",") != fresh(off) {
			t.Errorf("offset %d differs from a direct read (%v)", off, err)
		}
	}
	scans.Store(0)
	var b strings.Builder
	if err := export.Table(ctx, d, ref(name), db.FilterSet{}, export.Options{Format: "csv", Dialect: "partiql"}, &b, nil); err != nil || strings.Count(b.String(), "\n") < n || scans.Load() > n/1000+3 {
		t.Errorf("export: %d lines, %d scans, %v", strings.Count(b.String(), "\n"), scans.Load(), err)
	}
}
