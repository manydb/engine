package mssql

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"io"
	"net"
	"strconv"
	"strings"
	"testing"
	"unicode/utf16"

	"manydb/internal/config"
	"manydb/internal/db"
	"manydb/internal/db/sqlbase"
)

// wire is as much of a SQL Server as a login and statements without rows need: say gives the tokens that answer a batch.
func wire(t *testing.T, say func(batch string) []byte) config.Connection {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { l.Close() })
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			go func() {
				defer c.Close()
				var text []byte
				for {
					h := make([]byte, 8)
					if _, err := io.ReadFull(c, h); err != nil {
						return
					}
					body := make([]byte, int(binary.BigEndian.Uint16(h[2:]))-8)
					if _, err := io.ReadFull(c, body); err != nil {
						return
					}
					if text = append(text, body...); h[1]&1 == 0 { // more packets of this message
						continue
					}
					var out []byte
					switch h[0] {
					case 0x12: // PRELOGIN: a version, and no encryption
						out = []byte{0, 0, 11, 0, 6, 1, 0, 17, 0, 1, 0xff, 16, 0, 0, 0, 0, 0, 2}
					case 0x10: // LOGIN7
						ack := append([]byte{1, 0x74, 0, 0, 4}, short("fake")...)
						ack = append(ack, 16, 0, 0, 0)
						out = append(append([]byte{0xAD, byte(len(ack)), 0}, ack...), done(0, 0)...)
					default: // SQL batch: headers, then the text
						u := make([]uint16, 0, len(text)/2)
						for b := text[binary.LittleEndian.Uint32(text):]; len(b) > 1; b = b[2:] {
							u = append(u, binary.LittleEndian.Uint16(b))
						}
						out = say(string(utf16.Decode(u)))
					}
					text = nil
					p := []byte{4, 1, 0, 0, 0, 0, 1, 0}
					binary.BigEndian.PutUint16(p[2:], uint16(8+len(out)))
					c.Write(append(p, out...))
				}
			}()
		}
	}()
	host, port, _ := net.SplitHostPort(l.Addr().String())
	n, _ := strconv.Atoi(port)
	return config.Connection{Name: "wire", Driver: config.MSSQL, Host: host, Port: n, User: "sa", Password: "x", SSLMode: "disable"}
}

func ucs2(s string) (out []byte) {
	for _, u := range utf16.Encode([]rune(s)) {
		out = binary.LittleEndian.AppendUint16(out, u)
	}
	return out
}

func short(s string) []byte { return append([]byte{byte(len(s))}, ucs2(s)...) }

// says is an INFO token (0xAB) or an ERROR token (0xAA).
func says(token byte, number int, class byte, msg string) []byte {
	var b bytes.Buffer
	binary.Write(&b, binary.LittleEndian, int32(number))
	b.Write([]byte{1, class})
	binary.Write(&b, binary.LittleEndian, uint16(len(msg)))
	b.Write(ucs2(msg))
	b.Write(short("srv"))
	b.Write(short(""))
	binary.Write(&b, binary.LittleEndian, int32(1))
	return append([]byte{token, byte(b.Len()), byte(b.Len() >> 8)}, b.Bytes()...)
}

func done(status uint16, rows uint64) []byte {
	out := binary.LittleEndian.AppendUint16([]byte{0xFD}, status)
	return binary.LittleEndian.AppendUint64(append(out, 0, 0), rows)
}

// The messages go from the bytes of the server through the driver to the result of the statement they belong to.
func TestMessagesOnTheWire(t *testing.T) {
	const more, failed, count = 1, 2, 0x10
	c := wire(t, func(batch string) []byte {
		switch {
		case strings.HasPrefix(batch, "PRINT 'only"):
			return append(says(0xAB, 0, 0, "only print"), done(0, 0)...)
		case strings.HasPrefix(batch, "DECLARE"):
			return bytes.Join([][]byte{done(more|count, 1), says(0xAB, 0, 0, "step 1"), done(more|count, 1), says(0xAB, 0, 0, "step 2"), done(0, 0)}, nil)
		case strings.HasPrefix(batch, "UPDATE"):
			return append(says(0xAB, 50000, 10, "note"), done(count, 2)...)
		case strings.HasPrefix(batch, "PRINT 'before"):
			return bytes.Join([][]byte{says(0xAB, 0, 0, "before"), says(0xAA, 50000, 16, "boom"), says(0xAB, 3621, 0, "The statement has been terminated."), done(failed, 0)}, nil)
		}
		return done(0, 0)
	})
	pool, err := openPool(ctx, c, nil, "")
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	s := sqlbase.New(engine, c, sqlbase.NewSQL(pool, opts), "", "db", "dbo")
	for _, x := range [][2]string{
		{"PRINT 'only print'", "Statement executed\nonly print"},
		{"SET NOCOUNT ON", "Statement executed"}, // nothing is left over from the one before
		{"DECLARE @i int = 0; WHILE @i < 2 BEGIN SET @i += 1; PRINT concat('step ', @i); END", "Statement executed\nstep 1\nstep 2"},
		{"UPDATE t SET a = 1", "2 rows affected\nnote"},
	} {
		if res, err := s.Exec(ctx, x[0], 0); err != nil || res.Message != x[1] {
			t.Errorf("%s: %v %+v", x[0], err, res)
		}
	}
	if _, err := s.Exec(ctx, "PRINT 'before'; RAISERROR('boom', 16, 1)", 0); err == nil || !strings.Contains(err.Error(), "boom") || !strings.HasSuffix(err.Error(), "\nprinted before the error:\nbefore") {
		t.Errorf("%v", err)
	}
	if _, err := s.Exec(ctx, "SELECT 1 a\nGO 3\nSELECT 2 b", 0); err == nil || !strings.HasPrefix(err.Error(), "GO 3 is not supported") {
		t.Errorf("%v", err)
	}
}

