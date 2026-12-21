package jmsd

// Running one database statement for a caller, the database half of what
// "jms -c ... -- command" does for hosts. Koko cannot serve it: its only
// non-interactive path takes ssh tickets, and for databases it runs an
// interactive usql it builds the connection string for itself.
//
// So jmsd connects itself, the way Koko does underneath: mint a ticket as the
// caller (Core checks their grant), trade it for the account's secret, run
// the statement. The secret lives for one request in this process and is
// never logged or returned. What was run is audited (action "query").
//
// Service keys (user.Service, i.e. the sre-triage gateway and Gandalf) are
// held strictly read-only here; personal Google-authenticated keys are
// bounded only by the database account Core granted them.

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"net"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/go-sql-driver/mysql"
	"github.com/jumpserver-dev/sdk-go/model"
	"golang.org/x/crypto/ssh"
)

const (
	queryTimeout  = 30 * time.Second
	queryMaxRows  = 1000
	queryMaxBytes = 1 << 20
)

// queryRequest is the body of POST /v1/query.
type queryRequest struct {
	signedFields
	Asset    string `json:"asset"`
	Account  string `json:"account"`
	Protocol string `json:"protocol"`
	SQL      string `json:"sql"`
	Database string `json:"database,omitempty"`
	// AllowWrite opts a personal key into non-read-only execution. Omitted
	// (false) by older jms binaries and by Aurora reader-to-writer fallbacks,
	// so both default safely to read-only; service keys are always read-only
	// regardless of this flag.
	AllowWrite bool `json:"allow_write,omitempty"`
}

// QueryResult is what /v1/query returns. A nil cell is SQL NULL.
type QueryResult struct {
	Columns   []string    `json:"columns"`
	Rows      [][]*string `json:"rows"`
	Truncated bool        `json:"truncated,omitempty"` // stopped at queryMaxRows or queryMaxBytes
	// Error is the database's own refusal (syntax, permission, timeout):
	// the request itself succeeded, so it is a 200 with this set, and jms
	// prints it the way the mysql client would.
	Error string `json:"error,omitempty"`

	size     int    // bytes in Rows so far, for add
	affected *int64 // non-nil for Exec writes; recorded as audit rows
}

