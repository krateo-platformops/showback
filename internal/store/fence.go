package store

import (
	"context"
	"fmt"
	"log/slog"
	"math"
	"sort"
	"time"
)

// Lease-epoch fencing of billing.
//
// Two processes sample a tenant's child one after the other (a rollout hands the sampling over), each holding the sampler Lease for
// its tenure, and each posts a piece of the window it covered. The Lease keeps the tenures disjoint under its own timing assumptions,
// but it is not a fence: a holder frozen past the lease duration can finish one more poll after a successor took over, and then two
// pieces of one window overlap. Every piece therefore carries the lease epoch (the Lease's leaseTransitions when its holder acquired
// it), and a piece is rated for the part of it that no piece of a HIGHER epoch covers.
//
// For one (tenant, source, window) the rated quantity of a row with epoch e is
//
//	quantity x (the length of its span not covered by any span of an epoch > e) / (the length of its span)
//
// which is the quantity of the piece trimmed to the part nobody newer covers, assuming the level held over the piece is uniform (the
// piece is one integral and carries no finer detail). A piece fully covered by newer ones is rated 0 (its row stays, unpriced is NOT
// what that is: rated and rating_status are kept). The newer epoch is always rated whole. Rows with no epoch (a writer that sends
// none) are neither trimmed nor do they trim anything: they are rated as they always were.
//
// WHERE IT RUNS. Never at insert: the rating view rates each row alone, as it arrives, and inserts race (a frozen holder's piece can
// arrive before or after its successor's). Fence is a pure function of the stored usage rows; it recomputes the factor of every row of
// every window that has more than one epoch and rewrites the rated row of showback_records (a ReplacingMergeTree on rated_at) when it
// differs from what is stored: so it is idempotent (a second run writes nothing), it repairs the untrimmed row the view writes when a
// piece is re-posted or a window is re-rated (it runs after every Rerate and on a timer), and a row whose newer piece was never seen
// again is restored to whole. usage_records is never changed: it is the evidence.
//
// SAME-EPOCH OVERLAP must not happen (one process holds one epoch and samples each span once). If two rows of the same series and
// epoch with different record ids overlap, nothing is trimmed and nothing is summed silently: the window is counted in
// FenceResult.SameEpochOverlaps and logged with the marker showback.fence.same_epoch_overlap, for an operator to look at.

// FenceResult is what one Fence pass saw and did.
type FenceResult struct {
	Windows          int // (tenant, source, window) groups with more than one epoch
	Rows             int // usage rows in them
	Trimmed          int // rows whose rated quantity is below the piece's own (factor < 1)
	Rewritten        int // showback_records rows written (a changed quantity or cost)
	SameEpochOverlap int // groups with an overlap inside one epoch (flagged, never trimmed)
}

type fenceRow struct {
	id, tenant, source, series string
	ws                         time.Time
	start, end                 time.Time
	epoch                      uint32
	q                          float64
}

type fenceKey struct {
	tenant, source string
	ws             time.Time
}

type span struct{ s, e time.Time }

