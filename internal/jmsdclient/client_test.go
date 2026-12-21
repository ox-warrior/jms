package jmsdclient

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"golang.org/x/crypto/ssh"

	"github.com/leiyupeng/jumpserver-cli/internal/jmsd"
)

// The on-behalf-of name must travel with the request and be inside the
// signature, in the exact form jmsd's authorize rebuilds; without it, the
// signed payload must be what it always was, so older jmsd keep verifying.
func TestOnBehalfOfIsSent(t *testing.T) {
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	signer, err := ssh.NewSignerFromKey(priv)
	if err != nil {
		t.Fatal(err)
	}
	var got, payload string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		got = q.Get("on_behalf_of")
		payload = strings.Join([]string{q.Get("fp"), q.Get("ts"), q.Get("nonce")}, "|")
		if got != "" {
			payload += "|" + jmsd.OnBehalfPrefix + got
		}
		raw, _ := base64.StdEncoding.DecodeString(q.Get("sig"))
		var sig ssh.Signature
		if ssh.Unmarshal(raw, &sig) != nil || signer.PublicKey().Verify([]byte(payload), &sig) != nil {
			http.Error(w, `{"error":"bad signature"}`, http.StatusUnauthorized)
			return
		}
		w.Write([]byte(`{"username":"sre-triage-agent"}`))
	}))
	defer srv.Close()

	c := New(srv.URL, signer)
	if _, err := c.Whoami(context.Background()); err != nil || got != "" {
		t.Fatalf("without OnBehalfOf: err=%v, on_behalf_of=%q; want a plain, verifying request", err, got)
	}
	c.OnBehalfOf = "bob@example.com"
	if _, err := c.Whoami(context.Background()); err != nil || got != "bob@example.com" {
		t.Fatalf("with OnBehalfOf: err=%v, on_behalf_of=%q; want it sent and signed", err, got)
	}
}

// Query must omit database from both body and signature when empty so older
// jmsd keeps verifying, and sign it when set so it cannot be swapped in transit.
func TestQuerySignsDatabaseOnlyWhenSet(t *testing.T) {
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	signer, err := ssh.NewSignerFromKey(priv)
	if err != nil {
		t.Fatal(err)
	}
	var gotDB string
	var hasDB, hasAW bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		str := func(k string) string { s, _ := body[k].(string); return s }
		gotDB, hasDB = body["database"].(string)
		aw, _ := body["allow_write"].(bool)
		_, hasAW = body["allow_write"]
		parts := []string{str("fp"), str("ts"), str("nonce"), str("asset"), str("account"), str("protocol"), str("sql")}
		if gotDB != "" {
			parts = append(parts, gotDB)
		}
		if aw {
			parts = append(parts, jmsd.QueryAllowWriteTag)
		}
		raw, _ := base64.StdEncoding.DecodeString(str("sig"))
		var sig ssh.Signature
		if ssh.Unmarshal(raw, &sig) != nil || signer.PublicKey().Verify([]byte(strings.Join(parts, "|")), &sig) != nil {
			http.Error(w, `{"error":"bad signature"}`, http.StatusUnauthorized)
			return
		}
		w.Write([]byte(`{"columns":[],"rows":[]}`))
	}))
	defer srv.Close()

	c := New(srv.URL, signer)
	if _, err := c.Query(context.Background(), "a1", "acc", "postgresql", "select 1", "", false); err != nil || hasDB || hasAW {
		t.Fatalf("without optional fields: err=%v hasDB=%t hasAW=%t; want omitted and verified", err, hasDB, hasAW)
	}
	if _, err := c.Query(context.Background(), "a1", "acc", "postgresql", "select 1", "app_prod", true); err != nil || gotDB != "app_prod" || !hasAW {
		t.Fatalf("with database and allowWrite: err=%v gotDB=%q hasAW=%t; want signed", err, gotDB, hasAW)
	}
}
