package auth

import (
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"math/big"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// Test-only keys, generated per run: no real key of any issuer is here.
func testKey(t *testing.T) *rsa.PrivateKey {
	t.Helper()
	k, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	return k
}

func b64u(b []byte) string { return base64.RawURLEncoding.EncodeToString(b) }

// mint signs claims with key as alg (RS256 only is really signed; "none" and "HS256" are crafted).
func mint(t *testing.T, key *rsa.PrivateKey, kid, alg string, claims map[string]any) string {
	t.Helper()
	h, _ := json.Marshal(map[string]any{"alg": alg, "typ": "JWT", "kid": kid})
	p, _ := json.Marshal(claims)
	in := b64u(h) + "." + b64u(p)
	switch alg {
	case "none":
		return in + "."
	case "HS256":
		return in + "." + b64u([]byte("whatever"))
	}
	sum := sha256.Sum256([]byte(in))
	sig, err := rsa.SignPKCS1v15(rand.Reader, key, crypto.SHA256, sum[:])
	if err != nil {
		t.Fatal(err)
	}
	return in + "." + b64u(sig)
}

var now0 = time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)

func good(extra map[string]any) map[string]any {
	c := map[string]any{"iss": "https://issuer.test", "aud": []string{"showback"}, "sub": "alice", "groups": []string{"staff", "platform-admins"}, "principal": "human",
		"exp": now0.Add(time.Hour).Unix(), "iat": now0.Unix()}
	for k, v := range extra {
		if v == nil {
			delete(c, k)
		} else {
			c[k] = v
		}
	}
	return c
}

func verifier(t *testing.T, key *rsa.PrivateKey) *Authenticator {
	t.Helper()
	der, _ := x509.MarshalPKIXPublicKey(&key.PublicKey)
	v, err := NewJWTVerifier(JWTConfig{PublicKeyPEM: string(pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: der})),
		Issuer: "https://issuer.test", Audience: "showback", RequirePrincipal: "human", GroupsClaim: "groups", Now: func() time.Time { return now0 }})
	if err != nil {
		t.Fatal(err)
	}
	a, _ := New(ModeOff, "x", nil, nil, 0)
	a.SetAdminJWT(v, []string{"platform-admins"})
	return a
}

// verifierWith is verifier with the audience and principal settings of the test.
func verifierWith(t *testing.T, key *rsa.PrivateKey, audience, principal string) *Authenticator {
	t.Helper()
	der, _ := x509.MarshalPKIXPublicKey(&key.PublicKey)
	v, err := NewJWTVerifier(JWTConfig{PublicKeyPEM: string(pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: der})),
		Issuer: "https://issuer.test", Audience: audience, RequirePrincipal: principal, GroupsClaim: "groups", Now: func() time.Time { return now0 }})
	if err != nil {
		t.Fatal(err)
	}
	a, _ := New(ModeOff, "x", nil, nil, 0)
	a.SetAdminJWT(v, []string{"platform-admins"})
	return a
}

// authn issues no audience: with none configured the claim is not checked (present, absent or anything); when configured it is required.
func TestAudienceIsOptional(t *testing.T) {
	key := testKey(t)
	ctx := context.Background()
	none := verifierWith(t, key, "", "human")
	for name, aud := range map[string]any{"absent": nil, "other": []string{"whatever"}, "string": "x"} {
		if _, err := none.VerifyAdmin(ctx, mint(t, key, "", "RS256", good(map[string]any{"aud": aud}))); err != nil {
			t.Errorf("no audience configured, aud %s: %v", name, err)
		}
	}
	set := verifierWith(t, key, "showback", "human")
	if _, err := set.VerifyAdmin(ctx, mint(t, key, "", "RS256", good(nil))); err != nil {
		t.Errorf("audience configured and matching: %v", err)
	}
	for name, aud := range map[string]any{"absent": nil, "other": []string{"x"}} {
		if _, err := set.VerifyAdmin(ctx, mint(t, key, "", "RS256", good(map[string]any{"aud": aud}))); !errors.Is(err, ErrInvalidJWT) {
			t.Errorf("audience configured, aud %s: %v", name, err)
		}
	}
}

