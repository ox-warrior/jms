package jmsd

import (
	"errors"
	"reflect"
	"testing"
)

func TestReadOnlyRedisCommand(t *testing.T) {
	for _, tc := range []struct {
		line string
		want []any // nil = refused
	}{
		{`GET user:1`, []any{"GET", "user:1"}},
		{`hget "a key" 'f 1'`, []any{"hget", "a key", "f 1"}},
		{`get "q\"uote"`, []any{"get", `q"uote`}},
		{`MEMORY USAGE k`, []any{"MEMORY", "USAGE", "k"}},
		{`ROLE`, []any{"ROLE"}},
		{`CLUSTER NODES`, []any{"CLUSTER", "NODES"}},
		{`CLIENT LIST`, []any{"CLIENT", "LIST"}},
		{`MEMORY DOCTOR`, []any{"MEMORY", "DOCTOR"}},
		{`XINFO GROUPS mystream`, []any{"XINFO", "GROUPS", "mystream"}},
		{`LRANGE list 0 -1`, []any{"LRANGE", "list", "0", "1000"}},
		{`XRANGE s - +`, []any{"XRANGE", "s", "-", "+", "COUNT", "1001"}},
		{`ZRANGEBYSCORE z 0 9`, []any{"ZRANGEBYSCORE", "z", "0", "9", "LIMIT", "0", "1001"}},
		{`SCAN 0 MATCH user:* COUNT 100`, []any{"SCAN", "0", "MATCH", "user:*", "COUNT", "100"}},
		{`SCAN 0 COUNT 99999`, []any{"SCAN", "0", "COUNT", "1000"}},
		{`CLUSTER FAILOVER`, nil},
		{`CLIENT KILL 1.2.3.4:5`, nil},
		{`KEYS *`, nil},       // stalls the server
		{`CONFIG GET *`, nil}, // returns requirepass
		{`MEMORY PURGE`, nil}, // only USAGE/STATS/DOCTOR
		{`SET k v`, nil},
		{`DEL k`, nil},
		{`FLUSHALL`, nil},
		{`EVAL "return 1" 0`, nil},
		{`get "open`, nil},
		{``, nil},
	} {
		got, err := parseRedisCommand(tc.line, true)
		if tc.want == nil {
			if err == nil {
				t.Errorf("%q: allowed, want refused", tc.line)
			}
			continue
		}
		if err != nil || !reflect.DeepEqual(got, tc.want) {
			t.Errorf("%q = %v, %v; want %v", tc.line, got, err, tc.want)
		}
	}
}

func TestParseRedisCommandPersonalAllowsWrites(t *testing.T) {
	for _, tc := range []struct {
		line string
		want []any
	}{
		{`SET k "hello world"`, []any{"SET", "k", "hello world"}},
		{`SET 用户:1 "你好世界"`, []any{"SET", "用户:1", "你好世界"}},
		{`DEL k1 k2`, []any{"DEL", "k1", "k2"}},
		// Range reads stay clamped for personal keys too so jmsd does not OOM before truncating.
		{`LRANGE list 0 -1`, []any{"LRANGE", "list", "0", "1000"}},
		{`KEYS user:*`, []any{"KEYS", "user:*"}},
		{``, nil},
		{`SET k "unclosed`, nil},
	} {
		got, err := parseRedisCommand(tc.line, false)
		if tc.want == nil {
			if err == nil {
				t.Errorf("%q: allowed, want refused", tc.line)
			}
			continue
		}
		if err != nil || !reflect.DeepEqual(got, tc.want) {
			t.Errorf("%q = %v, %v; want %v", tc.line, got, err, tc.want)
		}
	}
}

func TestCanFollowMovedBlocksScriptCommands(t *testing.T) {
	for _, cmd := range []string{"EVAL", "evalsha", "EVAL_RO", "FCALL"} {
		if canFollowMoved([]any{cmd, "return 1", "0"}) {
			t.Errorf("%s must not follow MOVED redirects", cmd)
		}
	}
	for _, cmd := range []string{"GET", "SET", "DEL"} {
		if !canFollowMoved([]any{cmd, "k"}) {
			t.Errorf("%s should allow MOVED redirect", cmd)
		}
	}
}

func TestMovedAddr(t *testing.T) {
	if addr, ok := movedAddr(errors.New("MOVED 3999 10.0.1.5:6379")); !ok || addr != "10.0.1.5:6379" {
		t.Errorf("valid MOVED: got (%q, %v)", addr, ok)
	}
	for _, msg := range []string{
		"MOVED 3999 127.0.0.1:6379",
		"MOVED 3999 169.254.169.254:6379",
		"MOVED 3999 localhost:6379",
		"MOVED 3999 [::1]:6379",
		"ERR syntax error",
	} {
		if addr, ok := movedAddr(errors.New(msg)); ok {
			t.Errorf("%q: got (%q, true), want rejected", msg, addr)
		}
	}
}

// A value with newlines stays one cell; only INFO is split into lines.
func TestRedisRows(t *testing.T) {
	if got := redisRows("a\nb", false); len(got.Rows) != 1 || *got.Rows[0][0] != "a\nb" {
		t.Errorf("GET-style reply split: %v", got.Rows)
	}
	if got := redisRows("# Server\r\nredis_version:7\r\n", true); len(got.Rows) != 2 || *got.Rows[1][0] != "redis_version:7" {
		t.Errorf("INFO reply = %v", got.Rows)
	}
	got := redisRows([]any{"0", []any{"k1", "k2"}, nil, int64(3)}, false)
	if len(got.Rows) != 4 || *got.Rows[1][0] != `["k1","k2"]` || got.Rows[2][0] != nil || *got.Rows[3][0] != "3" {
		t.Errorf("array reply = %v", got.Rows)
	}
}
