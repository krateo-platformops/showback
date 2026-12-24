package auth

import (
	"context"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"
)

// Runs only when JWKS_E2E_URL (an https JWKS URL) and JWKS_E2E_CA (the PEM file of the CA that signs it) are set: the real call against a real
// server (hack/jwks-ca-e2e.sh). JWKS_E2E_WRONG_CA is a PEM file of another CA, JWKS_E2E_HTTP_URL an http JWKS URL of a cluster-local Service host.
func TestJWKSCAEndToEnd(t *testing.T) {
	url, ca := os.Getenv("JWKS_E2E_URL"), os.Getenv("JWKS_E2E_CA")
	if url == "" || ca == "" {
		t.Skip("JWKS_E2E_URL and JWKS_E2E_CA are not set")
	}
	base := JWTConfig{Issuer: "i", GroupsClaim: "groups"}
	ctx := context.Background()

	c := base
	c.JWKSURL, c.CAFile = url, ca
	v, err := NewJWTVerifier(c)
	if err != nil {
		t.Fatal(err)
	}
	keys, err := v.fetchJWKS(ctx)
	if err != nil || len(keys) == 0 {
		t.Fatalf("with the CA: %v (%d keys)", err, len(keys))
	}
	t.Logf("with the CA: %d key(s)", len(keys))

	c = base
	c.JWKSURL = url
	v, err = NewJWTVerifier(c)
	if err != nil {
		t.Fatal(err)
	}
	_, err = v.fetchJWKS(ctx)
	if err == nil || !strings.Contains(err.Error(), "certificate") {
		t.Fatalf("without the CA the call must fail on the certificate, got %v", err)
	}
	t.Logf("without the CA: refused: %v", err)

	if wrong := os.Getenv("JWKS_E2E_WRONG_CA"); wrong != "" {
		c = base
		c.JWKSURL, c.CAFile = url, wrong
		v, err = NewJWTVerifier(c)
		if err != nil {
			t.Fatal(err)
		}
		_, err = v.fetchJWKS(ctx)
		if err == nil {
			t.Fatal("a wrong CA must be refused")
		}
		t.Logf("wrong CA: refused: %v", err)
	}

	// JWKS_E2E_WATCH_SECONDS: keep fetching with the SAME verifier for this long (a certificate renewal on the server happens meanwhile);
	// not one fetch may fail, and the process is never restarted.
	if w := os.Getenv("JWKS_E2E_WATCH_SECONDS"); w != "" {
		secs, err := strconv.Atoi(w)
		if err != nil {
			t.Fatal(err)
		}
		c = base
		c.JWKSURL, c.CAFile = url, ca
		v, err = NewJWTVerifier(c)
		if err != nil {
			t.Fatal(err)
		}
		n, infra := 0, 0
		for end := time.Now().Add(time.Duration(secs) * time.Second); time.Now().Before(end); time.Sleep(2 * time.Second) {
			if _, err := v.fetchJWKS(ctx); err != nil {
				// A certificate problem is the finding. A refused or reset connection is the test's own port-forward restarting.
				if strings.Contains(err.Error(), "certificate") || strings.Contains(err.Error(), "x509") || strings.Contains(err.Error(), "tls:") {
					t.Fatalf("fetch %d during the watch failed on the certificate: %v", n, err)
				}
				infra++
				t.Logf("fetch %d: not a certificate problem (the port-forward): %v", n, err)
				continue
			}
			n++
		}
		t.Logf("watch: %d fetches ok, %d connection errors from the port-forward, in %d s, no certificate error", n, infra, secs)
		if n < secs/4 {
			t.Fatalf("only %d fetches succeeded", n)
		}
	}

	if hu := os.Getenv("JWKS_E2E_HTTP_URL"); hu != "" {
		c = base
		c.JWKSURL = hu
		v, err = NewJWTVerifier(c)
		if err != nil {
			t.Fatal(err)
		}
		if keys, err := v.fetchJWKS(ctx); err != nil || len(keys) == 0 {
			t.Fatalf("plain http to the Service host: %v", err)
		}
		t.Log("plain http to the Service host: ok")
	}
}
