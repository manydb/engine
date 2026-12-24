package db

import (
	"fmt"
	"strings"
)

// Parameters in Redis commands. There a value is a whole argument, or a part of one (user:${id}), whatever bytes it holds.

// redisArg is an argument without quotes that holds parameters.
type redisArg struct {
	start, end int
	index      int      // 0 is the command itself
	before     []string // the arguments in front of it
	params     []param
}

// redisParams calls fn for every argument with parameters. :name and ? have to be the whole argument, because a colon
// also joins the parts of a key and ? is a wildcard: user:name, KEYS *:session, KEYS h?llo.
func redisParams(text string, f ParamFormat, first int, fn func(a redisArg)) {
	q, n := first, len(text)
	var before []string
	blank := func(i int) bool { return strings.IndexByte(" \t\r", text[i]) >= 0 }
	for i := 0; i < n; {
		switch c := text[i]; {
		case c == '\n':
			before = nil
			i++
			continue
		case blank(i):
			i++
			continue
		case c == '#' && len(before) == 0: // a comment line of the editor
			for i < n && text[i] != '\n' {
				i++
			}
			continue
		}
		start := i
		if c := text[i]; c == '"' || c == '\'' {
			for i++; i < n && text[i] != c && text[i] != '\n'; i++ {
				if c == '"' && text[i] == '\\' {
					i++
				}
			}
			i = min(i+1, n)
		}
		quoted := i > start
		a := redisArg{start: start, index: len(before), before: before}
		for i < n && !blank(i) && text[i] != '\n' {
			end, name := 0, ""
			if !quoted {
				end, name = paramAt(text, i, f)
			}
			if end <= i {
				i++
				continue
			}
			whole := i == start && (end == n || blank(end) || text[end] == '\n')
			if name != "" && (whole || f != "colon" && f != "question") {
				if f == "question" {
					q++
					name = fmt.Sprint(q)
				}
				a.params = append(a.params, param{start: i, end: end, name: name})
			}
			i = end
		}
		a.end = i
		if len(a.params) > 0 {
			fn(a)
		}
		word := text[start:i]
		if w, err := RedisArgs(word); err == nil && len(w) == 1 {
			word = w[0]
		}
		before = append(before[:len(before):len(before)], word)
	}
}

func bindRedis(text string, f ParamFormat, vals map[string]string, first int) (string, error) {
	var args []param
	var with []string
	var err error
	redisParams(text, f, first, func(a redisArg) {
		var known []param
		var vs []string
		for _, p := range a.params {
			if v, ok := vals[p.name]; ok {
				known, vs = append(known, param{start: p.start - a.start, end: p.end - a.start, name: p.name}), append(vs, v)
			}
		}
		if len(known) == 0 || err != nil {
			return
		}
		if why := redisNoValue(a); why != "" {
			err = fmt.Errorf("parameter %s: %s", known[0].name, why)
			return
		}
		args, with = append(args, param{start: a.start, end: a.end}), append(with, RedisArg(replaceParams(text[a.start:a.end], known, vs)))
	})
	if err != nil {
		return "", err
	}
	return replaceParams(text, args, with), nil
}

var redisContainers = map[string]bool{"SCRIPT": true, "FUNCTION": true, "XGROUP": true, "XINFO": true, "CLUSTER": true, "MODULE": true, "COMMAND": true, "PUBSUB": true, "DEBUG": true, "SENTINEL": true}

// redisNoValue says why an argument can be no parameter: it names what is done, or it is code ("" = it can be one).
func redisNoValue(a redisArg) string {
	if a.index == 0 {
		return "it stands for the command, and only an argument of a command can be a parameter"
	}
	cmd := strings.ToUpper(a.before[0])
	switch {
	case a.index == 1 && (redisContainers[cmd] || redisReadSub[cmd] != nil):
		return "it stands for the subcommand of " + cmd + ", which has to be written out"
	case a.index == 1 && (cmd == "EVAL" || cmd == "EVAL_RO"), cmd == "SCRIPT", cmd == "FUNCTION":
		return "it stands for a script, which would run the value as code. Give the value to the script as an argument (ARGV)"
	}
	return ""
}
