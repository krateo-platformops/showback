package handlers

import (
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"sort"
	"time"

	"github.com/krateo-platformops/showback/internal/store"
)

// GET /v1/coverage?tenant=&from=&to=: how much of a period the compute feed actually measured. The compute feed samples fixed windows (the
// price window); a window that was never measured leaves no row and no zero, so the costs of that time are simply missing. This read counts
// them, so a page can say "usage was not measured for N minutes of this period; the costs shown are that much too low". It names COMPUTE
// usage only: the external ledger is event based and the llm feed is per call, neither has windows to miss. Nothing is estimated or filled
// in and no cost changes.
//
// Per tenant: measured = the distinct window starts of compute.cpu in the period (a window made of two pieces after a rollout is one, a
// re-posted row is not counted twice); expected = the window slots from start to end, where
//
//	start = the latest of from, the first window the tenant ever had (feed_state.first_seen_at, rounded down to a window), and the oldest
//	        day the raw retention still keeps (before it nothing can be said: unknownBefore),
//	end   = the earliest of to, now minus coverageGrace (a window that is merely late is not missing), and, for a retired tenant, the end
//	        of its last window.
//
// A window's length is read from its rows, never assumed: a tenant whose window length changed is counted per length, in seconds, so a
// change is not a gap. missingSeconds = expected - measured. A measured count above the expected one cannot happen if the rows and the
// feed state agree: it is a 500, never clipped to zero (a read that hides its own inconsistency would hide a gap too).
//
// useNotMeasuredSeconds counts something else: windows that WERE measured, where use is billed and not every program had a figure (a
// compute.cpu record of the window tagged basis "some" or "none"). Those programs are counted on what they reserve, so the costs of that time
// can be lower than by use. A writer that tags no such basis gives 0.
//
// Guarded like /v1/feeds: a read that names a tenant needs no token (the tenant RESTAction guard pins it), a read across tenants needs the
// signed-in admin's token and covers at most maxCoverageAllRange (the cost of the all-tenants read grows with the range).

const (
	// coverageGrace is how far before now the period ends: the 90 s grace of the reader and the 10 minutes it may still retry a window.
	coverageGrace = 15 * time.Minute
	// defaultCoverageWindow is the window length reported when a tenant has no row at all in the period (the compute feed's price window).
	defaultCoverageWindow = 300
	// maxCoverageAllRange bounds a read across tenants (measured: a month of 200 tenants is about 0.2 s, 400 days is seconds and gigabytes).
	maxCoverageAllRange = 31 * 24 * time.Hour
)

// coverageIn is what the arithmetic needs for one tenant.
type coverageIn struct {
	From, To  time.Time // the period asked for (From already no earlier than the oldest day kept)
	Now       time.Time
	FirstSeen time.Time // feed_state.first_seen_at of (compute, tenant): the time of the FIRST HEARTBEAT, which may come after the first window; the zero time when there is no feed state
	Retired   bool
	Counts    []store.CoverageCount // the tenant's distinct windows per length, with the first start and last end of each
}

// tenantCoverage is the answer for one tenant. Inconsistent is set (and the figures are zero) when the tenant's rows cannot be reconciled with
// its feed state: it is reported, never clipped, and never takes the other tenants' answers away.
type tenantCoverage struct {
	Tenant         string `json:"tenant"`
	WindowSeconds  int64  `json:"windowSeconds"`
	Expected       int64  `json:"expected"`
	Measured       int64  `json:"measured"`
	MissingSeconds int64  `json:"missingSeconds"`
	// UseNotMeasuredSeconds: measured time in which the use of some programs was not measured (see above).
	UseNotMeasuredSeconds int64           `json:"useNotMeasuredSeconds"`
	Lengths               []coverageCount `json:"lengths,omitempty"`
	Inconsistent          bool            `json:"inconsistent,omitempty"`
}

type coverageCount struct {
	WindowSeconds int64 `json:"windowSeconds"`
	Windows       int64 `json:"windows"`
}

// slots is how many multiples of step (seconds) start in [s, e): the window slots of a grid aligned to the epoch.
func slots(s, e, step int64) int64 {
	if e <= s || step <= 0 {
		return 0
	}
	ceil := func(x int64) int64 {
		q := x / step
		if x%step > 0 {
			q++
		}
		return q
	}
	return ceil(e) - ceil(s)
}

