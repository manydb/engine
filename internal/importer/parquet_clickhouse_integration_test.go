package importer

import (
	"bytes"
	"cmp"
	"context"
	"fmt"
	"math/rand/v2"
	"os"
	"testing"
	"time"

	"manydb/internal/db"
	"manydb/internal/export"
)

// #1075: the first and last times of every ClickHouse type, the hour that comes twice and the seconds around 1970 come back
// from a Parquet file as they were, whatever the zone of this machine or of the server's session.
func TestIntegrationClickHouseTimesThroughParquet(t *testing.T) {
	const env, url = "MANYDB_TEST_URL_CLICKHOUSE", "clickhouse://manydb:manydb@127.0.0.1:59000/manydb"
	s, driver := openURL(t, env, url)
	into := map[string]db.Session{"": s} // by the zone of its columns that name none; "": the server's
	for _, zone := range []string{"Asia/Kolkata", "America/New_York"} {
		into[zone], _ = openURL(t, "", cmp.Or(os.Getenv(env), url)+"?session_timezone="+zone)
	}
	ctx := context.Background()
	from, to := fmt.Sprintf("pq_times_%d", rand.IntN(1e9)), fmt.Sprintf("pq_times_to_%d", rand.IntN(1e9))
	defer s.Exec(ctx, "DROP TABLE IF EXISTS "+from, 0)
	defer s.Exec(ctx, "DROP TABLE IF EXISTS "+to, 0)
	const ( // points in time, in UTC; the last hour of summer time in New York comes twice
		whole = "'1970-01-01 00:00:00', '1970-01-01 00:00:01', '1970-01-01 02:46:39', '1970-01-01 02:46:40', '2024-11-03 05:30:00', '2024-11-03 06:30:00'"
		near  = whole + ", '1969-10-26 05:30:00', '1969-10-26 06:30:00', '1969-12-31 23:59:58', '1969-12-31 23:59:59'"
		half  = near + ", '1969-12-31 20:00:00.5', '1969-12-31 23:59:59.5', '1970-01-01 00:00:00.5', '1970-01-01 02:46:39.9'"
	)
	for _, c := range []struct {
		typ, points string
		prec        int
		first, last string // in the zone of the column
	}{
		{"DateTime", whole, 0, "1970-01-01 00:00:00", "2106-02-07 06:28:15"},
		{"DateTime('America/New_York')", whole, 0, "1969-12-31 19:00:00", "2106-02-07 01:28:15"},
		{"Nullable(DateTime('Asia/Kolkata'))", whole, 0, "1970-01-01 05:30:00", "2106-02-07 11:58:15"},
		{"DateTime64(0)", near, 0, "1900-01-01 00:00:00", "2299-12-31 23:59:59"},
		{"DateTime64(3)", half, 3, "1900-01-01 00:00:00", "2299-12-31 23:59:59.999"},
		{"DateTime64(6)", half, 6, "1900-01-01 00:00:00", "2299-12-31 23:59:59.999999"},
		{"Nullable(DateTime64(3, 'America/New_York'))", half, 3, "1900-01-01 00:00:00", "2299-12-31 18:59:59.999"},
		{"DateTime64(6, 'Asia/Kolkata')", half, 6, "1900-01-01 00:00:00", "2299-12-31 23:59:59.999999"},
		{"DateTime64(9)", half + ", '1969-12-31 23:59:59.999999999', '1970-01-01 00:00:00.000000001'", 9, "1900-01-01 00:00:00", "2261-12-31 23:59:59.999999999"},
		{"DateTime64(9, 'America/New_York')", half, 9, "1900-01-01 00:00:00", "2261-12-31 18:59:59.999999999"},
		{"Date", "", 0, "1970-01-01", "2149-06-06"},
		{"Date32", "", 0, "1900-01-01", "2299-12-31"},
	} {
		t.Run(c.typ, func(t *testing.T) {
			for _, q := range []string{"DROP TABLE IF EXISTS " + from, "DROP TABLE IF EXISTS " + to, "CREATE TABLE " + from + " (id Int64, c " + c.typ + ") ENGINE = MergeTree ORDER BY id", "CREATE TABLE " + to + " AS " + from,
				"INSERT INTO " + from + " VALUES (-2, '" + c.first + "'), (-1, '" + c.last + "')"} {
				query(t, s, q)
			}
			show := "toString(c)"
			if c.points != "" {
				query(t, s, fmt.Sprintf("INSERT INTO %s SELECT p.1, CAST(toDateTime64(p.2, %d, 'UTC') AS %s) FROM (SELECT arrayJoin(arrayZip(arrayEnumerate([%s]), [%s])) AS p)", from, c.prec, c.typ, c.points, c.points))
				if show += ", toString(toUnixTimestamp64Micro(toDateTime64(c, 6)))"; c.prec == 9 {
					show = "toString(c), toString(toUnixTimestamp64Nano(c))"
				}
			}
			was := time.Local
			defer func() { time.Local = was }()
			for zone, session := range map[string]string{"UTC": "Asia/Kolkata", "Asia/Kolkata": "America/New_York", "America/New_York": ""} {
				loc, err := time.LoadLocation(zone)
				if err != nil {
					t.Fatal(err)
				}
				time.Local = loc
				var file bytes.Buffer
				if err := export.Table(ctx, s, db.ObjRef{Name: from}, db.FilterSet{}, export.Options{Format: "parquet", Dialect: s.Caps().Lexer()}, &file, nil); err != nil {
					t.Fatal(err)
				}
				query(t, s, "TRUNCATE TABLE "+to)
				if err := Run(ctx, into[session], bytes.NewReader(file.Bytes()), Options{Source: "parquet", Table: db.ObjRef{Name: to}, Driver: driver}, nil); err != nil {
					t.Errorf("machine in %s, session in %q: %v", zone, session, err)
					continue
				}
				want, got := query(t, s, "SELECT id, "+show+" FROM "+from+" ORDER BY id"), query(t, s, "SELECT id, "+show+" FROM "+to+" ORDER BY id")
				if len(want.Rows) < 2 || fmt.Sprint(got.Rows) != fmt.Sprint(want.Rows) {
					t.Errorf("machine in %s, session in %q:\n%v\nwant\n%v", zone, session, got.Rows, want.Rows)
				}
			}
		})
	}
}