func (s *Server) handleQuery(w http.ResponseWriter, r *http.Request) {
	var req queryRequest
	if !decodeSignedPost(w, r, &req) {
		return
	}
	if req.Asset == "" || req.Account == "" || req.SQL == "" {
		fail(w, r, "", http.StatusBadRequest, "asset, account, sql are required")
		return
	}
	extra := []string{req.Asset, req.Account, req.Protocol, req.SQL}
	if req.Database != "" {
		// Appended only when set so older jms binaries (without --database)
		// keep signing the exact 4-field payload.
		extra = append(extra, req.Database)
	}
	if req.AllowWrite {
		// Tagged and appended only when true so legacy clients (which omit
		// allow_write and default to read-only) keep signing the exact same payload.
		extra = append(extra, QueryAllowWriteTag)
	}
	user := s.authorize(w, r, req.signedFields, extra...)
	if user == nil {
		return
	}
	started := time.Now()
	ev := auditEvent{Timestamp: started, Action: auditQuery, Status: "ok", User: user.Username, OnBehalfOf: user.OnBehalfOf,
		Remote: remoteIP(r.RemoteAddr), Asset: req.Asset, Account: req.Account, Protocol: req.Protocol, Database: req.Database, SQL: req.SQL}
	refuse := func(status int, msg string) {
		ev.Status, ev.Reason, ev.Ms = "denied", msg, time.Since(started).Milliseconds()
		if status >= 500 {
			ev.Status = "error"
		}
		s.audit.send(ev)
		fail(w, r, user.Username, status, msg)
	}
	// Checked before anything is minted or dialled: a refused statement
	// costs no ticket and never reaches the database. Service keys are always
	// read-only; personal keys must opt in via allow_write (omitted by older
	// jms clients and Aurora reader-to-writer fallbacks).
	run, err := prepareQuery(req.Protocol, req.SQL, req.Database, user.Service || !req.AllowWrite)
	if err != nil {
		refuse(http.StatusBadRequest, err.Error())
		return
	}

	// Minted as the caller, so Core applies their grant exactly as for a
	// Koko session -- and keeps its own record of who opened what.
	info, err := s.core.CreateSuperConnectToken(buildTokenRequest(user, req.Asset, req.Account, req.Protocol, r.RemoteAddr))
	if err != nil {
		refuse(http.StatusBadGateway, "mint connection token: "+err.Error())
		return
	}
	ev.Ticket = info.ID
	// expireNow: the ticket is used up here; nobody should be able to take
	// it to Koko afterwards.
	token, err := s.core.GetConnectTokenInfo(info.ID, true)
	if err != nil {
		refuse(http.StatusBadGateway, "load connection secret: "+err.Error())
		return
	}
	// Readable names over the ids the request carried: the alias jms sends
	// is the account's id, which means nothing to someone reading the audit.
	// Redis accounts often have no username (or JumpServer's "null"), so the
	// account's display name stands in.
	ev.AssetName, ev.Account = token.Asset.Name, token.Account.Name
	if u := token.Account.Username; u != "" && !token.Account.IsNull() {
		ev.Account = u
	}
	if t := token.Account.SecretType.Value; t != "" && t != "password" {
		refuse(http.StatusBadRequest, fmt.Sprintf("account %s uses a %s secret; only password accounts are supported", req.Account, t))
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), queryTimeout)
	defer cancel()
	// An asset in a JumpServer zone is reached through the gateway Core
	// picked for this ticket, exactly as Koko reaches it. nil dial = direct.
	var dial dialFunc
	if gw := token.Gateway; gw != nil {
		ev.Gateway = gw.Name
		client, err := dialGateway(ctx, gw)
		if err != nil {
			refuse(http.StatusBadGateway, fmt.Sprintf("gateway %s: %v", gw.Name, err))
			return
		}
		defer client.Close()
		// SSH channels ignore SetReadDeadline (noDeadlineConn), so closing the
		// per-request gateway client on ctx cancellation is what unblocks
		// blocking commands (e.g. Redis BLPOP) when queryTimeout fires.
		stopClose := context.AfterFunc(ctx, func() { _ = client.Close() })
		defer stopClose()
		dial = func(ctx context.Context, network, addr string) (net.Conn, error) {
			conn, err := client.DialContext(ctx, network, addr)
			if err != nil {
				return nil, err
			}
			return noDeadlineConn{conn}, nil
		}
	}
	result, err := run(ctx, &token, dial)
	ev.Ms = time.Since(started).Milliseconds()
	if err != nil {
		// The database answered (or could not be reached): reported to the
		// caller as the query's own error, the way a mysql client would.
		ev.Status, ev.Reason = "error", err.Error()
		s.audit.send(ev)
		note(r, user.Username, fmt.Sprintf("query asset=%s ticket=%s failed: %v", req.Asset, info.ID, err))
		writeJSON(w, QueryResult{Error: err.Error()})
		return
	}
	n := int64(len(result.Rows))
	if result.affected != nil {
		n = *result.affected
	}
	ev.Rows = &n
	s.audit.send(ev)
	note(r, user.Username, fmt.Sprintf("query asset=%s ticket=%s rows=%d", req.Asset, info.ID, n))
	writeJSON(w, result)
}

// dialFunc reaches a database: through a zone gateway, or nil for direct.
type dialFunc func(ctx context.Context, network, addr string) (net.Conn, error)

// DialContext lets a dialFunc stand in for the drivers' dialer interfaces.
func (d dialFunc) DialContext(ctx context.Context, network, addr string) (net.Conn, error) {
	return d(ctx, network, addr)
}

// queryRun runs one checked query against the database token describes.
type queryRun func(ctx context.Context, token *model.ConnectToken, dial dialFunc) (QueryResult, error)

var validDatabaseName = regexp.MustCompile(`^[A-Za-z0-9._$-]{1,128}$`)

