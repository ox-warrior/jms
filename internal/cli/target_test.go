package cli

import (
	"strings"
	"testing"

	"github.com/leiyupeng/jumpserver-cli/internal/jmsd"
)

func TestParseShortcut(t *testing.T) {
	cases := []struct {
		name    string
		command string
		want    shortcutTarget
	}{
		{"kind and name", "ec2 ng0", shortcutTarget{Kind: jmsd.ResourceEC2, Name: "ng0"}},
		{"kind only", "ec2", shortcutTarget{Kind: jmsd.ResourceEC2}},
		{"kubernetes alias", "kubernetes prod", shortcutTarget{Kind: jmsd.ResourceK8s, Name: "prod"}},
		{"case-insensitive kind", "K8S prod", shortcutTarget{Kind: jmsd.ResourceK8s, Name: "prod"}},
		// mfmc's own preprocessing collapses runs of whitespace before
		// splitting -- strings.Fields does this for free.
		{"extra whitespace collapses", "  ec2    ng0  ", shortcutTarget{Kind: jmsd.ResourceEC2, Name: "ng0"}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got, err := parseShortcut(c.command)
			if err != nil {
				t.Fatalf("parseShortcut(%q) error = %v, want nil", c.command, err)
			}
			if got != c.want {
				t.Errorf("parseShortcut(%q) = %+v, want %+v", c.command, got, c.want)
			}
		})
	}
}

func TestParseShortcutRejectsUnknownType(t *testing.T) {
	_, err := parseShortcut("ec3 ng0")
	if err == nil {
		t.Fatal("parseShortcut(\"ec3 ng0\") error = nil, want an error")
	}
}

func TestParseShortcutRejectsWrongFieldCount(t *testing.T) {
	cases := []string{"", "ec2 ng0 root", "  "}
	for _, command := range cases {
		if _, err := parseShortcut(command); err == nil {
			t.Errorf("parseShortcut(%q) error = nil, want an error -- mfmc's own syntax is exactly 1 or 2 fields", command)
		}
	}
}

// A remote command with nowhere to run must fail, not be dropped: dropped, it
// opens a TUI or a shell under a caller (often an AI agent) that asked for one
// command's output and has no way to answer either.
func TestRemoteCommandNeedsANamedAsset(t *testing.T) {
	for _, tc := range []struct {
		name    string
		flags   rootFlags
		wantErr bool
	}{
		{name: "named asset", flags: rootFlags{command: "ec2 ng0", remoteCommand: "uptime"}},
		{name: "no -c", flags: rootFlags{remoteCommand: "uptime"}, wantErr: true},
		{name: "kind only", flags: rootFlags{command: "ec2", remoteCommand: "uptime"}, wantErr: true},
		{name: "database with query", flags: rootFlags{command: "rds pg0", remoteCommand: "select 1", database: "app"}},
		{name: "database without query", flags: rootFlags{command: "rds pg0", database: "app"}, wantErr: true},
		{name: "database without -c", flags: rootFlags{database: "app"}, wantErr: true},
		{name: "uri database with query", flags: rootFlags{command: "redis redis://10.0.0.1:6379/2", remoteCommand: "INFO"}},
		{name: "uri database conflicts with flag", flags: rootFlags{command: "redis redis://10.0.0.1:6379/2", remoteCommand: "INFO", database: "3"}, wantErr: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := parseCommandFlags(tc.flags)
			if (err != nil) != tc.wantErr {
				t.Fatalf("parseCommandFlags(%+v) error = %v, wantErr %t", tc.flags, err, tc.wantErr)
			}
		})
	}
}

