package budget

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"strings"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"
)

// The Event a crossed threshold leaves. The platform's log shipper carries Kubernetes Events into the log store, and one Alert per
// (budget, threshold) counts the Events that name it (see the chart's budget-alerts policy). The reason, the annotation keys and the
// shape of the object are that contract: change them together with the policy.
const (
	EventReason         = "BudgetThresholdCrossed"
	AnnotationThreshold = "showback.krateo.io/threshold"
	AnnotationPeriod    = "showback.krateo.io/period"
	AnnotationBudget    = "showback.krateo.io/budget"
	EventComponent      = "showback"
)

var events = schema.GroupVersionResource{Group: "", Version: "v1", Resource: "events"}

// EventNotifier writes one core/v1 Event per notice (budget, period, threshold and notice number), in the Budget's own namespace, with a name that is a function
// of exactly those three (and the Budget's UID, so a budget that is deleted and created again under the same name is a new one). Writing
// it again is a no-op: an Event that already exists counts as sent. The message holds the budget's name, the threshold and the period,
// never an amount.
type EventNotifier struct {
	dyn dynamic.Interface
	now func() time.Time
}

// NewEventNotifier returns a Notifier that writes Events through dyn.
func NewEventNotifier(dyn dynamic.Interface) *EventNotifier {
	return &EventNotifier{dyn: dyn, now: time.Now}
}

// EventName is the fixed name of the Event of one notice: a function of the budget (its UID), the period, the threshold and the notice's number.
func EventName(budget, uid, period string, threshold, seq int64) string {
	sum := sha256.Sum256([]byte(fmt.Sprintf("%s|%s|%d|%d", uid, period, threshold, seq)))
	stem := budget
	if len(stem) > 40 {
		stem = stem[:40]
	}
	stem = strings.TrimRight(stem, "-.")
	return fmt.Sprintf("budget-%s-%s-t%d-%s", stem, period, threshold, hex.EncodeToString(sum[:])[:10])
}

// Notify writes the Event, or accepts that it is already there.
func (e *EventNotifier) Notify(ctx context.Context, n Notice) error {
	t := e.now().UTC()
	ev := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "v1",
		"kind":       "Event",
		"metadata": map[string]any{
			"name":      EventName(n.Name, n.UID, n.Period, n.Threshold, n.Seq),
			"namespace": n.Namespace,
			"annotations": map[string]any{
				AnnotationThreshold: fmt.Sprintf("%d", n.Threshold),
				AnnotationPeriod:    n.Period,
				AnnotationBudget:    n.Name,
			},
		},
		"involvedObject": map[string]any{
			"apiVersion": "showback.krateo.io/v1alpha1",
			"kind":       "Budget",
			"name":       n.Name,
			"namespace":  n.Namespace,
			"uid":        n.UID,
		},
		"reason":         EventReason,
		"message":        fmt.Sprintf("Budget %s reached %d percent of its limit in %s.", n.Name, n.Threshold, n.Period),
		"type":           "Warning", // the portal's bell counts and lists warnings first
		"source":         map[string]any{"component": EventComponent},
		"firstTimestamp": t.Format(time.RFC3339),
		"lastTimestamp":  t.Format(time.RFC3339),
		"count":          int64(1),
	}}
	_, err := e.dyn.Resource(events).Namespace(n.Namespace).Create(ctx, ev, metav1.CreateOptions{})
	if err != nil && !apierrors.IsAlreadyExists(err) {
		return fmt.Errorf("event: %w", err)
	}
	return nil
}
