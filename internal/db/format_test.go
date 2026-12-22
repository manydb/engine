package db

import (
	"testing"
	"time"
)

// ClickHouse DateTime64(9), Oracle TIMESTAMP(9) and DuckDB TIMESTAMP_NS hold nanoseconds.
func TestTimesKeepTheirNanoseconds(t *testing.T) {
	v := time.Date(2024, 5, 6, 7, 8, 9, 123456789, time.UTC)
	if got := FormatValue(v); got != "2024-05-06 07:08:09.123456789" {
		t.Errorf("shown as %s", got)
	}
	if got := PG.Literal(v); got != "'2024-05-06 07:08:09.123456789'" {
		t.Errorf("previewed as %s", got)
	}
	if got := FormatValue(v.Truncate(time.Second)); got != "2024-05-06 07:08:09" {
		t.Errorf("whole seconds: %s", got)
	}
}
