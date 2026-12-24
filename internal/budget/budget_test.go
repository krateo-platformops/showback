package budget

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"strings"
	"testing"
	"time"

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

const ns = "krateo-system"

type fakeSource struct {
	spend   map[string][]store.CurrencySpend // by period key (the start date of the query)
	unrated map[string]int64
	feeds   []store.FeedState
	err     error
}

func (f *fakeSource) BudgetSpend(_ context.Context, _ store.BudgetScopeQuery, from, _ time.Time) ([]store.CurrencySpend, error) {
	if f.err != nil {
		return nil, f.err
	}
	return f.spend[from.Format("2006-01")], nil
}
func (f *fakeSource) BudgetUnrated(_ context.Context, _ store.BudgetScopeQuery, from, _ time.Time) (int64, error) {
	return f.unrated[from.Format("2006-01")], nil
}
func (f *fakeSource) FeedStatesOf(context.Context, string) ([]store.FeedState, error) {
	return f.feeds, nil
}

type fakeNotifier struct {
	calls []Notice
	fail  bool
}

func (n *fakeNotifier) Notify(_ context.Context, x Notice) error {
	if n.fail {
		return errors.New("down")
	}
	n.calls = append(n.calls, x)
	return nil
}

func budgetObj(name, namespace string, spec map[string]any) *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": crd.Group + "/" + crd.Version, "kind": "Budget",
		"metadata": map[string]any{"name": name, "namespace": namespace, "generation": int64(1), "uid": "uid-" + name},
		"spec":     spec,
	}}
}

func goodSpec() map[string]any {
	return map[string]any{
		"scope":      map[string]any{"kind": "tenant", "name": "acme"},
		"limit":      "100",
		"currency":   "EUR",
		"thresholds": []any{int64(80), int64(100)},
	}
}

type rig struct {
	t   *testing.T
	r   *Runner
	dyn *dynfake.FakeDynamicClient
	src *fakeSource
	not *fakeNotifier
	now time.Time
}

func newRig(t *testing.T, now time.Time, objs ...runtime.Object) *rig {
	t.Helper()
	dyn := dynfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), map[schema.GroupVersionResource]string{crd.Budgets: "BudgetList"}, objs...)
	g := &rig{t: t, dyn: dyn, src: &fakeSource{spend: map[string][]store.CurrencySpend{}, unrated: map[string]int64{}}, not: &fakeNotifier{}, now: now}
	g.r = New(dyn, g.src, g.not, Config{Namespace: ns, Log: slog.New(slog.NewTextHandler(io.Discard, nil)), Now: func() time.Time { return g.now },
		Fresh: checker.Config{Log: slog.New(slog.NewTextHandler(io.Discard, nil))}})
	return g
}

func (g *rig) pass() {
	g.t.Helper()
	if err := g.r.Pass(context.Background()); err != nil {
		g.t.Fatalf("pass: %v", err)
	}
}

func (g *rig) status(name string) map[string]any {
	g.t.Helper()
	o, err := g.dyn.Resource(crd.Budgets).Namespace(ns).Get(context.Background(), name, metav1.GetOptions{})
	if err != nil {
		g.t.Fatal(err)
	}
	s, _, _ := unstructured.NestedMap(o.Object, "status")
	return s
}

func condStatus(st map[string]any, typ string) string {
	cs, _ := st["conditions"].([]any)
	for _, c := range cs {
		m, _ := c.(map[string]any)
		if m["type"] == typ {
			s, _ := m["status"].(string)
			return s
		}
	}
	return "absent"
}

func crossedThresholds(st map[string]any) []int64 {
	var out []int64
	l, _ := st["crossed"].([]any)
	for _, e := range l {
		m, _ := e.(map[string]any)
		switch v := m["threshold"].(type) {
		case int64:
			out = append(out, v)
		case float64:
			out = append(out, int64(v))
		}
	}
	return out
}

func eq(a, b []int64) bool {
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

var dec1 = time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)

