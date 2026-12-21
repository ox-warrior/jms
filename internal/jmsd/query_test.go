package jmsd

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"database/sql/driver"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"
)

// What reaches the database. DDL is the case that matters most: MySQL commits
// it implicitly, so the READ ONLY transaction would not stop it.
func TestReadOnlyStatement(t *testing.T) {
	for _, tc := range []struct {
		sql string
		ok  bool
	}{
		{"select 1", true},
		{"  SELECT * FROM t WHERE a = ';'", true},
		{"/* hi */ show tables", true},
		{"-- note\nexplain select 1", true},
		{"# note\ndesc t", true},
		{"with x as (select 1) select * from x", true},
		{"drop table t", false},
		{"/* select */ delete from t", false},
		{"update t set a=1", false},
		{"truncate t", false},
		{"select * from t into outfile '/tmp/x'", false},
		{"select * from t into /* comment */ outfile '/tmp/x'", false},
		{"select * from t into /* comment */ dumpfile '/tmp/x'", false},
		// In MySQL, -- only starts a comment when followed by whitespace/control,
		// and $$ is not a dollar-quote delimiter.
		{"select 1 --x\ninto outfile '/tmp/x'", false},
		{"select 1 --into outfile '/tmp/x'", false},
		{"select $$ into outfile '/tmp/x' $$", false},
		{"/*!50000 DROP TABLE t */ SELECT 1", false},
		{"SELECT 1 /*! ; DELETE FROM t */", false},
		{"", false},
		{"   ", false},
	} {
		if err := readOnlyStatement(tc.sql, true); (err == nil) != tc.ok {
			t.Errorf("readOnlyStatement(%q) = %v, want ok=%v", tc.sql, err, tc.ok)
		}
	}
}

// A bad database name must be refused before jmsd mints a ticket or builds a
// DSN, and Redis requires a non-negative DB index.
func TestPrepareQueryDatabaseValidation(t *testing.T) {
	for _, tc := range []struct {
		protocol, query, db string
		ok                  bool
	}{
		{"postgresql", "select 1", "app_prod", true},
		{"mysql", "select 1", "app-db_01", true},
		{"redis", "PING", "3", true},
		{"postgresql", "select 1", "db?sslmode=disable", false},
		{"postgresql", "select 1", "../other", false},
		{"redis", "PING", "notanumber", false},
		{"redis", "PING", "-1", false},
	} {
		if _, err := prepareQuery(tc.protocol, tc.query, tc.db, true); (err == nil) != tc.ok {
			t.Errorf("prepareQuery(%q, %q, db=%q, readOnly=true) = %v, want ok=%v", tc.protocol, tc.query, tc.db, err, tc.ok)
		}
	}
}

func TestPrepareQueryReadOnlyVsPersonal(t *testing.T) {
	for _, tc := range []struct {
		protocol, query string
		readOnly        bool
		ok              bool
	}{
		{"mysql", "DELETE FROM orders WHERE id = 1", true, false},
		{"mysql", "DELETE FROM orders WHERE id = 1", false, true},
		{"mysql", "   ", false, false},
		{"postgresql", "UPDATE orders SET status = 'done' WHERE id = 1 RETURNING id", true, false},
		{"postgresql", "UPDATE orders SET status = 'done' WHERE id = 1 RETURNING id", false, true},
		{"redis", "SET k v", true, false},
		{"redis", "SET k v", false, true},
		{"mongodb", `{"delete": "events", "deletes": [{"q": {"id": 1}, "limit": 1}]}`, true, false},
		{"mongodb", `{"delete": "events", "deletes": [{"q": {"id": 1}, "limit": 1}]}`, false, true},
	} {
		if _, err := prepareQuery(tc.protocol, tc.query, "", tc.readOnly); (err == nil) != tc.ok {
			t.Errorf("prepareQuery(%q, %q, readOnly=%v) = %v, want ok=%v", tc.protocol, tc.query, tc.readOnly, err, tc.ok)
		}
	}
}

