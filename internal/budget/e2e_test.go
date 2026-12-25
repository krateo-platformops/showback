//go:build e2e

package budget

import (
	"context"
	"os"
	"strconv"
	"strings"
	"testing"

	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/rest"
)

// TestE2ENotify writes the notice Event of one threshold into a real cluster, with the real notifier. hack/budgets/stage2/run.sh runs it.
// The Budget is named by the environment: E2E_HOST (a `kubectl proxy`, so no kubeconfig parser is needed), E2E_NAMESPACE, E2E_BUDGET, E2E_UID, E2E_PERIOD, E2E_THRESHOLD, E2E_SEQ (default 1).
func TestE2ENotify(t *testing.T) {
	dyn, err := dynamic.NewForConfig(&rest.Config{Host: os.Getenv("E2E_HOST")})
	if err != nil {
		t.Fatal(err)
	}
	th, err := strconv.ParseInt(os.Getenv("E2E_THRESHOLD"), 10, 64)
	if err != nil {
		t.Fatal(err)
	}
	seq := int64(1)
	if v := os.Getenv("E2E_SEQ"); v != "" {
		if seq, err = strconv.ParseInt(v, 10, 64); err != nil {
			t.Fatal(err)
		}
	}
	n := Notice{Namespace: os.Getenv("E2E_NAMESPACE"), Name: os.Getenv("E2E_BUDGET"), UID: os.Getenv("E2E_UID"), Period: os.Getenv("E2E_PERIOD"), Threshold: th, Seq: seq}
	if err := NewEventNotifier(dyn).Notify(context.Background(), n); err != nil {
		t.Fatal(err)
	}
}

// TestE2EPrune runs the real AlertPruner against a real cluster: it deletes the Alerts of the Budget E2E_UID whose threshold is not in
// E2E_KEEP (a comma list). hack/budgets/stage2/run.sh runs it after a threshold was taken out of a Budget.
func TestE2EPrune(t *testing.T) {
	dyn, err := dynamic.NewForConfig(&rest.Config{Host: os.Getenv("E2E_HOST")})
	if err != nil {
		t.Fatal(err)
	}
	var keep []int64
	for _, s := range strings.Split(os.Getenv("E2E_KEEP"), ",") {
		v, err := strconv.ParseInt(strings.TrimSpace(s), 10, 64)
		if err != nil {
			t.Fatal(err)
		}
		keep = append(keep, v)
	}
	if err := NewAlertPruner(dyn).Prune(context.Background(), os.Getenv("E2E_NAMESPACE"), os.Getenv("E2E_UID"), keep); err != nil {
		t.Fatal(err)
	}
}