// prepareQuery validates text for protocol and returns what runs it.
// When readOnly is true (service keys), anything that can write is refused
// before a ticket is minted. The protocols here are exactly QueryProtocols
// (kind.go), which jms uses to decide what "-- command" means for an asset.
func prepareQuery(protocol, text, database string, readOnly bool) (queryRun, error) {
	if database != "" && !validDatabaseName.MatchString(database) {
		return nil, fmt.Errorf("invalid database name %q", database)
	}
	switch protocol {
	case "mysql", "postgresql":
		if strings.TrimSpace(text) == "" {
			return nil, errors.New("empty query")
		}
		isPG := protocol == "postgresql"
		if readOnly {
			// PostgreSQL enforces READ ONLY for DDL too, and runReadOnly uses
			// PrepareContext (Extended Query Protocol) to forbid multi-statement
			// escape like "SELECT 1; COMMIT; DELETE ...". MySQL commits DDL
			// implicitly, so the verb check + blocking /*! comments is the real gate.
			if err := readOnlyStatement(text, !isPG); err != nil {
				return nil, err
			}
		}
		if isPG {
			expectRows := readOnly || pgExpectRows(text)
			return func(ctx context.Context, t *model.ConnectToken, d dialFunc) (QueryResult, error) {
				return runPostgres(ctx, t, d, text, database, readOnly, expectRows)
			}, nil
		}
		expectRows := readOnly || mysqlExpectRows(text)
		return func(ctx context.Context, t *model.ConnectToken, d dialFunc) (QueryResult, error) {
			return runMySQL(ctx, t, d, text, database, readOnly, expectRows)
		}, nil
	case "redis":
		if database != "" {
			if n, err := strconv.Atoi(database); err != nil || n < 0 {
				return nil, fmt.Errorf("redis database must be a non-negative integer, not %q", database)
			}
		}
		args, err := parseRedisCommand(text, readOnly)
		if err != nil {
			return nil, err
		}
		return func(ctx context.Context, t *model.ConnectToken, d dialFunc) (QueryResult, error) {
			return runRedis(ctx, t, d, args, database)
		}, nil
	case "mongodb":
		q, err := parseMongoCommand(text, readOnly)
		if err != nil {
			return nil, err
		}
		return func(ctx context.Context, t *model.ConnectToken, d dialFunc) (QueryResult, error) {
			return runMongo(ctx, t, d, q, database)
		}, nil
	}
	return nil, fmt.Errorf("queries are supported over %s, not %q", strings.Join(QueryProtocols, ", "), protocol)
}

// add appends a row unless the result is already at queryMaxRows or past
// queryMaxBytes, in which case it marks the result truncated and reports
// false so the caller stops reading.
func (r *QueryResult) add(row []*string) bool {
	if len(r.Rows) >= queryMaxRows || r.size > queryMaxBytes {
		r.Truncated = true
		return false
	}
	for _, c := range row {
		if c != nil {
			r.size += len(*c)
		}
	}
	r.Rows = append(r.Rows, row)
	return true
}

// runMySQL connects as token's account, the way Koko would, and runs query.
func runMySQL(ctx context.Context, token *model.ConnectToken, dial dialFunc, query, database string, readOnly, expectRows bool) (QueryResult, error) {
	port := token.Asset.ProtocolPort("mysql")
	if port == 0 {
		port = 3306
	}
	cfg := mysql.NewConfig()
	cfg.User, cfg.Passwd = token.Account.Username, token.Account.Secret
	cfg.Net, cfg.Addr = "tcp", net.JoinHostPort(token.Asset.Address, strconv.Itoa(port))
	cfg.DBName = token.Asset.SpecInfo.DBName
	if database != "" {
		cfg.DBName = database
	}
	cfg.Timeout, cfg.ReadTimeout = 10*time.Second, queryTimeout+5*time.Second
	if dial != nil {
		cfg.DialFunc = dial
	}
	connector, err := mysql.NewConnector(cfg)
	if err != nil {
		return QueryResult{}, err
	}
	// Server-side timeout for read-only SELECTs (MySQL ignores
	// MAX_EXECUTION_TIME for writes and some flavours; ctx deadline still holds).
	setup := fmt.Sprintf("SET SESSION MAX_EXECUTION_TIME=%d", queryTimeout.Milliseconds())
	if readOnly {
		return runReadOnly(ctx, connector, setup, query, false)
	}
	return runStatement(ctx, connector, setup, query, false, expectRows)
}