func TestSQLRoutingHelpers(t *testing.T) {
	for _, tc := range []struct {
		sql           string
		wantMySQLRows bool
		wantPGRows    bool
	}{
		{"SELECT 1", true, true},
		{"CALL my_proc()", true, false},
		{"ANALYZE TABLE orders", true, false},
		{"SELECT * FROM t INTO OUTFILE '/tmp/x'", false, true},
		{"SELECT * FROM t INTO /* c */ OUTFILE '/tmp/x'", false, true},
		{"WITH x AS (SELECT 1) SELECT * FROM x", true, true},
		{"WITH x AS (SELECT 1) DELETE FROM t WHERE id IN (SELECT * FROM x)", false, false},
		{"WITH x AS (SELECT 1) UPDATE t SET a = 1", false, false},
		{"WITH d AS (DELETE FROM t RETURNING id) SELECT * FROM d", true, true},
		{"DELETE FROM t WHERE id = 1", false, false},
		{"DELETE FROM t WHERE note = 'returning' -- returning", false, false},
		{"DELETE FROM t WHERE note = $$returning$$", false, false},
		{"DELETE FROM t WHERE id = 1 RETURNING *", false, true},
		// PostgreSQL JSON operators (#>, #>>) must not be parsed as MySQL # comments.
		{"UPDATE t SET j = j #> '{a}' WHERE id = 1 RETURNING j #>> '{b}'", false, true},
	} {
		if got := mysqlExpectRows(tc.sql); got != tc.wantMySQLRows {
			t.Errorf("mysqlExpectRows(%q) = %v, want %v", tc.sql, got, tc.wantMySQLRows)
		}
		if got := pgExpectRows(tc.sql); got != tc.wantPGRows {
			t.Errorf("pgExpectRows(%q) = %v, want %v", tc.sql, got, tc.wantPGRows)
		}
	}
}

// Verify driver-level invariants:
//  1. runReadOnly(usePrepared=true) prepares the query inside the READ ONLY tx
//     (forcing PostgreSQL Extended Query Protocol so multi-statements fail).
//  2. runStatement(expectRows=false) records real RowsAffected on both the
//     returned one-row table and result.affected (used by audit).
//  3. scanRows surfaces a rows.Close() error even after truncating at queryMaxRows.
func TestRunSQLDriverContracts(t *testing.T) {
	t.Run("pg read-only uses PrepareContext inside read-only tx", func(t *testing.T) {
		fc := &fakeSQLConn{rowsCols: []string{"v"}, rowsCount: 1}
		res, err := runReadOnly(context.Background(), fakeConnector{fc}, "SET LOCAL statement_timeout = 30000", "SELECT 1", true)
		if err != nil {
			t.Fatalf("runReadOnly error: %v", err)
		}
		if !fc.beginReadOnly || !fc.rolledBack || !fc.prepared || fc.queriedDirectly {
			t.Fatalf("tx state = beginRO:%v rollback:%v prepared:%v directQuery:%v",
				fc.beginReadOnly, fc.rolledBack, fc.prepared, fc.queriedDirectly)
		}
		if len(res.Rows) != 1 {
			t.Fatalf("rows = %v, want 1 row", res.Rows)
		}
	})

	t.Run("write Exec reports RowsAffected to client and audit", func(t *testing.T) {
		fc := &fakeSQLConn{execAffected: 7}
		res, err := runStatement(context.Background(), fakeConnector{fc}, "SET SESSION MAX_EXECUTION_TIME=30000", "DELETE FROM t", false, false)
		if err != nil {
			t.Fatalf("runStatement error: %v", err)
		}
		if len(res.Columns) != 1 || res.Columns[0] != "rows_affected" || len(res.Rows) != 1 || *res.Rows[0][0] != "7" {
			t.Fatalf("result = %+v, want rows_affected=7", res)
		}
		if res.affected == nil || *res.affected != 7 {
			t.Fatalf("affected = %v, want 7", res.affected)
		}
	})

	t.Run("pg write uses PrepareContext for single-statement enforcement", func(t *testing.T) {
		fc := &fakeSQLConn{execAffected: 4}
		res, err := runStatement(context.Background(), fakeConnector{fc}, "SET statement_timeout = 30000", "DELETE FROM t", true, false)
		if err != nil {
			t.Fatalf("runStatement(pg) error: %v", err)
		}
		if !fc.prepared || fc.queriedDirectly {
			t.Fatalf("pg write state = prepared:%v directQuery:%v, want prepared only", fc.prepared, fc.queriedDirectly)
		}
		if res.affected == nil || *res.affected != 4 {
			t.Fatalf("affected = %v, want 4", res.affected)
		}
	})

	t.Run("truncation does not swallow rows.Close error", func(t *testing.T) {
		wantErr := errors.New("server error after truncation")
		fc := &fakeSQLConn{rowsCols: []string{"id"}, rowsCount: queryMaxRows + 5, closeErr: wantErr}
		_, err := runStatement(context.Background(), fakeConnector{fc}, "SET statement_timeout = 30000", "DELETE FROM t RETURNING id", true, true)
		if !errors.Is(err, wantErr) {
			t.Fatalf("err = %v, want %v", err, wantErr)
		}
	})
}