// Fence rates the pieces of the windows starting in [from, to) by their lease epoch. See the file comment.
func (s *Store) Fence(ctx context.Context, from, to time.Time) (FenceResult, error) {
	var res FenceResult
	rows, err := s.conn.Query(ctx, fmt.Sprintf(`
		SELECT record_id, tenant, source, window_start, window_end, piece_start, piece_end, piece_epoch, quantity,
		       concat(blueprint, '|', resource_id, '|', metric, '|', composition_id, '|', class)
		  FROM %[1]s.usage_records FINAL
		 WHERE window_start >= ? AND window_start < ? AND piece_epoch IS NOT NULL
		   AND (tenant, source, window_start) IN (
		       SELECT tenant, source, window_start FROM %[1]s.usage_records FINAL
		        WHERE window_start >= ? AND window_start < ? AND piece_epoch IS NOT NULL
		        GROUP BY tenant, source, window_start
		       HAVING uniqExact(piece_epoch) > 1
		           OR count() > uniqExact(concat(blueprint, '|', resource_id, '|', metric, '|', composition_id, '|', class)))`, s.db),
		from.UTC(), to.UTC(), from.UTC(), to.UTC())
	if err != nil {
		return res, fmt.Errorf("fence: reading the pieces: %w", err)
	}
	defer rows.Close()
	groups := map[fenceKey][]fenceRow{}
	for rows.Next() {
		var r fenceRow
		var we, ps, pe time.Time
		var ep *uint32
		if err := rows.Scan(&r.id, &r.tenant, &r.source, &r.ws, &we, &ps, &pe, &ep, &r.q, &r.series); err != nil {
			return res, fmt.Errorf("fence: %w", err)
		}
		r.ws = r.ws.UTC()
		r.start, r.end = r.ws, we.UTC()
		if ps.Unix() > 0 { // the epoch is "starts with its window"
			r.start = ps.UTC()
		}
		if pe.Unix() > 0 {
			r.end = pe.UTC()
		}
		if ep == nil || !r.end.After(r.start) {
			continue
		}
		r.epoch = *ep
		k := fenceKey{r.tenant, r.source, r.ws}
		groups[k] = append(groups[k], r)
		res.Rows++
	}
	if err := rows.Err(); err != nil {
		return res, fmt.Errorf("fence: %w", err)
	}
	res.Windows = len(groups)
	if len(groups) == 0 {
		return res, nil
	}

	factors := map[string]float64{} // record_id -> factor
	quantity := map[string]float64{}
	for k, g := range groups {
		if sameEpochOverlap(g) {
			res.SameEpochOverlap++
			s.log.Warn("showback.fence.same_epoch_overlap: two pieces of one series and one epoch overlap; nothing is trimmed, an operator should look",
				slog.String("tenant", k.tenant), slog.String("source", k.source), slog.Time("window", k.ws))
		}
		for _, r := range g {
			f := factorOf(r, g)
			factors[r.id], quantity[r.id] = f, r.q
			if f < 1 {
				res.Trimmed++
			}
		}
	}

	ids := make([]string, 0, len(factors))
	for id := range factors {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	cols := "record_id, org, tenant, blueprint, resource_id, metric, quantity, unit, unit_price, cost, currency, price_list_id, rated, rating_status, window_start, window_end, tags, composition_id, blueprint_version, class, piece_start, piece_end, piece_epoch"
	type rated struct {
		id, org, tenant, blueprint, resource, metric, unit, currency, plist, status, comp, ver, class string
		q, price                                                                                      float64
		cost                                                                                          *float64
		rated                                                                                         uint8
		ws, we, ps, pe                                                                                time.Time
		tags                                                                                          map[string]string
		epoch                                                                                         *uint32
	}
	var out []rated
	for i := 0; i < len(ids); i += 1000 {
		j := min(i+1000, len(ids))
		rs, err := s.conn.Query(ctx, fmt.Sprintf(`SELECT %s FROM %s.showback_records FINAL WHERE window_start >= ? AND window_start < ? AND record_id IN ?`, cols, s.db),
			from.UTC(), to.UTC(), ids[i:j])
		if err != nil {
			return res, fmt.Errorf("fence: reading the rated rows: %w", err)
		}
		for rs.Next() {
			var r rated
			if err := rs.Scan(&r.id, &r.org, &r.tenant, &r.blueprint, &r.resource, &r.metric, &r.q, &r.unit, &r.price, &r.cost, &r.currency, &r.plist, &r.rated,
				&r.status, &r.ws, &r.we, &r.tags, &r.comp, &r.ver, &r.class, &r.ps, &r.pe, &r.epoch); err != nil {
				rs.Close()
				return res, fmt.Errorf("fence: %w", err)
			}
			out = append(out, r)
		}
		err = rs.Err()
		rs.Close()
		if err != nil {
			return res, fmt.Errorf("fence: %w", err)
		}
	}

	batch, err := s.conn.PrepareBatch(ctx, fmt.Sprintf("INSERT INTO %s.showback_records (%s, rated_at)", s.db, cols))
	if err != nil {
		return res, fmt.Errorf("fence: %w", err)
	}
	now := time.Now().UTC()
	for _, r := range out {
		f := factors[r.id]
		want := quantity[r.id]
		if f < 1 {
			want = quantity[r.id] * f
		}
		cost := r.cost
		if r.rated == 1 {
			c := want * r.price
			cost = &c
		}
		if near(r.q, want) && sameCost(r.cost, cost) {
			continue
		}
		if err := batch.Append(r.id, r.org, r.tenant, r.blueprint, r.resource, r.metric, want, r.unit, r.price, cost, r.currency, r.plist, r.rated, r.status,
			r.ws, r.we, r.tags, r.comp, r.ver, r.class, r.ps, r.pe, r.epoch, now); err != nil {
			return res, fmt.Errorf("fence: %w", err)
		}
		res.Rewritten++
	}
	if res.Rewritten == 0 {
		_ = batch.Abort()
		return res, nil
	}
	if err := batch.Send(); err != nil {
		return res, fmt.Errorf("fence: writing the rated rows: %w", err)
	}
	return res, nil
}

func near(a, b float64) bool {
	return math.Abs(a-b) <= 1e-12*math.Max(1, math.Max(math.Abs(a), math.Abs(b)))
}

func sameCost(a, b *float64) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return near(*a, *b)
}

// factorOf is the part of r's span that no piece of a higher epoch of its group covers, as a fraction of the span.
func factorOf(r fenceRow, g []fenceRow) float64 {
	var higher []span
	for _, o := range g {
		if o.epoch > r.epoch {
			higher = append(higher, span{o.start, o.end})
		}
	}
	if len(higher) == 0 {
		return 1
	}
	covered := overlapLen(span{r.start, r.end}, mergeSpans(higher))
	total := r.end.Sub(r.start)
	if covered >= total {
		return 0
	}
	return float64(total-covered) / float64(total)
}

func mergeSpans(in []span) []span {
	sort.Slice(in, func(i, j int) bool { return in[i].s.Before(in[j].s) })
	var out []span
	for _, s := range in {
		if n := len(out); n > 0 && !s.s.After(out[n-1].e) {
			if s.e.After(out[n-1].e) {
				out[n-1].e = s.e
			}
			continue
		}
		out = append(out, s)
	}
	return out
}

func overlapLen(a span, merged []span) time.Duration {
	var d time.Duration
	for _, m := range merged {
		lo, hi := a.s, a.e
		if m.s.After(lo) {
			lo = m.s
		}
		if m.e.Before(hi) {
			hi = m.e
		}
		if hi.After(lo) {
			d += hi.Sub(lo)
		}
	}
	return d
}

// sameEpochOverlap reports two rows of one series and one epoch, with different record ids, whose spans overlap.
func sameEpochOverlap(g []fenceRow) bool {
	type k struct {
		series string
		epoch  uint32
	}
	by := map[k][]fenceRow{}
	for _, r := range g {
		by[k{r.series, r.epoch}] = append(by[k{r.series, r.epoch}], r)
	}
	for _, rs := range by {
		sort.Slice(rs, func(i, j int) bool { return rs[i].start.Before(rs[j].start) })
		for i := 1; i < len(rs); i++ {
			if rs[i].start.Before(rs[i-1].end) {
				return true
			}
		}
	}
	return false
}
