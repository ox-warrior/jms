package jmsd

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net"
	"strconv"
	"strings"

	"github.com/jumpserver-dev/sdk-go/model"
	"github.com/redis/go-redis/v9"
)

const redisCap = queryMaxRows + 1

// redisReadCommands are the commands a query may run: reads that touch a
// bounded amount of data. KEYS is the notable absence -- it walks the whole
// keyspace on the server's single thread and stalls a production instance;
// SCAN is the answer. CONFIG GET is out too: it hands back requirepass.
var redisReadCommands = map[string]bool{
	"get": true, "mget": true, "strlen": true, "getrange": true, "exists": true, "type": true, "ttl": true, "pttl": true,
	"bitcount": true, "pfcount": true, "role": true,
	"hget": true, "hmget": true, "hgetall": true, "hkeys": true, "hvals": true, "hlen": true, "hexists": true, "hstrlen": true,
	"lrange": true, "llen": true, "lindex": true,
	"smembers": true, "scard": true, "sismember": true, "smismember": true, "srandmember": true,
	"zrange": true, "zrangebyscore": true, "zrevrange": true, "zrevrangebyscore": true, "zcard": true,
	"zscore": true, "zrank": true, "zrevrank": true, "zcount": true,
	"xrange": true, "xrevrange": true, "xlen": true, "xpending": true,
	"scan": true, "hscan": true, "sscan": true, "zscan": true,
	"info": true, "dbsize": true, "ping": true,
	// Two-word commands: only these subcommands.
	"memory usage": true, "memory stats": true, "memory doctor": true,
	"slowlog get": true, "slowlog len": true,
	"object encoding": true, "object idletime": true, "object freq": true,
	"cluster info": true, "cluster nodes": true, "cluster slots": true, "cluster shards": true,
	"xinfo stream": true, "xinfo groups": true, "xinfo consumers": true,
	"client list": true,
}

var (
	redisTwoWordPrefixes = map[string]bool{
		"memory": true, "slowlog": true, "object": true,
		"cluster": true, "xinfo": true, "client": true,
	}
	redisLineReplies = map[string]bool{
		"info": true, "cluster info": true, "cluster nodes": true,
		"client list": true, "memory doctor": true,
	}
)

func redisCommandKey(words []string) string {
	if len(words) == 0 {
		return ""
	}
	name := strings.ToLower(words[0])
	if redisTwoWordPrefixes[name] && len(words) > 1 {
		name += " " + strings.ToLower(words[1])
	}
	return name
}

// parseRedisCommand splits a redis-cli style line into arguments. When
// readOnly is true (service keys), anything outside redisReadCommands is
// refused. Range commands are always clamped so a single unbounded read cannot
// exhaust jmsd memory before truncation.
func parseRedisCommand(line string, readOnly bool) ([]any, error) {
	words, err := splitRedisLine(line)
	if err != nil {
		return nil, err
	}
	if len(words) == 0 {
		return nil, errors.New("empty command")
	}
	name := redisCommandKey(words)
	if readOnly && !redisReadCommands[name] {
		return nil, fmt.Errorf("redis command %q is not allowed; only reads such as GET, HGETALL, SCAN, TTL, INFO are (KEYS is not: use SCAN)", name)
	}
	words = clampRedisArgs(name, words)
	args := make([]any, len(words))
	for i, w := range words {
		args[i] = w
	}
	return args, nil
}

