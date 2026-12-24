package dynamodb

import (
	"bytes"
	"math/big"
	"strings"

	"github.com/aws/aws-sdk-go-v2/service/dynamodb/types"

	"manydb/internal/db"
)

// searches: with these operators a filter on any column looks for a value anywhere in an item, at any depth. A
// FilterExpression cannot say that: it needs the path of every value, has none for "each element of a list", and is limited
// to 4 KB. DynamoDB reads, and bills, the same items with a filter and without, so they are searched here.
// shortcut: with "or" between several filters the server filters, by the attributes themselves (anyCond).
func searches(op string) bool {
	switch op {
	case "=", "<>", "Contains", "Not contains", "Has prefix":
		return true
	}
	return false
}

// found is the page of the items that hold what the plan searches for.
func (p *readPlan) found(items []map[string]types.AttributeValue, last map[string]types.AttributeValue, count int32) *pageOut {
	if len(p.search) == 0 {
		return &pageOut{items: items, last: last, count: int(count)}
	}
	kept := items[:0]
	for _, it := range items {
		ok := true
		for _, f := range p.search {
			ok = ok && holds(&types.AttributeValueMemberM{Value: it}, f) != db.NegatedOp(f.Op)
		}
		if ok {
			kept = append(kept, it)
		}
	}
	return &pageOut{items: kept, last: last, count: len(kept)}
}

// holds reports whether av is, or has inside, a value that f looks for; for a negated operator, one that it rules out.
func holds(av types.AttributeValue, f db.Filter) bool {
	text := func(s string) bool {
		switch f.Op {
		case "Contains", "Not contains":
			return strings.Contains(s, f.Value)
		case "Has prefix":
			return strings.HasPrefix(s, f.Value)
		}
		return s == f.Value
	}
	number := func(s string) bool {
		if text(s) {
			return true
		}
		if f.Op != "=" && f.Op != "<>" || !numRe.MatchString(strings.TrimSpace(f.Value)) {
			return false
		}
		a, _, err := big.ParseFloat(s, 10, 200, big.ToNearestEven)
		b, _, err2 := big.ParseFloat(strings.TrimSpace(f.Value), 10, 200, big.ToNearestEven)
		return err == nil && err2 == nil && a.Cmp(b) == 0
	}
	binary := func(b []byte) bool { // only as a whole
		want, err := parseBinary(f.Value)
		return (f.Op == "=" || f.Op == "<>") && err == nil && bytes.Equal(b, want)
	}
	switch v := av.(type) {
	case *types.AttributeValueMemberS:
		return text(v.Value)
	case *types.AttributeValueMemberN:
		return number(v.Value)
	case *types.AttributeValueMemberBOOL:
		return v.Value && text("true") || !v.Value && text("false")
	case *types.AttributeValueMemberB:
		return binary(v.Value)
	case *types.AttributeValueMemberSS:
		for _, s := range v.Value {
			if text(s) {
				return true
			}
		}
	case *types.AttributeValueMemberNS:
		for _, s := range v.Value {
			if number(s) {
				return true
			}
		}
	case *types.AttributeValueMemberBS:
		for _, b := range v.Value {
			if binary(b) {
				return true
			}
		}
	case *types.AttributeValueMemberL:
		for _, e := range v.Value {
			if holds(e, f) {
				return true
			}
		}
	case *types.AttributeValueMemberM:
		for _, e := range v.Value {
			if holds(e, f) {
				return true
			}
		}
	}
	return false
}