type fakeConnector struct{ conn *fakeSQLConn }

func (f fakeConnector) Connect(context.Context) (driver.Conn, error) { return f.conn, nil }
func (f fakeConnector) Driver() driver.Driver                        { return nil }

type fakeSQLConn struct {
	beginReadOnly   bool
	rolledBack      bool
	prepared        bool
	queriedDirectly bool
	execAffected    int64
	rowsCols        []string
	rowsCount       int
	closeErr        error
}

func (c *fakeSQLConn) Prepare(string) (driver.Stmt, error) {
	c.prepared = true
	return &fakeSQLStmt{conn: c}, nil
}
func (c *fakeSQLConn) Close() error              { return nil }
func (c *fakeSQLConn) Begin() (driver.Tx, error) { return &fakeSQLTx{conn: c}, nil }
func (c *fakeSQLConn) BeginTx(_ context.Context, opts driver.TxOptions) (driver.Tx, error) {
	c.beginReadOnly = opts.ReadOnly
	return &fakeSQLTx{conn: c}, nil
}
func (c *fakeSQLConn) ExecContext(_ context.Context, _ string, _ []driver.NamedValue) (driver.Result, error) {
	return driver.RowsAffected(c.execAffected), nil
}
func (c *fakeSQLConn) QueryContext(_ context.Context, _ string, _ []driver.NamedValue) (driver.Rows, error) {
	c.queriedDirectly = true
	return &fakeSQLRows{cols: c.rowsCols, total: c.rowsCount, closeErr: c.closeErr}, nil
}

type fakeSQLTx struct{ conn *fakeSQLConn }

func (t *fakeSQLTx) Commit() error   { return nil }
func (t *fakeSQLTx) Rollback() error { t.conn.rolledBack = true; return nil }

type fakeSQLStmt struct{ conn *fakeSQLConn }

func (s *fakeSQLStmt) Close() error  { return nil }
func (s *fakeSQLStmt) NumInput() int { return 0 }
func (s *fakeSQLStmt) Exec([]driver.Value) (driver.Result, error) {
	return driver.RowsAffected(s.conn.execAffected), nil
}
func (s *fakeSQLStmt) Query([]driver.Value) (driver.Rows, error) {
	return &fakeSQLRows{cols: s.conn.rowsCols, total: s.conn.rowsCount, closeErr: s.conn.closeErr}, nil
}

type fakeSQLRows struct {
	cols     []string
	total    int
	idx      int
	closeErr error
}

func (r *fakeSQLRows) Columns() []string { return r.cols }
func (r *fakeSQLRows) Close() error      { return r.closeErr }
func (r *fakeSQLRows) Next(dest []driver.Value) error {
	if r.idx >= r.total {
		return io.EOF
	}
	r.idx++
	for i := range dest {
		dest[i] = []byte("1")
	}
	return nil
}

