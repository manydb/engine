package postgres

import (
	"context"
	"encoding/binary"
	"fmt"
	"io"
	"net"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"manydb/internal/config"
	"manydb/internal/db"
)

// A cancel request stops whatever its connection runs when it arrives, and nothing tells when it has arrived: a
// pooler may take one and deliver it later, and the server signals the backend twice for one request. So a result
// that is cut or closed is stopped from a second connection where the server can be asked to (pool.stop), and with
// a cancel request only where its connection is given up afterwards. These tests put a relay between the session
// and the server that delivers cancel requests late, the two ways that happens, and check that the statement after
// a cut or closed result is never the one stopped.

// lateRelay passes connections on to the server. A connection that carries a cancel request is delayed:
//
//	held:  the request reaches the server after delay, and the client is hung up on once the server answered
//	       (a slow path; the client may have stopped waiting by then)
//	early: the client is hung up on at once, and the request reaches the server after delay
//	       (a pooler or proxy that takes a request and delivers it when it gets to it)
type lateRelay struct {
	ln       net.Listener
	server   string
	early    bool
	delay    time.Duration
	requests atomic.Int64 // cancel requests seen
}

const cancelRequestCode = 80877102

func newLateRelay(t *testing.T, c config.Connection, early bool, delay time.Duration) *lateRelay {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	r := &lateRelay{ln: ln, server: net.JoinHostPort(c.Host, strconv.Itoa(c.EffectivePort())), early: early, delay: delay}
	t.Cleanup(func() { ln.Close() })
	go func() {
		for {
			client, err := ln.Accept()
			if err != nil {
				return
			}
			go r.serve(client)
		}
	}()
	return r
}

func (r *lateRelay) serve(client net.Conn) {
	defer client.Close()
	head := make([]byte, 8) // length and code of the first message
	if _, err := io.ReadFull(client, head); err != nil {
		return
	}
	if binary.BigEndian.Uint32(head[4:]) != cancelRequestCode {
		server, err := net.Dial("tcp", r.server)
		if err != nil {
			return
		}
		defer server.Close()
		if _, err := server.Write(head); err != nil {
			return
		}
		go func() { io.Copy(server, client); server.(*net.TCPConn).CloseWrite() }()
		io.Copy(client, server)
		return
	}
	request := make([]byte, binary.BigEndian.Uint32(head))
	copy(request, head)
	if _, err := io.ReadFull(client, request[8:]); err != nil {
		return
	}
	r.requests.Add(1)
	if r.early {
		client.Close()
	}
	time.Sleep(r.delay)
	if server, err := net.Dial("tcp", r.server); err == nil {
		server.Write(request)
		io.Copy(io.Discard, server) // the server hangs up when it has dealt with the request
		server.Close()
	}
}

// testServer is the server of the integration tests, without TLS (the relay has to read the first message).
func testServer(t *testing.T) config.Connection {
	t.Helper()
	if os.Getenv("MANYDB_INTEGRATION") != "1" {
		t.Skip("set MANYDB_INTEGRATION=1")
	}
	url := os.Getenv("MANYDB_TEST_URL_POSTGRES")
	if url == "" {
		url = "postgresql://manydb:manydb@127.0.0.1:55432/manydb"
	}
	c, err := config.ParseURL(url)
	if err != nil {
		t.Fatal(err)
	}
	c.SSLMode = "disable"
	return c
}

