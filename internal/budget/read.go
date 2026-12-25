package budget

import (
	"context"
	"fmt"
	"sort"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/client-go/dynamic"

	"github.com/krateo-platformops/showback/internal/crd"
)

// View is what a tenant sees of a Budget that counts that tenant's own cost: its limit and how far it is. Amounts are decimal strings (exact,
// never a float). It holds nothing of any other tenant, no tag and no description (a free text an admin may have written for the admins).
type View struct {
	Name          string    `json:"name"`
	Limit         string    `json:"limit"`
	Currency      string    `json:"currency"`
	Period        string    `json:"period"`
	PeriodStart   string    `json:"periodStart"`
	PeriodEnd     string    `json:"periodEnd"`
	Spent         string    `json:"spent"`
	PercentUsed   string    `json:"percentUsed"`
	Thresholds    []int64   `json:"thresholds"`
	Crossed       []Crossed `json:"crossed"`
	PriceGap      bool      `json:"priceGap"`
	DataStale     bool      `json:"dataStale"`
	EvaluatedAt   string    `json:"evaluatedAt"`
	Evaluated     bool      `json:"evaluated"`
	OtherCurrency bool      `json:"otherCurrency"`
}

// Crossed is a threshold reached in the period, and when.
type Crossed struct {
	Threshold int64  `json:"threshold"`
	At        string `json:"at"`
}

// Reader reads the Budgets of the platform namespace. Only a Budget whose scope is a tenant, and that tenant is the one asked for, is returned.
type Reader struct {
	dyn dynamic.Interface
	ns  string
}

// NewReader returns a Reader of the Budgets in namespace ns (the platform namespace: the only one whose budgets are honoured).
func NewReader(dyn dynamic.Interface, ns string) *Reader { return &Reader{dyn: dyn, ns: ns} }

// TenantBudgets returns the tenant's own budgets, by name. An empty answer is the same whether other budgets exist or not.
func (r *Reader) TenantBudgets(ctx context.Context, tenant string) ([]View, error) {
	l, err := r.dyn.Resource(crd.Budgets).Namespace(r.ns).List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil, fmt.Errorf("listing budgets: %w", err)
	}
	out := []View{}
	for i := range l.Items {
		o := &l.Items[i]
		kind, _, _ := unstructured.NestedString(o.Object, "spec", "scope", "kind")
		name, _, _ := unstructured.NestedString(o.Object, "spec", "scope", "name")
		if kind != crd.ScopeTenant || name == "" || name != tenant {
			continue
		}
		out = append(out, view(o))
	}
	sort.Slice(out, func(a, b int) bool { return out[a].Name < out[b].Name })
	return out, nil
}

func view(o *unstructured.Unstructured) View {
	str := func(path ...string) string { s, _, _ := unstructured.NestedString(o.Object, path...); return s }
	v := View{
		Name: o.GetName(), Limit: str("spec", "limit"), Currency: str("spec", "currency"), Period: str("status", "period"),
		PeriodStart: str("status", "periodStart"), PeriodEnd: str("status", "periodEnd"), Spent: str("status", "spent"),
		PercentUsed: str("status", "percentUsed"), EvaluatedAt: str("status", "evaluatedAt"), Thresholds: []int64{}, Crossed: []Crossed{},
	}
	v.Evaluated = v.EvaluatedAt != ""
	if l, ok, _ := unstructured.NestedSlice(o.Object, "spec", "thresholds"); ok {
		for _, e := range l {
			if n, ok := asInt(e); ok {
				v.Thresholds = append(v.Thresholds, n)
			}
		}
	}
	for _, c := range readCrossed(statusOf(o)) {
		v.Crossed = append(v.Crossed, Crossed{Threshold: c.Threshold, At: c.At})
	}
	if n, ok := asInt(statusOf(o)["unratedRows"]); ok && n > 0 {
		v.PriceGap = true
	}
	if n, ok := asInt(statusOf(o)["otherCurrencies"]); ok && n > 0 {
		v.OtherCurrency = true
	}
	v.DataStale = condTrue(statusOf(o), CondDataStale)
	return v
}

func statusOf(o *unstructured.Unstructured) map[string]any {
	st, _, _ := unstructured.NestedMap(o.Object, "status")
	return st
}

func condTrue(st map[string]any, typ string) bool {
	cs, _ := st["conditions"].([]any)
	for _, c := range cs {
		m, _ := c.(map[string]any)
		if m["type"] == typ {
			s, _ := m["status"].(string)
			return s == "True"
		}
	}
	return false
}
