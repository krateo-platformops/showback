package handlers

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/krateo-platformops/showback/internal/auth"
)

type fakeCredit struct {
	data  map[string]string
	found bool
	err   error
}

func (f fakeCredit) Data(context.Context) (map[string]string, bool, error) {
	return f.data, f.found, f.err
}

const creditEntry = `{"plan":"p1","owner":"acme","state":"suspended","reason":"monthly_limit","since":"2026-01-02T00:00:00Z","windowStart":"2026-01-01T00:00:00Z","windowEnd":"2026-02-01T00:00:00Z","spentUsd":4.5,"allowanceUsd":4,"allowanceSource":"plan","checkedAt":"2026-01-10T10:00:00Z","newField":{"a":1}}`

func creditServer(t *testing.T, src fakeCredit, withSource bool) *http.ServeMux {
	t.Helper()
	a, err := auth.New(auth.ModeEnforce, "showback", tokens, nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	var opts []Option
	if withSource {
		opts = append(opts, WithCredit(src))
	}
	Routes(mux, &fakeBackend{}, slog.New(slog.NewTextHandler(io.Discard, nil)), a, opts...)
	return mux
}

func TestCreditEntryPresentNeedsNoToken(t *testing.T) {
	mux := creditServer(t, fakeCredit{data: map[string]string{"tenant-acme": creditEntry, "tenant-globex": strings.Replace(creditEntry, "acme", "globex", 1)}, found: true}, true)
	for _, tenant := range []string{"tenant-acme", "acme"} { // the namespace, or the tenant label's value
		w := do(mux, "GET", "/v1/credit?tenant="+tenant, "", "")
		if w.Code != 200 {
			t.Fatalf("%s: %d %s", tenant, w.Code, w.Body)
		}
		for _, want := range []string{`"state":"suspended"`, `"reason":"monthly_limit"`, `"plan":"p1"`, `"allowanceUsd":4`, `"spentUsd":4.5`,
			`"windowStart":"2026-01-01T00:00:00Z"`, `"windowEnd":"2026-02-01T00:00:00Z"`, `"checkedAt":"2026-01-10T10:00:00Z"`} {
			if !strings.Contains(w.Body.String(), want) {
				t.Errorf("%s: no %s in %s", tenant, want, w.Body)
			}
		}
		if strings.Contains(w.Body.String(), "newField") || strings.Contains(w.Body.String(), "globex") {
			t.Errorf("%s: unknown fields and other tenants' entries are not part of the answer: %s", tenant, w.Body)
		}
	}
}

func TestCreditAbsentEntryAndAbsentConfigMapAreUnmetered(t *testing.T) {
	for name, src := range map[string]fakeCredit{
		"no entry":     {data: map[string]string{"tenant-globex": strings.Replace(creditEntry, "acme", "globex", 1)}, found: true},
		"no ConfigMap": {found: false},
	} {
		w := do(creditServer(t, src, true), "GET", "/v1/credit?tenant=tenant-acme", "", "")
		if w.Code != 200 || strings.TrimSpace(w.Body.String()) != `{"state":"unmetered"}` {
			t.Errorf("%s: %d %s", name, w.Code, w.Body)
		}
	}
}

func TestCreditMalformedIs502WithNoDataLeaked(t *testing.T) {
	mux := creditServer(t, fakeCredit{data: map[string]string{"tenant-acme": `{"state":"active","allowanceUsd":"SENTINEL","spentUsd":1`}, found: true}, true)
	w := do(mux, "GET", "/v1/credit?tenant=tenant-acme", "", "")
	if w.Code != 502 {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
	if strings.Contains(w.Body.String(), "SENTINEL") || strings.Contains(w.Body.String(), "allowance") {
		t.Fatalf("the body leaks the entry: %s", w.Body)
	}
	// a wrong type is as malformed as broken JSON
	mux = creditServer(t, fakeCredit{data: map[string]string{"tenant-acme": `{"state":"active","allowanceUsd":"SENTINEL","spentUsd":1}`}, found: true}, true)
	if w := do(mux, "GET", "/v1/credit?tenant=tenant-acme", "", ""); w.Code != 502 || strings.Contains(w.Body.String(), "SENTINEL") {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
}

func TestCreditSourceErrorIs502AndNotConfiguredIs503(t *testing.T) {
	w := do(creditServer(t, fakeCredit{err: errors.New("boom: secret detail")}, true), "GET", "/v1/credit?tenant=acme", "", "")
	if w.Code != 502 || strings.Contains(w.Body.String(), "secret detail") {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
	if w := do(creditServer(t, fakeCredit{}, false), "GET", "/v1/credit?tenant=acme", "", ""); w.Code != 503 {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
}

// Per tenant only, and strict like the other tenant reads: nothing unknown, the tenant given once.
func TestCreditIsPerTenantAndStrict(t *testing.T) {
	mux := creditServer(t, fakeCredit{data: map[string]string{"tenant-acme": creditEntry}, found: true}, true)
	for name, p := range map[string]string{
		"no tenant":        "/v1/credit",
		"empty tenant":     "/v1/credit?tenant=",
		"two tenants":      "/v1/credit?tenant=tenant-acme&tenant=tenant-globex",
		"unknown param":    "/v1/credit?tenant=tenant-acme&org=x",
		"too long":         "/v1/credit?tenant=" + strings.Repeat("a", 300),
		"a token of admin": "/v1/credit",
	} {
		tok := ""
		if name == "a token of admin" {
			tok = "tr" // even a privileged token does not widen the read
		}
		if w := do(mux, "GET", p, tok, ""); w.Code != 400 {
			t.Errorf("%s: %d %s", name, w.Code, w.Body)
		}
	}
	if w := do(mux, "POST", "/v1/credit?tenant=tenant-acme", "", ""); w.Code != http.StatusMethodNotAllowed {
		t.Errorf("POST: %d", w.Code)
	}
	_ = httptest.NewRecorder
}
