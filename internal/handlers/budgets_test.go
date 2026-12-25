package handlers

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynfake "k8s.io/client-go/dynamic/fake"

	"github.com/krateo-platformops/showback/internal/auth"
	"github.com/krateo-platformops/showback/internal/budget"
	"github.com/krateo-platformops/showback/internal/crd"
)

const platformNS = "krateo-system"

func budgetCR(name, ns, kind, scopeName string, status map[string]any) *unstructured.Unstructured {
	o := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": crd.Group + "/" + crd.Version, "kind": "Budget",
		"metadata": map[string]any{"name": name, "namespace": ns, "uid": "uid-" + name},
		"spec": map[string]any{
			"scope": map[string]any{"kind": kind, "name": scopeName}, "limit": "100.5", "currency": "EUR",
			"thresholds": []any{int64(80), int64(100)}, "description": "SECRET-ADMIN-NOTE",
		},
	}}
	if status != nil {
		o.Object["status"] = status
	}
	return o
}

func budgetsServer(t *testing.T, src BudgetSource) *http.ServeMux {
	t.Helper()
	a, err := auth.New(auth.ModeEnforce, "showback", tokens, nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	var opts []Option
	if src != nil {
		opts = append(opts, WithBudgets(src))
	}
	Routes(mux, &fakeBackend{}, slog.New(slog.NewTextHandler(io.Discard, nil)), a, opts...)
	return mux
}

func readerOf(objs ...runtime.Object) *budget.Reader {
	d := dynfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), map[schema.GroupVersionResource]string{crd.Budgets: "BudgetList"}, objs...)
	return budget.NewReader(d, platformNS)
}

var evaluated = map[string]any{
	"period": "2026-12", "periodStart": "2026-12-01T00:00:00Z", "periodEnd": "2027-01-01T00:00:00Z", "spent": "85.250000", "percentUsed": "84",
	"unratedRows": int64(2), "evaluatedAt": "2026-12-24T10:00:00Z",
	"crossed":    []any{map[string]any{"threshold": int64(80), "at": "2026-12-20T00:00:00Z", "limit": "100.5"}},
	"conditions": []any{map[string]any{"type": "DataStale", "status": "True"}},
}

func TestTenantReadsItsOwnBudgetAndNothingElse(t *testing.T) {
	mux := budgetsServer(t, readerOf(
		budgetCR("acme-monthly", platformNS, "tenant", "acme", evaluated),
		budgetCR("globex-monthly", platformNS, "tenant", "globex", evaluated),
		budgetCR("org-wide", platformNS, "org", "acme", evaluated), // another scope that happens to carry the same name: never listed
		budgetCR("elsewhere", "other-ns", "tenant", "acme", evaluated),
	))
	w := do(mux, "GET", "/v1/budgets?tenant=acme", "", "")
	if w.Code != 200 {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
	body := w.Body.String()
	for _, want := range []string{`"name":"acme-monthly"`, `"limit":"100.5"`, `"currency":"EUR"`, `"spent":"85.250000"`, `"percentUsed":"84"`, `"thresholds":[80,100]`,
		`"crossed":[{"threshold":80,"at":"2026-12-20T00:00:00Z"}]`, `"priceGap":true`, `"dataStale":true`, `"evaluated":true`} {
		if !strings.Contains(body, want) {
			t.Errorf("answer lacks %s: %s", want, body)
		}
	}
	// The planted others: another tenant's budget, another scope, another namespace, and the admins' free text.
	for _, bad := range []string{"globex", "org-wide", "elsewhere", "SECRET-ADMIN-NOTE"} {
		if strings.Contains(body, bad) {
			t.Errorf("a tenant's answer must not hold %q: %s", bad, body)
		}
	}
	if strings.Count(body, `"name"`) != 1 {
		t.Errorf("exactly one budget expected: %s", body)
	}
}

// The same answer, byte for byte, for a tenant with no budget whether other tenants have budgets or not: no count, no hint.
func TestNoBudgetIsTheSameAnswerWhetherOthersExistOrNot(t *testing.T) {
	none := do(budgetsServer(t, readerOf()), "GET", "/v1/budgets?tenant=initech", "", "")
	others := do(budgetsServer(t, readerOf(budgetCR("a", platformNS, "tenant", "acme", evaluated), budgetCR("b", platformNS, "tenant", "globex", nil))), "GET", "/v1/budgets?tenant=initech", "", "")
	if none.Code != 200 || others.Code != 200 {
		t.Fatalf("%d %d", none.Code, others.Code)
	}
	if none.Body.String() != others.Body.String() || strings.TrimSpace(none.Body.String()) != `{"items":[]}` {
		t.Errorf("not the same empty answer: %q vs %q", none.Body, others.Body)
	}
}

func TestBudgetNotYetEvaluatedIsShownAsNotEvaluated(t *testing.T) {
	w := do(budgetsServer(t, readerOf(budgetCR("new", platformNS, "tenant", "acme", nil))), "GET", "/v1/budgets?tenant=acme", "", "")
	if w.Code != 200 || !strings.Contains(w.Body.String(), `"evaluated":false`) || !strings.Contains(w.Body.String(), `"crossed":[]`) {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
}

func TestBudgetsReadRefusals(t *testing.T) {
	mux := budgetsServer(t, readerOf(budgetCR("a", platformNS, "tenant", "acme", evaluated)))
	for name, path := range map[string]string{
		"no tenant":      "/v1/budgets",
		"empty tenant":   "/v1/budgets?tenant=",
		"two tenants":    "/v1/budgets?tenant=acme&tenant=globex",
		"another filter": "/v1/budgets?tenant=acme&org=x",
	} {
		if w := do(mux, "GET", path, "", ""); w.Code != 400 {
			t.Errorf("%s: %d %s", name, w.Code, w.Body)
		}
	}
	if w := do(budgetsServer(t, nil), "GET", "/v1/budgets?tenant=acme", "", ""); w.Code != 503 {
		t.Errorf("not configured: %d", w.Code)
	}
}

type failingBudgets struct{}

func (failingBudgets) TenantBudgets(context.Context, string) ([]budget.View, error) {
	return nil, errors.New("boom: SENTINEL detail")
}

func TestBudgetsReadFailureLeaksNothing(t *testing.T) {
	w := do(budgetsServer(t, failingBudgets{}), "GET", "/v1/budgets?tenant=acme", "", "")
	if w.Code != 502 || strings.Contains(w.Body.String(), "SENTINEL") {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
}

type nilSource struct{}

func (nilSource) TenantBudgets(context.Context, string) ([]budget.View, error) { return nil, nil }

// A source that returns no slice at all must still answer an empty list, never null (the page iterates over items).
func TestNilFromTheSourceIsAnEmptyList(t *testing.T) {
	rec := do(budgetsServer(t, nilSource{}), "GET", "/v1/budgets?tenant=acme", "", "")
	if rec.Code != 200 || strings.TrimSpace(rec.Body.String()) != `{"items":[]}` {
		t.Errorf("%d %q", rec.Code, rec.Body)
	}
}
