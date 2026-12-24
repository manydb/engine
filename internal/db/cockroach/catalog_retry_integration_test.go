package cockroach

import (
	"context"
	"fmt"
	"os"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"manydb/internal/config"
	"manydb/internal/db"
)

// #885: reading a structure while another session changes the schema of the database now and then failed with 40001.
func TestStructureIsReadWhileTheSchemaChanges(t *testing.T) {
	s, ctx := openTest(t), context.Background()
	defer s.Close()
	name := fmt.Sprintf("catalog_retry_%d", os.Getpid())
	if _, err := s.Exec(ctx, "CREATE DATABASE "+name, 0); err != nil {
		t.Fatal(err)
	}
	defer s.Exec(context.Background(), "DROP DATABASE "+name+" CASCADE", 0)
	open := func() db.Session {
		c, err := config.ParseURL("cockroachdb://manydb@127.0.0.1:56257/" + name + "?sslmode=disable")
		if url := os.Getenv("MANYDB_TEST_URL_COCKROACH"); url != "" {
			c, err = config.ParseURL(url)
			c.Database = name
		}
		if err != nil {
			t.Fatal(err)
		}
		d, _ := db.Lookup(config.Cockroach)
		o, err := d.Open(ctx, c, nil)
		if err != nil {
			t.Fatal(err)
		}
		return o
	}
	reader, writer := open(), open()
	defer reader.Close()
	if _, err := writer.Exec(ctx, "CREATE TABLE p (id int PRIMARY KEY)", 0); err != nil {
		t.Fatal(err)
	}
	if _, err := writer.Exec(ctx, "CREATE TABLE t (id int PRIMARY KEY, p int REFERENCES p (id), v text, INDEX (v))", 0); err != nil {
		t.Fatal(err)
	}
	stop, ended, changes := make(chan bool), make(chan bool), 0
	go func() {
		defer close(ended)
		defer writer.Close()
		for i := 0; ; i++ {
			for _, q := range []string{"ALTER TABLE t ADD COLUMN x%d int", "GRANT CREATE ON DATABASE " + name + " TO public", "ALTER TABLE t DROP COLUMN x%d", "REVOKE CREATE ON DATABASE " + name + " FROM public"} {
				select {
				case <-stop:
					return
				default:
				}
				if q[0] != 'G' && q[0] != 'R' {
					q = fmt.Sprintf(q, i)
				}
				if _, err := writer.Exec(ctx, q, 0); err == nil {
					changes++
				}
			}
		}
	}()
	ref := db.ObjRef{Schema: "public", Name: "t", Kind: db.KindTable}
	start := time.Now()
	var failed, reads atomic.Int32
	var all sync.WaitGroup
	for range 4 {
		all.Go(func() {
			for reads.Add(1) <= 200 && time.Since(start) < time.Minute {
				_, a := reader.Columns(ctx, ref)
				_, b := reader.Indexes(ctx, ref)
				_, c := reader.ForeignKeys(ctx, ref)
				for _, err := range []error{a, b, c} {
					if err != nil && failed.Add(1) < 5 {
						t.Error(err)
					}
				}
			}
		})
	}
	all.Wait()
	close(stop)
	<-ended
	t.Logf("%d of %d reads failed in %v while %d schema changes were made", failed.Load(), min(200, reads.Load()), time.Since(start).Round(time.Second), changes)
}
