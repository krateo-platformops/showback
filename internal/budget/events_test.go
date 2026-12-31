package budget

import (
	"context"
	"errors"
	"regexp"
	"strings"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/api/validation/path"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynfake "k8s.io/client-go/dynamic/fake"
	k8stesting "k8s.io/client-go/testing"
)

func newEventDyn() *dynfake.FakeDynamicClient {
	return dynfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), map[schema.GroupVersionResource]string{events: "EventList"})
}

func listEvents(t *testing.T, d *dynfake.FakeDynamicClient) []unstructured.Unstructured {
	t.Helper()
	l, err := d.Resource(events).Namespace("krateo-system").List(context.Background(), metav1.ListOptions{})
	if err != nil {
		t.Fatal(err)
	}
	return l.Items
}

func TestEventIsWrittenOncePerBudgetPeriodAndThreshold(t *testing.T) {
	d := newEventDyn()
	n := NewEventNotifier(d)
	n.now = func() time.Time { return time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC) }
	a := Notice{Namespace: "krateo-system", Name: "acme-monthly", UID: "uid-1", Period: "2026-12", Threshold: 80, Seq: 1}
	for i := 0; i < 3; i++ { // the same notice again and again (a crash before the status was written)
		if err := n.Notify(context.Background(), a); err != nil {
			t.Fatal(err)
		}
	}
	if got := len(listEvents(t, d)); got != 1 {
		t.Fatalf("the same notice three times must leave one Event, got %d", got)
	}
	for _, other := range []Notice{
		{Namespace: "krateo-system", Name: "acme-monthly", UID: "uid-1", Period: "2026-12", Threshold: 100},
		{Namespace: "krateo-system", Name: "acme-monthly", UID: "uid-1", Period: "2027-01", Threshold: 80},
		{Namespace: "krateo-system", Name: "acme-monthly", UID: "uid-2", Period: "2026-12", Threshold: 80}, // same name, a budget created again
		{Namespace: "krateo-system", Name: "other", UID: "uid-3", Period: "2026-12", Threshold: 80},
	} {
		if err := n.Notify(context.Background(), other); err != nil {
			t.Fatal(err)
		}
	}
	if got := len(listEvents(t, d)); got != 5 {
		t.Fatalf("five distinct notices must leave five Events, got %d", got)
	}
}

func TestEventCarriesWhatThePolicyMatches(t *testing.T) {
	d := newEventDyn()
	n := NewEventNotifier(d)
	if err := n.Notify(context.Background(), Notice{Namespace: "krateo-system", Name: "acme-monthly", UID: "uid-1", Period: "2026-12", Threshold: 80}); err != nil {
		t.Fatal(err)
	}
	ev := listEvents(t, d)[0]
	get := func(f ...string) string { s, _, _ := unstructured.NestedString(ev.Object, f...); return s }
	for k, want := range map[string]string{
		"reason": EventReason, "type": "Warning", "involvedObject.kind": "Budget", "involvedObject.name": "acme-monthly",
		"involvedObject.uid": "uid-1", "involvedObject.apiVersion": "showback.krateo.io/v1alpha1", "source.component": "showback",
	} {
		if got := get(strings.Split(k, ".")...); got != want {
			t.Errorf("%s = %q, want %q", k, got, want)
		}
	}
	if got := ev.GetAnnotations()[AnnotationThreshold]; got != "80" {
		t.Errorf("threshold annotation = %q", got)
	}
	if got := ev.GetAnnotations()[AnnotationPeriod]; got != "2026-12" {
		t.Errorf("period annotation = %q", got)
	}
	msg := get("message")
	if !strings.Contains(msg, "80 percent") || !strings.Contains(msg, "2026-12") {
		t.Errorf("message %q", msg)
	}
	if regexp.MustCompile(`[0-9]+[.,][0-9]|EUR|USD`).MatchString(msg) {
		t.Errorf("message %q looks like it holds an amount", msg)
	}
}

func TestEventNameIsAValidNameWhateverTheBudgetIsCalled(t *testing.T) {
	long := strings.Repeat("a", 60) + "." + strings.Repeat("b", 100)
	for _, name := range []string{"a", "acme-monthly", long, strings.Repeat("x-", 100), "a" + strings.Repeat("-", 45) + "b"} {
		got := EventName(name, "uid", "2026-12", 1000, 1)
		if len(got) > 253 {
			t.Errorf("%q: %d characters", name, len(got))
		}
		if errs := path.ValidatePathSegmentName(got, false); len(errs) > 0 {
			t.Errorf("%q: %v", got, errs)
		}
		if !regexp.MustCompile(`^[a-z0-9]([-a-z0-9]*[a-z0-9])?(\.[a-z0-9]([-a-z0-9]*[a-z0-9])?)*$`).MatchString(got) {
			t.Errorf("%q is not a DNS subdomain", got)
		}
	}
	if EventName("a", "u", "2026-12", 80, 1) == EventName("a", "u", "2026-12", 100, 1) {
		t.Error("two thresholds got one name")
	}
	if EventName("a", "u", "2026-12", 80, 1) == EventName("a", "u", "2026-12", 80, 2) {
		t.Error("the same threshold noticed a second time got the first one's name: the second notice would be swallowed")
	}
	if EventName("a", "u", "2026-12", 80, 1) != EventName("a", "u", "2026-12", 80, 1) {
		t.Error("the name is not a function of its inputs")
	}
}

func TestEventWriteFailureIsReported(t *testing.T) {
	d := newEventDyn()
	d.PrependReactor("create", "events", func(k8stesting.Action) (bool, runtime.Object, error) { return true, nil, errors.New("boom") })
	err := NewEventNotifier(d).Notify(context.Background(), Notice{Namespace: "krateo-system", Name: "a", UID: "u", Period: "2026-12", Threshold: 50})
	if err == nil {
		t.Fatal("a failed write must be an error, or the threshold would be recorded without a notice")
	}
}