func TestEachThresholdIsNoticedOnceAndRecorded(t *testing.T) {
	g := newRig(t, dec1, budgetObj("b", ns, goodSpec()))
	g.src.spend["2026-12"] = []store.CurrencySpend{{Currency: "EUR", Cost: 50}}
	g.pass()
	if len(g.not.calls) != 0 || len(crossedThresholds(g.status("b"))) != 0 {
		t.Fatalf("below every threshold: %+v %+v", g.not.calls, g.status("b"))
	}
	if st := g.status("b"); st["spent"] != "50.000000" || st["percentUsed"] != "50" || condStatus(st, "Ready") != "True" {
		t.Errorf("status: %+v", st)
	}
	g.src.spend["2026-12"] = []store.CurrencySpend{{Currency: "EUR", Cost: 80}}
	g.pass()
	if len(g.not.calls) != 1 || g.not.calls[0].Threshold != 80 || g.not.calls[0].Period != "2026-12" || g.not.calls[0].Name != "b" {
		t.Fatalf("the 80 notice: %+v", g.not.calls)
	}
	g.pass()
	g.pass()
	if len(g.not.calls) != 1 {
		t.Errorf("a repeated pass noticed again: %+v", g.not.calls)
	}
	// Past both at once: only the one not yet noticed is sent.
	g.src.spend["2026-12"] = []store.CurrencySpend{{Currency: "EUR", Cost: 130}}
	g.pass()
	if len(g.not.calls) != 2 || g.not.calls[1].Threshold != 100 {
		t.Errorf("the 100 notice: %+v", g.not.calls)
	}
	if got := crossedThresholds(g.status("b")); !eq(got, []int64{80, 100}) {
		t.Errorf("crossed: %v", got)
	}
	if st := g.status("b"); st["percentUsed"] != "130" {
		t.Errorf("above 100 percent: %+v", st)
	}
}

func TestSeveralThresholdsAtOnceAreNoticedSeparately(t *testing.T) {
	g := newRig(t, dec1, budgetObj("b", ns, goodSpec()))
	g.src.spend["2026-12"] = []store.CurrencySpend{{Currency: "EUR", Cost: 150}}
	g.pass()
	if len(g.not.calls) != 2 || g.not.calls[0].Threshold != 80 || g.not.calls[1].Threshold != 100 {
		t.Errorf("two notices, ascending: %+v", g.not.calls)
	}
}

// PLANTED FAILURE: the notice goes out, then the status write fails (a crash between the two). The next pass sends the same notice
// again (the notifier is idempotent) and records it once.
func TestCrashBetweenNoticeAndStatusRepeatsTheNoticeNotTheRecord(t *testing.T) {
	g := newRig(t, dec1, budgetObj("b", ns, goodSpec()))
	g.src.spend["2026-12"] = []store.CurrencySpend{{Currency: "EUR", Cost: 85}}
	failing := true
	g.dyn.PrependReactor("patch", "budgets", func(k8stesting.Action) (bool, runtime.Object, error) {
		if failing {
			return true, nil, errors.New("apiserver down")
		}
		return false, nil, nil
	})
	if err := g.r.Pass(context.Background()); err == nil {
		t.Fatal("the pass should report the failed write")
	}
	if len(g.not.calls) != 1 || len(crossedThresholds(g.status("b"))) != 0 {
		t.Fatalf("notice sent, nothing recorded: calls %d status %+v", len(g.not.calls), g.status("b"))
	}
	failing = false
	g.pass()
	if len(g.not.calls) != 2 || g.not.calls[0] != g.not.calls[1] {
		t.Errorf("the same notice is repeated, identical: %+v", g.not.calls)
	}
	if got := crossedThresholds(g.status("b")); !eq(got, []int64{80}) {
		t.Errorf("recorded once: %v", got)
	}
	g.pass()
	if len(g.not.calls) != 2 {
		t.Error("noticed again after it was recorded")
	}
}

