package db

import (
	"context"
	"errors"
)

// RowStreamer is implemented by sessions that can read all rows of a table in one go, for a whole-table export. Pages of
// a table that others write to can repeat rows and leave others out, and without a key they have no order to page by.
//
// StreamRows reads every row q selects and hands them to each in turn, StreamBatch rows or fewer at a time.
//   - q.ObjRef, Filters and Columns count as they do for Rows. Limit, Offset, Seek and Key are ignored.
//   - q.Sort is the order of the rows. Without it they come as the server reads them. A driver that cannot keep the order
//     and still read each row once while others write leaves the order out.
//   - A row that is there all the time comes once. What others add, change or remove meanwhile may or may not be seen.
//   - each is called one batch after another, never at the same time, and at least once: a table without rows gives one
//     Result with the columns and no rows. A Result is not used again by the driver, so each may keep or change it (the
//     guard masks it in place). Columns are the same in every batch; documents that bring new
//     fields add theirs at the end.
//   - An error of each ends the read and is returned as it is.
//   - An error in the middle is returned after the batches before it were handed out, also when the server ended the
//     statement or the connection: nil means that every row was read. What was written until then is incomplete.
//   - When ctx ends, the statement is stopped on the server too and the error is that of ctx (errors.Is).
//   - ErrNoStream means that this table cannot be read this way; each was not called, and the caller pages.
//
// The driver sees to it that a time limit the server has for one statement does not end a read that pages would have
// survived, and that a read which waits for each does not keep others from writing longer than the engine makes it.
type RowStreamer interface {
	StreamRows(ctx context.Context, q RowQuery, each func(*Result) error) error
}

// StreamBatch is how many rows StreamRows hands out at a time.
const StreamBatch = 1000

// ErrNoStream is the answer of StreamRows for a table that has to be paged through.
var ErrNoStream = errors.New("this table cannot be read in one go")

// StreamRows is sess.StreamRows where sess has it, else ErrNoStream.
func StreamRows(ctx context.Context, sess Session, q RowQuery, each func(*Result) error) error {
	if s, ok := sess.(RowStreamer); ok {
		return s.StreamRows(ctx, q, each)
	}
	return ErrNoStream
}