// openVia opens a session through relay (nil: straight to the server) with the given server settings.
func openVia(t *testing.T, c config.Connection, relay *lateRelay, settings map[string]string) db.Session {
	t.Helper()
	if relay != nil {
		host, port, _ := net.SplitHostPort(relay.ln.Addr().String())
		c.Host = host
		c.Port, _ = strconv.Atoi(port)
	}
	c.Options = settings
	d, err := db.Lookup("postgres")
	if err != nil {
		t.Fatal(err)
	}
	s, err := d.Open(context.Background(), c, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	return s
}

// lateTables makes a 200,000-row table and a one-row-per-worker table, dropped when the test ends.
func lateTables(t *testing.T, c config.Connection) (big, small string) {
	t.Helper()
	s := openVia(t, c, nil, nil)
	big, small = tempName(), tempName()+"_s"
	for _, q := range []string{
		"CREATE TABLE " + big + " (id int PRIMARY KEY, v text)",
		"INSERT INTO " + big + " SELECT g, repeat('x', 200) FROM generate_series(1, 200000) g",
		"CREATE TABLE " + small + " (id int PRIMARY KEY, n int)",
		"INSERT INTO " + small + " SELECT g, 0 FROM generate_series(0, 99) g",
	} {
		if _, err := s.Exec(context.Background(), q, 0); err != nil {
			t.Fatal(err)
		}
	}
	t.Cleanup(func() {
		s.Exec(context.Background(), "DROP TABLE "+big, 0)
		s.Exec(context.Background(), "DROP TABLE "+small, 0)
	})
	return big, small
}

// slowRows is a result of 9 KB rows, one every 10 ms: each row fills the server's send buffer, so rows arrive as they
// are made and the statement is still running whenever it is cut.
const slowRows = "SELECT g, repeat('x', 9000), pg_sleep(0.01) FROM generate_series(1, 100000) g"

// hidden makes a server that does not show what its backends run, as a pooler hides them: no result can be stopped
// from a second connection, every one is stopped with a cancel request and its connection given up.
var hidden = map[string]string{"track_activities": "off"}

// The statement after a cut result, a closed open result and an open result closed after a further page, however
// late a cancel request arrives: none is stopped, and a connection that was sent a cancel request is not used again.
// 8 workers with one result each per case; MANYDB_TEST_WORKERS and MANYDB_TEST_ROUNDS set other numbers (32 and 32
// make 1,024 results a case in about ten minutes).
func TestIntegrationLateCancelRequestNeverStopsTheNextStatement(t *testing.T) {
	c := testServer(t)
	big, small := lateTables(t, c)
	workers, rounds := 8, 1
	if n, _ := strconv.Atoi(os.Getenv("MANYDB_TEST_WORKERS")); n > 0 && n <= 100 {
		workers = n
	}
	if n, _ := strconv.Atoi(os.Getenv("MANYDB_TEST_ROUNDS")); n > 0 {
		rounds = n
	}
	for _, tc := range []struct {
		name     string
		relay    bool
		early    bool
		delay    time.Duration
		settings map[string]string
	}{
		{"straight to the server", false, false, 0, nil},
		{"relayed at once", true, false, 0, nil},
		{"answered first, delivered at once", true, true, 0, nil},
		{"delivered after 300 ms", true, false, 300 * time.Millisecond, nil},
		{"answered first, delivered after 300 ms", true, true, 300 * time.Millisecond, nil},
		{"delivered after 2 s", true, false, 2 * time.Second, nil},
		{"answered first, delivered after 2 s", true, true, 2 * time.Second, nil},
		{"cancel requests only, answered first, delivered at once", true, true, 0, hidden},
		{"cancel requests only, delivered after 300 ms", true, false, 300 * time.Millisecond, hidden},
		{"cancel requests only, answered first, delivered after 300 ms", true, true, 300 * time.Millisecond, hidden},
		{"cancel requests only, answered first, delivered after 2 s", true, true, 2 * time.Second, hidden},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var stopped, kept, results, refused atomic.Int64
			var wg sync.WaitGroup
			for w := 0; w < workers; w++ {
				var relay *lateRelay
				if tc.relay {
					relay = newLateRelay(t, c, tc.early, tc.delay) // one each: a write closes the open results of its server
				}
				s := openVia(t, c, relay, tc.settings)
				wg.Add(1)
				go func() {
					defer wg.Done()
					ctx := context.Background()
					// long enough to be running when a request that is still on its way arrives
					after := fmt.Sprintf("%.3f", (tc.delay + 250*time.Millisecond).Seconds())
					if tc.delay == 0 {
						after = "0.03"
					}
					for i := 0; i < rounds; i++ {
						cut, limit := slowRows, 2
						if tc.delay == 0 && i%2 == 0 { // a table read at full speed
							cut, limit = "SELECT * FROM "+big, 1+i%300
						}
						cut = "SELECT pg_backend_pid(), q.* FROM (" + cut + ") q"
						var pid any
						switch kind := (w + i) % 3; kind {
						case 0:
							res, err := s.Exec(ctx, cut, limit)
							if lost(err) {
								refused.Add(1)
								continue
							}
							if err != nil || !res.Truncated || len(res.Rows) != limit {
								t.Errorf("worker %d, cut result %d: %v", w, i, err)
								return
							}
							pid = res.Rows[0][0]
						default:
							res, cur, err := db.ExecCursor(ctx, s, cut, limit)
							if lost(err) {
								refused.Add(1)
								continue
							}
							if err != nil || cur == nil || !res.Truncated || len(res.Rows) != limit {
								t.Errorf("worker %d, open result %d: %v, cursor %v", w, i, err, cur != nil)
								return
							}
							pid = res.Rows[0][0]
							if kind == 2 {
								// without a relay the workers share a server, and a write of one closes the open results of all
								if page, err := cur.Next(ctx, 2); err != nil && !lost(err) || err == nil && len(page.Rows) != 2 {
									t.Errorf("worker %d, the next page of open result %d: %v", w, i, err)
									return
								}
							}
							cur.Close()
						}
						results.Add(1)
						next := "SELECT pg_backend_pid(), pg_sleep(" + after + ")"
						if i%2 == 1 {
							next = fmt.Sprintf("UPDATE %s SET n = n + 1 FROM (SELECT pg_sleep(%s)) wait WHERE id = %d RETURNING pg_backend_pid()", small, after, w) // one sleep whatever the plan
						}
						res, err := s.Exec(ctx, next, 0)
						if lost(err) {
							refused.Add(1)
							continue
						}
						if err != nil {
							stopped.Add(1)
							t.Errorf("worker %d: the statement after result %d failed: %v", w, i, err)
							continue
						}
						if len(res.Rows) == 1 && res.Rows[0][0] == pid {
							kept.Add(1)
						}
					}
				}()
			}
			wg.Wait()
			if tc.settings != nil && kept.Load() > 0 {
				t.Errorf("%d connections were used again after a cancel request was sent for them", kept.Load())
			}
			if n := refused.Load(); n > int64(workers*rounds)/2 {
				t.Errorf("%d statements had no connection", n)
			}
			t.Logf("%d results, each followed at once by a statement: %d of those were stopped; %d ran on the connection of the result; %d statements had no connection", results.Load(), stopped.Load(), kept.Load(), refused.Load())
		})
	}
}

