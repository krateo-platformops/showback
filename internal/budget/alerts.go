package budget

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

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

// RemoveAllAlerts deletes every budget Alert of the namespace (those that carry the Budget's UID label, never another one) and returns only when
// none has been there for settle: the chart runs it after the alerts policy is gone (switch-off, uninstall). It deletes again what appears
// meanwhile, and fails when ctx ends with an Alert still there. Without the Alert CRD there is nothing to remove.
func RemoveAllAlerts(ctx context.Context, dyn dynamic.Interface, namespace string, settle, every time.Duration) error {
	var noneSince time.Time
	var left []string
	var last error
	for {
		l, err := dyn.Resource(alerts).Namespace(namespace).List(ctx, metav1.ListOptions{LabelSelector: LabelBudgetUID})
		switch {
		case err != nil && (apierrors.IsNotFound(err) || meta.IsNoMatchError(err)):
			return nil
		case err != nil:
			last, noneSince = fmt.Errorf("listing budget alerts: %w", err), time.Time{}
		case len(l.Items) == 0:
			left, last = nil, nil
			if noneSince.IsZero() {
				noneSince = time.Now()
			}
			if time.Since(noneSince) >= settle {
				return nil
			}
		default:
			left, last, noneSince = nil, nil, time.Time{}
			for i := range l.Items {
				name := l.Items[i].GetName()
				left = append(left, name)
				if err := dyn.Resource(alerts).Namespace(namespace).Delete(ctx, name, metav1.DeleteOptions{}); err != nil && !apierrors.IsNotFound(err) {
					last = fmt.Errorf("deleting alert %s: %w", name, err)
				}
			}
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("budget alerts are not all gone from %s (still there: %s): %w", namespace, strings.Join(left, ", "), errors.Join(last, ctx.Err()))
		case <-time.After(every):
		}
	}
}
