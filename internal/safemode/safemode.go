// Package safemode decides whether a statement batch needs confirmation or a password.
package safemode

import "fmt"

type Level string

const (
	Silent Level = "silent"
	Alert1 Level = "alert1"
	Alert2 Level = "alert2"
	Safe1  Level = "safe1"
	Safe2  Level = "safe2"
)

var All = []Level{Silent, Alert1, Alert2, Safe1, Safe2}

// Parse accepts the level names; "" is Silent. An unknown value returns Safe2 with the error,
// so a caller that ignores the error fails closed (asks for the password) instead of open.
func Parse(s string) (Level, error) {
	if s == "" {
		return Silent, nil
	}
	for _, l := range All {
		if string(l) == s {
			return l, nil
		}
	}
	return Safe2, fmt.Errorf("unknown safe mode %q (want silent|alert1|alert2|safe1|safe2)", s)
}

func (l Level) Label() string {
	return map[Level]string{Silent: "Silent Mode", Alert1: "Alert Mode 1", Alert2: "Alert Mode 2", Safe1: "Safe Mode 1", Safe2: "Safe Mode 2"}[l]
}

// Stricter is the level that asks for everything that a or b asks for.
func Stricter(a, b Level) Level {
	asks := func(l Level, readOnly bool) int {
		switch confirm, password := l.Gate(readOnly); {
		case password:
			return 2
		case confirm:
			return 1
		}
		return 0
	}
	switch reads, writes := asks(a, true)-asks(b, true), asks(a, false)-asks(b, false); {
	case reads >= 0 && writes >= 0:
		return a
	case reads <= 0 && writes <= 0:
		return b
	}
	return Safe1 // Alert Mode 1 confirms reads, Safe Mode 2 wants the password for writes
}

// Gate says what the user must do before the batch is sent.
// readOnly means every statement is SELECT/EXPLAIN/SHOW-like (see db.IsReadOnly).
func (l Level) Gate(readOnly bool) (confirm, password bool) {
	switch l {
	case Alert1:
		return true, false
	case Alert2:
		return !readOnly, false
	case Safe1:
		return true, true
	case Safe2:
		return !readOnly, !readOnly
	}
	return false, false
}