// Only a person's sign-in reads across tenants: the principal must be the required one and no act (delegation) may be present, whatever the groups.
func TestPrincipalAndDelegation(t *testing.T) {
	key := testKey(t)
	ctx := context.Background()
	a := verifierWith(t, key, "", "human")
	cases := []struct {
		name string
		mod  map[string]any
		want error
	}{
		{"human admin", nil, nil},
		{"human non-admin", map[string]any{"groups": []string{"staff"}}, ErrForbidden},
		{"service with admin groups (authn's own token, snowplow's background calls)", map[string]any{"principal": "service"}, ErrForbidden},
		{"agent with admin groups", map[string]any{"principal": "agent"}, ErrForbidden},
		{"controller with admin groups", map[string]any{"principal": "controller"}, ErrForbidden},
		{"principal absent (authn before 0.39.0)", map[string]any{"principal": nil}, ErrForbidden},
		{"principal empty", map[string]any{"principal": ""}, ErrForbidden},
		{"human acting on a user's behalf (act)", map[string]any{"act": map[string]any{"sub": "agent-1"}}, ErrForbidden},
		{"act empty object", map[string]any{"act": map[string]any{}}, ErrForbidden},
	}
	for _, c := range cases {
		_, err := a.VerifyAdmin(ctx, mint(t, key, "", "RS256", good(c.mod)))
		if !errors.Is(err, c.want) || (c.want == nil && err != nil) {
			t.Errorf("%s: got %v, want %v", c.name, err, c.want)
		}
	}
	// With the check off (requirePrincipal empty) a service or an absent principal passes, but delegation is still refused.
	off := verifierWith(t, key, "", "")
	if _, err := off.VerifyAdmin(ctx, mint(t, key, "", "RS256", good(map[string]any{"principal": nil}))); err != nil {
		t.Errorf("principal check off: %v", err)
	}
	if _, err := off.VerifyAdmin(ctx, mint(t, key, "", "RS256", good(map[string]any{"act": map[string]any{"sub": "x"}}))); !errors.Is(err, ErrForbidden) {
		t.Errorf("act is refused whatever the principal check: %v", err)
	}
	// The principal is read only after the signature: a forged principal is a bad signature.
	other := testKey(t)
	if _, err := a.VerifyAdmin(ctx, mint(t, other, "", "RS256", good(nil))); !errors.Is(err, ErrInvalidJWT) {
		t.Errorf("forged: %v", err)
	}
}

