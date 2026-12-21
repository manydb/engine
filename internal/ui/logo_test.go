package ui

import (
	"testing"
	"unicode/utf8"
)

// The banner draws Mark beside Logo line by line: Mark is one row shorter (the last Logo row is only the tail
// of the y), every Mark row is exactly markW cells, and every Logo row is as wide as logoW says.
func TestMarkMatchesBanner(t *testing.T) {
	if len(Mark) != len(Logo)-1 {
		t.Fatalf("Mark has %d rows, Logo %d", len(Mark), len(Logo))
	}
	for i, r := range Mark {
		if n := utf8.RuneCountInString(r); n != markW {
			t.Errorf("Mark row %d is %d cells, want %d", i, n, markW)
		}
	}
	for i, r := range Logo {
		if n := utf8.RuneCountInString(r); n != logoW-markW-3 {
			t.Errorf("Logo row %d is %d cells, want %d", i, n, logoW-markW-3)
		}
	}
}