// ints is a result with one int column: its header, its rows, and the DONE token with their number.
func ints(status uint16, name string, vals ...int32) []byte {
	out := append([]byte{0x81, 1, 0, 0, 0, 0, 0, 0, 0, 0x38}, short(name)...)
	for _, v := range vals {
		out = binary.LittleEndian.AppendUint32(append(out, 0xD1), uint32(v))
	}
	return append(out, done(status|0x10, uint64(len(vals)))...)
}

// #925: what the server answers decides what is shown, not the first word: T-SQL needs no ; between statements.
func TestResultsOnTheWire(t *testing.T) {
	const more, count = 1, 0x10
	answers := map[string][][]byte{
		"PRINT 'a'\nSELECT 1 AS a":                            {says(0xAB, 0, 0, "a"), done(more, 0), ints(0, "a", 1)},
		"SET NOCOUNT ON\nSELECT 1 AS a":                       {done(more, 0), ints(0, "a", 1)},
		"SELECT 1 AS a\nSELECT 2 AS b":                        {ints(more, "a", 1), ints(0, "b", 2)},
		"UPDATE t SET a = 1\nSELECT a FROM t":                 {done(more|count, 3), ints(0, "a", 1, 1, 1)},
		"PRINT 'x' UPDATE t SET a = 1 PRINT 'y'":              {says(0xAB, 0, 0, "x"), done(more, 0), done(more|count, 3), says(0xAB, 0, 0, "y"), done(0, 0)},
		"FETCH NEXT FROM c":                                   {ints(0, "a", 7)},
		"SET NOCOUNT ON":                                      {done(0, 0)},
		"PRINT 'a'\nSELECT a FROM t PRINT 'b'\nSELECT 5 AS b": {says(0xAB, 0, 0, "a"), done(more, 0), ints(more, "a", 1, 2, 3, 4), says(0xAB, 0, 0, "b"), done(more, 0), ints(0, "b", 5)},
	}
	c := wire(t, func(batch string) []byte {
		if a, ok := answers[batch]; ok {
			return bytes.Join(a, nil)
		}
		return done(0, 0)
	})
	pool, err := openPool(ctx, c, nil, "")
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	s := sqlbase.New(engine, c, sqlbase.NewSQL(pool, opts), "", "db", "dbo")
	for stmt, want := range map[string]string{
		"PRINT 'a'\nSELECT 1 AS a":                            `"a" [[1]]`,
		"SET NOCOUNT ON\nSELECT 1 AS a":                       `"" [[1]]`,
		"SELECT 1 AS a\nSELECT 2 AS b":                        `"" [[1]] [[2]]`,
		"UPDATE t SET a = 1\nSELECT a FROM t":                 `"3 rows affected" [[1] [1]] cut`,
		"PRINT 'x' UPDATE t SET a = 1 PRINT 'y'":              `"3 rows affected\nx\ny"`,
		"FETCH NEXT FROM c":                                   `"" [[7]]`,
		"SET NOCOUNT ON":                                      `"Statement executed"`,
		"PRINT 'a'\nSELECT a FROM t PRINT 'b'\nSELECT 5 AS b": `"a\nb" [[1] [2]] cut [[5]]`,
	} {
		res, err := s.Exec(ctx, stmt, 2)
		if err != nil {
			t.Errorf("%s: %v", stmt, err)
			continue
		}
		got := strconv.Quote(res.Message)
		for _, r := range append([]*db.Result{res}, res.More...) {
			if r.HasRows {
				got += fmt.Sprint(" ", r.Rows)
			}
			if r.Truncated {
				got += " cut"
			}
		}
		if got != want {
			t.Errorf("%s\n got %s\nwant %s", stmt, got, want)
		}
	}
}