func clampRedisArgs(name string, words []string) []string {
	isScoreOrLexZRange := false
	if name == "zrange" {
		for _, w := range words[min(4, len(words)):] {
			if strings.EqualFold(w, "BYSCORE") || strings.EqualFold(w, "BYLEX") {
				isScoreOrLexZRange = true
				break
			}
		}
	}
	switch {
	case name == "lrange" || name == "zrevrange" || (name == "zrange" && !isScoreOrLexZRange):
		if len(words) >= 4 {
			start, err1 := strconv.ParseInt(words[2], 10, 64)
			stop, err2 := strconv.ParseInt(words[3], 10, 64)
			if err1 == nil && err2 == nil {
				if (start >= 0 && (stop < 0 || stop-start >= redisCap)) || (start < 0 && stop < 0 && stop-start >= redisCap) {
					if start <= math.MaxInt64-(redisCap-1) {
						words[3] = strconv.FormatInt(start+redisCap-1, 10)
					}
				}
			}
		}
	case name == "zrangebyscore" || name == "zrevrangebyscore" || isScoreOrLexZRange:
		if len(words) >= 4 {
			clamped := false
			for i := 4; i+2 < len(words); i++ {
				if strings.EqualFold(words[i], "LIMIT") {
					if c, err := strconv.ParseInt(words[i+2], 10, 64); err == nil && (c < 0 || c > redisCap) {
						words[i+2] = strconv.Itoa(redisCap)
					}
					clamped = true
					break
				}
			}
			if !clamped {
				words = append(words, "LIMIT", "0", strconv.Itoa(redisCap))
			}
		}
	case name == "xrange" || name == "xrevrange":
		if len(words) >= 4 {
			clamped := false
			for i := 4; i+1 < len(words); i++ {
				if strings.EqualFold(words[i], "COUNT") {
					if n, err := strconv.ParseInt(words[i+1], 10, 64); err == nil && (n <= 0 || n > redisCap) {
						words[i+1] = strconv.Itoa(redisCap)
					}
					clamped = true
					break
				}
			}
			if !clamped {
				words = append(words, "COUNT", strconv.Itoa(redisCap))
			}
		}
	case name == "scan" || name == "hscan" || name == "sscan" || name == "zscan":
		startOpt := 3
		if name == "scan" {
			startOpt = 2
		}
		for i := startOpt; i < len(words); i++ {
			if strings.EqualFold(words[i], "MATCH") || strings.EqualFold(words[i], "TYPE") {
				i++
				continue
			}
			if strings.EqualFold(words[i], "COUNT") && i+1 < len(words) {
				if n, err := strconv.ParseInt(words[i+1], 10, 64); err == nil && n > queryMaxRows {
					words[i+1] = strconv.Itoa(queryMaxRows)
				}
				i++
			}
		}
	}
	return words
}

// splitRedisLine splits on ASCII spaces, honouring '...' and "..." quoting and
// backslash escapes inside double quotes -- enough of redis-cli's syntax for
// keys with spaces or colons. Operates on raw bytes so multi-byte UTF-8 values
// (such as CJK keys/values) are preserved verbatim instead of re-encoded.
func splitRedisLine(line string) ([]string, error) {
	var words []string
	var cur strings.Builder
	inWord := false
	var quote byte
	for i := 0; i < len(line); i++ {
		c := line[i]
		switch {
		case quote != 0 && c == quote:
			quote = 0
		case quote == '"' && c == '\\' && i+1 < len(line):
			i++
			cur.WriteByte(line[i])
		case quote != 0:
			cur.WriteByte(c)
		case c == '"' || c == '\'':
			quote, inWord = c, true
		case c == ' ' || c == '\t' || c == '\n':
			if inWord {
				words, inWord = append(words, cur.String()), false
				cur.Reset()
			}
		default:
			cur.WriteByte(c)
			inWord = true
		}
	}
	if quote != 0 {
		return nil, errors.New("unbalanced quotes")
	}
	if inWord {
		words = append(words, cur.String())
	}
	return words, nil
}

