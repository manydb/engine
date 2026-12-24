package db

import (
	"encoding/json"
	"strings"
)

// A CSV file, and a Parquet file for this, has no type for the _id of a MongoDB document: 24 hexadecimal digits stand for an
// ObjectId, 5 for a number, {"a":1} for a document. A text that reads as one of them stands in double quotes, as in JSON.

// IDText is the text s, which is the _id of a document, as such a file has it; null is what stands for NULL there.
func IDText(s, null string) string {
	if t := strings.TrimSpace(s); t != "" && s != null && !json.Valid([]byte(s)) && !IsObjectID(t) {
		return s
	}
	var b strings.Builder
	e := json.NewEncoder(&b)
	e.SetEscapeHTML(false)
	e.Encode(s) // a string cannot fail
	return strings.TrimSuffix(b.String(), "\n")
}

// QuotedID is the value of a cell that IDText put in quotes, ok false for any other.
func QuotedID(cell string) (v DocValue, ok bool) {
	return DocValue(cell), strings.HasPrefix(cell, `"`) && json.Valid([]byte(cell))
}

// IsObjectID: s is the text of a MongoDB ObjectId, 24 hexadecimal digits.
func IsObjectID(s string) bool {
	return len(s) == 24 && strings.Trim(s, "0123456789abcdefABCDEF") == ""
}
