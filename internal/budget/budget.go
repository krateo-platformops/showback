// Package budget evaluates the Budget resources: an advisory limit on the cost showback rates in a period (a calendar month, UTC), with
// percent thresholds. A budget blocks nothing. Every pass reads the daily rollups, writes the spend, the thresholds crossed and the
// conditions into the Budget's status, and hands each newly crossed threshold to a Notifier before it records it, so a crash between
// the two repeats the notice's own idempotent write and never loses it.
//
// The spend is recomputed from the rollups every pass, so it can fall or rise when days are re-rated. A threshold that was crossed stays
// crossed for the period and is never noticed twice; a threshold first reached later is noticed once, then. Cost without a price is not
// in the rollups: it is counted and shown as the PriceGap condition, never read as "under budget".
//
// Only budgets in the platform namespace are evaluated. A Budget anywhere else is marked not honoured and counts nothing.
package budget

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"math/big"
	"reflect"
	"sync"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/dynamic"

	"github.com/krateo-platformops/showback/internal/checker"
	"github.com/krateo-platformops/showback/internal/crd"
	"github.com/krateo-platformops/showback/internal/store"
)

// Condition types. Ready is true when the spec is valid and the last evaluation succeeded. The others are true when the problem exists.
const (
	CondReady            = "Ready"
	CondPriceGap         = "PriceGap"
	CondDataStale        = "DataStale"
	CondCurrencyMismatch = "CurrencyMismatch"
)

// MaxHistory is how many finished periods a status keeps.
const MaxHistory = 12

// refreshEvery is how often an unchanged status gets a fresh evaluatedAt.
const refreshEvery = time.Hour

// Source is what the evaluation reads from the store.
type Source interface {
	BudgetSpend(ctx context.Context, q store.BudgetScopeQuery, from, to time.Time) ([]store.CurrencySpend, error)
	BudgetUnrated(ctx context.Context, q store.BudgetScopeQuery, from, to time.Time) (int64, error)
	FeedStatesOf(ctx context.Context, tenant string) ([]store.FeedState, error)
}

// Notice is one crossed threshold, for a Notifier.
type Notice struct {
	Namespace, Name, UID string
	Period               string
	Threshold            int64
}

// Notifier tells the world about a crossed threshold. It must be idempotent for one (budget, period, threshold): it is called again when
// the status write that records the crossing failed. A returned error stops the pass for this budget; the threshold is tried again.
type Notifier interface {
	Notify(ctx context.Context, n Notice) error
}

// Config configures the runner.
type Config struct {
	// Namespace is the platform namespace: the only one whose budgets are evaluated.
	Namespace string
	// Interval is the time between passes (default 5m: the rollups refresh every 5 minutes).
	Interval time.Duration
	// Fresh holds the feed freshness limits (the checker's).
	Fresh checker.Config
	Log   *slog.Logger
	Now   func() time.Time
}

// Runner evaluates budgets.
type Runner struct {
	dyn      dynamic.Interface
	src      Source
	notifier Notifier
	cfg      Config
	log      *slog.Logger
	now      func() time.Time

	mu sync.Mutex
}

// New builds a Runner. notifier may be nil (the status alone then records the crossings).
func New(dyn dynamic.Interface, src Source, notifier Notifier, cfg Config) *Runner {
	if cfg.Interval <= 0 {
		cfg.Interval = 5 * time.Minute
	}
	if cfg.Log == nil {
		cfg.Log = slog.Default()
	}
	cfg.Fresh = cfg.Fresh.WithDefaults()
	now := cfg.Now
	if now == nil {
		now = func() time.Time { return time.Now().UTC() }
	}
	return &Runner{dyn: dyn, src: src, notifier: notifier, cfg: cfg, log: cfg.Log, now: now}
}

// Run evaluates every Interval until ctx is done.
func (r *Runner) Run(ctx context.Context) {
	for {
		if err := r.Pass(ctx); err != nil {
			r.log.Warn("budget pass failed", slog.Any("err", err))
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(r.cfg.Interval):
		}
	}
}