func TestVerifyAdmin(t *testing.T) {
	key, other := testKey(t), testKey(t)
	a := verifier(t, key)
	ctx := context.Background()
	if sub, err := a.VerifyAdmin(ctx, mint(t, key, "", "RS256", good(nil))); err != nil || sub != "alice" {
		t.Fatalf("a valid admin: %q %v", sub, err)
	}
	if _, err := a.VerifyAdmin(ctx, mint(t, key, "", "RS256", good(map[string]any{"aud": "showback", "groups": "platform-admins"}))); err != nil {
		t.Fatalf("aud and groups as single strings: %v", err)
	}
	// valid but not an admin: 403
	for name, c := range map[string]map[string]any{
		"other groups": good(map[string]any{"groups": []string{"staff"}}),
		"no groups":    good(map[string]any{"groups": nil}),
		// snowplow's own service identity, with a valid signature and valid claims, is not an end user: it carries no admin group
		"service identity": good(map[string]any{"sub": "system:serviceaccount:krateo-system:snowplow", "groups": []string{"system:serviceaccounts"}}),
		"group by prefix":  good(map[string]any{"groups": []string{"platform-admins-extra", "x-platform-admins"}}),
	} {
		if _, err := a.VerifyAdmin(ctx, mint(t, key, "", "RS256", c)); !errors.Is(err, ErrForbidden) {
			t.Errorf("%s: want forbidden, got %v", name, err)
		}
	}
	// not valid: 401
	bad := map[string]string{
		"wrong issuer":     mint(t, key, "", "RS256", good(map[string]any{"iss": "https://elsewhere.test"})),
		"wrong audience":   mint(t, key, "", "RS256", good(map[string]any{"aud": []string{"other"}})),
		"no audience":      mint(t, key, "", "RS256", good(map[string]any{"aud": nil})),
		"expired":          mint(t, key, "", "RS256", good(map[string]any{"exp": now0.Add(-time.Hour).Unix()})),
		"no expiry":        mint(t, key, "", "RS256", good(map[string]any{"exp": nil})),
		"not yet valid":    mint(t, key, "", "RS256", good(map[string]any{"nbf": now0.Add(time.Hour).Unix()})),
		"bad signature":    mint(t, other, "", "RS256", good(nil)),
		"alg none":         mint(t, key, "", "none", good(nil)),
		"alg HS256":        mint(t, key, "", "HS256", good(nil)),
		"tampered claims":  strings.Join([]string{strings.Split(mint(t, key, "", "RS256", good(nil)), ".")[0], b64u([]byte(`{"iss":"https://issuer.test","aud":"showback","exp":9999999999,"groups":["platform-admins"]}`)), strings.Split(mint(t, key, "", "RS256", good(nil)), ".")[2]}, "."),
		"not a jwt":        "abc",
		"empty":            "",
		"two parts":        "a.b",
		"garbage segments": "!.!.!",
	}
	for name, tok := range bad {
		if _, err := a.VerifyAdmin(ctx, tok); !errors.Is(err, ErrInvalidJWT) {
			t.Errorf("%s: want invalid, got %v", name, err)
		}
	}
	// within the leeway an expiry is tolerated, past it not
	if _, err := a.VerifyAdmin(ctx, mint(t, key, "", "RS256", good(map[string]any{"exp": now0.Add(-10 * time.Second).Unix()}))); err != nil {
		t.Errorf("10s past exp is inside the leeway: %v", err)
	}
	// an error never carries the token
	tok := mint(t, other, "", "RS256", good(nil))
	_, err := a.VerifyAdmin(ctx, tok)
	for _, seg := range strings.Split(tok, ".") {
		if strings.Contains(err.Error(), seg) {
			t.Errorf("the error carries token material: %v", err)
		}
	}
	// nothing configured: nobody reads across tenants (a valid token is not enough)
	none, _ := New(ModeOff, "x", nil, nil, 0)
	if _, err := none.VerifyAdmin(ctx, mint(t, key, "", "RS256", good(nil))); !errors.Is(err, ErrInvalidJWT) {
		t.Errorf("unconfigured: %v", err)
	}
}

func TestNewJWTVerifierValidates(t *testing.T) {
	ok := JWTConfig{JWKSURL: "https://x.test/jwks", Issuer: "i", Audience: "a", GroupsClaim: "groups"}
	if _, err := NewJWTVerifier(ok); err != nil {
		t.Fatal(err)
	}
	noAud := ok
	noAud.Audience = ""
	if _, err := NewJWTVerifier(noAud); err != nil {
		t.Fatalf("the audience is optional: %v", err)
	}
	for name, mod := range map[string]func(*JWTConfig){
		"no key source":   func(c *JWTConfig) { c.JWKSURL = "" },
		"two key sources": func(c *JWTConfig) { c.PublicKeyPEM = "x" },
		"no issuer":       func(c *JWTConfig) { c.Issuer = "" },
		"no groups claim": func(c *JWTConfig) { c.GroupsClaim = "" },
		"alg none":        func(c *JWTConfig) { c.Algs = []string{"none"} },
		"alg HS256":       func(c *JWTConfig) { c.Algs = []string{"HS256"} },
		"ftp url":         func(c *JWTConfig) { c.JWKSURL = "ftp://x" },
		"not pem":         func(c *JWTConfig) { c.JWKSURL = ""; c.PublicKeyPEM = "x" },
	} {
		c := ok
		mod(&c)
		if _, err := NewJWTVerifier(c); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func jwksServer(t *testing.T, keys map[string]*rsa.PrivateKey, hits *atomic.Int64, fail *atomic.Bool) *httptest.Server {
	return httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		if fail.Load() {
			http.Error(w, "down", 503)
			return
		}
		var set struct {
			Keys []map[string]string `json:"keys"`
		}
		for kid, k := range keys {
			set.Keys = append(set.Keys, map[string]string{"kty": "RSA", "use": "sig", "alg": "RS256", "kid": kid,
				"n": b64u(k.N.Bytes()), "e": b64u(big.NewInt(int64(k.E)).Bytes())})
		}
		_ = json.NewEncoder(w).Encode(set)
	}))
}