// runReadOnly runs sql inside a READ ONLY transaction that is always rolled
// back. The transaction is the second line of defence -- the first is that
// the account granted should only hold SELECT -- and readOnlyStatement is
// what stops DDL, which would commit implicitly and escape it.
//
// When usePrepared is true (PostgreSQL), the statement is prepared inside the
// transaction so PostgreSQL's Extended Query Protocol rejects multi-statement
// strings (lib/pq's parameterless QueryContext otherwise uses Simple Query,
// which would allow "SELECT 1; COMMIT; DELETE ...").
//
// setup runs first inside the transaction (a server-side statement timeout);
// its failure is ignored.
func runReadOnly(ctx context.Context, connector driver.Connector, setup, query string, usePrepared bool) (QueryResult, error) {
	db := sql.OpenDB(connector)
	defer db.Close()
	conn, err := db.Conn(ctx)
	if err != nil {
		return QueryResult{}, err
	}
	defer conn.Close()
	tx, err := conn.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return QueryResult{}, err
	}
	defer func() { _ = tx.Rollback() }()
	_, _ = tx.ExecContext(ctx, setup)

	var rows *sql.Rows
	if usePrepared {
		stmt, err := tx.PrepareContext(ctx, query)
		if err != nil {
			return QueryResult{}, err
		}
		defer stmt.Close()
		rows, err = stmt.QueryContext(ctx)
		if err != nil {
			return QueryResult{}, err
		}
	} else {
		rows, err = tx.QueryContext(ctx, query)
		if err != nil {
			return QueryResult{}, err
		}
	}
	return scanRows(rows)
}

// runStatement runs a personal statement in autocommit mode on one dedicated
// connection. When usePrepared is true (PostgreSQL), PrepareContext forces the
// Extended Query Protocol so single-statement semantics hold just like MySQL's
// multiStatements=false. When expectRows is true, rows are scanned; otherwise
// RowsAffected is returned in a one-row result so jms prints it with no
// response-format change.
func runStatement(ctx context.Context, connector driver.Connector, setup, query string, usePrepared, expectRows bool) (QueryResult, error) {
	db := sql.OpenDB(connector)
	defer db.Close()
	conn, err := db.Conn(ctx)
	if err != nil {
		return QueryResult{}, err
	}
	defer conn.Close()
	_, _ = conn.ExecContext(ctx, setup)

	if usePrepared {
		stmt, err := conn.PrepareContext(ctx, query)
		if err != nil {
			return QueryResult{}, err
		}
		defer stmt.Close()
		if expectRows {
			rows, err := stmt.QueryContext(ctx)
			if err != nil {
				return QueryResult{}, err
			}
			return scanRows(rows)
		}
		res, err := stmt.ExecContext(ctx)
		if err != nil {
			return QueryResult{}, err
		}
		n, _ := res.RowsAffected()
		return rowsAffectedResult(n), nil
	}

	if expectRows {
		rows, err := conn.QueryContext(ctx, query)
		if err != nil {
			return QueryResult{}, err
		}
		return scanRows(rows)
	}
	res, err := conn.ExecContext(ctx, query)
	if err != nil {
		return QueryResult{}, err
	}
	n, _ := res.RowsAffected()
	return rowsAffectedResult(n), nil
}

func rowsAffectedResult(n int64) QueryResult {
	s := strconv.FormatInt(n, 10)
	return QueryResult{
		Columns:  []string{"rows_affected"},
		Rows:     [][]*string{{&s}},
		affected: &n,
	}
}

// scanRows consumes rows up to queryMaxRows/queryMaxBytes and explicitly checks
// rows.Close() so a server error arriving after truncation (e.g. a failing
// PostgreSQL RETURNING statement) is never swallowed by a deferred close.
func scanRows(rows *sql.Rows) (QueryResult, error) {
	cols, err := rows.Columns()
	if err != nil {
		_ = rows.Close()
		return QueryResult{}, err
	}
	out := QueryResult{Columns: cols, Rows: [][]*string{}}
	raw := make([]sql.RawBytes, len(cols))
	dest := make([]any, len(cols))
	for i := range raw {
		dest[i] = &raw[i]
	}
	for rows.Next() {
		if err := rows.Scan(dest...); err != nil {
			_ = rows.Close()
			return QueryResult{}, err
		}
		row := make([]*string, len(cols))
		for i, b := range raw {
			if b != nil {
				v := string(b)
				row[i] = &v
			}
		}
		if !out.add(row) {
			break
		}
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return QueryResult{}, err
	}
	if err := rows.Close(); err != nil {
		return QueryResult{}, err
	}
	return out, nil
}