// lost reports a statement that failed for want of a connection, not because it was stopped: with many workers the
// cases that log in again after every result bring the server (or what forwards its port) to refuse and drop
// connections, and that is not what these tests are about. A stopped statement says so (57014).
func lost(err error) bool {
	return err != nil && !strings.Contains(err.Error(), "57014")
}

// The server ends a statement by its own statement_timeout with the SQLSTATE a cancel request gives. A result that
// ended that way is over: it must not be sent a cancel request, which would stop the next statement instead, and a
// cancel request that did go out (where the result cannot be stopped another way) means its connection is given up.
func TestIntegrationServerTimeoutIsNotACancelRequest(t *testing.T) {
	c := testServer(t)
	big, small := lateTables(t, c)
	ctx := context.Background()
	nexts := []string{
		"SELECT pg_sleep(0.7), 'the statement after'",
		"UPDATE " + small + " SET n = n + 1 FROM (SELECT pg_sleep(0.7)) wait WHERE id = 1", // one sleep whatever the plan
	}
	with := func(settings map[string]string, timeout string) map[string]string {
		out := map[string]string{"statement_timeout": timeout}
		for k, v := range settings {
			out[k] = v
		}
		return out
	}
	open := func(t *testing.T, s db.Session) db.Cursor {
		res, cur, err := db.ExecCursor(ctx, s, "SELECT * FROM "+big+" ORDER BY id", 50)
		if err != nil || cur == nil || len(res.Rows) != 50 {
			t.Fatalf("open result: %v, cursor %v", err, cur != nil)
		}
		time.Sleep(1300 * time.Millisecond) // the server's timeout ends the statement meanwhile
		return cur
	}
	for i, settings := range []map[string]string{nil, hidden} {
		how := map[bool]string{false: "", true: ", cancel requests only"}[settings != nil]
		// Load more after the timeout: the rows already sent arrive, then the page fails. The statement is over, so it
		// is not stopped at all.
		t.Run("a failed page"+how, func(t *testing.T) {
			relay := newLateRelay(t, c, true, 300*time.Millisecond)
			s := openVia(t, c, relay, with(settings, "1000"))
			cur := open(t, s)
			var err error
			for page := 0; err == nil; page++ {
				if page > 400 {
					t.Fatal("no page failed after the statement timeout")
				}
				_, err = cur.Next(ctx, 1000)
			}
			if _, err := s.Exec(ctx, nexts[i], 0); err != nil {
				t.Errorf("the statement after the failed page: %v", err)
			}
			if n := relay.requests.Load(); n != 0 {
				t.Errorf("%d cancel requests were sent for a statement that was over", n)
			}
		})
		t.Run("closed after the timeout"+how, func(t *testing.T) {
			s := openVia(t, c, newLateRelay(t, c, true, 300*time.Millisecond), with(settings, "1000"))
			open(t, s).Close()
			if _, err := s.Exec(ctx, nexts[1-i], 0); err != nil {
				t.Errorf("the statement after the closed result: %v", err)
			}
		})
		// a cut result whose statement the timeout ends (after 400 ms) while a cancel request is on its way (500 ms)
		t.Run("cut, then the timeout"+how, func(t *testing.T) {
			s := openVia(t, c, newLateRelay(t, c, true, 500*time.Millisecond), with(settings, "400"))
			if res, err := s.Exec(ctx, slowRows, 2); err != nil || !res.Truncated {
				t.Fatalf("cut result: %v", err)
			}
			if _, err := s.Exec(ctx, strings.Replace(nexts[i], "0.7", "0.3", 1), 0); err != nil {
				t.Errorf("the statement after the cut result: %v", err)
			}
		})
	}
}

