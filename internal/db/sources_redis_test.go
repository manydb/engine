package db

import (
	"slices"
	"strings"
	"testing"
)

func TestRedisReplyOf(t *testing.T) {
	for stmt, want := range map[string]RedisReply{
		"HGET k email":              {RedisFields, []string{"email"}},
		`hget k "e mail"`:           {RedisFields, []string{"e mail"}},
		"HMGET k name email":        {RedisFields, []string{"name", "email"}},
		"HINCRBY k n 1":             {RedisFields, []string{"n"}},
		"HGETDEL k FIELDS 2 a b":    {RedisFields, []string{"a", "b"}},
		"HGETEX k EX 10 FIELDS 1 a": {RedisFields, []string{"a"}},
		"HGETALL k":                 {RedisPairs, nil},
		"HRANDFIELD k 2":            {RedisPlain, nil},
		"HRANDFIELD k 2 withvalues": {RedisPairs, nil},
		"HSCAN k 0":                 {RedisScan, nil},
		"XRANGE s - +":              {RedisEntries, nil},
		"XINFO STREAM s":            {RedisEntries, nil},
		"SORT l BY u:*->n LIMIT 0 5 GET # GET u:*->email ASC": {RedisFields, []string{"", "email"}},
		"SORT l ALPHA STORE d":                                {RedisPlain, nil},
		"SORT l FROM x":                                       {},
		"GET k":                                               {RedisPlain, nil},
		"JSON.GET k":                                          {RedisPlain, nil},
		"JSON.GET k INDENT x $":                               {RedisPlain, nil},
		"JSON.GET k $.email":                                  {},
		"JSON.MGET a b $":                                     {RedisPlain, nil},
		"JSON.MGET a b $.email":                               {},
		"SLOWLOG LEN":                                         {RedisPlain, nil},
		"SLOWLOG GET":                                         {},
		"HVALS k":                                             {},
		"DUMP k":                                              {},
		"GETRANGE k 0 5":                                      {},
		"SUBSTR k 0 5":                                        {},
		"LCS a b":                                             {},
		"EVAL 'return 1' 0":                                   {},
		"EVAL_RO 'return 1' 0":                                {},
		"EVALSHA x 0":                                         {},
		"FCALL f 0":                                           {},
		"NEWCOMMAND k":                                        {},
		"DEBUG OBJECT k":                                      {},
		"HGET k":                                              {},
		`HGET k "email`:                                       {},
	} {
		if got := RedisReplyOf(stmt); got.Shape != want.Shape || !slices.Equal(got.Fields, want.Fields) {
			t.Errorf("%s: %+v, want %+v", stmt, got, want)
		}
	}
	for c := range redisRead { // a read that is new in the list of reads has to be judged here as well
		known := redisPlain[c] || redisEntries[c] || strings.Contains(" HGET HMGET HGETALL HVALS HSCAN HRANDFIELD DUMP GETRANGE SUBSTR LCS SORT_RO EVAL_RO EVALSHA_RO FCALL_RO JSON.GET ", " "+c+" ")
		if !known {
			t.Errorf("%s is not judged", c)
		}
	}
}
