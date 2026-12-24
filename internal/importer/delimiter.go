package importer

import "fmt"

// Delimiters is what a CSV preview found out about the delimiter: the one it read with, and the one the file seems to have when
// that is another ("" = nothing speaks against the one used).
type Delimiters struct{ Used, Likely string }

// Note says it for the reader, the same in both UIs; "" for nothing to say.
func (d Delimiters) Note() string {
	if d.Likely == "" {
		return ""
	}
	return fmt.Sprintf("Read with the delimiter %s, which is not in the first line. The file looks like it is separated by %s.", delimiterName(d.Used), delimiterName(d.Likely))
}

func delimiterName(d string) string {
	if d == "\t" {
		return "tab"
	}
	return `"` + d + `"`
}

const sniffed = 64 << 10 // bytes of the file that likelyDelimiter looks at

// likelyDelimiter is the delimiter the start of a CSV file has in place of used, 0 when it is not certain: used is nowhere in the
// first line, and one other is there and as often in each of the next lines. Quoted text does not count. cut: head is not the
// whole file, so its last line may not be whole.
func likelyDelimiter(head string, used, quote rune, cut bool) rune {
	const others = ",;\t|"
	var first map[rune]int
	same := map[rune]bool{}
	now, quoted, blank, lines := map[rune]int{}, false, true, 0
	end := func() {
		if blank {
			return
		}
		if lines++; lines == 1 {
			first = now
			for _, d := range others {
				same[d] = d != used && d != quote && now[d] > 0
			}
		}
		for _, d := range others {
			same[d] = same[d] && now[d] == first[d]
		}
		now, blank = map[rune]int{}, true
	}
	for _, c := range head {
		switch {
		case c == quote:
			quoted, blank = !quoted, false
		case quoted:
		case c == '\n' || c == '\r':
			end()
		default:
			now[c]++
			blank = false
		}
	}
	if !cut && !quoted {
		end()
	}
	if first == nil || first[used] > 0 {
		return 0
	}
	var found []rune
	for _, d := range others {
		if same[d] {
			found = append(found, d)
		}
	}
	if len(found) != 1 {
		return 0
	}
	return found[0]
}