// A page that reads the result to its end while it is being given up: the result is whole, but it was stopped, and
// where that takes a cancel request the request is on its way.
func TestIntegrationWholeResultThatWasStopped(t *testing.T) {
	c := testServer(t)
	ctx := context.Background()
	for _, settings := range []map[string]string{nil, hidden} {
		s := openVia(t, c, newLateRelay(t, c, true, 500*time.Millisecond), settings)
		// 60 rows; after the first page one every 20 ms
		res, cur, err := db.ExecCursor(ctx, s, "SELECT g, repeat('x', 9000), CASE WHEN g > 51 THEN pg_sleep(0.02) END FROM generate_series(1, 60) g", 50)
		if err != nil || cur == nil || len(res.Rows) != 50 {
			t.Fatalf("open result: %v, cursor %v", err, cur != nil)
		}
		short, stop := context.WithTimeout(ctx, 60*time.Millisecond) // given up while the last rows arrive
		cur.Next(short, 1000)
		stop()
		if _, err := s.Exec(ctx, "SELECT pg_sleep(0.8)", 0); err != nil {
			t.Errorf("the statement after the result (settings %v): %v", settings, err)
		}
	}
}

// A cut result whose caller gives up while the rest is being stopped: pgx then sends a cancel request of its own.
func TestIntegrationCutWhileTheCallerGivesUp(t *testing.T) {
	c := testServer(t)
	for _, settings := range []map[string]string{nil, hidden} {
		s := openVia(t, c, newLateRelay(t, c, true, 300*time.Millisecond), settings)
		ctx := context.Background()
		if _, err := s.Exec(ctx, "SELECT 1", 0); err != nil {
			t.Fatal(err)
		}
		short, stop := context.WithTimeout(ctx, 150*time.Millisecond) // the first page is there after 30 ms
		res, err := s.Exec(short, slowRows, 2)
		stop()
		if err != nil || !res.Truncated {
			t.Fatalf("cut result: %v", err)
		}
		if _, err := s.Exec(ctx, "SELECT pg_sleep(0.6)", 0); err != nil {
			t.Errorf("the statement after the cut result (settings %v): %v", settings, err)
		}
	}
}