// Pass evaluates every Budget once. One budget's failure never stops the others.
func (r *Runner) Pass(ctx context.Context) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	list, err := r.dyn.Resource(crd.Budgets).List(ctx, metav1.ListOptions{})
	if err != nil {
		return fmt.Errorf("listing budgets: %w", err)
	}
	var first error
	for i := range list.Items {
		if err := r.evaluate(ctx, &list.Items[i]); err != nil {
			r.log.Warn("budget not evaluated", slog.String("budget", list.Items[i].GetNamespace()+"/"+list.Items[i].GetName()), slog.Any("err", err))
			if first == nil {
				first = err
			}
		}
	}
	return first
}

type crossing struct {
	Threshold int64
	At        string
}

type periodResult struct {
	spent    *big.Rat
	unrated  int64
	others   int
	crossed  []crossing // all crossed, old and new, ascending by threshold
	newly    []int64
	notified bool
}

func (r *Runner) evaluate(ctx context.Context, obj *unstructured.Unstructured) error {
	now := r.now().UTC()
	if obj.GetNamespace() != r.cfg.Namespace {
		return r.writeStatus(ctx, obj, map[string]any{"conditions": []any{cond(obj, CondReady, false, "NotHonoured", "A budget is only evaluated in the platform namespace; this one counts nothing.", now)}}, now)
	}
	var spec crd.Budget
	if err := crd.Decode(obj, &spec); err != nil {
		return r.writeStatus(ctx, obj, map[string]any{"conditions": []any{cond(obj, CondReady, false, "Invalid", "The spec could not be read.", now)}}, now)
	}
	parsed, err := spec.Parse()
	if err != nil {
		return r.writeStatus(ctx, obj, map[string]any{"conditions": []any{cond(obj, CondReady, false, "Invalid", err.Error(), now)}}, now)
	}
	q := store.BudgetScopeQuery{Kind: parsed.Scope.Kind, Name: parsed.Scope.Name, TagKey: parsed.Scope.TagKey, TagValue: parsed.Scope.TagValue}
	cur := crd.MonthOf(now)
	st, _, _ := unstructured.NestedMap(obj.Object, "status")

	oldKey, _ := st["period"].(string)
	history := readHistory(st)
	fields := map[string]any{}

	// A new month: evaluate the month that ended one last time, archive it, start the new one with no marks.
	var prior []crossing
	if oldKey != "" && oldKey != cur.Key() {
		oldStart, perr := time.Parse("2006-01", oldKey)
		if perr == nil {
			op := crd.BudgetPeriod{Start: oldStart.UTC(), End: oldStart.UTC().AddDate(0, 1, 0)}
			res, err := r.period(ctx, obj, q, parsed, op, readCrossed(st), now)
			if err != nil {
				return r.fail(ctx, obj, err, now)
			}
			if !res.notified && len(res.newly) > 0 {
				return r.fail(ctx, obj, fmt.Errorf("a notice could not be sent"), now)
			}
			history = append(history, map[string]any{"period": oldKey, "spent": ratString(res.spent), "crossed": thresholdsOf(res.crossed)})
			if len(history) > MaxHistory {
				history = history[len(history)-MaxHistory:]
			}
		}
	} else {
		prior = readCrossed(st)
	}

	res, err := r.period(ctx, obj, q, parsed, cur, prior, now)
	if err != nil {
		return r.fail(ctx, obj, err, now)
	}
	// A notice that could not be sent is not recorded (only what was sent is), and Ready says so; the rest is tried again.
	fields["period"] = cur.Key()
	fields["periodStart"] = cur.Start.Format(time.RFC3339)
	fields["periodEnd"] = cur.End.Format(time.RFC3339)
	fields["spent"] = ratString(res.spent)
	fields["percentUsed"] = floorPercent(res.spent, parsed.Limit)
	fields["unratedRows"] = res.unrated
	fields["otherCurrencies"] = res.others
	fields["crossed"] = crossedMaps(res.crossed)
	fields["history"] = history

	stale, serr := r.stale(ctx, q, now)
	if serr != nil {
		return r.fail(ctx, obj, serr, now)
	}
	ready := res.notified || len(res.newly) == 0
	rr, rm := "Evaluated", "The budget was evaluated."
	if !ready {
		rr, rm = "NoticeFailed", "A crossed threshold could not be noticed; it is tried again."
	}
	fields["conditions"] = []any{
		cond(obj, CondReady, ready, rr, rm, now),
		cond(obj, CondPriceGap, res.unrated > 0, boolReason(res.unrated > 0, "UnratedUsage", "AllRated"),
			boolReason(res.unrated > 0, "Some usage in this scope has no price, so it is not counted: the spend shown is a lower bound.", "Every usage row in this scope is rated."), now),
		cond(obj, CondDataStale, stale, boolReason(stale, "StaleFeed", "Fresh"),
			boolReason(stale, "A feed of this scope has not reported recently, so the spend may be incomplete.", "The feeds of this scope are fresh."), now),
		cond(obj, CondCurrencyMismatch, res.others > 0, boolReason(res.others > 0, "OtherCurrency", "SingleCurrency"),
			boolReason(res.others > 0, "Cost in another currency than the budget's exists in this scope and is not counted.", "No cost in another currency."), now),
	}
	return r.writeStatus(ctx, obj, fields, now)
}

