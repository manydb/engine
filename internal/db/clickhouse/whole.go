package clickhouse

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"math"
	"regexp"
	"strconv"
	"time"

	ch "github.com/ClickHouse/clickhouse-go/v2"
	chdriver "github.com/ClickHouse/clickhouse-go/v2/lib/driver"
)

// A query that is killed after it computed its last row can end like a whole one, without the blocks that were still
// waiting to be sent. The protocol says how many rows were sent, not how many there are. But a LIMIT counts the rows that
// reach it, before they wait, and that count is sent at the end. So a query without a LIMIT gets one that nothing reaches,
// from the setting of that name. The count can be too high for a result that is whole (a DISTINCT after a sort), so
// it is only the reason to look into the server's log of queries, which knows the rows of the result.

const noLimit = math.MaxInt64 / 2

var (
	limitWordRe = regexp.MustCompile(`(?i)\b(limit|offset|top|fetch)\b`)
	lastLimitRe = regexp.MustCompile(`(?is)\blimit\s+(\d+)(?:\s+offset\s+(\d+))?(?:\s+settings\s[^()]*)?[\s;]*$`)
)

const codeUnknownSetting, codeBadLimit = 115, 440

// ending is what is known about the end of one query.
type ending struct {
	id            string
	limit, offset uint64 // limit 0: not known, so nothing is checked
	info          ch.ProfileInfo
}

// queryNoted is conn.Query that notes how the query ends.
func (s *session) queryNoted(ctx context.Context, conn chdriver.Conn, sql string, args ...any) (chdriver.Rows, *ending, error) {
	start := func(e *ending, set ch.Settings) (chdriver.Rows, *ending, error) {
		id := make([]byte, 16)
		rand.Read(id)
		e.id = "manydb-" + hex.EncodeToString(id)
		rows, err := conn.Query(ch.Context(ctx, ch.WithQueryID(e.id), ch.WithSettings(set), ch.WithProfileInfo(func(p *ch.ProfileInfo) { e.info = *p })), sql, args...)
		return rows, e, err
	}
	words := limitWordRe.FindAllString(sql, 3)
	if m := lastLimitRe.FindStringSubmatch(sql); m != nil && (len(words) == 1 || len(words) == 2 && m[2] != "") {
		e := &ending{}
		e.limit, _ = strconv.ParseUint(m[1], 10, 64)
		e.offset, _ = strconv.ParseUint(m[2], 10, 64)
		return start(e, nil)
	}
	if len(words) > 0 || !queryRe.MatchString(sql) || !s.mayCount(ctx, conn) {
		return start(&ending{}, nil)
	}
	rows, e, err := start(&ending{limit: noLimit}, ch.Settings{"limit": strconv.Itoa(noLimit)})
	var ex *ch.Exception
	if errors.As(err, &ex) && (ex.Code == codeReadonly || ex.Code == codeSettingConstraint || ex.Code == codeUnknownSetting || ex.Code == codeBadLimit) { // refused before the first row
		if ex.Code != codeBadLimit { // that one is about the statement, the others about the account or the server
			s.setCount(false)
		}
		return start(&ending{}, nil)
	}
	return rows, e, err
}

// mayCount: not where the account has a limit of its own in that setting, which ours would lift.
func (s *session) mayCount(ctx context.Context, conn chdriver.Conn) bool {
	s.mu.RLock()
	known := s.count
	s.mu.RUnlock()
	if known != nil {
		return *known
	}
	var value string
	if err := conn.QueryRow(ctx, "SELECT value FROM system.settings WHERE name = 'limit'").Scan(&value); err != nil {
		return false // asked again next time
	}
	s.setCount(value == "0")
	return value == "0"
}

func (s *session) setCount(v bool) {
	s.mu.Lock()
	s.count = &v
	s.mu.Unlock()
}

var setLimitRe = regexp.MustCompile(`(?is)^` + chWS + `set\b.*\blimit\b`)

// whole is an error when the query ended without an error but the server had more rows than it sent. It needs the log of
// queries for that: an account that may not read it, or not have it written out, gets no error.
func (s *session) whole(ctx context.Context, conn chdriver.Conn, e *ending) error {
	sent, before := e.info.Rows, e.info.RowsBeforeLimit
	if e.limit == 0 || sent >= e.limit || before <= e.offset || before-e.offset <= sent {
		return nil
	}
	ctx, cancel := context.WithTimeout(untimed{ctx}, 10*time.Second)
	defer cancel()
	ctx = untimed{ctx}
	conn.Exec(ctx, "SYSTEM FLUSH LOGS")
	var rows uint64
	if err := conn.QueryRow(ctx, "SELECT result_rows FROM system.query_log WHERE event_date >= yesterday() AND query_id = '"+e.id+"' AND type = 'QueryFinish' LIMIT 1").Scan(&rows); err != nil || rows <= sent {
		return nil
	}
	return fmt.Errorf("the query was stopped on the server: only %d of its %d rows arrived, so the result is not complete", sent, rows)
}
