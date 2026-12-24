package mssql

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"sync"

	gomssql "github.com/microsoft/go-mssqldb"
	"github.com/microsoft/go-mssqldb/msdsn"

	"manydb/internal/db"
)

// What a statement says besides its rows (PRINT, RAISERROR up to severity 10, SET STATISTICS) comes in between the answers of
// the server. The driver hands such a message to its logger, with the context of the statement: that one says who collects it.
// The number of rows of every part of the statement comes the same way.

func init() { gomssql.SetContextLogger(messageLog{}) }

type messageLog struct{}

func (messageLog) Log(ctx context.Context, category msdsn.Log, msg string) {
	m, ok := ctx.Value(messagesKey{}).(*messages)
	if !ok {
		return
	}
	switch category {
	case msdsn.LogMessages:
		m.add(msg)
	case msdsn.LogRows: // "(Rows affected: 2)", inside a procedure "(2 rows affected)"
		if n, err := strconv.ParseInt(strings.Trim(msg, "(Rows affected: )"), 10, 64); err == nil {
			m.mu.Lock()
			m.rows += n
			m.mu.Unlock()
		}
	}
}

type messagesKey struct{}

// maxMessages is how many bytes of messages one statement keeps: a loop can print any number.
const maxMessages = 128 << 10

type messages struct {
	mu   sync.Mutex // the driver reads the answer in a goroutine
	text strings.Builder
	n    int
	left int // messages that found no room
	rows int64
}

func (m *messages) add(msg string) {
	for _, own := range []string{"Changed database context to ", "Changed language setting to ", "The statement has been terminated."} { // the server's own, with a USE, and next to every error
		if strings.HasPrefix(msg, own) {
			return
		}
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.left > 0 || m.n > 0 && m.text.Len()+len(msg) > maxMessages {
		m.left++
		return
	}
	if m.n > 0 {
		m.text.WriteByte('\n')
	}
	m.text.WriteString(strings.ReplaceAll(msg, "\r\n", "\n"))
	m.n++
}

func (m *messages) String() string {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := m.text.String()
	if m.left > 0 {
		out += fmt.Sprintf("\n(%d more messages are not shown)", m.left)
	}
	return out
}

func collectMessages(ctx context.Context) (context.Context, func() string) {
	m := &messages{}
	return context.WithValue(ctx, messagesKey{}, m), m.String
}

// counted is sqlbase's Counted for a statement that runs with the context of collectMessages.
func counted(ctx context.Context) func() int64 {
	m, ok := ctx.Value(messagesKey{}).(*messages)
	if !ok {
		return nil
	}
	return func() int64 {
		m.mu.Lock()
		defer m.mu.Unlock()
		return m.rows
	}
}

func refuse(stmt string) error {
	if line, ok := db.GoCount(stmt); ok {
		return fmt.Errorf("%s is not supported: manydb runs a batch once. This statement was not sent. Write GO without the number and run the batch again, or put it in a WHILE loop", line)
	}
	return nil
}
