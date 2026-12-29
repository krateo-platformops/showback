package budget

import (
	"context"
	"errors"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynfake "k8s.io/client-go/dynamic/fake"
	k8stesting "k8s.io/client-go/testing"
)

func anAlert(namespace, name string, labels map[string]any) *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "observability.krateo.io/v1alpha1", "kind": "Alert",
		"metadata": map[string]any{"namespace": namespace, "name": name, "labels": labels},
	}}
}

func alertClient(objs ...runtime.Object) *dynfake.FakeDynamicClient {
	return dynfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), map[schema.GroupVersionResource]string{alerts: "AlertList"}, objs...)
}

func names(t *testing.T, d *dynfake.FakeDynamicClient, namespace string) []string {
	t.Helper()
	l, err := d.Resource(alerts).Namespace(namespace).List(context.Background(), metav1.ListOptions{})
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, a := range l.Items {
		out = append(out, a.GetName())
	}
	return out
}

func TestRemoveAllAlertsTakesOnlyTheBudgetOnesOfTheNamespace(t *testing.T) {
	mine := map[string]any{LabelBudgetUID: "u1", LabelThreshold: "50"}
	d := alertClient(anAlert(ns, "budget-a-t50", mine), anAlert(ns, "budget-b-t80", map[string]any{LabelBudgetUID: "u2"}),
		anAlert(ns, "platform-alert", map[string]any{"app": "x"}), anAlert("other", "budget-c-t50", mine))
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := RemoveAllAlerts(ctx, d, ns, 20*time.Millisecond, time.Millisecond); err != nil {
		t.Fatal(err)
	}
	if got := names(t, d, ns); len(got) != 1 || got[0] != "platform-alert" {
		t.Errorf("left in the namespace: %v", got)
	}
	if got := names(t, d, "other"); len(got) != 1 {
		t.Errorf("another namespace was touched: %v", got)
	}
}

func TestRemoveAllAlertsFailsWhileOneIsStillThere(t *testing.T) {
	d := alertClient(anAlert(ns, "budget-a-t50", map[string]any{LabelBudgetUID: "u1"}))
	d.PrependReactor("delete", "alerts", func(k8stesting.Action) (bool, runtime.Object, error) { return true, nil, errors.New("forbidden") })
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	if err := RemoveAllAlerts(ctx, d, ns, 10*time.Millisecond, time.Millisecond); err == nil {
		t.Fatal("an Alert is still there and no error was returned")
	}
}
