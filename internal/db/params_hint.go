package db

import (
	"fmt"
	"regexp"
	"strconv"
	"strings"
)

// ParamsHint is the line both UIs add to the message msg of a server that refused stmt because of a parameter in it: how
// to run it with values. "" when the message is about something else. f is [editor] param_format, on is [editor]
// query_params, key names what opens the dialog for the values ("" = no key does).
func ParamsHint(dialect, stmt, msg string, f ParamFormat, on bool, key func() string) string {
	base, _ := cutLexer(dialect)
	if base == "mongo" || base == "redis" || len(stmt) > 1<<20 { // a statement of that size is a script's, not one to fill in
		return ""
	}
	for _, g := range append([]ParamFormat{f}, "colon", "dollar", "at", "brace", "mustache", "question") { // as the dialog looks for them
		if on && g == f {
			continue
		}
		p, ok := refusedParam(base, dialect, stmt, msg, g)
		if !ok {
			continue
		}
		var set []string
		if !on {
			set = append(set, "query_params = true")
		}
		if g != f {
			set = append(set, fmt.Sprintf("param_format = %q", string(g)))
		}
		asks := " asks"
		if len(set) > 1 {
			asks = " ask"
		}
		opens := key()
		if opens == "" {
			opens = `The action "variables"`
		}
		return fmt.Sprintf("%s was sent as it is written. %s asks for its value and runs the statement with it; [editor] %s%s on every run.", strings.Join(strings.Fields(stmt[p.start:p.end]), " "), opens, strings.Join(set, " and "), asks)
	}
	return ""
}

// refusedParam is the parameter of format f in stmt that msg is about.
func refusedParam(base, dialect, stmt, msg string, f ParamFormat) (found param, ok bool) {
	native := f == "at" && (base == "mysql" || base == "mariadb" || base == "mssql") // a variable of the engine's own
	if native && !undeclaredRe.MatchString(msg) {
		return found, false
	}
	at, tail := errorPlace(stmt, msg)
	scanParams(stmt, f, dialect, 0, func(p param) {
		if ok {
			return
		}
		src := stmt[p.start:p.end]
		switch {
		case native:
			ok = quotes(msg, src)
		case at >= 0: // PostgreSQL reads a ? as an operator and stumbles over what comes after it
			ok = p.start <= at && strings.TrimSpace(stmt[min(at, p.end):at]) == ""
		case tail != "": // it may begin inside: MySQL takes the $ of ${a} for a name
			ok = strings.HasPrefix(stmt[p.start:], tail) || p.end-p.start > 1 && strings.HasPrefix(stmt[p.start+1:], tail)
		default:
			ok = unboundRe.MatchString(msg) || quotes(msg, src) || quotes(msg, src[:1]) || (f == "brace" || f == "mustache") && (quotes(msg, "{") || quotes(msg, src[:2]))
		}
		if ok {
			found = p
		}
	})
	return found, ok
}

func quotes(msg, s string) bool {
	return strings.Contains(msg, "'"+s+"'") || strings.Contains(msg, `"`+s+`"`) || strings.Contains(msg, "`"+s+"`")
}

var (
	lineColumnRe = regexp.MustCompile(`\(SQLSTATE \w+\) at line (\d+), column (\d+)`) // see postgres.atPosition
	positionRe   = regexp.MustCompile(`Syntax error: failed at position (\d+)`)       // ClickHouse, counted in bytes
	nearRe       = regexp.MustCompile(`(?s)syntax to use near '(.+)' at line \d+`)    // MySQL, MariaDB: the text from there on
	undeclaredRe = regexp.MustCompile(`(?i)must declare the scalar variable`)
	// unboundRe: the engine knows such parameters itself and got no value for one
	unboundRe = regexp.MustCompile(`(?i)^missing (named )?argument |values were not provided for the following parameters|prepared statement parameters cannot be used|not all variables bound|query parameter .* not found|number of parameters|bind variable`)
)

// errorPlace is where in stmt the server found the error: the byte offset (-1 = it does not say), or the text from there on.
func errorPlace(stmt, msg string) (at int, tail string) {
	if m := positionRe.FindStringSubmatch(msg); m != nil {
		if n, _ := strconv.Atoi(m[1]); n > 0 && n <= len(stmt)+1 {
			return n - 1, ""
		}
	}
	if m := lineColumnRe.FindStringSubmatch(msg); m != nil {
		line, _ := strconv.Atoi(m[1])
		col, _ := strconv.Atoi(m[2])
		from := 0
		for ; line > 1; line-- {
			i := strings.IndexByte(stmt[from:], '\n')
			if i < 0 {
				return -1, ""
			}
			from += i + 1
		}
		for i := range stmt[from:] + " " {
			if col--; col == 0 {
				return from + i, ""
			}
		}
	}
	if m := nearRe.FindStringSubmatch(msg); m != nil {
		return -1, m[1]
	}
	return -1, ""
}