// Service keys must remain read-only on /v1/query even when personal keys can
// run writes. Refusal happens before Core is called.
func TestHandleQueryKeepsServiceKeyReadOnly(t *testing.T) {
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	signer, err := ssh.NewSignerFromKey(priv)
	if err != nil {
		t.Fatal(err)
	}
	pub := string(ssh.MarshalAuthorizedKey(signer.PublicKey()))
	fp := ssh.FingerprintSHA256(signer.PublicKey())

	audit := &auditShipper{q: make(chan auditEvent, 2), host: "test"}
	srv := &Server{
		cfg: Config{
			Google:      GoogleConfig{HostedDomains: []string{"example.com"}},
			ServiceKeys: []ServiceKey{{PublicKey: pub}},
		},
		users: newUserDirectory(func() ([]userRecord, error) {
			return []userRecord{{ID: "u1", Username: "alice", Email: "alice@example.com"}}, nil
		}, 0),
		state: newMemStateStore(),
		audit: audit,
	}

	ts, nonce := strconv.FormatInt(time.Now().Unix(), 10), "q1"
	sqlText := "DELETE FROM orders WHERE id = 1"
	// Service key stays read-only even when it explicitly sends allow_write=true.
	payload := strings.Join([]string{fp, ts, nonce, "asset-1", "rw", "mysql", sqlText, QueryAllowWriteTag, OnBehalfPrefix + "alice@example.com"}, "|")
	sig, err := signer.Sign(rand.Reader, []byte(payload))
	if err != nil {
		t.Fatal(err)
	}
	body, _ := json.Marshal(queryRequest{
		signedFields: signedFields{
			Fingerprint: fp, Ts: ts, Nonce: nonce,
			Sig:        base64.StdEncoding.EncodeToString(ssh.Marshal(sig)),
			OnBehalfOf: "alice@example.com",
		},
		Asset: "asset-1", Account: "rw", Protocol: "mysql", SQL: sqlText, AllowWrite: true,
	})
	w := httptest.NewRecorder()
	srv.handleQuery(w, httptest.NewRequest(http.MethodPost, "/v1/query", strings.NewReader(string(body))))
	if w.Code != http.StatusBadRequest {
		t.Fatalf("status = %d %s, want 400", w.Code, w.Body)
	}
	select {
	case ev := <-audit.q:
		if ev.Action != auditQuery || ev.Status != "denied" || ev.OnBehalfOf != "alice@example.com" {
			t.Fatalf("unexpected audit event: %+v", ev)
		}
	default:
		t.Fatal("expected denied audit event")
	}

	// Legacy personal client (omitting allow_write) and Aurora reader->writer
	// fallback (allow_write=false) must both default safely to read-only.
	_, devPriv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	devSigner, err := ssh.NewSignerFromKey(devPriv)
	if err != nil {
		t.Fatal(err)
	}
	devPub := string(ssh.MarshalAuthorizedKey(devSigner.PublicKey()))
	devFP := ssh.FingerprintSHA256(devSigner.PublicKey())
	if err := srv.state.BindKey(devFP, keyBinding{UserID: "u1", PublicKey: devPub}, time.Now().Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	legacyPayload := strings.Join([]string{devFP, ts, "q2", "asset-1", "rw", "mysql", sqlText}, "|")
	legacySig, err := devSigner.Sign(rand.Reader, []byte(legacyPayload))
	if err != nil {
		t.Fatal(err)
	}
	legacyBody, _ := json.Marshal(queryRequest{
		signedFields: signedFields{
			Fingerprint: devFP, Ts: ts, Nonce: "q2",
			Sig: base64.StdEncoding.EncodeToString(ssh.Marshal(legacySig)),
		},
		Asset: "asset-1", Account: "rw", Protocol: "mysql", SQL: sqlText,
	})
	wLegacy := httptest.NewRecorder()
	srv.handleQuery(wLegacy, httptest.NewRequest(http.MethodPost, "/v1/query", strings.NewReader(string(legacyBody))))
	if wLegacy.Code != http.StatusBadRequest {
		t.Fatalf("legacy personal client without allow_write: status = %d %s, want 400", wLegacy.Code, wLegacy.Body)
	}

	// Flipping allow_write=true in transit without signing it must fail auth.
	tamperedBody, _ := json.Marshal(queryRequest{
		signedFields: signedFields{
			Fingerprint: devFP, Ts: ts, Nonce: "q3",
			Sig: base64.StdEncoding.EncodeToString(ssh.Marshal(legacySig)),
		},
		Asset: "asset-1", Account: "rw", Protocol: "mysql", SQL: sqlText, AllowWrite: true,
	})
	wTampered := httptest.NewRecorder()
	srv.handleQuery(wTampered, httptest.NewRequest(http.MethodPost, "/v1/query", strings.NewReader(string(tamperedBody))))
	if wTampered.Code != http.StatusUnauthorized {
		t.Fatalf("unsigned allow_write=true: status = %d %s, want 401", wTampered.Code, wTampered.Body)
	}
}
