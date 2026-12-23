package handlers

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/krateo-platformops/showback/internal/auth"
	"github.com/krateo-platformops/showback/internal/store"
)

const obsQ = "/v1/observed/sum?tenant=acme&metric=llm_unpriced_requests&from=2026-01-01T00:00:00Z&to=2026-01-02T00:00:00Z"

// The caller rule is the one of GET /v1/usage/sum: a token, a listed reader, and the metric by name.
func TestObservedSumAuthorization(t *testing.T) {
	mux, fb := server(t, auth.ModeEnforce, tokens)
	for name, tok := range map[string]string{"none": "", "invalid": "nope"} {
		if w := do(mux, "GET", obsQ, tok, ""); w.Code != 401 {
			t.Errorf("%s token: %d", name, w.Code)
		}
	}
	if len(fb.observedSums) != 0 {
		t.Error("an unauthenticated call reached the store")
	}
	if w := do(mux, "GET", strings.Replace(obsQ, "llm_unpriced_requests", "llm_cost_usd", 1), "treaper", ""); w.Code != 200 {
		t.Errorf("a reader listed for the metric: %d", w.Code)
	}
	if w := do(mux, "GET", obsQ, "treaper", ""); w.Code != 403 {
		t.Errorf("a reader not listed for the metric name must be refused: %d", w.Code)
	}
	if w := do(mux, "GET", obsQ, "tanalyst", ""); w.Code != 200 {
		t.Errorf("a wildcard reader: %d", w.Code)
	}
	for _, tok := range []string{"tc", "tr", "tu"} {
		if w := do(mux, "GET", obsQ, tok, ""); w.Code != 403 {
			t.Errorf("non-reader %s: %d", tok, w.Code)
		}
	}
	w := do(mux, "GET", obsQ, "tanalyst", "")
	var res store.ObservedSumResult
	if err := json.Unmarshal(w.Body.Bytes(), &res); err != nil || res.Quantity != 2 || res.Rows != 4 || res.Tenant != "acme" || res.Metric != "llm_unpriced_requests" {
		t.Errorf("body %s (%v)", w.Body, err)
	}
}

func TestObservedSumStrictValidationAndBoundValues(t *testing.T) {
	mux, fb := server(t, auth.ModeEnforce, tokens)
	base := "tenant=acme&metric=llm_unpriced_requests&from=2026-01-01T00:00:00Z&to=2026-01-02T00:00:00Z"
	bad := map[string]string{
		"no tenant":                      strings.Replace(base, "tenant=acme&", "", 1),
		"no metric":                      strings.Replace(base, "metric=llm_unpriced_requests&", "", 1),
		"date only":                      strings.Replace(base, "from=2026-01-01T00:00:00Z", "from=2026-01-01", 1),
		"from after to":                  "tenant=acme&metric=m&from=2026-01-03T00:00:00Z&to=2026-01-02T00:00:00Z",
		"source is not a parameter here": base + "&source=gateway",
		"unknown feed":                   base + "&feed=nope",
		"repeated feed":                  base + "&feed=llm&feed=compute",
		"401 days":                       "tenant=acme&metric=m&from=2025-01-01T00:00:00Z&to=2026-02-06T00:00:00Z",
	}
	for name, q := range bad {
		if w := do(mux, "GET", "/v1/observed/sum?"+q, "tanalyst", ""); w.Code != 400 {
			t.Errorf("%s: %d %s", name, w.Code, w.Body)
		}
	}
	if len(fb.observedSums) != 0 {
		t.Errorf("an invalid request reached the store: %d", len(fb.observedSums))
	}
	q := "/v1/observed/sum?tenant=a%27%3B+DROP+TABLE+x&metric=llm_unpriced_requests&feed=llm&from=2026-01-01T00:00:00%2B01:00&to=2026-01-02T00:00:00Z"
	if w := do(mux, "GET", q, "tanalyst", ""); w.Code != 200 {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
	p := fb.observedSums[0]
	if p.Tenant != "a'; DROP TABLE x" || p.Feed != "llm" || p.From.UTC().Hour() != 23 {
		t.Errorf("%+v", p)
	}
}

func TestObservedSumErrors(t *testing.T) {
	mux, fb := server(t, auth.ModeEnforce, tokens)
	fb.sumErr = store.ErrMixedUnits
	if w := do(mux, "GET", obsQ, "tanalyst", ""); w.Code != 409 {
		t.Errorf("mixed units: %d", w.Code)
	}
}
