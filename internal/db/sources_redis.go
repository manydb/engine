// sources_redis.go: Where the reply of a Redis command holds the values of hash and stream fields. The counterpart of
// ResultSources: a reply names no columns, the field stands in the command or beside its value.

package db

import (
	"slices"
	"strconv"
	"strings"
)

// RedisShape is how a reply holds the values of fields.
type RedisShape int

const (
	RedisLost    RedisShape = iota // not known: a value can stand anywhere, with nothing that names its field
	RedisPlain                     // no value of a field: numbers, names, or the values of keys of another type
	RedisFields                    // the values of RedisReply.Fields, in turn and again from the first
	RedisPairs                     // a field and its value in turn
	RedisScan                      // a cursor, then such pairs in a list of their own
	RedisEntries                   // entries of streams at any depth: an id and a list of pairs
)

type RedisReply struct {
	Shape  RedisShape
	Fields []string // "" = not the value of a field
}

var (
	redisPlain = wordSet(`ACL APPEND ASKING AUTH BGREWRITEAOF BGSAVE BITCOUNT BITFIELD BITFIELD_RO BITOP BITPOS BLMOVE BLMPOP BLPOP BRPOP
		BRPOPLPUSH BZMPOP BZPOPMAX BZPOPMIN CLIENT CLUSTER COMMAND CONFIG COPY DBSIZE DECR DECRBY DEL ECHO EXISTS EXPIRE EXPIREAT EXPIRETIME
		FAILOVER FLUSHALL FLUSHDB FUNCTION GEOADD GEODIST GEOHASH GEOPOS GEORADIUS GEORADIUS_RO GEORADIUSBYMEMBER GEORADIUSBYMEMBER_RO
		GEOSEARCH GEOSEARCHSTORE GET GETBIT GETDEL GETEX GETSET HDEL HELLO HEXISTS HEXPIRE HEXPIREAT HEXPIRETIME HKEYS HLEN HMSET HPERSIST
		HPEXPIRE HPEXPIREAT HPEXPIRETIME HPTTL HSET HSETEX HSETNX HSTRLEN HTTL INCR INCRBY INCRBYFLOAT INFO KEYS LASTSAVE LATENCY LINDEX
		LINSERT LLEN LMOVE LMPOP LOLWUT LPOP LPOS LPUSH LPUSHX LRANGE LREM LSET LTRIM MEMORY MGET MIGRATE MODULE MOVE MSET MSETNX OBJECT
		PERSIST PEXPIRE PEXPIREAT PEXPIRETIME PFADD PFCOUNT PFMERGE PING PSETEX PSUBSCRIBE PTTL PUBLISH PUBSUB PUNSUBSCRIBE QUIT RANDOMKEY
		READONLY READWRITE RENAME RENAMENX REPLICAOF RESET RESTORE ROLE RPOP RPOPLPUSH RPUSH RPUSHX SADD SAVE SCAN SCARD SCRIPT SDIFF
		SDIFFSTORE SELECT SET SETBIT SETEX SETNX SETRANGE SHUTDOWN SINTER SINTERCARD SINTERSTORE SISMEMBER SLAVEOF SMEMBERS SMISMEMBER
		SMOVE SPOP SPUBLISH SRANDMEMBER SREM SSCAN SSUBSCRIBE STRLEN SUBSCRIBE SUNION SUNIONSTORE SUNSUBSCRIBE SWAPDB TIME TOUCH TTL TYPE
		UNLINK UNSUBSCRIBE WAIT WAITAOF XACK XADD XDEL XGROUP XLEN XPENDING XSETID XTRIM ZADD ZCARD ZCOUNT ZDIFF ZDIFFSTORE ZINCRBY ZINTER
		ZINTERCARD ZINTERSTORE ZLEXCOUNT ZMPOP ZMSCORE ZPOPMAX ZPOPMIN ZRANDMEMBER ZRANGE ZRANGEBYLEX ZRANGEBYSCORE ZRANGESTORE ZRANK ZREM
		ZREMRANGEBYLEX ZREMRANGEBYRANK ZREMRANGEBYSCORE ZREVRANGE ZREVRANGEBYLEX ZREVRANGEBYSCORE ZREVRANK ZSCAN ZSCORE ZUNION ZUNIONSTORE
		JSON.SET JSON.MSET JSON.MERGE JSON.DEL JSON.FORGET JSON.CLEAR JSON.TYPE JSON.OBJKEYS JSON.OBJLEN JSON.ARRLEN JSON.ARRAPPEND
		JSON.ARRINSERT JSON.ARRTRIM JSON.ARRINDEX JSON.STRLEN JSON.STRAPPEND`)
	redisEntries = wordSet(`XRANGE XREVRANGE XREAD XREADGROUP XCLAIM XAUTOCLAIM XINFO`)
)