// coverageOf is the arithmetic. It returns an error when more was measured than was expected.
//
// The slots are counted on the grid of the SMALLEST window length present (a longer window is a whole number of them; counted on the longer
// length, a window that starts off that grid would make the expected seconds smaller than the measured ones). The tenant's start is the
// earlier of its first heartbeat (rounded down to a window) and its first measured window: the first heartbeat may come after the first
// window. A retired tenant's end is the end of its newest measured window (the feed state's last_window_end is never written), so a gap right
// before the removal is not seen.
func coverageOf(in coverageIn) (tenantCoverage, error) {
	out := tenantCoverage{WindowSeconds: defaultCoverageWindow}
	var measuredSeconds int64
	var first, last time.Time
	ws := int64(0)
	for _, c := range in.Counts {
		measuredSeconds += c.Seconds * c.Windows
		out.Lengths = append(out.Lengths, coverageCount{WindowSeconds: c.Seconds, Windows: c.Windows})
		if c.Seconds > 0 && (ws == 0 || c.Seconds < ws) {
			ws = c.Seconds
		}
		if first.IsZero() || c.FirstStart.Before(first) {
			first = c.FirstStart
		}
		if c.LastEnd.After(last) {
			last = c.LastEnd
		}
	}
	if len(out.Lengths) < 2 {
		out.Lengths = nil // one length is the windowSeconds
	}
	if ws == 0 {
		ws = defaultCoverageWindow
	}
	out.WindowSeconds = ws
	start, end := in.From.Unix(), in.To.Unix()
	if g := in.Now.Add(-coverageGrace).Unix(); g < end {
		end = g
	}
	if in.Retired {
		if last.IsZero() {
			end = start
		} else if l := last.Unix(); l < end {
			end = l
		}
	}
	if len(in.Counts) > 1 && !last.IsZero() && last.Unix() > end {
		end = last.Unix() // a longer window that starts before the end may finish after it: its seconds were measured
	}
	// The tenant's own beginning: the earlier of the first heartbeat and the first window. Neither (no feed state, no row): nothing is expected.
	begin, have := int64(0), false
	if !in.FirstSeen.IsZero() && in.FirstSeen.Unix() > 0 {
		begin, have = in.FirstSeen.Unix()/ws*ws, true
	}
	if !first.IsZero() && (!have || first.Unix() < begin) {
		begin, have = first.Unix(), true
	}
	if !have {
		end = start
	} else if begin > start {
		start = begin
	}
	n := slots(start, end, ws)
	out.Expected = n
	expectedSeconds := n * ws
	if measuredSeconds > expectedSeconds {
		return out, fmt.Errorf("measured %d s exceeds the expected %d s", measuredSeconds, expectedSeconds)
	}
	out.Measured = measuredSeconds / ws
	out.MissingSeconds = expectedSeconds - measuredSeconds
	return out, nil
}

// oldestKept is the first day whose windows the raw retention certainly still holds: the UTC midnight at or after now minus the retention.
// The zero time when raw rows are kept forever.
func (h *handler) oldestKept() time.Time {
	m := h.st.RawMonths()
	if m <= 0 {
		return time.Time{}
	}
	t := h.now().UTC().AddDate(0, -m, 0)
	d := time.Date(t.Year(), t.Month(), t.Day(), 0, 0, 0, 0, time.UTC)
	if d.Before(t) {
		d = d.AddDate(0, 0, 1)
	}
	return d
}