// The key comes from a JWKS URL: selected by kid, cached, refetched for an unknown kid (rotation) at most every 30 s, kept through an outage.
func TestJWKS(t *testing.T) {
	k1, k2 := testKey(t), testKey(t)
	keys := map[string]*rsa.PrivateKey{"k1": k1}
	var hits atomic.Int64
	var down atomic.Bool
	srv := jwksServer(t, keys, &hits, &down)
	defer srv.Close()
	clock := now0
	v, err := NewJWTVerifier(JWTConfig{JWKSURL: srv.URL, HTTP: srv.Client(), Issuer: "https://issuer.test", Audience: "showback", GroupsClaim: "groups", Now: func() time.Time { return clock }})
	if err != nil {
		t.Fatal(err)
	}
	a, _ := New(ModeOff, "x", nil, nil, 0)
	a.SetAdminJWT(v, []string{"platform-admins"})
	ctx := context.Background()
	if _, err := a.VerifyAdmin(ctx, mint(t, k1, "k1", "RS256", good(nil))); err != nil {
		t.Fatalf("k1: %v", err)
	}
	if _, err := a.VerifyAdmin(ctx, mint(t, k1, "k1", "RS256", good(nil))); err != nil || hits.Load() != 1 {
		t.Fatalf("cached: %v, %d fetches", err, hits.Load())
	}
	// a key the set does not list is refused, and a flood of them does not hammer the endpoint
	for i := 0; i < 5; i++ {
		if _, err := a.VerifyAdmin(ctx, mint(t, k2, "k2", "RS256", good(nil))); !errors.Is(err, ErrInvalidJWT) {
			t.Fatalf("unknown kid: %v", err)
		}
	}
	if hits.Load() != 1 {
		t.Fatalf("an unknown kid within 30 s of the last fetch refetched %d times, want none", hits.Load()-1)
	}
	// rotation: the issuer publishes k2; after the throttle the new kid verifies
	keys["k2"] = k2
	clock = clock.Add(31 * time.Second)
	if _, err := a.VerifyAdmin(ctx, mint(t, k2, "k2", "RS256", good(map[string]any{"exp": clock.Add(time.Hour).Unix()}))); err != nil {
		t.Fatalf("rotated key: %v", err)
	}
	// the key endpoint goes down: the last good set keeps verifying (past its TTL too)
	down.Store(true)
	clock = clock.Add(10 * time.Minute)
	if _, err := a.VerifyAdmin(ctx, mint(t, k1, "k1", "RS256", good(map[string]any{"exp": clock.Add(time.Hour).Unix()}))); err != nil {
		t.Fatalf("through an outage: %v", err)
	}
	// a token signed by another key under a listed kid is refused
	if _, err := a.VerifyAdmin(ctx, mint(t, k2, "k1", "RS256", good(map[string]any{"exp": clock.Add(time.Hour).Unix()}))); !errors.Is(err, ErrInvalidJWT) {
		t.Fatalf("wrong key for kid: %v", err)
	}
}