// RedisReplyOf says what the reply to a command line holds. A command it does not know, a script, a part of a value
// (GETRANGE) and what has the values without their fields (HVALS, DUMP) are RedisLost.
func RedisReplyOf(stmt string) RedisReply {
	args, err := RedisArgs(stmt)
	if err != nil || len(args) == 0 {
		return RedisReply{}
	}
	cmd := strings.ToUpper(args[0])
	arg := func(i int) string {
		if i < len(args) {
			return strings.ToUpper(args[i])
		}
		return ""
	}
	switch {
	case redisPlain[cmd]:
		return RedisReply{Shape: RedisPlain}
	case redisEntries[cmd]:
		return RedisReply{Shape: RedisEntries}
	}
	switch cmd {
	case "SLOWLOG":
		if arg(1) != "GET" { // it has the commands with their values
			return RedisReply{Shape: RedisPlain}
		}
	case "HGET", "HINCRBY", "HINCRBYFLOAT":
		if len(args) > 2 {
			return RedisReply{Shape: RedisFields, Fields: args[2:3]}
		}
	case "HMGET":
		if len(args) > 2 {
			return RedisReply{Shape: RedisFields, Fields: args[2:]}
		}
	case "HGETDEL", "HGETEX": // key [EX seconds | ...] FIELDS n field ...
		for i := 2; i+2 < len(args); i++ {
			if arg(i) == "FIELDS" {
				return RedisReply{Shape: RedisFields, Fields: args[i+2:]}
			}
		}
	case "HGETALL":
		return RedisReply{Shape: RedisPairs}
	case "HRANDFIELD":
		if arg(3) == "WITHVALUES" {
			return RedisReply{Shape: RedisPairs}
		}
		return RedisReply{Shape: RedisPlain}
	case "HSCAN":
		return RedisReply{Shape: RedisScan}
	case "SORT", "SORT_RO":
		return redisSort(args)
	case "JSON.GET", "JSON.MGET": // a path takes a value out of its document; the document itself has the names
		paths := args[1:]
		if cmd == "JSON.MGET" {
			paths = args[max(len(args)-1, 1):]
		} else if len(paths) > 0 {
			paths = paths[1:]
			for len(paths) > 1 && slices.Contains([]string{"INDENT", "NEWLINE", "SPACE"}, strings.ToUpper(paths[0])) {
				paths = paths[2:]
			}
		}
		if !slices.ContainsFunc(paths, func(p string) bool { return p != "$" && p != "." }) {
			return RedisReply{Shape: RedisPlain}
		}
	}
	return RedisReply{}
}

// redisSort: SORT key [BY pattern] [LIMIT offset count] [GET pattern ...] [ASC|DESC] [ALPHA] [STORE key]. The pattern
// weight_*->field reads a field of the hash that the element names.
func redisSort(args []string) RedisReply {
	var fields []string
	for i := 2; i < len(args); i++ {
		switch strings.ToUpper(args[i]) {
		case "ASC", "DESC", "ALPHA":
		case "BY", "STORE":
			i++
		case "LIMIT":
			i += 2
		case "GET":
			if i++; i < len(args) {
				_, field, _ := strings.Cut(args[i], "->")
				fields = append(fields, field)
			}
		default:
			return RedisReply{}
		}
	}
	if len(fields) == 0 {
		return RedisReply{Shape: RedisPlain}
	}
	return RedisReply{Shape: RedisFields, Fields: fields}
}

// RedisEntryID says whether s has the form of the id of a stream entry: 1700000000000-0.
func RedisEntryID(s string) bool {
	ms, seq, ok := strings.Cut(s, "-")
	if !ok {
		return false
	}
	_, err := strconv.ParseUint(ms, 10, 64)
	_, err2 := strconv.ParseUint(seq, 10, 64)
	return err == nil && err2 == nil
}