func TestTargetCredentialRejectionAndNormalization(t *testing.T) {
	for _, tc := range []struct {
		raw, secret string
	}{
		{"redis redis://:s3cr3t@10.0.0.1:6379/2", "s3cr3t"},
		{"rds mysql://admin:s3cr3t@db.example.com:3306/app", "s3cr3t"},
		{"redis redis://10.0.0.1:6379/2?password=s3cr3t", "s3cr3t"},
		{"redis redis://10.0.0.1:6379/2?%70wd=s3cr3t", "s3cr3t"},
		{"redis :s3cr3t@10.0.0.1:6379", "s3cr3t"},
		{"ec2 user:s3cr3t@10.0.0.1", "s3cr3t"},
		{"k8s user:s3cr3t@cluster-a", "s3cr3t"},
		{"redis redis://:two s3cr3t@db", "s3cr3t"},
		{"rds db password=s3cr3t", "s3cr3t"},
	} {
		_, err := parseCommandFlags(rootFlags{command: tc.raw, remoteCommand: "INFO"})
		if err == nil {
			t.Fatalf("expected credential rejection for %q", tc.raw)
		}
		if strings.Contains(err.Error(), tc.secret) {
			t.Fatalf("error leaked secret for %q: %v", tc.raw, err)
		}
	}

	// Database conflict must not echo raw database values.
	_, err := parseCommandFlags(rootFlags{command: "redis redis://10.0.0.1:6379/secret_uri_db", remoteCommand: "INFO", database: "secret_flag_db"})
	if err == nil || strings.Contains(err.Error(), "secret_uri_db") || strings.Contains(err.Error(), "secret_flag_db") {
		t.Fatalf("database conflict error = %v, want rejection without echoing db names", err)
	}

	// Scheme must match resource kind.
	if _, err := parseCommandFlags(rootFlags{command: "redis mysql://10.0.0.1:3306/app", remoteCommand: "INFO"}); err == nil {
		t.Fatal("expected scheme/kind mismatch rejection for redis + mysql://")
	}

	got, err := parseCommandFlags(rootFlags{command: "redis redis://10.210.1.125:6379/2", remoteCommand: "INFO"})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if got.Name != "10.210.1.125" || got.Scheme != "redis" || got.Port != 6379 || got.Database != "2" {
		t.Fatalf("got %+v, want Name=10.210.1.125 Scheme=redis Port=6379 Database=2", got)
	}

	gotHP, err := parseCommandFlags(rootFlags{command: "rds db.example.com:3306", remoteCommand: "select 1"})
	if err != nil || gotHP.Name != "db.example.com" || gotHP.Port != 3306 {
		t.Fatalf("host:port parse = (%+v, %v), want db.example.com:3306", gotHP, err)
	}

	// Protocol validation: default port fallback, unknown port, scheme mismatch, Aurora SSH guard.
	if err := validateHeadlessProtocol(headlessTarget{Port: 3307}, "db", jmsd.ProtocolOption{Name: "mysql", Port: 0}, true, false); err == nil {
		t.Fatal("expected default port 3306 vs requested 3307 mismatch")
	}
	if err := validateHeadlessProtocol(headlessTarget{Port: 3306}, "db", jmsd.ProtocolOption{Name: "mysql", Port: 0}, true, false); err != nil {
		t.Fatalf("expected default port 3306 to satisfy requested 3306, got %v", err)
	}
	if err := validateHeadlessProtocol(headlessTarget{Port: 9000}, "db", jmsd.ProtocolOption{Name: "custom", Port: 0}, true, false); err == nil {
		t.Fatal("expected rejection when protocol port cannot be verified")
	}
	if err := validateHeadlessProtocol(headlessTarget{Scheme: "mysql"}, "db", jmsd.ProtocolOption{Name: "postgresql", Port: 5432}, true, false); err == nil {
		t.Fatal("expected rejection for mysql URI against postgresql asset")
	}
	if err := validateHeadlessProtocol(headlessTarget{}, "db", jmsd.ProtocolOption{Name: "ssh", Port: 22}, false, true); err == nil {
		t.Fatal("expected Aurora fallback to refuse non-query SSH protocol")
	}
}
