package jmsd

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/jumpserver-dev/sdk-go/model"
	"golang.org/x/crypto/ssh"
)

func TestBuildTokenRequestUsesVerifiedUserID(t *testing.T) {
	user := &userRecord{ID: "verified-user-id", Username: "alice"}
	req := buildTokenRequest(user, "asset-1", "root", "ssh", "10.0.0.9:51234")
	if req.UserId != user.ID {
		t.Fatalf("UserId = %q, want %q (must always come from the hop①-verified record, never client input)", req.UserId, user.ID)
	}
	if req.AssetId != "asset-1" || req.Account != "root" || req.Protocol != "ssh" {
		t.Fatalf("unexpected token request: %+v", req)
	}
	// Forwarded so Core's own connection-token record names the caller's
	// machine. Left blank, jmsd's log was the only place a ticket could be
	// traced to a source and the JumpServer console showed none at all.
	if req.RemoteAddr != "10.0.0.9:51234" {
		t.Errorf("RemoteAddr = %q, want the caller's address forwarded to Core", req.RemoteAddr)
	}
	if req.ConnectMethod == "" {
		t.Fatal("ConnectMethod must be non-empty: the field has no blank=True on the Core side")
	}
}

func TestFilterKokoProtocols(t *testing.T) {
	in := []model.Protocol{
		{Name: "ssh", Port: 22},
		{Name: "rdp", Port: 3389},
		{Name: "MySQL", Port: 3306},
		{Name: "vnc", Port: 5900},
	}
	out := filterKokoProtocols(in)
	if len(out) != 2 {
		t.Fatalf("filterKokoProtocols(%v) = %v, want 2 koko-compatible entries", in, out)
	}
	if out[0].Name != "ssh" || out[1].Name != "MySQL" {
		t.Fatalf("unexpected protocols kept: %+v", out)
	}
}

func TestToAccountOptionsExcludesInput(t *testing.T) {
	in := []model.PermAccount{
		{Alias: "root", Name: "root", Username: "root"},
		{Alias: inputAccountAlias, Name: "manual", Username: ""},
		{Alias: "@ANON", Name: "anonymous", Username: ""},
	}
	out := toAccountOptions(in)
	if len(out) != 2 {
		t.Fatalf("toAccountOptions(%v) = %v, want @INPUT filtered out", in, out)
	}
	for _, a := range out {
		if a.Alias == inputAccountAlias {
			t.Fatalf("inputAccountAlias leaked through: %+v", out)
		}
	}
}

func TestServiceConnectPolicy(t *testing.T) {
	serviceUser := &userRecord{ID: "u1", Username: "alice", Service: true}
	personUser := &userRecord{ID: "u1", Username: "alice", Service: false}

	for _, tc := range []struct {
		name     string
		user     *userRecord
		protocol string
		command  string
		denied   bool
	}{
		{"service interactive ssh", serviceUser, "ssh", "", true},
		{"service whitespace command ssh", serviceUser, "ssh", "   ", true},
		{"service interactive mysql", serviceUser, "mysql", "", true},
		{"service mysql with command", serviceUser, "MySQL", "select 1", true},
		{"service oracle with command", serviceUser, "oracle", "select 1 from dual", true},
		{"service k8s with command", serviceUser, "k8s", "get pods", true},
		{"service sftp with command", serviceUser, "sftp", "ls", true},
		{"service ssh remote command", serviceUser, "ssh", "uptime", false},
		{"person interactive mysql", personUser, "mysql", "", false},
		{"person interactive ssh", personUser, "ssh", "", false},
	} {
		got := serviceConnectDenyReason(tc.user, tc.protocol, tc.command) != ""
		if got != tc.denied {
			t.Errorf("%s: denied=%v, want %v", tc.name, got, tc.denied)
		}
	}
}

// Service keys (sre-triage gateway / Gandalf) must be refused with 403 and a
// denied audit event before Core is ever asked to mint a ticket.
func TestHandleConnectionsRefusesServiceInteractiveAndDB(t *testing.T) {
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

	audit := &auditShipper{q: make(chan auditEvent, 4), host: "test"}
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

	post := func(nonce, protocol, command string) *httptest.ResponseRecorder {
		ts := strconv.FormatInt(time.Now().Unix(), 10)
		extra := []string{"asset-1", "root", protocol}
		if command != "" {
			extra = append(extra, command)
		}
		extra = append(extra, OnBehalfPrefix+"alice@example.com")
		payload := strings.Join(append([]string{fp, ts, nonce}, extra...), "|")
		sig, err := signer.Sign(rand.Reader, []byte(payload))
		if err != nil {
			t.Fatal(err)
		}
		body, _ := json.Marshal(connectionRequest{
			signedFields: signedFields{
				Fingerprint: fp, Ts: ts, Nonce: nonce,
				Sig:        base64.StdEncoding.EncodeToString(ssh.Marshal(sig)),
				OnBehalfOf: "alice@example.com",
			},
			Asset: "asset-1", Account: "root", Protocol: protocol, Command: command,
		})
		w := httptest.NewRecorder()
		srv.handleConnections(w, httptest.NewRequest(http.MethodPost, "/v1/connections", strings.NewReader(string(body))))
		return w
	}

	for i, tc := range []struct{ protocol, command string }{
		{"ssh", ""},
		{"mysql", ""},
		{"postgresql", "select 1"},
	} {
		w := post("n"+strconv.Itoa(i), tc.protocol, tc.command)
		if w.Code != http.StatusForbidden {
			t.Fatalf("%s/%q: status = %d %s, want 403", tc.protocol, tc.command, w.Code, w.Body)
		}
		select {
		case ev := <-audit.q:
			if ev.Action != auditTicket || ev.Status != "denied" || ev.OnBehalfOf != "alice@example.com" {
				t.Fatalf("unexpected audit event: %+v", ev)
			}
		default:
			t.Fatalf("%s/%q: expected denied audit event", tc.protocol, tc.command)
		}
	}
}
