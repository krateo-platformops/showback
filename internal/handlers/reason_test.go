package handlers

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"log/slog"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/krateo-platformops/showback/internal/auth"
)

// A refusal is logged with ONE `reason`, a value of the fixed set auth.Reasons, and the answer (status, body) is what it was. Nothing taken
// from the token, the subject, the claims or the groups reaches the log.

const (
	needleSubject = "subject-needle-7f3a"
	needleGroup   = "group-needle-9c1e"
	needleToken   = "token-needle-4b2d"
)

type refusalFixture struct {
	mux *http.ServeMux
	log *bytes.Buffer
}

func refusalServer(t *testing.T, withJWT bool) refusalFixture {
	t.Helper()
	a, err := auth.New(auth.ModeEnforce, "showback", tokens, []auth.Writer{
		{User: "collector", Sources: []string{"cmp-usage-collector"}},
		{User: "reader", Sources: []string{"ledger-reader"}},
		{User: "root", Admin: true},
	}, 0)
	if err != nil {
		t.Fatal(err)
	}
	if err := a.SetReaders([]auth.Reader{{User: "reaper", Metrics: []string{"llm_cost_usd"}}}); err != nil {
		t.Fatal(err)
	}
	if withJWT {
		a.SetAdminJWT(newVerifier(t), []string{"platform-admins"})
	}
	var buf bytes.Buffer
	mux := http.NewServeMux()
	Routes(mux, &fakeBackend{}, slog.New(slog.NewTextHandler(&buf, nil)), a)
	return refusalFixture{mux, &buf}
}

// refusalLines returns the log lines of the refusals, each as its reason.
func (f refusalFixture) reasons() []string {
	var out []string
	for _, l := range strings.Split(strings.TrimSpace(f.log.String()), "\n") {
		if i := strings.Index(l, "reason="); i >= 0 {
			v := l[i+len("reason="):]
			if j := strings.IndexByte(v, ' '); j >= 0 {
				v = v[:j]
			}
			out = append(out, v)
		}
	}
	return out
}

// tamper returns the token with its signature replaced by another one of the same length: a signature that does not verify.
func tamper(tok string) string {
	i := strings.LastIndexByte(tok, '.')
	return tok[:i+1] + base64.RawURLEncoding.EncodeToString(bytes.Repeat([]byte{7}, 256))
}

// noneToken is a token of the allowed shape whose header says alg "none".
func noneToken(claims map[string]any) string {
	h, _ := json.Marshal(map[string]string{"alg": "none"})
	p, _ := json.Marshal(claims)
	return base64.RawURLEncoding.EncodeToString(h) + "." + base64.RawURLEncoding.EncodeToString(p) + "."
}

func TestRefusalReasonOnReadsAcrossTenants(t *testing.T) {
	groups := []string{needleGroup} // a group nobody is admin by
	admin := []string{"platform-admins", needleGroup}
	now := time.Now()
	cases := []struct {
		name   string
		token  string
		status int
		want   auth.Reason
	}{
		{"no token", "", 401, auth.ReasonNoToken},
		{"not a JWT", needleToken, 401, auth.ReasonMalformed},
		{"alg none", noneToken(map[string]any{"sub": needleSubject}), 401, auth.ReasonAlgNotAllowed},
		{"bad signature", tamper(jwt(t, needleSubject, admin, nil)), 401, auth.ReasonBadSignature},
		{"wrong issuer", jwt(t, needleSubject, admin, map[string]any{"iss": "https://elsewhere.test"}), 401, auth.ReasonWrongIssuer},
		{"wrong audience", jwt(t, needleSubject, admin, map[string]any{"aud": []string{"other"}}), 401, auth.ReasonWrongAudience},
		{"no expiry", jwt(t, needleSubject, admin, map[string]any{"exp": nil}), 401, auth.ReasonNoExpiry},
		{"expired", jwt(t, needleSubject, admin, map[string]any{"exp": now.Add(-time.Hour).Unix()}), 401, auth.ReasonExpired},
		{"not yet valid", jwt(t, needleSubject, admin, map[string]any{"nbf": now.Add(time.Hour).Unix()}), 401, auth.ReasonNotYetValid},
		{"not an admin", jwt(t, needleSubject, groups, nil), 403, auth.ReasonNotAdminGroup},
		{"not a person", jwt(t, needleSubject, admin, map[string]any{"principal": "service"}), 403, auth.ReasonNotAPerson},
		{"delegated", jwt(t, needleSubject, admin, map[string]any{"act": map[string]any{"sub": needleSubject}}), 403, auth.ReasonDelegated},
	}
	seen := map[auth.Reason]bool{}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			f := refusalServer(t, true)
			w := do(f.mux, "GET", "/v1/showback?from=2026-01-01&to=2026-02-01", c.token, "")
			if w.Code != c.status {
				t.Fatalf("status %d, want %d: %s", w.Code, c.status, w.Body)
			}
			got := f.reasons()
			if len(got) != 1 || got[0] != string(c.want) {
				t.Fatalf("reasons %v, want exactly [%s]; log:\n%s", got, c.want, f.log)
			}
			seen[c.want] = true
			assertNoLeak(t, f.log.String(), c.token)
			// The answer says nothing of the reason.
			if strings.Contains(w.Body.String(), string(c.want)) && c.want != auth.ReasonExpired {
				t.Errorf("the body names the reason: %s", w.Body)
			}
		})
	}
	t.Run("verification not configured", func(t *testing.T) {
		f := refusalServer(t, false)
		tok := jwt(t, needleSubject, admin, nil)
		w := do(f.mux, "GET", "/v1/showback?from=2026-01-01&to=2026-02-01", tok, "")
		if w.Code != 401 {
			t.Fatalf("status %d", w.Code)
		}
		if got := f.reasons(); len(got) != 1 || got[0] != string(auth.ReasonNotConfigured) {
			t.Fatalf("reasons %v; log:\n%s", got, f.log)
		}
		assertNoLeak(t, f.log.String(), tok)
		seen[auth.ReasonNotConfigured] = true
	})
	for _, r := range []auth.Reason{auth.ReasonNoToken, auth.ReasonMalformed, auth.ReasonAlgNotAllowed, auth.ReasonBadSignature, auth.ReasonWrongIssuer, auth.ReasonWrongAudience,
		auth.ReasonNoExpiry, auth.ReasonExpired, auth.ReasonNotYetValid, auth.ReasonNotAdminGroup, auth.ReasonNotAPerson, auth.ReasonDelegated, auth.ReasonNotConfigured} {
		if !seen[r] {
			t.Errorf("reason %q is not tested on the read path", r)
		}
	}
}