func (h *handler) coverage(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	if err := only(q, "tenant", "from", "to"); err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	tenant, err := one(q, "tenant", false)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	if tenant == "" && !h.crossTenantRead(w, r) {
		return
	}
	var from, to time.Time
	for _, f := range []struct {
		name string
		dst  *time.Time
	}{{"from", &from}, {"to", &to}} {
		v, err := one(q, f.name, true)
		if err != nil {
			writeErr(w, http.StatusBadRequest, err)
			return
		}
		t, err := time.Parse(time.RFC3339, v)
		if err != nil {
			writeErr(w, http.StatusBadRequest, fmt.Errorf("%s must be RFC3339 (e.g. 2026-01-01T00:00:00Z)", f.name))
			return
		}
		*f.dst = t.UTC()
	}
	if !from.Before(to) {
		writeErr(w, http.StatusBadRequest, errors.New("from must be before to"))
		return
	}
	if to.Sub(from) > maxSumRange {
		writeErr(w, http.StatusBadRequest, errors.New("the range must not exceed 400 days"))
		return
	}
	if tenant == "" && to.Sub(from) > maxCoverageAllRange {
		writeErr(w, http.StatusBadRequest, errors.New("a read across tenants must not exceed 31 days: name a tenant for a longer range"))
		return
	}

	// Before the oldest day kept nothing can be said, so nothing is counted there and the answer says so.
	unknownBefore := ""
	if ok := h.oldestKept(); !ok.IsZero() && from.Before(ok) {
		unknownBefore = ok.Format("2006-01-02")
		from = ok
	}
	now := h.now().UTC()
	end := to
	if g := now.Add(-coverageGrace); g.Before(end) {
		end = g
	}
	states, err := h.st.FeedStatesOf(r.Context(), tenant)
	if err != nil {
		h.log.Error("coverage read failed", slog.String("what", "feed state"), slog.Any("err", err))
		writeErr(w, http.StatusInternalServerError, errors.New("coverage read failed"))
		return
	}
	byTenant := map[string]store.FeedState{}
	for _, f := range states {
		if f.Feed == store.CoverageFeed {
			byTenant[f.Tenant] = f
		}
	}
	counts := map[string][]store.CoverageCount{}
	if from.Before(end) {
		rows, err := h.st.CoverageWindows(r.Context(), tenant, from, end)
		if err != nil {
			h.log.Error("coverage read failed", slog.String("what", "windows"), slog.Any("err", err))
			writeErr(w, http.StatusInternalServerError, errors.New("coverage read failed"))
			return
		}
		for _, c := range rows {
			counts[c.Tenant] = append(counts[c.Tenant], c)
		}
	}
	unmeasured := map[string]int64{}
	if from.Before(end) {
		if unmeasured, err = h.st.UseNotMeasured(r.Context(), tenant, from, end); err != nil {
			h.log.Error("coverage read failed", slog.String("what", "use figures"), slog.Any("err", err))
			writeErr(w, http.StatusInternalServerError, errors.New("coverage read failed"))
			return
		}
	}
	names := map[string]bool{}
	for t := range byTenant {
		names[t] = true
	}
	for t := range counts {
		names[t] = true
	}
	if tenant != "" {
		names = map[string]bool{tenant: true}
	}
	list := make([]string, 0, len(names))
	for t := range names {
		list = append(list, t)
	}
	sort.Strings(list)

	items := make([]tenantCoverage, 0, len(list))
	var totalMissing, totalUnmeasured, inconsistent int64
	for _, t := range list {
		fs := byTenant[t]
		c, err := coverageOf(coverageIn{From: from, To: to, Now: now, FirstSeen: fs.FirstSeenAt, Retired: fs.Retired, Counts: counts[t]})
		if err != nil {
			h.log.Error("coverage is inconsistent", slog.String("tenant", t), slog.Any("err", err))
			if tenant != "" {
				writeErr(w, http.StatusInternalServerError, errors.New("coverage is inconsistent: more usage was measured than the feed state expects"))
				return
			}
			// Across tenants one tenant that cannot be reconciled does not take the answer away from the others.
			items = append(items, tenantCoverage{Tenant: t, Inconsistent: true, UseNotMeasuredSeconds: unmeasured[t]})
			totalUnmeasured += unmeasured[t]
			inconsistent++
			continue
		}
		c.Tenant = t
		c.UseNotMeasuredSeconds = unmeasured[t]
		totalUnmeasured += unmeasured[t]
		items = append(items, c)
		totalMissing += c.MissingSeconds
	}
	out := map[string]any{"missingSeconds": totalMissing, "useNotMeasuredSeconds": totalUnmeasured, "inconsistent": inconsistent, "tenants": items}
	if unknownBefore != "" {
		out["unknownBefore"] = unknownBefore
	}
	if tenant != "" && len(items) == 1 {
		out["windowSeconds"], out["expected"], out["measured"] = items[0].WindowSeconds, items[0].Expected, items[0].Measured
	}
	writeJSON(w, http.StatusOK, out)
}