func TestNoticeFailureIsNotRecordedAndShownAndRetried(t *testing.T) {
	g := newRig(t, dec1, budgetObj("b", ns, goodSpec()))
	g.src.spend["2026-12"] = []store.CurrencySpend{{Currency: "EUR", Cost: 90}}
	g.not.fail = true
	g.pass()
	st := g.status("b")
	if len(crossedThresholds(st)) != 0 || condStatus(st, "Ready") != "False" {
		t.Errorf("not recorded, not ready: %+v", st)
	}
	g.not.fail = false
	g.pass()
	if got := crossedThresholds(g.status("b")); !eq(got, []int64{80}) || condStatus(g.status("b"), "Ready") != "True" {
		t.Errorf("retried: %+v", g.status("b"))
	}
}

// PLANTED FAILURE: usage without a price is not in the rollups. The budget must say so, and say nothing when there is none (control).
func TestPriceGapIsShownNeverReadAsUnderBudget(t *testing.T) {
	g := newRig(t, dec1, budgetObj("b", ns, goodSpec()))
	g.src.spend["2026-12"] = []store.CurrencySpend{{Currency: "EUR", Cost: 10}}
	g.pass()
	if condStatus(g.status("b"), "PriceGap") != "False" {
		t.Errorf("control: no unrated rows, no gap: %+v", g.status("b"))
	}
	g.src.unrated["2026-12"] = 7
	g.pass()
	st := g.status("b")
	if condStatus(st, "PriceGap") != "True" || st["unratedRows"] != int64(7) {
		t.Errorf("a gap of 7 rows: %+v", st)
	}
}

func TestOtherCurrencyIsReportedAndNotAdded(t *testing.T) {
	g := newRig(t, dec1, budgetObj("b", ns, goodSpec()))
	g.src.spend["2026-12"] = []store.CurrencySpend{{Currency: "EUR", Cost: 10}, {Currency: "USD", Cost: 5000}}
	g.pass()
	st := g.status("b")
	if st["spent"] != "10.000000" || condStatus(st, "CurrencyMismatch") != "True" || st["otherCurrencies"] != int64(1) || len(g.not.calls) != 0 {
		t.Errorf("other currency: %+v", st)
	}
}

// PLANTED FAILURE: a feed that stopped. The budget says the figure may be incomplete; with a fresh feed it does not (control).
func TestStaleFeedIsShown(t *testing.T) {
	g := newRig(t, dec1, budgetObj("b", ns, goodSpec()))
	g.src.spend["2026-12"] = []store.CurrencySpend{{Currency: "EUR", Cost: 10}}
	fresh := store.FeedState{Feed: store.FeedExternal, Tenant: "acme", LastObservedAt: dec1.Add(-time.Minute), FirstSeenAt: dec1.Add(-48 * time.Hour)}
	g.src.feeds = []store.FeedState{fresh}
	g.pass()
	if condStatus(g.status("b"), "DataStale") != "False" {
		t.Errorf("control: a fresh feed: %+v", g.status("b"))
	}
	old := fresh
	old.LastObservedAt = dec1.Add(-6 * time.Hour)
	g.src.feeds = []store.FeedState{old}
	g.pass()
	if condStatus(g.status("b"), "DataStale") != "True" {
		t.Errorf("a feed silent for hours: %+v", g.status("b"))
	}
}

