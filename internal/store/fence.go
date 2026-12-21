package store

import (
	"context"
	"fmt"
	"log/slog"
	"sort"
	"time"
)

// Lease-epoch fencing of billing.
//
// Two processes sample a tenant's child one after the other (a rollout hands the sampling over), each holding the sampler Lease for
// its tenure, and each posts a piece of the window it covered. The Lease keeps the tenures disjoint under its own timing assumptions,
// but it is not a fence: a holder frozen past the lease duration can finish one more poll after a successor took over, and then two
// pieces of one window overlap. Every piece therefore carries its tenure: the Lease ("<namespace>/<name>") and its creation time, and the
// epoch (the Lease's leaseTransitions when its holder acquired it). Pieces are ordered by (lease creation, epoch), which keeps a recreated
// Lease (count back at 0) ahead of a holder from before; they are compared only within ONE Lease (the child reader and the sandbox meter hold
// different Leases and post the same source) and only within ONE series (a piece of one series never trims another). A piece is rated for
// the part of it that no piece of a HIGHER order of its series and Lease covers:
//
//	factor = (the length of its span not covered by a span of a higher order) / (the length of its span)
//
// WHERE IT RUNS: IN THE READ PATH, never at insert and never as a stored value. The rating view rates each row alone, as it arrives, and
// inserts race, so the factor is a function of the stored usage rows computed when they are read: the view showback_fence (ddl/005b) is
// the factor per record, showback_rated (ddl/005c) the rated rows with it applied, and every reader of rated data goes through it: the
// daily rollups (ddl/009, 011, and so the monthly views, the budgets and the cost pages that read them) and the composition page
// (CompositionItems). Nothing is stored that could lag behind: a late or re-posted piece, a re-rate, and an overlap that arrives months
// after the window all give the same value at the next read, and a window with one epoch is read as the stored row.
//
// This file is the read-only diagnostic and the reference the SQL is tested against: FenceReport counts the windows the fence trims, and
// the SAME-EPOCH OVERLAP that must not happen (two pieces of one series and one epoch with different record ids that overlap: one process
// samples each span once). It is neither trimmed nor summed in silence: it is counted and logged with the marker
// showback.fence.same_epoch_overlap, for an operator to look at.

// FenceResult is what one FenceReport saw.
type FenceResult struct {
	Windows          int // (tenant, source, window) groups with more than one epoch, or with a repeated series
	Rows             int // usage rows in them
	Trimmed          int // rows whose rated quantity is below the piece's own (factor < 1)
	SameEpochOverlap int // groups with an overlap inside one epoch (flagged, never trimmed)
}

type fenceRow struct {
	id, tenant, source, lease, series string
	ws                                time.Time
	start, end                        time.Time
	ord                               uint64 // piece_lease_at * 2^32 + piece_epoch
	q                                 float64
}

// fenceKey is what one fence compares within: pieces of one series, one Lease and one window. An epoch means something only within a Lease,
// and a piece of one series never trims another series.
type fenceKey struct {
	lease, series, tenant string
	ws                    time.Time
}

func (r fenceRow) key() fenceKey { return fenceKey{r.lease, r.series, r.tenant, r.ws} }

type span struct{ s, e time.Time }

// seriesKey is what one meter reads: the parts of a record's id.
const seriesSQL = "concat(org, '|', source, '|', blueprint, '|', resource_id, '|', metric, '|', composition_id, '|', class)"

// FenceReport reads the pieces of the windows starting in [from, to) and reports what the fence does with them (it changes nothing). See the file comment.
func (s *Store) FenceReport(ctx context.Context, from, to time.Time) (FenceResult, error) {
	var res FenceResult
	rows, err := s.conn.Query(ctx, fmt.Sprintf(`
		SELECT record_id, tenant, source, piece_lease, window_start, window_end, piece_start, piece_end,
		       toUInt64(piece_lease_at) * 4294967296 + assumeNotNull(piece_epoch) AS ord, quantity, %[2]s AS series
		  FROM %[1]s.usage_records FINAL
		 WHERE window_start >= ? AND window_start < ? AND piece_epoch IS NOT NULL AND piece_lease != ''
		   AND (tenant, piece_lease, %[2]s, window_start) IN (
		       SELECT tenant, piece_lease, %[2]s, window_start FROM %[1]s.usage_records FINAL
		        WHERE window_start >= ? AND window_start < ? AND piece_epoch IS NOT NULL AND piece_lease != ''
		        GROUP BY tenant, piece_lease, %[2]s, window_start
		       HAVING uniqExact(piece_lease_at, piece_epoch) > 1 OR count() > 1)`, s.db, seriesSQL),
		from.UTC(), to.UTC(), from.UTC(), to.UTC())
	if err != nil {
		return res, fmt.Errorf("fence report: reading the pieces: %w", err)
	}
	defer rows.Close()
	groups := map[fenceKey][]fenceRow{}
	for rows.Next() {
		var r fenceRow
		var we, ps, pe time.Time
		if err := rows.Scan(&r.id, &r.tenant, &r.source, &r.lease, &r.ws, &we, &ps, &pe, &r.ord, &r.q, &r.series); err != nil {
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
		if !r.end.After(r.start) {
			continue
		}
		groups[r.key()] = append(groups[r.key()], r)
		res.Rows++
	}
	if err := rows.Err(); err != nil {
		return res, fmt.Errorf("fence: %w", err)
	}
	res.Windows = len(groups)
	if len(groups) == 0 {
		return res, nil
	}

	for k, g := range groups {
		if sameEpochOverlap(g) {
			res.SameEpochOverlap++
			s.log.Warn("showback.fence.same_epoch_overlap: two pieces of one series and one epoch overlap; nothing is trimmed, an operator should look",
				slog.String("tenant", k.tenant), slog.String("lease", k.lease), slog.String("series", k.series), slog.Time("window", k.ws))
		}
		for _, r := range g {
			if factorOf(r, g) < 1 {
				res.Trimmed++
			}
		}
	}
	return res, nil
}

// factorOf is the part of r's span that no piece of a higher epoch of its group covers, as a fraction of the span.
func factorOf(r fenceRow, g []fenceRow) float64 {
	var higher []span
	for _, o := range g {
		if o.ord > r.ord {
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

// sameEpochOverlap reports two rows of one series, one Lease and one tenure (equal order), with different record ids, whose spans overlap.
func sameEpochOverlap(g []fenceRow) bool {
	by := map[uint64][]fenceRow{}
	for _, r := range g {
		by[r.ord] = append(by[r.ord], r)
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