var (
	// readOnlyVerbs are statements that cannot change data. Everything else
	// is refused before a connection is made, DDL above all: MySQL commits
	// DDL implicitly, so a READ ONLY transaction would not contain it.
	readOnlyVerbs = map[string]bool{"select": true, "show": true, "describe": true, "desc": true, "explain": true, "with": true}
	mysqlRowVerbs = map[string]bool{
		"select": true, "show": true, "describe": true, "desc": true, "explain": true,
		"call": true, "analyze": true, "check": true, "optimize": true, "repair": true, "checksum": true,
		"table": true, "values": true,
	}
	pgRowVerbs = map[string]bool{"select": true, "show": true, "explain": true, "table": true, "values": true}
)

// sqlTopTokens returns lowercase ASCII words at parenthesis depth 0, skipping
// dialect-appropriate comments and string/quoted literals:
//   - mysql=true:  "-- " (space/control/EOF after --), "#", "/*...*/", '...', "...", `...`
//   - mysql=false (PostgreSQL): "--", "/*...*/", '...', "...", $$...$$, $tag$...$tag$
//     (leaving #>, #>> JSON operators intact, and not treating $$ as quotes in MySQL).
func sqlTopTokens(s string, mysql bool) []string {
	var tokens []string
	depth := 0
	for i := 0; i < len(s); {
		c := s[i]
		switch {
		case c == '-' && i+1 < len(s) && s[i+1] == '-' && (!mysql || i+2 == len(s) || s[i+2] <= ' '):
			i += 2
			for i < len(s) && s[i] != '\n' {
				i++
			}
		case mysql && c == '#':
			for i < len(s) && s[i] != '\n' {
				i++
			}
		case c == '/' && i+1 < len(s) && s[i+1] == '*':
			i += 2
			for i+1 < len(s) && !(s[i] == '*' && s[i+1] == '/') {
				i++
			}
			if i+1 < len(s) {
				i += 2
			} else {
				i = len(s)
			}
		case c == '\'' || c == '"' || (mysql && c == '`'):
			quote := c
			i++
			for i < len(s) {
				if mysql && s[i] == '\\' && quote != '`' && i+1 < len(s) {
					i += 2
					continue
				}
				if s[i] == quote {
					i++
					if i < len(s) && s[i] == quote {
						i++
						continue
					}
					break
				}
				i++
			}
		case !mysql && c == '$':
			if end := dollarQuoteEnd(s, i); end > i {
				i = end
			} else {
				i++
			}
		case c == '(':
			depth++
			i++
		case c == ')':
			if depth > 0 {
				depth--
			}
			i++
		case (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || c == '_':
			start := i
			for i < len(s) && ((s[i] >= 'a' && s[i] <= 'z') || (s[i] >= 'A' && s[i] <= 'Z') || (s[i] >= '0' && s[i] <= '9') || s[i] == '_') {
				i++
			}
			if depth == 0 {
				tokens = append(tokens, strings.ToLower(s[start:i]))
			}
		default:
			i++
		}
	}
	return tokens
}

// dollarQuoteEnd parses a PostgreSQL $tag$...$tag$ string starting at s[i] == '$',
// returning the index past the closing tag, or i if s[i:] is not a dollar quote.
func dollarQuoteEnd(s string, i int) int {
	j := i + 1
	for j < len(s) && ((s[j] >= 'a' && s[j] <= 'z') || (s[j] >= 'A' && s[j] <= 'Z') || (s[j] >= '0' && s[j] <= '9') || s[j] == '_') {
		j++
	}
	if j >= len(s) || s[j] != '$' {
		return i
	}
	tag := s[i : j+1]
	if idx := strings.Index(s[j+1:], tag); idx >= 0 {
		return j + 1 + idx + len(tag)
	}
	return len(s)
}

func hasIntoFileClause(tokens []string) bool {
	for i := 0; i+1 < len(tokens); i++ {
		if tokens[i] == "into" && (tokens[i+1] == "outfile" || tokens[i+1] == "dumpfile") {
			return true
		}
	}
	return false
}

func readOnlyStatement(query string, hashComment bool) error {
	// MySQL executes /*! ... */ comments as SQL; reject them in read-only mode
	// rather than letting comment stripping hide a write or multi-statement.
	if strings.Contains(query, "/*!") {
		return errors.New("MySQL executable comments (/*! ... */) are not allowed in read-only mode")
	}
	tokens := sqlTopTokens(query, hashComment)
	verb := ""
	if len(tokens) > 0 {
		verb = tokens[0]
	}
	if !readOnlyVerbs[verb] {
		return fmt.Errorf("only SELECT, SHOW, DESCRIBE, EXPLAIN and WITH statements are allowed, not %q", verb)
	}
	if hasIntoFileClause(tokens) {
		return errors.New("SELECT ... INTO OUTFILE/DUMPFILE is not allowed")
	}
	return nil
}

// withMainVerbIsRow inspects tokens after an initial "with" (whose CTE bodies
// were already skipped by sqlTopTokens's parenthesis tracking) to tell whether
// the main statement produces rows (SELECT/TABLE/VALUES) or is a write
// (INSERT/UPDATE/DELETE/MERGE).
func withMainVerbIsRow(tokens []string) bool {
	for _, tok := range tokens[1:] {
		switch tok {
		case "select", "table", "values":
			return true
		case "insert", "update", "delete", "merge":
			return false
		}
	}
	return true
}

func mysqlExpectRows(query string) bool {
	tokens := sqlTopTokens(query, true)
	if len(tokens) == 0 || hasIntoFileClause(tokens) {
		return false
	}
	if tokens[0] == "with" {
		return withMainVerbIsRow(tokens)
	}
	return mysqlRowVerbs[tokens[0]]
}

// pgExpectRows reports whether a PostgreSQL statement returns rows: either a
// top-level RETURNING clause, or a main verb that produces a result set.
func pgExpectRows(query string) bool {
	tokens := sqlTopTokens(query, false)
	if len(tokens) == 0 {
		return false
	}
	for _, tok := range tokens {
		if tok == "returning" {
			return true
		}
	}
	if tokens[0] == "with" {
		return withMainVerbIsRow(tokens)
	}
	return pgRowVerbs[tokens[0]]
}

// dialGateway logs in to a zone's gateway the way Koko does
// (pkg/proxy/domain_gateway.go createGatewaySSHClient): its account's key or
// password, and no host key check -- JumpServer stores none to check against,
// and this matches the risk Koko already runs.
//
// Bounded by ctx as a whole, handshake included: ssh.ClientConfig.Timeout
// covers only the TCP connect, and a gateway that accepts the socket but never
// speaks would otherwise hold the request forever.
func dialGateway(ctx context.Context, gw *model.Gateway) (*ssh.Client, error) {
	var auth []ssh.AuthMethod
	if gw.Account.IsSSHKey() {
		signer, err := ssh.ParsePrivateKey([]byte(gw.Account.Secret))
		if err != nil {
			return nil, fmt.Errorf("parse gateway key: %w", err)
		}
		auth = append(auth, ssh.PublicKeys(signer))
	} else {
		secret := gw.Account.Secret
		auth = append(auth, ssh.Password(secret), ssh.KeyboardInteractive(
			func(string, string, []string, []bool) ([]string, error) { return []string{secret}, nil }))
	}
	port := gw.Protocols.GetProtocolPort("ssh")
	if port == 0 {
		port = 22
	}
	addr := net.JoinHostPort(gw.Address, strconv.Itoa(port))
	var d net.Dialer
	conn, err := d.DialContext(ctx, "tcp", addr)
	if err != nil {
		return nil, err
	}
	if deadline, ok := ctx.Deadline(); ok {
		_ = conn.SetDeadline(deadline)
	}
	c, chans, reqs, err := ssh.NewClientConn(conn, addr, &ssh.ClientConfig{
		User:            gw.Account.Username,
		Auth:            auth,
		HostKeyCallback: ssh.InsecureIgnoreHostKey(),
	})
	if err != nil {
		_ = conn.Close()
		return nil, err
	}
	_ = conn.SetDeadline(time.Time{}) // the query's own timeouts take over from here
	return ssh.NewClient(c, chans, reqs), nil
}

// noDeadlineConn is a connection forwarded through a gateway. The MySQL
// driver sets read/write deadlines on every packet and treats a failure as a
// dead connection ("invalid connection"); an SSH channel supports none. The
// deadlines are dropped: the query context, MAX_EXECUTION_TIME and closing
// the gateway client are what bound the query instead.
type noDeadlineConn struct{ net.Conn }

func (noDeadlineConn) SetDeadline(time.Time) error      { return nil }
func (noDeadlineConn) SetReadDeadline(time.Time) error  { return nil }
func (noDeadlineConn) SetWriteDeadline(time.Time) error { return nil }