// A re-rate lowers the spend under a crossed threshold: the mark stays and is not repeated. A re-rate that raises it over a new one notices it.
func TestReRateNeverWithdrawsOrRepeatsAMark(t *testing.T) {
	g := newRig(t, dec1, budgetObj("b", ns, goodSpec()))
	g.src.spend["2026-12"] = []store.CurrencySpend{{Currency: "EUR", Cost: 85}}
	g.pass()
	g.src.spend["2026-12"] = []store.CurrencySpend{{Currency: "EUR", Cost: 40}}
	g.pass()
	if got := crossedThresholds(g.status("b")); !eq(got, []int64{80}) || len(g.not.calls) != 1 {
		t.Errorf("after a fall: %v calls %d", got, len(g.not.calls))
	}
	g.src.spend["2026-12"] = []store.CurrencySpend{{Currency: "EUR", Cost: 85}}
	g.pass()
	if len(g.not.calls) != 1 {
		t.Errorf("the same mark again: %d", len(g.not.calls))
	}
	g.src.spend["2026-12"] = []store.CurrencySpend{{Currency: "EUR", Cost: 120}}
	g.pass()
	if got := crossedThresholds(g.status("b")); !eq(got, []int64{80, 100}) || len(g.not.calls) != 2 {
		t.Errorf("a new mark: %v calls %d", got, len(g.not.calls))
	}
}

func TestMonthRolloverArchivesAndStartsClean(t *testing.T) {
	g := newRig(t, time.Date(2026, 12, 31, 23, 50, 0, 0, time.UTC), budgetObj("b", ns, goodSpec()))
	g.src.spend["2026-12"] = []store.CurrencySpend{{Currency: "EUR", Cost: 85}}
	g.pass()
	// The first instant of January. Late rows reached December before the last look; January has nothing yet.
	g.src.spend["2026-12"] = []store.CurrencySpend{{Currency: "EUR", Cost: 105}}
	g.now = time.Date(2027, 1, 1, 0, 5, 0, 0, time.UTC)
	g.pass()
	st := g.status("b")
	if st["period"] != "2027-01" || st["spent"] != "0.000000" || len(crossedThresholds(st)) != 0 {
		t.Errorf("a clean January: %+v", st)
	}
	h, _ := st["history"].([]any)
	if len(h) != 1 {
		t.Fatalf("history: %+v", st["history"])
	}
	e := h[0].(map[string]any)
	if e["period"] != "2026-12" || e["spent"] != "105.000000" {
		t.Errorf("archived December: %+v", e)
	}
	// December's last look also noticed the 100 mark it had not yet seen.
	if len(g.not.calls) != 2 || g.not.calls[1].Threshold != 100 || g.not.calls[1].Period != "2026-12" {
		t.Errorf("notices: %+v", g.not.calls)
	}
	// January reaching 80 is a new notice (new period).
	g.src.spend["2027-01"] = []store.CurrencySpend{{Currency: "EUR", Cost: 81}}
	g.pass()
	if len(g.not.calls) != 3 || g.not.calls[2].Period != "2027-01" || g.not.calls[2].Threshold != 80 {
		t.Errorf("January notice: %+v", g.not.calls)
	}
}

func TestHistoryKeepsTwelvePeriods(t *testing.T) {
	g := newRig(t, time.Date(2026, 1, 15, 0, 0, 0, 0, time.UTC), budgetObj("b", ns, goodSpec()))
	for m := 0; m < 15; m++ {
		g.now = time.Date(2026, time.Month(1+m), 15, 0, 0, 0, 0, time.UTC)
		g.pass()
	}
	h, _ := g.status("b")["history"].([]any)
	if len(h) != MaxHistory {
		t.Errorf("history has %d periods", len(h))
	}
}

func TestInvalidAndMisplacedBudgetsCountNothing(t *testing.T) {
	bad := goodSpec()
	bad["limit"] = "0"
	g := newRig(t, dec1, budgetObj("bad", ns, bad), budgetObj("elsewhere", "tenant-a", goodSpec()))
	g.src.spend["2026-12"] = []store.CurrencySpend{{Currency: "EUR", Cost: 999}}
	g.pass()
	o, _ := g.dyn.Resource(crd.Budgets).Namespace(ns).Get(context.Background(), "bad", metav1.GetOptions{})
	st, _, _ := unstructured.NestedMap(o.Object, "status")
	if condStatus(st, "Ready") != "False" || st["spent"] != nil || len(g.not.calls) != 0 {
		t.Errorf("invalid: %+v", st)
	}
	o, _ = g.dyn.Resource(crd.Budgets).Namespace("tenant-a").Get(context.Background(), "elsewhere", metav1.GetOptions{})
	st, _, _ = unstructured.NestedMap(o.Object, "status")
	if condStatus(st, "Ready") != "False" || st["spent"] != nil || len(g.not.calls) != 0 {
		t.Errorf("a budget in a tenant namespace: %+v", st)
	}
}

