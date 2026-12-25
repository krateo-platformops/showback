package budget

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"sort"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynfake "k8s.io/client-go/dynamic/fake"
	k8stesting "k8s.io/client-go/testing"

	"github.com/krateo-platformops/showback/internal/checker"
	"github.com/krateo-platformops/showback/internal/crd"
	"github.com/krateo-platformops/showback/internal/store"
)

func alertObj(name, uid, threshold string) *unstructured.Unstructured {
	labels := map[string]any{}
	if uid != "" {
		labels[LabelBudgetUID] = uid
		labels[LabelThreshold] = threshold
	}
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "observability.krateo.io/v1alpha1", "kind": "Alert",
		"metadata": map[string]any{"name": name, "namespace": ns, "labels": labels},
	}}
}

func alertRig(t *testing.T, objs ...runtime.Object) (*Runner, *dynfake.FakeDynamicClient) {
	t.Helper()
	dyn := dynfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), map[schema.GroupVersionResource]string{crd.Budgets: "BudgetList", alerts: "AlertList"}, objs...)
	quiet := slog.New(slog.NewTextHandler(io.Discard, nil))
	src := &fakeSource{spend: map[string][]store.CurrencySpend{}, unrated: map[string]int64{}}
	r := New(dyn, src, &fakeNotifier{}, Config{Namespace: ns, Log: quiet, Pruner: NewAlertPruner(dyn),
		Now: func() time.Time { return dec1 }, Fresh: checker.Config{Log: quiet}})
	return r, dyn
}

func alertNames(t *testing.T, dyn *dynfake.FakeDynamicClient) []string {
	t.Helper()
	l, err := dyn.Resource(alerts).Namespace(ns).List(context.Background(), metav1.ListOptions{})
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, a := range l.Items {
		out = append(out, a.GetName())
	}
	sort.Strings(out)
	return out
}

func sameNames(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// The budget had 50, 80 and 100 and now has 80 and 100: the Alert of 50 goes, and only that one. The Alerts of another budget, an Alert with
// no labels (somebody else's) and the Alerts of the two thresholds that stay are left alone.
func TestAlertOfARemovedThresholdIsDeleted(t *testing.T) {
	r, dyn := alertRig(t,
		budgetObj("acme", ns, goodSpec()), // thresholds 80, 100
		alertObj("budget-acme-t50", "uid-acme", "50"),
		alertObj("budget-acme-t80", "uid-acme", "80"),
		alertObj("budget-acme-t100", "uid-acme", "100"),
		alertObj("budget-other-t50", "uid-other", "50"),
		alertObj("somebody-elses", "", ""),
	)
	if err := r.Pass(context.Background()); err != nil {
		t.Fatal(err)
	}
	want := []string{"budget-acme-t100", "budget-acme-t80", "budget-other-t50", "somebody-elses"}
	if got := alertNames(t, dyn); !sameNames(got, want) {
		t.Fatalf("alerts left = %v, want %v", got, want)
	}
	// and again: nothing more to remove, no error
	if err := r.Pass(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := alertNames(t, dyn); !sameNames(got, want) {
		t.Fatalf("second pass changed the alerts: %v", got)
	}
}

// Alerts off in the cluster (no Alert CRD): the list answers "no match" and the budget is evaluated all the same.
func TestNoAlertCRDIsNotAnError(t *testing.T) {
	r, dyn := alertRig(t, budgetObj("acme", ns, goodSpec()))
	dyn.PrependReactor("list", "alerts", func(k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, &meta.NoKindMatchError{GroupKind: schema.GroupKind{Group: "observability.krateo.io", Kind: "Alert"}, SearchedVersions: []string{"v1alpha1"}}
	})
	if err := r.Pass(context.Background()); err != nil {
		t.Fatal(err)
	}
	st, _, _ := unstructured.NestedMap(mustGet(t, dyn, "acme").Object, "status")
	if condStatus(st, CondReady) != "True" {
		t.Fatalf("budget not evaluated: %v", st)
	}
}

// A failing prune (apiserver down) never stops the budget's own evaluation; the removal is tried again on the next pass.
func TestFailedPruneDoesNotStopTheEvaluation(t *testing.T) {
	r, dyn := alertRig(t, budgetObj("acme", ns, goodSpec()), alertObj("budget-acme-t50", "uid-acme", "50"))
	fail := true
	dyn.PrependReactor("delete", "alerts", func(k8stesting.Action) (bool, runtime.Object, error) {
		if fail {
			return true, nil, errors.New("down")
		}
		return false, nil, nil
	})
	if err := r.Pass(context.Background()); err != nil {
		t.Fatal(err)
	}
	st, _, _ := unstructured.NestedMap(mustGet(t, dyn, "acme").Object, "status")
	if condStatus(st, CondReady) != "True" {
		t.Fatalf("budget not evaluated: %v", st)
	}
	if got := alertNames(t, dyn); len(got) != 1 {
		t.Fatalf("alert must still be there while the delete fails: %v", got)
	}
	fail = false
	if err := r.Pass(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := alertNames(t, dyn); len(got) != 0 {
		t.Fatalf("alert must go on the next pass: %v", got)
	}
}

func mustGet(t *testing.T, dyn *dynfake.FakeDynamicClient, name string) *unstructured.Unstructured {
	t.Helper()
	o, err := dyn.Resource(crd.Budgets).Namespace(ns).Get(context.Background(), name, metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	return o
}
