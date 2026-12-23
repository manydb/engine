package db

import "strings"

var redisReadSub = map[string]map[string]bool{} // container commands: only these subcommands read

func init() {
	// Decided: EVAL_RO, EVALSHA_RO, FCALL_RO and SELECT are reads. Redis refuses every write inside a script started by
	// one of the _RO forms (a script that loops can still keep the server busy, as a slow KEYS can), and SELECT only
	// changes which database this session reads, as USE does.
	for _, c := range strings.Fields(`SELECT PEXPIRETIME DUMP LCS SUBSTR HRANDFIELD HTTL HPTTL HEXPIRETIME HPEXPIRETIME LPOS SINTERCARD
		ZMSCORE ZRANDMEMBER ZLEXCOUNT ZREVRANGEBYLEX ZINTER ZINTERCARD ZUNION ZDIFF XREAD XPENDING GEOHASH GEORADIUS_RO
		GEORADIUSBYMEMBER_RO BITFIELD_RO SORT_RO EVAL_RO EVALSHA_RO FCALL_RO COMMAND PUBSUB ROLE`) {
		redisRead[c] = true
	}
	for c, subs := range map[string]string{"CONFIG": "GET", "CLIENT": "LIST INFO ID GETNAME", "MEMORY": "USAGE STATS DOCTOR",
		"OBJECT": "ENCODING FREQ IDLETIME REFCOUNT", "SLOWLOG": "GET LEN", "LATENCY": "LATEST HISTORY", "ACL": "WHOAMI CAT"} {
		redisReadSub[c] = map[string]bool{}
		for _, s := range strings.Fields(subs) {
			redisReadSub[c][s] = true
		}
	}
}

func redisReadOnly(stmt string) bool {
	f := strings.Fields(stmt)
	if len(f) == 0 {
		return true
	}
	cmd := strings.ToUpper(f[0])
	if subs, ok := redisReadSub[cmd]; ok {
		return len(f) > 1 && subs[strings.ToUpper(f[1])]
	}
	return redisRead[cmd]
}