func (r *Runner) fail(ctx context.Context, obj *unstructured.Unstructured, cause error, now time.Time) error {
	if err := r.writeStatus(ctx, obj, map[string]any{"conditions": []any{cond(obj, CondReady, false, "EvaluationFailed", "The spend could not be read; it is tried again.", now)}}, now); err != nil {
		return err
	}
	return cause
}

// period computes the spend of one period and the thresholds it has crossed, notifying each newly crossed one before it is recorded.
func (r *Runner) period(ctx context.Context, obj *unstructured.Unstructured, q store.BudgetScopeQuery, p crd.ParsedBudget, per crd.BudgetPeriod, prior []crossing, now time.Time) (periodResult, error) {
	res := periodResult{spent: new(big.Rat), crossed: append([]crossing(nil), prior...), notified: true}
	rows, err := r.src.BudgetSpend(ctx, q, per.Start, per.End)
	if err != nil {
		return res, fmt.Errorf("spend: %w", err)
	}
	for _, c := range rows {
		if c.Currency == p.Currency {
			v := new(big.Rat)
			if _, ok := v.SetString(fmt.Sprintf("%.9f", c.Cost)); !ok {
				return res, fmt.Errorf("spend: a cost is not a number")
			}
			res.spent.Add(res.spent, v)
		} else if c.Cost != 0 {
			res.others++
		}
	}
	if res.unrated, err = r.src.BudgetUnrated(ctx, q, per.Start, per.End); err != nil {
		return res, fmt.Errorf("unrated: %w", err)
	}
	have := map[int64]bool{}
	for _, c := range prior {
		have[c.Threshold] = true
	}
	for _, t := range p.Thresholds {
		if have[t] {
			continue
		}
		// spent * 100 >= limit * t
		lhs := new(big.Rat).Mul(res.spent, big.NewRat(100, 1))
		rhs := new(big.Rat).Mul(p.Limit, big.NewRat(t, 1))
		if lhs.Cmp(rhs) < 0 {
			continue
		}
		res.newly = append(res.newly, t)
		if r.notifier != nil {
			if err := r.notifier.Notify(ctx, Notice{Namespace: obj.GetNamespace(), Name: obj.GetName(), UID: string(obj.GetUID()), Period: per.Key(), Threshold: t}); err != nil {
				r.log.Warn("budget notice not sent", slog.String("budget", obj.GetNamespace()+"/"+obj.GetName()), slog.Int64("threshold", t), slog.Any("err", err))
				res.notified = false
				break
			}
		}
		res.crossed = append(res.crossed, crossing{Threshold: t, At: now.Format(time.RFC3339)})
		r.log.Info("showback.budget.crossed", slog.String("budget", obj.GetNamespace()+"/"+obj.GetName()), slog.String("period", per.Key()), slog.Int64("threshold", t))
	}
	sortCrossed(res.crossed)
	return res, nil
}

// stale reports whether a feed of the scope is overdue: a tenant scope looks at its own feeds, any other at every feed. A retired feed
// (its tenant left) is never stale.
func (r *Runner) stale(ctx context.Context, q store.BudgetScopeQuery, now time.Time) (bool, error) {
	tenant := ""
	if q.Kind == crd.ScopeTenant {
		tenant = q.Name
	}
	states, err := r.src.FeedStatesOf(ctx, tenant)
	if err != nil {
		return false, fmt.Errorf("feeds: %w", err)
	}
	for _, f := range states {
		if v := checker.Evaluate(f, now, r.cfg.Fresh); v.Stale {
			return true, nil
		}
	}
	return false, nil
}