func TestEvaluationFailureIsShownAndTheOldFiguresStay(t *testing.T) {
	g := newRig(t, dec1, budgetObj("b", ns, goodSpec()))
	g.src.spend["2026-12"] = []store.CurrencySpend{{Currency: "EUR", Cost: 30}}
	g.pass()
	g.src.err = errors.New("clickhouse down")
	if err := g.r.Pass(context.Background()); err == nil {
		t.Fatal("expected the failure to be reported")
	}
	st := g.status("b")
	if condStatus(st, "Ready") != "False" || st["spent"] != "30.000000" {
		t.Errorf("failed pass: %+v", st)
	}
	if c := st["conditions"].([]any)[0].(map[string]any); strings.Contains(c["message"].(string), "clickhouse") {
		t.Errorf("the condition repeats the error text: %v", c["message"])
	}
}

func TestStatusIsNotRewrittenWhenNothingChanged(t *testing.T) {
	g := newRig(t, dec1, budgetObj("b", ns, goodSpec()))
	g.src.spend["2026-12"] = []store.CurrencySpend{{Currency: "EUR", Cost: 30}}
	patches := 0
	g.dyn.PrependReactor("patch", "budgets", func(k8stesting.Action) (bool, runtime.Object, error) { patches++; return false, nil, nil })
	g.pass()
	first := patches
	g.now = g.now.Add(5 * time.Minute)
	g.pass()
	g.pass()
	if patches != first {
		t.Errorf("rewrote an unchanged status: %d -> %d", first, patches)
	}
	g.now = g.now.Add(2 * time.Hour)
	g.pass()
	if patches != first+1 {
		t.Errorf("evaluatedAt is refreshed after an hour: %d", patches)
	}
}

// setSpec changes the Budget's spec the way an administrator's edit does (status untouched).
func (g *rig) setSpec(name string, f func(spec map[string]any)) {
	g.t.Helper()
	o, err := g.dyn.Resource(crd.Budgets).Namespace(ns).Get(context.Background(), name, metav1.GetOptions{})
	if err != nil {
		g.t.Fatal(err)
	}
	spec, _, _ := unstructured.NestedMap(o.Object, "spec")
	f(spec)
	if err := unstructured.SetNestedMap(o.Object, spec, "spec"); err != nil {
		g.t.Fatal(err)
	}
	if _, err := g.dyn.Resource(crd.Budgets).Namespace(ns).Update(context.Background(), o, metav1.UpdateOptions{}); err != nil {
		g.t.Fatal(err)
	}
}

func (g *rig) spend(v float64) {
	g.src.spend["2026-12"] = []store.CurrencySpend{{Currency: "EUR", Cost: v}}
}

func noticed(g *rig) []int64 {
	var out []int64
	for _, c := range g.not.calls {
		out = append(out, c.Threshold)
	}
	return out
}

