package handlers

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/krateo-platformops/showback/internal/auth"
	"github.com/krateo-platformops/showback/internal/store"
)

const sumQ = "/v1/usage/sum?tenant=acme&metric=llm_cost_usd&from=2026-01-01T00:00:00Z&to=2026-01-02T00:00:00Z"

func TestSumAuthentication(t *testing.T) {
	mux, fb := server(t, auth.ModeEnforce, tokens)
	for name, tok := range map[string]string{"none": "", "invalid": "nope"} {
		if w := do(mux, "GET", sumQ, tok, ""); w.Code != 401 {
			t.Errorf("%s token: %d", name, w.Code)
		}
	}
	if len(fb.sums) != 0 {
		t.Error("an unauthenticated call reached the store")
	}
}

func TestSumAuthorization(t *testing.T) {
	mux, fb := server(t, auth.ModeEnforce, tokens)
	// The reader is allowed its metric.
	w := do(mux, "GET", sumQ, "treaper", "")
	if w.Code != 200 {
		t.Fatalf("reader: %d %s", w.Code, w.Body)
	}
	var res store.SumResult
	if err := json.Unmarshal(w.Body.Bytes(), &res); err != nil || res.Quantity != 1.5 || res.Records != 3 || res.Tenant != "acme" {
		t.Errorf("body %s (%v)", w.Body, err)
	}
	// ... and not another metric.
	other := strings.Replace(sumQ, "llm_cost_usd", "vcpu.used", 1)
	if w := do(mux, "GET", other, "treaper", ""); w.Code != 403 {
		t.Errorf("another metric: %d", w.Code)
	}
	// A wildcard reader may read any metric; a writer and an unlisted user are not readers.
	if w := do(mux, "GET", other, "tanalyst", ""); w.Code != 200 {
		t.Errorf("wildcard reader: %d", w.Code)
	}
	for _, tok := range []string{"tc", "tr", "tu"} {
		if w := do(mux, "GET", sumQ, tok, ""); w.Code != 403 {
			t.Errorf("non-reader %s: %d", tok, w.Code)
		}
	}
	if len(fb.sums) != 2 {
		t.Errorf("the store was called %d times, want 2", len(fb.sums))
	}
}

func TestSumPassesBoundValuesToTheStore(t *testing.T) {
	mux, fb := server(t, auth.ModeEnforce, tokens)
	// A quote and a statement in a value stay a value: the handler never builds SQL.
	q := "/v1/usage/sum?tenant=" + "a%27%3B+DROP+TABLE+x" + "&metric=llm_cost_usd&source=gateway&from=2026-01-01T00:00:00%2B01:00&to=2026-01-02T00:00:00Z"
	if w := do(mux, "GET", q, "treaper", ""); w.Code != 200 {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
	p := fb.sums[0]
	if p.Tenant != "a'; DROP TABLE x" || p.Source != "gateway" || p.From.UTC().Hour() != 23 {
		t.Errorf("%+v", p)
	}
}

func TestSumStrictValidation(t *testing.T) {
	mux, fb := server(t, auth.ModeEnforce, tokens)
	base := "tenant=acme&metric=llm_cost_usd&from=2026-01-01T00:00:00Z&to=2026-01-02T00:00:00Z"
	bad := map[string]string{
		"no tenant":        strings.Replace(base, "tenant=acme&", "", 1),
		"empty tenant":     strings.Replace(base, "tenant=acme", "tenant=", 1),
		"no metric":        strings.Replace(base, "metric=llm_cost_usd&", "", 1),
		"no from":          strings.Replace(base, "from=2026-01-01T00:00:00Z&", "", 1),
		"no to":            strings.Replace(base, "&to=2026-01-02T00:00:00Z", "", 1),
		"date only":        strings.Replace(base, "from=2026-01-01T00:00:00Z", "from=2026-01-01", 1),
		"garbage from":     strings.Replace(base, "from=2026-01-01T00:00:00Z", "from=yesterday", 1),
		"from after to":    "tenant=acme&metric=llm_cost_usd&from=2026-01-03T00:00:00Z&to=2026-01-02T00:00:00Z",
		"from equals to":   "tenant=acme&metric=llm_cost_usd&from=2026-01-02T00:00:00Z&to=2026-01-02T00:00:00Z",
		"401 days":         "tenant=acme&metric=llm_cost_usd&from=2025-01-01T00:00:00Z&to=2026-02-06T00:00:00Z",
		"unknown param":    base + "&org=x",
		"repeated tenant":  base + "&tenant=other",
		"overlong tenant":  strings.Replace(base, "tenant=acme", "tenant="+strings.Repeat("a", 257), 1),
		"unknown (legacy)": base + "&blueprint=b",
	}
	for name, q := range bad {
		if w := do(mux, "GET", "/v1/usage/sum?"+q, "treaper", ""); w.Code != 400 {
			t.Errorf("%s: %d %s", name, w.Code, w.Body)
		}
	}
	if len(fb.sums) != 0 {
		t.Errorf("an invalid request reached the store: %d", len(fb.sums))
	}
	// Exactly 400 days is allowed.
	ok := "tenant=acme&metric=llm_cost_usd&from=2025-01-01T00:00:00Z&to=2026-02-05T00:00:00Z"
	if w := do(mux, "GET", "/v1/usage/sum?"+ok, "treaper", ""); w.Code != 200 {
		t.Errorf("400 days: %d %s", w.Code, w.Body)
	}
}

func TestSumErrors(t *testing.T) {
	mux, fb := server(t, auth.ModeEnforce, tokens)
	fb.sumErr = store.ErrMixedUnits
	if w := do(mux, "GET", sumQ, "treaper", ""); w.Code != 409 {
		t.Errorf("mixed units: %d", w.Code)
	}
	fb.sumErr = errors.New("clickhouse says secret-detail")
	w := do(mux, "GET", sumQ, "treaper", "")
	if w.Code != 500 || strings.Contains(w.Body.String(), "secret-detail") {
		t.Errorf("internal error must not leak: %d %s", w.Code, w.Body)
	}
}

func TestSumModeOffIsLegacyAndOtherReadsUnchanged(t *testing.T) {
	mux, _ := server(t, auth.ModeOff, nil)
	if w := do(mux, "GET", sumQ, "", ""); w.Code != 200 {
		t.Errorf("mode off: %d", w.Code)
	}
	// A read naming one tenant needs no token; across tenants it needs a reader (TestCrossTenantReadsNeedAReaderToken).
	mux, _ = server(t, auth.ModeEnforce, tokens)
	if w := do(mux, "GET", "/v1/showback?tenant=acme", "", ""); w.Code != http.StatusOK {
		t.Errorf("one tenant: %d", w.Code)
	}
	if w := do(mux, "GET", "/v1/showback", "", ""); w.Code != http.StatusUnauthorized {
		t.Errorf("all tenants: %d", w.Code)
	}
	_ = httptest.NewRecorder
}
