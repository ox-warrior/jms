package jmsd

import "testing"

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
		{"", false},
		{"   ", false},
	} {
		if err := readOnlyStatement(tc.sql); (err == nil) != tc.ok {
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
		if _, err := prepareQuery(tc.protocol, tc.query, tc.db); (err == nil) != tc.ok {
			t.Errorf("prepareQuery(%q, %q, db=%q) = %v, want ok=%v", tc.protocol, tc.query, tc.db, err, tc.ok)
		}
	}
}
