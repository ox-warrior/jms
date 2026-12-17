package cli

import (
	"errors"
	"fmt"
	"net"
	"net/url"
	"regexp"
	"strconv"
	"strings"

	"github.com/leiyupeng/jumpserver-cli/internal/jmsd"
)

// shortcutTarget is the parsed form of "-c TYPE [NAME]", mfmc's own syntax
// carried over so the muscle memory transfers. Name is "" for the kind-only
// form ("-c ec2"), which pre-filters the TUI (tui.Options.InitialKind) instead
// of connecting headlessly.
type shortcutTarget struct {
	Kind     jmsd.ResourceKind
	Name     string
	Scheme   string
	Port     int
	Database string
}

var (
	// Reject any URI authority containing '@' (userinfo), any bare user:pass@host
	// token anywhere in the string, or password query/kv pairs.
	targetCredRe   = regexp.MustCompile(`(?i)://[^/\r\n]*@|(?:^|\s)[^/\s@]*:[^/\s@]+@|[?&](?:password|passwd|pwd)=|(?:^|\s)(?:password|passwd|pwd)\s*=`)
	safeKindTokRe  = regexp.MustCompile(`^[A-Za-z0-9_-]{1,32}$`)
	errTargetCred  = errors.New("-c: target must not contain credentials (remove username/password and pass the asset name, address, or passwordless URI)")
	rdsURISchemes  = map[string]bool{"mysql": true, "mariadb": true, "postgres": true, "postgresql": true, "mongodb": true, "mongodb+srv": true, "clickhouse": true, "oracle": true, "sqlserver": true}
	redisURIScheme = map[string]bool{"redis": true, "rediss": true}
)

func hasTargetCredential(raw string) bool {
	if targetCredRe.MatchString(raw) {
		return true
	}
	if decoded, err := url.QueryUnescape(raw); err == nil && decoded != raw && targetCredRe.MatchString(decoded) {
		return true
	}
	if decoded, err := url.PathUnescape(raw); err == nil && decoded != raw && targetCredRe.MatchString(decoded) {
		return true
	}
	return false
}

// normalizeDBTarget strips passwordless connection URIs (redis://host:6379/2)
// and host:port forms for database targets, rejecting embedded credentials
// without echoing the raw input.
func normalizeDBTarget(kind jmsd.ResourceKind, raw, flagDB string) (name, scheme string, port int, database string, err error) {
	if hasTargetCredential(raw) {
		return "", "", 0, "", errTargetCred
	}
	database = flagDB
	if strings.Contains(raw, "://") {
		u, err := url.Parse(raw)
		if err != nil || u.Hostname() == "" {
			return "", "", 0, "", errors.New("-c: invalid database URI")
		}
		scheme = strings.ToLower(u.Scheme)
		allowed := (kind == jmsd.ResourceRedis && redisURIScheme[scheme]) ||
			(kind == jmsd.ResourceRDS && rdsURISchemes[scheme])
		if !allowed {
			return "", "", 0, "", fmt.Errorf("-c: URI scheme %q is not valid for %s targets", scheme, kind)
		}
		if u.User != nil {
			return "", "", 0, "", errTargetCred
		}
		for k := range u.Query() {
			switch strings.ToLower(k) {
			case "password", "passwd", "pwd":
				return "", "", 0, "", errTargetCred
			}
		}
		if p := u.Port(); p != "" {
			n, err := strconv.Atoi(p)
			if err != nil || n < 1 || n > 65535 {
				return "", "", 0, "", errors.New("-c: invalid port in target URI")
			}
			port = n
		}
		if uriDB := strings.TrimPrefix(u.Path, "/"); uriDB != "" {
			if strings.Contains(uriDB, "/") {
				return "", "", 0, "", errors.New("-c: invalid database path in target URI")
			}
			if database != "" && database != uriDB {
				return "", "", 0, "", errors.New("--database conflicts with database in target URI")
			}
			database = uriDB
		}
		return u.Hostname(), scheme, port, database, nil
	}
	if host, portStr, err := net.SplitHostPort(raw); err == nil && host != "" {
		if n, err := strconv.Atoi(portStr); err == nil && n >= 1 && n <= 65535 {
			return host, "", n, database, nil
		}
	}
	return raw, "", 0, database, nil
}

// parseShortcut parses one "-c" value. Exactly one or two whitespace-separated
// fields, so a third field is not "extra text ignored" but "not this syntax",
// and is refused -- the same call mfmc makes.
func parseShortcut(command string) (shortcutTarget, error) {
	if hasTargetCredential(command) {
		return shortcutTarget{}, errTargetCred
	}
	fields := strings.Fields(command)
	if len(fields) != 1 && len(fields) != 2 {
		return shortcutTarget{}, errors.New("-c: expected \"type\" or \"type name\"")
	}
	kind, ok := jmsd.ParseResourceKind(fields[0])
	if !ok {
		if safeKindTokRe.MatchString(fields[0]) {
			return shortcutTarget{}, fmt.Errorf("-c: unknown resource type %q (want one of: %s)",
				fields[0], strings.Join(jmsd.ResourceKindTokens(), ", "))
		}
		return shortcutTarget{}, fmt.Errorf("-c: unknown resource type (want one of: %s)",
			strings.Join(jmsd.ResourceKindTokens(), ", "))
	}
	target := shortcutTarget{Kind: kind}
	if len(fields) == 2 {
		target.Name = fields[1]
	}
	return target, nil
}

// parseCommandFlags validates and parses the "-c"/"--account" flag pair.
// A nil target means no "-c" was given -- the ordinary TUI launch.
//
// --account is rejected outright when it cannot mean anything: with no "-c"
// at all, or with a kind-only "-c" (nothing to connect to, so nothing to pin
// an account on). Silently ignoring it in either case would connect as the
// default account with no sign that --account was even noticed.
//
// A remote command ("-- CMD") gets the same treatment for the same reason:
// without a named asset there is nowhere to run it, and dropping it would open
// a TUI or a shell where the caller -- often a script or an AI agent -- asked
// for one command's output.
func parseCommandFlags(flags rootFlags) (*shortcutTarget, error) {
	if flags.command == "" {
		if flags.account != "" {
			return nil, errors.New("--account requires -c \"type name\"")
		}
		if flags.database != "" {
			return nil, errors.New("--database requires -c \"type name\" -- query")
		}
		if flags.remoteCommand != "" {
			return nil, errors.New("a remote command requires -c \"type name\", as in: jms -c \"ec2 name\" -- uptime")
		}
		return nil, nil
	}
	target, err := parseShortcut(flags.command)
	if err != nil {
		return nil, err
	}
	if flags.account != "" && target.Name == "" {
		return nil, errors.New("--account requires -c \"type name\" (a name, not just a type)")
	}
	if flags.database != "" && (target.Name == "" || flags.remoteCommand == "") {
		return nil, errors.New("--database requires -c \"type name\" -- query")
	}
	if flags.remoteCommand != "" && target.Name == "" {
		return nil, errors.New("a remote command requires -c \"type name\" (a name, not just a type)")
	}
	target.Database = flags.database
	if target.Name != "" && (target.Kind == jmsd.ResourceRDS || target.Kind == jmsd.ResourceRedis) {
		name, scheme, port, db, err := normalizeDBTarget(target.Kind, target.Name, flags.database)
		if err != nil {
			return nil, err
		}
		target.Name = name
		target.Scheme = scheme
		target.Port = port
		if flags.remoteCommand != "" {
			target.Database = db
		}
	}
	return &target, nil
}