// A raised limit arms the thresholds that are out of reach again: limit 100, 80 and 100 percent reached, the limit goes to 1000, and the 80
// percent of the new limit (800) is noticed when it is reached. Every notice has a number of its own.
func TestRaisedLimitArmsThresholdsAgain(t *testing.T) {
	g := newRig(t, dec1, budgetObj("b", ns, goodSpec()))
	g.spend(120)
	g.pass()
	if !eq(noticed(g), []int64{80, 100}) {
		t.Fatalf("first: %v", noticed(g))
	}
	g.setSpec("b", func(s map[string]any) { s["limit"] = "1000" })
	g.pass()
	if got := crossedThresholds(g.status("b")); len(got) != 0 {
		t.Errorf("neither threshold is reached at the new limit, so neither stays recorded: %v", got)
	}
	if len(g.not.calls) != 2 {
		t.Errorf("raising the limit alone notices nothing: %v", noticed(g))
	}
	g.spend(800)
	g.pass()
	if !eq(noticed(g), []int64{80, 100, 80}) {
		t.Fatalf("the 80 percent of the new limit is noticed: %v", noticed(g))
	}
	g.pass()
	if len(g.not.calls) != 3 {
		t.Errorf("and only once: %v", noticed(g))
	}
	if g.not.calls[2].Seq == g.not.calls[0].Seq || g.not.calls[2].Seq <= g.not.calls[1].Seq {
		t.Errorf("the second notice of 80 must have a number of its own, or an idempotent write swallows it: %+v", g.not.calls)
	}
	if EventName("b", "uid-b", "2026-12", 80, g.not.calls[0].Seq) == EventName("b", "uid-b", "2026-12", 80, g.not.calls[2].Seq) {
		t.Error("the two notices of 80 would be one Event")
	}
}

// A threshold still reached at the new limit stays and is not noticed twice.
func TestThresholdStillReachedAtTheNewLimitStays(t *testing.T) {
	g := newRig(t, dec1, budgetObj("b", ns, goodSpec()))
	g.spend(120)
	g.pass()
	g.setSpec("b", func(s map[string]any) { s["limit"] = "140" }) // 80 percent of 140 is 112: still reached; 100 percent is 140: not
	g.pass()
	if got := crossedThresholds(g.status("b")); !eq(got, []int64{80}) {
		t.Errorf("80 stays, 100 drops out: %v", got)
	}
	g.pass()
	if len(g.not.calls) != 2 {
		t.Errorf("nothing is noticed again: %v", noticed(g))
	}
	g.spend(140)
	g.pass()
	if !eq(noticed(g), []int64{80, 100, 100}) {
		t.Errorf("100 is noticed when it is reached at the new limit: %v", noticed(g))
	}
}

// A lowered limit puts more thresholds in reach: the new ones are noticed, the old ones are not repeated.
func TestLoweredLimitNoticesTheNewlyReached(t *testing.T) {
	g := newRig(t, dec1, budgetObj("b", ns, goodSpec()))
	g.spend(85)
	g.pass()
	g.setSpec("b", func(s map[string]any) { s["limit"] = "50" })
	g.pass()
	if !eq(noticed(g), []int64{80, 100}) {
		t.Errorf("80 stays (not repeated), 100 is reached at the lower limit and noticed: %v", noticed(g))
	}
	if got := crossedThresholds(g.status("b")); !eq(got, []int64{80, 100}) {
		t.Errorf("both recorded: %v", got)
	}
	g.pass()
	n := len(g.not.calls)
	g.pass()
	if len(g.not.calls) != n {
		t.Error("repeated")
	}
}

// Raised and back: 100 -> 1000 -> 100. At the old limit the thresholds are reached again and are noticed again, with new numbers.
func TestRaisedAndBackNoticesAgain(t *testing.T) {
	g := newRig(t, dec1, budgetObj("b", ns, goodSpec()))
	g.spend(90)
	g.pass() // 80 noticed (1)
	g.setSpec("b", func(s map[string]any) { s["limit"] = "1000" })
	g.pass() // 80 dropped
	g.setSpec("b", func(s map[string]any) { s["limit"] = "100" })
	g.pass() // 80 reached again at 100
	if !eq(noticed(g), []int64{80, 80}) {
		t.Fatalf("notices: %v", noticed(g))
	}
	if g.not.calls[0].Seq == g.not.calls[1].Seq {
		t.Errorf("the same number twice: %+v", g.not.calls)
	}
	g.pass()
	if len(g.not.calls) != 2 {
		t.Errorf("repeated: %v", noticed(g))
	}
}

