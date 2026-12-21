package auth

import (
	"context"
	"crypto/rsa"
	"errors"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// Every refusal of VerifyAdmin carries exactly one Reason of the fixed set, the one of the branch that refused, and keeps the sentinel and the
// text it always had. One case per reason the JWT path can give.
func TestVerifyAdminRefusalReasons(t *testing.T) {
	key, other := testKey(t), testKey(t)
	ctx := context.Background()
	a := verifier(t, key)
	m := func(k *rsa.PrivateKey, alg string, extra map[string]any) string {
		return mint(t, k, "", alg, good(extra))
	}
	cases := []struct {
		name  string
		token string
		want  Reason
		is    error
	}{
		{"not a JWT", "abc", ReasonMalformed, ErrInvalidJWT},
		{"not base64url", "a!.b!.c!", ReasonMalformed, ErrInvalidJWT},
		{"alg none", m(key, "none", nil), ReasonAlgNotAllowed, ErrInvalidJWT},
		{"alg HS256", m(key, "HS256", nil), ReasonAlgNotAllowed, ErrInvalidJWT},
		{"bad signature", m(other, "RS256", nil), ReasonBadSignature, ErrInvalidJWT},
		{"wrong issuer", m(key, "RS256", map[string]any{"iss": "https://elsewhere.test"}), ReasonWrongIssuer, ErrInvalidJWT},
		{"wrong audience", m(key, "RS256", map[string]any{"aud": []string{"other"}}), ReasonWrongAudience, ErrInvalidJWT},
		{"no expiry", m(key, "RS256", map[string]any{"exp": nil}), ReasonNoExpiry, ErrInvalidJWT},
		{"expired", m(key, "RS256", map[string]any{"exp": now0.Add(-time.Hour).Unix()}), ReasonExpired, ErrInvalidJWT},
		{"not yet valid", m(key, "RS256", map[string]any{"nbf": now0.Add(time.Hour).Unix()}), ReasonNotYetValid, ErrInvalidJWT},
		{"not an admin", m(key, "RS256", map[string]any{"groups": []string{"staff"}}), ReasonNotAdminGroup, ErrForbidden},
		{"not a person", m(key, "RS256", map[string]any{"principal": "service"}), ReasonNotAPerson, ErrForbidden},
		{"no principal", m(key, "RS256", map[string]any{"principal": nil}), ReasonNotAPerson, ErrForbidden},
		{"delegated", m(key, "RS256", map[string]any{"act": map[string]any{"sub": "agent-1"}}), ReasonDelegated, ErrForbidden},
	}
	seen := map[Reason]bool{}
	for _, c := range cases {
		_, err := a.VerifyAdmin(ctx, c.token)
		if !errors.Is(err, c.is) {
			t.Errorf("%s: %v is not %v", c.name, err, c.is)
		}
		if got := ReasonOf(err); got != c.want {
			t.Errorf("%s: reason %q, want %q", c.name, got, c.want)
		}
		seen[c.want] = true
		// The refusal text is what it was before reasons existed.
		if c.is == ErrInvalidJWT && !strings.HasPrefix(err.Error(), "invalid token: ") {
			t.Errorf("%s: text %q", c.name, err)
		}
		if c.is == ErrForbidden && err.Error() != "forbidden" {
			t.Errorf("%s: text %q", c.name, err)
		}
	}
	// The same admin passes, and carries no reason.
	if _, err := a.VerifyAdmin(ctx, m(key, "RS256", nil)); err != nil || ReasonOf(err) != "" {
		t.Fatalf("an admin: %v", err)
	}

	// Verification not configured at all.
	off, _ := New(ModeOff, "x", nil, nil, 0)
	if _, err := off.VerifyAdmin(ctx, m(key, "RS256", nil)); !errors.Is(err, ErrInvalidJWT) || ReasonOf(err) != ReasonNotConfigured {
		t.Errorf("not configured: %v %q", err, ReasonOf(err))
	}
	seen[ReasonNotConfigured] = true

	// A key set: an unknown key, and no key set at all.
	k1, k2 := testKey(t), testKey(t)
	var hits atomic.Int64
	var down atomic.Bool
	srv := jwksServer(t, map[string]*rsa.PrivateKey{"k1": k1}, &hits, &down)
	defer srv.Close()
	v, err := NewJWTVerifier(JWTConfig{JWKSURL: srv.URL, HTTP: srv.Client(), Issuer: "https://issuer.test", Audience: "showback", GroupsClaim: "groups", Now: func() time.Time { return now0 }})
	if err != nil {
		t.Fatal(err)
	}
	ja, _ := New(ModeOff, "x", nil, nil, 0)
	ja.SetAdminJWT(v, []string{"platform-admins"})
	if _, err := ja.VerifyAdmin(ctx, mint(t, k2, "k2", "RS256", good(nil))); ReasonOf(err) != ReasonUnknownKey || !errors.Is(err, ErrInvalidJWT) {
		t.Errorf("unknown key: %v %q", err, ReasonOf(err))
	}
	seen[ReasonUnknownKey] = true
	down.Store(true)
	cold, _ := NewJWTVerifier(JWTConfig{JWKSURL: srv.URL, HTTP: srv.Client(), Issuer: "https://issuer.test", Audience: "showback", GroupsClaim: "groups", Now: func() time.Time { return now0 }})
	ca, _ := New(ModeOff, "x", nil, nil, 0)
	ca.SetAdminJWT(cold, []string{"platform-admins"})
	if _, err := ca.VerifyAdmin(ctx, mint(t, k1, "k1", "RS256", good(nil))); ReasonOf(err) != ReasonKeySetUnavailable || !errors.Is(err, ErrInvalidJWT) {
		t.Errorf("no key set: %v %q", err, ReasonOf(err))
	}
	seen[ReasonKeySetUnavailable] = true

	// Every reason the JWT path can give was exercised: the set cannot grow a member nobody tests.
	jwtPath := []Reason{ReasonNotConfigured, ReasonMalformed, ReasonAlgNotAllowed, ReasonKeySetUnavailable, ReasonUnknownKey, ReasonBadSignature, ReasonWrongIssuer,
		ReasonWrongAudience, ReasonNoExpiry, ReasonExpired, ReasonNotYetValid, ReasonNotAdminGroup, ReasonNotAPerson, ReasonDelegated}
	for _, r := range jwtPath {
		if !seen[r] {
			t.Errorf("reason %q is not exercised", r)
		}
	}
}

// The set is closed and every member is a lower-case snake_case word: a bounded, machine-readable label.
func TestReasonsAreAFixedSet(t *testing.T) {
	seen := map[Reason]bool{}
	for _, r := range Reasons {
		if seen[r] {
			t.Errorf("%q listed twice", r)
		}
		seen[r] = true
		if r == "" || strings.Trim(string(r), "abcdefghijklmnopqrstuvwxyz_") != "" {
			t.Errorf("%q is not snake_case", r)
		}
	}
	if len(Reasons) != 20 {
		t.Errorf("%d reasons: a new one needs a test and an entry in the docs", len(Reasons))
	}
	if ReasonOf(errors.New("anything")) != "" || ReasonOf(nil) != "" {
		t.Error("an error without a reason has none")
	}
}