// ---- status ----

func cond(obj *unstructured.Unstructured, typ string, status bool, reason, msg string, now time.Time) map[string]any {
	s := "False"
	if status {
		s = "True"
	}
	last := now.Format(time.RFC3339)
	existing, _, _ := unstructured.NestedSlice(obj.Object, "status", "conditions")
	for _, c := range existing {
		if cm, ok := c.(map[string]any); ok && cm["type"] == typ && cm["status"] == s {
			if t, ok := cm["lastTransitionTime"].(string); ok && t != "" {
				last = t
			}
		}
	}
	return map[string]any{"type": typ, "status": s, "reason": reason, "message": msg, "observedGeneration": obj.GetGeneration(), "lastTransitionTime": last}
}

func boolReason(b bool, yes, no string) string {
	if b {
		return yes
	}
	return no
}

// writeStatus merge-patches fields into the status subresource when they differ from what it holds; evaluatedAt is refreshed with every
// real change and otherwise at most once an hour, so an unchanged budget does not make a write (and a watch event) every pass.
func (r *Runner) writeStatus(ctx context.Context, obj *unstructured.Unstructured, fields map[string]any, now time.Time) error {
	cur, _, _ := unstructured.NestedMap(obj.Object, "status")
	changed := false
	for k, v := range fields {
		if !reflect.DeepEqual(norm(cur[k]), norm(v)) {
			changed = true
		}
	}
	if !changed {
		at, _ := cur["evaluatedAt"].(string)
		t, err := time.Parse(time.RFC3339, at)
		if err == nil && now.Sub(t) < refreshEvery {
			return nil
		}
	}
	fields["evaluatedAt"] = now.Format(time.RFC3339)
	patch, err := json.Marshal(map[string]any{"status": fields})
	if err != nil {
		return err
	}
	_, err = r.dyn.Resource(crd.Budgets).Namespace(obj.GetNamespace()).Patch(ctx, obj.GetName(), types.MergePatchType, patch, metav1.PatchOptions{}, "status")
	if apierrors.IsNotFound(err) {
		return nil
	}
	return err
}

func norm(v any) any {
	b, err := json.Marshal(v)
	if err != nil {
		return v
	}
	var out any
	_ = json.Unmarshal(b, &out)
	return out
}

func readCrossed(st map[string]any) []crossing {
	var out []crossing
	list, _ := st["crossed"].([]any)
	for _, e := range list {
		m, _ := e.(map[string]any)
		var t int64
		switch v := m["threshold"].(type) {
		case int64:
			t = v
		case float64:
			t = int64(v)
		default:
			continue
		}
		at, _ := m["at"].(string)
		out = append(out, crossing{Threshold: t, At: at})
	}
	return out
}

func readHistory(st map[string]any) []any {
	list, _ := st["history"].([]any)
	return append([]any(nil), list...)
}

func crossedMaps(c []crossing) []any {
	out := make([]any, 0, len(c))
	for _, x := range c {
		out = append(out, map[string]any{"threshold": x.Threshold, "at": x.At})
	}
	return out
}

func thresholdsOf(c []crossing) []any {
	out := make([]any, 0, len(c))
	for _, x := range c {
		out = append(out, x.Threshold)
	}
	return out
}

func sortCrossed(c []crossing) {
	for i := 1; i < len(c); i++ {
		for j := i; j > 0 && c[j].Threshold < c[j-1].Threshold; j-- {
			c[j], c[j-1] = c[j-1], c[j]
		}
	}
}

// ratString is the amount with six decimals, the precision the spend is kept at.
func ratString(r *big.Rat) string { return r.FloatString(6) }

// floorPercent is the whole percent of the limit spent, as a string (it can exceed 100, and is exact).
func floorPercent(spent, limit *big.Rat) string {
	q := new(big.Rat).Quo(new(big.Rat).Mul(spent, big.NewRat(100, 1)), limit)
	return new(big.Int).Div(q.Num(), q.Denom()).String()
}