func TestJWKSUnreachableAtStart(t *testing.T) {
	var hits atomic.Int64
	var down atomic.Bool
	down.Store(true)
	srv := jwksServer(t, map[string]*rsa.PrivateKey{}, &hits, &down)
	defer srv.Close()
	v, _ := NewJWTVerifier(JWTConfig{JWKSURL: srv.URL, HTTP: srv.Client(), Issuer: "https://issuer.test", Audience: "showback", GroupsClaim: "groups", Now: func() time.Time { return now0 }})
	a, _ := New(ModeOff, "x", nil, nil, 0)
	a.SetAdminJWT(v, []string{"platform-admins"})
	if _, err := a.VerifyAdmin(context.Background(), mint(t, testKey(t), "k", "RS256", good(nil))); !errors.Is(err, ErrInvalidJWT) {
		t.Fatalf("no key set: %v", err)
	}
}

// http is for cluster-local Service DNS only; everything else needs https. Empty is not this function's business (JWT off).
func TestValidateJWKSURL(t *testing.T) {
	for _, u := range []string{
		"http://authn.krateo-system.svc:8082/.well-known/jwks.json",
		"http://authn.krateo-system.svc/jwks",
		"http://authn.krateo-system.svc.cluster.local:8082/jwks",
		"http://AUTHN.Krateo-System.SVC.Cluster.Local/jwks",
		"https://issuer.example.com/jwks",
		"https://authn.krateo-system.svc/jwks",
		"https://127.0.0.1:8443/jwks",
	} {
		if err := ValidateJWKSURL(u); err != nil {
			t.Errorf("%s: refused: %v", u, err)
		}
	}
	for _, u := range []string{
		"http://issuer.example.com/jwks",
		"http://127.0.0.1:8080/jwks",
		"http://localhost/jwks",
		"http://evil.svc.example.com/jwks",
		"http://svc.cluster.local.evil.com/jwks",
		"http://evil.com/x.svc",
		"http://evil.com/?h=a.svc",
		"http://a.svc@evil.com/jwks",
		"http://evil.com:80#a.svc",
		"http://.svc/jwks",
		"http://svc/jwks",
		"http://authn.svc.local/jwks",
		"ftp://authn.svc/jwks",
		"authn.svc/jwks",
	} {
		if err := ValidateJWKSURL(u); err == nil {
			t.Errorf("%s: accepted", u)
		}
	}
	// the verifier enforces it at construction (the service refuses to start), and an empty URL with a key is JWT as before
	base := JWTConfig{Issuer: "i", GroupsClaim: "groups"}
	for u, want := range map[string]bool{"http://authn.ns.svc/jwks": true, "http://authn.ns.svc.cluster.local:80/jwks": true, "https://x.test/jwks": true, "http://x.test/jwks": false, "http://evil.svc.example.com/jwks": false} {
		c := base
		c.JWKSURL = u
		if _, err := NewJWTVerifier(c); (err == nil) != want {
			t.Errorf("NewJWTVerifier(%s): err=%v, want accepted=%v", u, err, want)
		}
	}
}

// A token whose signature differs from the real one in a single byte in the middle is refused, every time. (Replacing the LAST character of
// the signature is not a reliable corruption: for RS256 it carries 2 significant bits and 4 pad bits that the base64url decoder ignores, so
// the decoded bytes can be identical and the token still valid. The signature bytes are what is verified, so that is not a bypass.)
func TestVerifyRefusesSignatureWithOneMiddleByteChanged(t *testing.T) {
	key := testKey(t)
	a := verifier(t, key)
	ctx := context.Background()
	for i := 0; i < 8; i++ {
		tok := mint(t, key, "", "RS256", good(map[string]any{"jti": i}))
		if _, err := a.VerifyAdmin(ctx, tok); err != nil {
			t.Fatalf("the untouched token: %v", err)
		}
		parts := strings.Split(tok, ".")
		sig, err := base64.RawURLEncoding.DecodeString(parts[2])
		if err != nil {
			t.Fatal(err)
		}
		sig[len(sig)/2] ^= 0x01
		forged := parts[0] + "." + parts[1] + "." + b64u(sig)
		if forged == tok {
			t.Fatal("the corrupted token equals the original")
		}
		if _, err := a.VerifyAdmin(ctx, forged); !errors.Is(err, ErrInvalidJWT) {
			t.Errorf("one middle byte changed: want invalid, got %v", err)
		}
	}
}
