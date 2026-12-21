package jmsd

import (
	"testing"

	"go.mongodb.org/mongo-driver/v2/bson"
)

func TestReadOnlyMongoCommand(t *testing.T) {
	for _, tc := range []struct {
		text string
		ok   bool
	}{
		{`{"find": "events", "filter": {"uid": 1}, "limit": 10}`, true},
		{`{"aggregate": "events", "pipeline": [{"$match": {"uid": 1}}], "cursor": {}}`, true},
		{`{"count": "events", "$db": "logs"}`, true},
		{`{"listDatabases": 1}`, true},
		{`{"explain": {"find": "events", "filter": {"uid": 1}}}`, true},
		{`{"hostInfo": 1}`, true},
		{`{"explain": {"aggregate": "events", "pipeline": [{"$out": "copy"}]}}`, false},
		{`{"explain": {"explain": {"find": "events"}}}`, false},
		{`{"aggregate": "events", "pipeline": [{"$out": "copy"}], "cursor": {}}`, false},
		{`{"aggregate": "events", "pipeline": [{"$merge": {"into": "x"}}], "cursor": {}}`, false},
		{`{"insert": "events", "documents": [{}]}`, false},
		{`{"update": "events", "updates": []}`, false},
		{`{"drop": "events"}`, false},
		{`{"filter": {}, "find": "events"}`, false}, // the command is the first key
		{`db.events.find({uid: 1})`, false},         // mongosh syntax is not JSON
		{`{}`, false},
	} {
		if _, err := parseMongoCommand(tc.text, true); (err == nil) != tc.ok {
			t.Errorf("%s: err=%v, want ok=%v", tc.text, err, tc.ok)
		}
	}
}

// find and aggregate are capped one past queryMaxRows so a full result is
// told apart from a truncated one; a smaller limit the caller set stays.
func TestReadOnlyMongoCommandCapsResults(t *testing.T) {
	q, _ := parseMongoCommand(`{"find": "e"}`, true)
	if n, _ := asInt(lookup(q.cmd, "limit")); n != queryMaxRows+1 {
		t.Errorf("find without limit: limit=%v", lookup(q.cmd, "limit"))
	}
	q, _ = parseMongoCommand(`{"find": "e", "limit": 5}`, true)
	if n, _ := asInt(lookup(q.cmd, "limit")); n != 5 {
		t.Errorf("find limit 5 became %v", lookup(q.cmd, "limit"))
	}
	q, _ = parseMongoCommand(`{"aggregate": "e", "pipeline": [], "cursor": {}}`, true)
	stages := lookup(q.cmd, "pipeline").(bson.A)
	if last := stages[len(stages)-1].(bson.D); last[0].Key != "$limit" {
		t.Errorf("aggregate pipeline not capped: %v", stages)
	}
	if q, _ = parseMongoCommand(`{"count": "e", "$db": "logs"}`, true); q.db != "logs" || lookup(q.cmd, "$db") != nil {
		t.Errorf("$db not taken out: db=%q cmd=%v", q.db, q.cmd)
	}
	if q, _ = parseMongoCommand(`{"explain": {"find": "e"}}`, true); lookup(lookup(q.cmd, "explain").(bson.D), "limit") != nil {
		t.Errorf("explain unexpectedly capped inner find: %v", q.cmd)
	}
}

func TestParseMongoCommandPersonalAllowsWrites(t *testing.T) {
	q, err := parseMongoCommand(`{"delete": "events", "deletes": [{"q": {"uid": 1}, "limit": 1}], "$db": "app"}`, false)
	if err != nil || q.db != "app" || q.cmd[0].Key != "delete" {
		t.Fatalf("delete command: q=%+v err=%v", q, err)
	}
	// Plain read aggregate keeps $limit and batchSize so firstBatch is not
	// stopped at MongoDB's default 101 documents.
	q, err = parseMongoCommand(`{"aggregate": "events", "pipeline": [{"$match": {"uid": 1}}], "cursor": {}}`, false)
	if err != nil {
		t.Fatalf("read aggregate refused: %v", err)
	}
	stages := lookup(q.cmd, "pipeline").(bson.A)
	if last := stages[len(stages)-1].(bson.D); last[0].Key != "$limit" {
		t.Fatalf("personal read aggregate lost $limit: %v", stages)
	}
	// $out must remain the final pipeline stage (never append a $limit after it).
	q, err = parseMongoCommand(`{"aggregate": "events", "pipeline": [{"$out": "copy"}], "cursor": {}}`, false)
	if err != nil {
		t.Fatalf("aggregate with $out refused: %v", err)
	}
	stages = lookup(q.cmd, "pipeline").(bson.A)
	if len(stages) != 1 || stages[0].(bson.D)[0].Key != "$out" {
		t.Fatalf("aggregate pipeline modified: %v", stages)
	}
	if _, err := parseMongoCommand(`{}`, false); err == nil {
		t.Error("empty document allowed")
	}
	if _, err := parseMongoCommand(`db.events.deleteOne({})`, false); err == nil {
		t.Error("non-JSON command allowed")
	}
}