// A threshold taken out of the spec drops out of the record; put back, it is noticed when reached.
func TestThresholdRemovedAndAddedAgain(t *testing.T) {
	g := newRig(t, dec1, budgetObj("b", ns, goodSpec()))
	g.spend(120)
	g.pass()
	g.setSpec("b", func(s map[string]any) { s["thresholds"] = []any{int64(100)} })
	g.pass()
	if got := crossedThresholds(g.status("b")); !eq(got, []int64{100}) {
		t.Errorf("80 dropped out: %v", got)
	}
	g.setSpec("b", func(s map[string]any) { s["thresholds"] = []any{int64(80), int64(100)} })
	g.pass()
	if !eq(noticed(g), []int64{80, 100, 80}) {
		t.Errorf("80 put back and reached: noticed again: %v", noticed(g))
	}
}

// Re-rating down and up with an unchanged limit moves no mark: a lower spend withdraws none, and the same spend again repeats none.
func TestReRatingDownAndUpAtTheSameLimitMovesNoMark(t *testing.T) {
	g := newRig(t, dec1, budgetObj("b", ns, goodSpec()))
	g.spend(120)
	g.pass()
	g.spend(30)
	g.pass()
	if got := crossedThresholds(g.status("b")); !eq(got, []int64{80, 100}) {
		t.Errorf("a re-rating that lowers the spend withdrew a mark: %v", got)
	}
	g.spend(125)
	g.pass()
	if len(g.not.calls) != 2 {
		t.Errorf("repeated: %v", noticed(g))
	}
}

// At the turn of the month a notice for the month that ended cannot be sent: Ready says NoticeFailed (not that the spend could not be read),
// the new month is evaluated all the same, the old notice is kept and tried again, and it is archived once it has gone out.
func TestNoticeThatKeepsFailingOverTheTurnOfTheMonth(t *testing.T) {
	g := newRig(t, dec1, budgetObj("b", ns, goodSpec()))
	g.spend(50)
	g.pass()
	// the last day of December ends with 85 spent, unnoticed; then the month turns and the notifier is down
	g.spend(85)
	g.now = time.Date(2027, 1, 1, 0, 10, 0, 0, time.UTC)
	g.src.spend["2027-01"] = []store.CurrencySpend{{Currency: "EUR", Cost: 20}}
	g.not.fail = true
	g.pass()
	st := g.status("b")
	if st["period"] != "2027-01" || st["spent"] != "20.000000" {
		t.Errorf("the new month is evaluated although a notice fails: %+v", st)
	}
	if condStatus(st, "Ready") != "False" {
		t.Fatalf("not ready: %+v", st)
	}
	for _, c := range st["conditions"].([]any) {
		m := c.(map[string]any)
		if m["type"] == "Ready" && m["reason"] != "NoticeFailed" {
			t.Errorf("wrong reason: %v", m["reason"])
		}
	}
	if _, ok := st["previous"].(map[string]any); !ok {
		t.Fatalf("the unsent notice must be kept: %+v", st)
	}
	if h, _ := st["history"].([]any); len(h) != 0 {
		t.Errorf("archived before it was sent: %+v", h)
	}
	g.pass() // still failing, still kept, still the new month
	if _, ok := g.status("b")["previous"].(map[string]any); !ok {
		t.Error("lost while it keeps failing")
	}
	// the notifier comes back
	g.not.fail = false
	g.pass()
	st = g.status("b")
	if condStatus(st, "Ready") != "True" {
		t.Errorf("ready again: %+v", st)
	}
	if _, ok := st["previous"]; ok && st["previous"] != nil {
		t.Errorf("previous must be cleared: %+v", st["previous"])
	}
	h, _ := st["history"].([]any)
	if len(h) != 1 || h[0].(map[string]any)["period"] != "2026-12" {
		t.Fatalf("archived: %+v", h)
	}
	var dec []Notice
	for _, c := range g.not.calls {
		if c.Period == "2026-12" {
			dec = append(dec, c)
		}
	}
	if len(dec) != 1 || dec[0].Threshold != 80 {
		t.Errorf("the December notice went out once: %+v", g.not.calls)
	}
}
