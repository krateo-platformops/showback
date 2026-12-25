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
	// Seq numbers the notices of a period (1, 2, ...). It is part of a notice's identity, so a threshold noticed again after it was armed
	// again (the limit was raised, or the threshold removed and added back) is a new notice and not a repeat of the first. A crash between a
	// notice and the status write repeats it with the same Seq.
	Seq int64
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
	// Pruner removes the Alerts of thresholds a Budget no longer has. nil: nothing is removed.
	Pruner Pruner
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

// crossing is one threshold reached in a period, with the limit it was reached at: a threshold stays recorded only while it is still reached
// at the limit now in force, so raising the limit arms it again.
type crossing struct {
	Threshold int64
	At        string
	Limit     string // the limit it was reached at (exact), "" for a mark written before limits were recorded
}

// previous is a period that has ended but whose notices have not all been sent: it is kept, and tried again every pass, beside the new period.
type previous struct {
	Period  string
	Seq     int64
	Crossed []crossing
}

type periodResult struct {
	spent    *big.Rat
	unrated  int64
	others   int
	crossed  []crossing // all crossed, old and new, ascending by threshold
	newly    []int64
	seq      int64 // the notice sequence after this pass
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
	if r.cfg.Pruner != nil { // a failed prune never stops the budget's own evaluation: it is tried again on the next pass
		if err := r.cfg.Pruner.Prune(ctx, obj.GetNamespace(), string(obj.GetUID()), parsed.Thresholds); err != nil {
			r.log.Warn("budget alerts not pruned", slog.String("budget", obj.GetName()), slog.Any("err", err))
		}
	}
	q := store.BudgetScopeQuery{Kind: parsed.Scope.Kind, Name: parsed.Scope.Name, TagKey: parsed.Scope.TagKey, TagValue: parsed.Scope.TagValue}
	cur := crd.MonthOf(now)
	st, _, _ := unstructured.NestedMap(obj.Object, "status")

	oldKey, _ := st["period"].(string)
	history := readHistory(st)
	fields := map[string]any{}
	prev := readPrevious(st)

	// A new month: the month that ended is kept as `previous` until every notice for it has been sent, then archived. A notice that cannot
	// be sent holds back nothing else: the new month is evaluated all the same.
	var prior []crossing
	seq := int64(0)
	if oldKey != "" && oldKey != cur.Key() {
		if prev != nil { // a notice that has failed for a whole month: the older period is archived as it stands, never dropped
			history = appendHistory(history, map[string]any{"period": prev.Period, "spent": "", "crossed": thresholdsOf(prev.Crossed)})
		}
		prev = &previous{Period: oldKey, Seq: readSeq(st), Crossed: readCrossed(st)}
	} else {
		prior = readCrossed(st)
		seq = readSeq(st)
	}
	prevFailed := false
	if prev != nil {
		pStart, perr := time.Parse("2006-01", prev.Period)
		if perr != nil {
			prev = nil
		} else {
			op := crd.BudgetPeriod{Start: pStart.UTC(), End: pStart.UTC().AddDate(0, 1, 0)}
			pres, err := r.period(ctx, obj, q, parsed, op, prev.Crossed, prev.Seq, now)
			if err != nil {
				return r.fail(ctx, obj, err, now)
			}
			if pres.notified {
				history = appendHistory(history, map[string]any{"period": prev.Period, "spent": ratString(pres.spent), "crossed": thresholdsOf(pres.crossed)})
				prev = nil
			} else {
				prev.Crossed, prev.Seq, prevFailed = pres.crossed, pres.seq, true
			}
		}
	}

	res, err := r.period(ctx, obj, q, parsed, cur, prior, seq, now)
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
	fields["noticeSeq"] = res.seq
	if prev != nil {
		fields["previous"] = previousMap(prev)
	} else {
		fields["previous"] = nil
	}

	stale, serr := r.stale(ctx, q, now)
	if serr != nil {
		return r.fail(ctx, obj, serr, now)
	}
	ready := res.notified && !prevFailed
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
func (r *Runner) period(ctx context.Context, obj *unstructured.Unstructured, q store.BudgetScopeQuery, p crd.ParsedBudget, per crd.BudgetPeriod, prior []crossing, seq int64, now time.Time) (periodResult, error) {
	res := periodResult{spent: new(big.Rat), seq: seq, notified: true}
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
	// What was recorded still holds only if the threshold is still in the spec and still reached at the limit now in force. A mark made at
	// another limit is checked again: kept (and now at this limit) when the spend still reaches it, dropped when it does not, so a threshold
	// that the new limit has put out of reach is noticed again when it is reached. At an unchanged limit nothing is checked: a re-rating that
	// lowers the spend withdraws no mark.
	limitNow := p.Limit.RatString()
	inSpec := map[int64]bool{}
	for _, t := range p.Thresholds {
		inSpec[t] = true
	}
	have := map[int64]bool{}
	for _, c := range prior {
		if !inSpec[c.Threshold] {
			continue
		}
		if c.Limit != "" && c.Limit != limitNow && !reaches(res.spent, p.Limit, c.Threshold) {
			continue
		}
		c.Limit = limitNow
		have[c.Threshold] = true
		res.crossed = append(res.crossed, c)
	}
	for _, t := range p.Thresholds {
		if have[t] {
			continue
		}
		if !reaches(res.spent, p.Limit, t) {
			continue
		}
		res.newly = append(res.newly, t)
		if r.notifier != nil {
			if err := r.notifier.Notify(ctx, Notice{Namespace: obj.GetNamespace(), Name: obj.GetName(), UID: string(obj.GetUID()), Period: per.Key(), Threshold: t, Seq: res.seq + 1}); err != nil {
				r.log.Warn("budget notice not sent", slog.String("budget", obj.GetNamespace()+"/"+obj.GetName()), slog.Int64("threshold", t), slog.Any("err", err))
				res.notified = false
				break
			}
		}
		res.seq++
		res.crossed = append(res.crossed, crossing{Threshold: t, At: now.Format(time.RFC3339), Limit: limitNow})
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
		lim, _ := m["limit"].(string)
		out = append(out, crossing{Threshold: t, At: at, Limit: lim})
	}
	return out
}

// reaches reports spent * 100 >= limit * threshold, exactly.
func reaches(spent, limit *big.Rat, threshold int64) bool {
	lhs := new(big.Rat).Mul(spent, big.NewRat(100, 1))
	rhs := new(big.Rat).Mul(limit, big.NewRat(threshold, 1))
	return lhs.Cmp(rhs) >= 0
}

func asInt(v any) (int64, bool) {
	switch x := v.(type) {
	case int64:
		return x, true
	case float64:
		return int64(x), true
	case int:
		return int64(x), true
	}
	return 0, false
}

func readSeq(st map[string]any) int64 { n, _ := asInt(st["noticeSeq"]); return n }

func readPrevious(st map[string]any) *previous {
	m, ok := st["previous"].(map[string]any)
	if !ok {
		return nil
	}
	per, _ := m["period"].(string)
	if per == "" {
		return nil
	}
	n, _ := asInt(m["noticeSeq"])
	return &previous{Period: per, Seq: n, Crossed: readCrossed(m)}
}

func previousMap(p *previous) map[string]any {
	return map[string]any{"period": p.Period, "noticeSeq": p.Seq, "crossed": crossedMaps(p.Crossed)}
}

func appendHistory(h []any, e map[string]any) []any {
	h = append(h, e)
	if len(h) > MaxHistory {
		h = h[len(h)-MaxHistory:]
	}
	return h
}

func readHistory(st map[string]any) []any {
	list, _ := st["history"].([]any)
	return append([]any(nil), list...)
}

func crossedMaps(c []crossing) []any {
	out := make([]any, 0, len(c))
	for _, x := range c {
		m := map[string]any{"threshold": x.Threshold, "at": x.At}
		if x.Limit != "" {
			m["limit"] = x.Limit
		}
		out = append(out, m)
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