// runRedis connects as token's account with the same rules Koko applies
// (pkg/proxy/server.go getRedisConn): the username is sent only when the
// platform says to authenticate with one and it is not JumpServer's "null"
// placeholder; TLS when the asset asks for it, unverified as in Koko.
// Cluster MOVED redirects are followed once, reusing the same dialer, auth and TLS.
func runRedis(ctx context.Context, token *model.ConnectToken, dial dialFunc, args []any, database string) (QueryResult, error) {
	port := token.Asset.ProtocolPort("redis")
	if port == 0 {
		port = 6379
	}
	username := token.Account.Username
	if p, ok := token.Platform.GetProtocolSetting("redis"); !ok || !p.GetSetting().AuthUsername || token.Account.IsNull() {
		username = ""
	}
	dbName := token.Asset.SpecInfo.DBName
	if database != "" {
		dbName = database
	}
	db, _ := strconv.Atoi(dbName)
	opts := &redis.Options{
		Addr:     net.JoinHostPort(token.Asset.Address, strconv.Itoa(port)),
		Username: username, Password: token.Account.Secret, DB: db,
		Protocol: 2, // flat arrays: HGETALL as field, value, field, value -- what redis-cli prints
		// One command, one connection: no pool to keep, no retry that could
		// run a command twice.
		PoolSize: 1, MaxRetries: -1,
		ReadTimeout: queryTimeout, WriteTimeout: queryTimeout,
		DisableIdentity: true, // skip CLIENT SETINFO, which older servers reject
	}
	if dial != nil {
		opts.Dialer = dial
	}
	if token.Asset.SpecInfo.UseSSL {
		opts.TLSConfig = &tls.Config{InsecureSkipVerify: true, ServerName: token.Asset.Address}
	}

	reply, err := execRedis(ctx, opts, args)
	if canFollowMoved(args) {
		if nextAddr, ok := movedAddr(err); ok {
			movedOpts := *opts
			movedOpts.Addr = nextAddr
			if opts.TLSConfig != nil {
				host, _, _ := net.SplitHostPort(nextAddr)
				tlsCfg := opts.TLSConfig.Clone()
				tlsCfg.ServerName = host
				movedOpts.TLSConfig = tlsCfg
			}
			reply, err = execRedis(ctx, &movedOpts, args)
		}
	}
	if errors.Is(err, redis.Nil) {
		return QueryResult{Rows: [][]*string{{nil}}}, nil
	}
	if err != nil {
		return QueryResult{}, err
	}
	cmdHead := make([]string, 0, 2)
	for i := 0; i < len(args) && i < 2; i++ {
		cmdHead = append(cmdHead, fmt.Sprint(args[i]))
	}
	return redisRows(reply, redisLineReplies[redisCommandKey(cmdHead)]), nil
}

func execRedis(ctx context.Context, opts *redis.Options, args []any) (any, error) {
	client := redis.NewClient(opts)
	defer client.Close()
	return client.Do(ctx, args...).Result()
}

// redisScriptCommands can return caller-crafted error strings (e.g. Lua
// redis.error_reply("MOVED 0 attacker:6379")), so their errors must never
// trigger automatic credential-carrying MOVED redirects.
var redisScriptCommands = map[string]bool{
	"eval": true, "evalsha": true, "eval_ro": true, "evalsha_ro": true,
	"fcall": true, "fcall_ro": true,
}

func canFollowMoved(args []any) bool {
	if len(args) == 0 {
		return false
	}
	return !redisScriptCommands[strings.ToLower(fmt.Sprint(args[0]))]
}

func movedAddr(err error) (string, bool) {
	if err == nil {
		return "", false
	}
	fields := strings.Fields(err.Error())
	if len(fields) != 3 || fields[0] != "MOVED" {
		return "", false
	}
	if _, err := strconv.Atoi(fields[1]); err != nil {
		return "", false
	}
	host, portStr, err := net.SplitHostPort(fields[2])
	if err != nil || host == "" {
		return "", false
	}
	port, err := strconv.Atoi(portStr)
	if err != nil || port < 1 || port > 65535 {
		return "", false
	}
	if strings.EqualFold(host, "localhost") {
		return "", false
	}
	if ip := net.ParseIP(host); ip != nil && (ip.IsLoopback() || ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() || ip.IsUnspecified()) {
		return "", false
	}
	return fields[2], true
}

// redisRows lays a reply out one value per row, as redis-cli --raw does.
// lines splits a text reply into its lines (INFO); an element that is
// itself a list (SCAN's cursor + keys, XRANGE entries) is written as JSON on
// its row rather than flattened, so structure is not lost.
func redisRows(reply any, lines bool) QueryResult {
	out := QueryResult{Rows: [][]*string{}}
	switch v := reply.(type) {
	case []any:
		for _, item := range v {
			if !out.add([]*string{redisCell(item)}) {
				break
			}
		}
	case string:
		if !lines {
			out.add([]*string{&v})
			break
		}
		for _, line := range strings.Split(strings.TrimRight(v, "\r\n"), "\n") {
			line = strings.TrimRight(line, "\r")
			if !out.add([]*string{&line}) {
				break
			}
		}
	default:
		out.add([]*string{redisCell(v)})
	}
	return out
}

func redisCell(v any) *string {
	var s string
	switch x := v.(type) {
	case nil:
		return nil
	case string:
		s = x
	case []any:
		b, _ := json.Marshal(x)
		s = string(b)
	default:
		s = fmt.Sprint(x)
	}
	return &s
}