// The write endpoints and the per-user reads: the reason of every refusal.
func TestRefusalReasonOnWritesAndSums(t *testing.T) {
	cases := []struct {
		name, method, path, token, body string
		status                          int
		want                            auth.Reason
	}{
		{"write, no token", "POST", "/v1/usage", "", usage("cmp-usage-collector"), 401, auth.ReasonNoToken},
		{"write, token rejected", "POST", "/v1/usage", needleToken, usage("cmp-usage-collector"), 401, auth.ReasonTokenRejected},
		{"write, source not permitted", "POST", "/v1/usage", "tc", usage("someone-elses"), 403, auth.ReasonSourceNotPermitted},
		{"admin write, not an admin writer", "POST", "/v1/pricelists", "tc", price, 403, auth.ReasonNotAdminWriter},
		{"sum, not a reader", "GET", "/v1/usage/sum?tenant=t&metric=llm_cost_usd&from=2026-01-01&to=2026-01-02", "tc", "", 403, auth.ReasonNotReader},
		{"sum, metric not readable", "GET", "/v1/usage/sum?tenant=t&metric=tokens&from=2026-01-01T00:00:00Z&to=2026-01-02T00:00:00Z", "treaper", "", 403, auth.ReasonMetricNotReadable},
		{"ledger write, source not permitted", "POST", "/v1/resources", "tc", `{"rows":[]}`, 403, auth.ReasonSourceNotPermitted},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			f := refusalServer(t, true)
			w := do(f.mux, c.method, c.path, c.token, c.body)
			if w.Code != c.status {
				t.Fatalf("status %d, want %d: %s", w.Code, c.status, w.Body)
			}
			if got := f.reasons(); len(got) != 1 || got[0] != string(c.want) {
				t.Fatalf("reasons %v, want exactly [%s]; log:\n%s", got, c.want, f.log)
			}
			// The token is never logged, whatever the refusal.
			if c.token != "" && strings.Contains(f.log.String(), c.token) && len(c.token) > 3 {
				t.Errorf("the token is in the log:\n%s", f.log)
			}
		})
	}
}

// A refusal never logs the token, a piece of it, the subject, a claim or a group, and the reason is one of the fixed set.
func assertNoLeak(t *testing.T, log, token string) {
	t.Helper()
	pieces := []string{needleSubject, needleGroup, needleToken, "platform-admins", "https://issuer.test", "https://elsewhere.test", "Bearer"}
	if token != "" {
		pieces = append(pieces, token)
		for _, p := range strings.Split(token, ".") {
			if len(p) > 8 {
				pieces = append(pieces, p)
			}
		}
	}
	for _, p := range pieces {
		if strings.Contains(log, p) {
			t.Errorf("%q reaches the log:\n%s", p, log)
		}
	}
	for _, l := range strings.Split(strings.TrimSpace(log), "\n") {
		if i := strings.Index(l, "reason="); i >= 0 {
			v := strings.Fields(l[i+len("reason="):])[0]
			ok := false
			for _, r := range auth.Reasons {
				ok = ok || string(r) == v
			}
			if !ok {
				t.Errorf("reason %q is not in the fixed set", v)
			}
		}
	}
}
