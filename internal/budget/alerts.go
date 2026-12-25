package budget

import (
	"context"
	"fmt"
	"strconv"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"
)

// The Alerts the chart's budget-alerts policy generates carry these two labels: the Budget's UID and the threshold. The policy creates and
// updates them, but it never removes the Alert of a threshold that was taken out of the Budget (its generate rule only knows the current
// list), so showback, which knows the list, does it.
const (
	LabelBudgetUID = "showback.krateo.io/budget-uid"
	LabelThreshold = "showback.krateo.io/threshold"
)

var alerts = schema.GroupVersionResource{Group: "observability.krateo.io", Version: "v1alpha1", Resource: "alerts"}

// Pruner removes what a Budget no longer asks for.
type Pruner interface {
	// Prune deletes the Alerts of the Budget uid whose threshold is not in keep.
	Prune(ctx context.Context, namespace, uid string, keep []int64) error
}

// AlertPruner deletes the Alert of a threshold that is no longer in its Budget. It touches only Alerts that carry the Budget's UID label, so
// an Alert of anyone else is never listed, let alone deleted. Without the Alert CRD (alerts off) it does nothing.
type AlertPruner struct{ dyn dynamic.Interface }

// NewAlertPruner returns a Pruner that works through dyn.
func NewAlertPruner(dyn dynamic.Interface) *AlertPruner { return &AlertPruner{dyn: dyn} }

// Prune implements Pruner.
func (p *AlertPruner) Prune(ctx context.Context, namespace, uid string, keep []int64) error {
	if uid == "" {
		return nil
	}
	want := map[string]bool{}
	for _, t := range keep {
		want[strconv.FormatInt(t, 10)] = true
	}
	l, err := p.dyn.Resource(alerts).Namespace(namespace).List(ctx, metav1.ListOptions{LabelSelector: LabelBudgetUID + "=" + uid})
	if err != nil {
		if apierrors.IsNotFound(err) || meta.IsNoMatchError(err) {
			return nil
		}
		return fmt.Errorf("listing alerts of budget: %w", err)
	}
	var first error
	for i := range l.Items {
		a := &l.Items[i]
		if want[a.GetLabels()[LabelThreshold]] {
			continue
		}
		if err := p.dyn.Resource(alerts).Namespace(namespace).Delete(ctx, a.GetName(), metav1.DeleteOptions{}); err != nil && !apierrors.IsNotFound(err) && first == nil {
			first = fmt.Errorf("deleting alert %s: %w", a.GetName(), err)
		}
	}
	return first
}
