package store

import (
	"context"
	"fmt"
	"time"
)

// UtilParams selects what GET /v1/utilization reads.
//
// Without CompositionID and ByComposition it reads usage_observed, what each feed saw per window, per (tenant, feed, metric, unit). With
// either it reads usage_records of one tenant that name a composition, per (composition, metric, unit): the quantities of a composition's
// resources in the same window are added into the composition's value of that window, then those values are what avg, peak and latest
// are taken over. No other arithmetic: a window that has no row is absent, never zero, and nothing is interpolated or smoothed.
type UtilParams struct {
	Tenant        string // "" = every tenant (usage_observed only; the gateway's tenant "*" total is not a tenant and is left out)
	CompositionID string // one composition of Tenant
	ByComposition bool   // every composition of Tenant
	From, To      time.Time
	Bucket        time.Duration
	Series        bool
	// Samples reads the one-minute samples (usage_samples_1m, and its hourly rollup for a bucket of an hour or more) instead of the
	// stored windows. A one-minute bucket is always read from samples. Needs Store.SamplesEnabled.
	Samples bool
	// BucketAuto is set by the parser when the request named no bucket (the handler may then pick the finest one there is).
	BucketAuto bool
}

// UtilPoint is one bucket of a series: the windows that START inside [Start, Start+bucket).
type UtilPoint struct {
	Start   time.Time `json:"start"`
	Windows int64     `json:"windows"`
	Avg     float64   `json:"avg"`
	Peak    float64   `json:"peak"`
	Latest  float64   `json:"latest"`
}

// UtilItem is the utilization of one metric over the range: Windows is how many stored windows start in it, Avg their mean, Peak their
// largest and Latest the one of the newest (LatestAt is its window start).
type UtilItem struct {
	Tenant      string      `json:"tenant"`
	Composition string      `json:"composition,omitempty"`
	Feed        string      `json:"feed,omitempty"`
	Metric      string      `json:"metric"`
	Unit        string      `json:"unit"`
	Windows     int64       `json:"windows"`
	Avg         float64     `json:"avg"`
	Peak        float64     `json:"peak"`
	Latest      float64     `json:"latest"`
	LatestAt    time.Time   `json:"latestAt"`
	Series      []UtilPoint `json:"series,omitempty"`
}

type utilKey struct{ tenant, comp, feed, metric, unit string }

// source returns the per-window rows the aggregation reads, as a subquery with the columns tenant, comp, feed, metric, unit,
// window_start, q, and its bound arguments.
func (s *Store) utilSource(p UtilParams) (string, []any) {
	from, to := p.From.UTC().Format(sumTime), p.To.UTC().Format(sumTime)
	if p.Samples {
		return s.sampleSource(p, from, to)
	}
	if p.CompositionID != "" || p.ByComposition {
		q := fmt.Sprintf(`SELECT tenant, composition_id AS comp, '' AS feed, metric, unit, window_start, sum(quantity) AS q
		  FROM %s.usage_records FINAL
		 WHERE tenant = ? AND composition_id != '' AND window_start >= toDateTime64(?, 3, 'UTC') AND window_start < toDateTime64(?, 3, 'UTC')`, s.db)
		args := []any{p.Tenant, from, to}
		if p.CompositionID != "" {
			q += " AND composition_id = ?"
			args = append(args, p.CompositionID)
		}
		return q + " GROUP BY tenant, comp, metric, unit, window_start", args
	}
	q := fmt.Sprintf(`SELECT tenant, '' AS comp, feed, metric, unit, window_start, sum(quantity) AS q
	  FROM %s.usage_observed FINAL
	 WHERE window_start >= toDateTime64(?, 3, 'UTC') AND window_start < toDateTime64(?, 3, 'UTC')`, s.db)
	args := []any{from, to}
	if p.Tenant != "" {
		q += " AND tenant = ?"
		args = append(args, p.Tenant)
	} else {
		q += " AND tenant != '*'"
	}
	// The pieces of a window (usage_observed.piece_start) are one value of that window: their sum.
	q += " GROUP BY tenant, feed, metric, unit, window_start"
	return q, args
}

// Utilization returns, per metric, the average, peak and latest of the stored windows that start in [From, To), and, when p.Series is
// set, the same per bucket (buckets are aligned to the epoch, so 1 h and 1 d buckets start on the hour and at UTC midnight).
func (s *Store) Utilization(ctx context.Context, p UtilParams) ([]UtilItem, error) {
	src, args := s.utilSource(p)
	rows, err := s.conn.Query(ctx, fmt.Sprintf(
		`SELECT tenant, comp, feed, metric, unit, count() AS n, avg(q), max(q), argMax(q, window_start), max(window_start)
		   FROM (%s) GROUP BY tenant, comp, feed, metric, unit ORDER BY tenant, comp, feed, metric, unit`, src), args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []UtilItem{}
	idx := map[utilKey]int{}
	for rows.Next() {
		var it UtilItem
		var n uint64
		if err := rows.Scan(&it.Tenant, &it.Composition, &it.Feed, &it.Metric, &it.Unit, &n, &it.Avg, &it.Peak, &it.Latest, &it.LatestAt); err != nil {
			return nil, err
		}
		it.Windows = int64(n)
		it.LatestAt = it.LatestAt.UTC()
		idx[utilKey{it.Tenant, it.Composition, it.Feed, it.Metric, it.Unit}] = len(out)
		out = append(out, it)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if !p.Series || len(out) == 0 {
		return out, nil
	}
	srows, err := s.conn.Query(ctx, fmt.Sprintf(
		`SELECT tenant, comp, feed, metric, unit, toStartOfInterval(window_start, toIntervalSecond(?)) AS b, count(), avg(q), max(q), argMax(q, window_start)
		   FROM (%s) GROUP BY tenant, comp, feed, metric, unit, b ORDER BY tenant, comp, feed, metric, unit, b`, src),
		append([]any{int64(p.Bucket / time.Second)}, args...)...)
	if err != nil {
		return nil, err
	}
	defer srows.Close()
	for srows.Next() {
		var k utilKey
		var pt UtilPoint
		var n uint64
		if err := srows.Scan(&k.tenant, &k.comp, &k.feed, &k.metric, &k.unit, &pt.Start, &n, &pt.Avg, &pt.Peak, &pt.Latest); err != nil {
			return nil, err
		}
		pt.Windows, pt.Start = int64(n), pt.Start.UTC()
		if i, ok := idx[k]; ok {
			out[i].Series = append(out[i].Series, pt)
		}
	}
	return out, srows.Err()
}

// sampleSource is utilSource over usage_samples_1m: the tenant-level reading (composition_id ”) per feed, or the composition reading
// (composition_id set) summed over the composition's feeds, per minute. The minute is the window.
func (s *Store) sampleSource(p UtilParams, from, to string) (string, []any) {
	if p.CompositionID != "" || p.ByComposition {
		q := fmt.Sprintf(`SELECT tenant, composition_id AS comp, '' AS feed, metric, unit, minute AS window_start, sum(quantity) AS q
		  FROM %s.usage_samples_1m FINAL
		 WHERE tenant = ? AND composition_id != '' AND minute >= toDateTime(?, 'UTC') AND minute < toDateTime(?, 'UTC')`, s.db)
		args := []any{p.Tenant, from, to}
		if p.CompositionID != "" {
			q += " AND composition_id = ?"
			args = append(args, p.CompositionID)
		}
		return q + " GROUP BY tenant, comp, metric, unit, window_start", args
	}
	q := fmt.Sprintf(`SELECT tenant, '' AS comp, feed, metric, unit, minute AS window_start, sum(quantity) AS q
	  FROM %s.usage_samples_1m FINAL
	 WHERE composition_id = '' AND minute >= toDateTime(?, 'UTC') AND minute < toDateTime(?, 'UTC')`, s.db)
	args := []any{from, to}
	if p.Tenant != "" {
		q += " AND tenant = ?"
		args = append(args, p.Tenant)
	} else {
		q += " AND tenant != '*'"
	}
	return q + " GROUP BY tenant, feed, metric, unit, window_start", args
}

// UtilizationRollup is Utilization over the hourly rollup of the one-minute samples, for a bucket of an hour or more: what outlives the
// raw minutes. Windows counts MINUTES; Avg is the mean of the minutes (the rollup's total over its minutes, so an hour with a gap
// weighs its minutes, never zero-fills); Peak is the largest minute; Latest the newest minute's value. A bucket holds the hours that
// start in it.
func (s *Store) UtilizationRollup(ctx context.Context, p UtilParams) ([]UtilItem, error) {
	comp := "composition_id = ''"
	args := []any{p.From.UTC().Format(sumTime), p.To.UTC().Format(sumTime)}
	sel := "tenant, '' AS comp, feed"
	grp := "tenant, feed, metric, unit"
	if p.CompositionID != "" || p.ByComposition {
		// A composition's value is the sum over its feeds: the hourly rows are per feed, so the sum of two feeds' hours is not a minute's
		// value; the rollup answers per (composition, feed) and the feed is left in the item.
		comp = "composition_id != ''"
		sel, grp = "tenant, composition_id AS comp, feed", "tenant, comp, feed, metric, unit"
	}
	where := fmt.Sprintf("%s AND hour >= toDateTime(?, 'UTC') AND hour < toDateTime(?, 'UTC')", comp)
	if p.Tenant != "" {
		where += " AND tenant = ?"
		args = append(args, p.Tenant)
	} else if !(p.CompositionID != "" || p.ByComposition) {
		where += " AND tenant != '*'"
	}
	if p.CompositionID != "" {
		where += " AND composition_id = ?"
		args = append(args, p.CompositionID)
	}
	rows, err := s.conn.Query(ctx, fmt.Sprintf(
		`SELECT %s, metric, unit, sum(minutes), sum(total) / sum(minutes), max(peak), argMax(latest, latest_at), max(latest_at)
		   FROM %s.usage_samples_1h FINAL WHERE %s GROUP BY %s ORDER BY %s`, sel, s.db, where, grp, grp), args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []UtilItem{}
	idx := map[utilKey]int{}
	for rows.Next() {
		var it UtilItem
		var n uint64
		if err := rows.Scan(&it.Tenant, &it.Composition, &it.Feed, &it.Metric, &it.Unit, &n, &it.Avg, &it.Peak, &it.Latest, &it.LatestAt); err != nil {
			return nil, err
		}
		it.Windows, it.LatestAt = int64(n), it.LatestAt.UTC()
		idx[utilKey{it.Tenant, it.Composition, it.Feed, it.Metric, it.Unit}] = len(out)
		out = append(out, it)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if !p.Series || len(out) == 0 {
		return out, nil
	}
	bucket := fmt.Sprintf("toStartOfInterval(hour, toIntervalSecond(%d))", int64(p.Bucket/time.Second))
	srows, err := s.conn.Query(ctx, fmt.Sprintf(
		`SELECT %s, metric, unit, %s AS b, sum(minutes), sum(total) / sum(minutes), max(peak), argMax(latest, latest_at)
		   FROM %s.usage_samples_1h FINAL WHERE %s GROUP BY %s, b ORDER BY %s, b`, sel, bucket, s.db, where, grp, grp), args...)
	if err != nil {
		return nil, err
	}
	defer srows.Close()
	for srows.Next() {
		var k utilKey
		var pt UtilPoint
		var n uint64
		if err := srows.Scan(&k.tenant, &k.comp, &k.feed, &k.metric, &k.unit, &pt.Start, &n, &pt.Avg, &pt.Peak, &pt.Latest); err != nil {
			return nil, err
		}
		pt.Windows, pt.Start = int64(n), pt.Start.UTC()
		if i, ok := idx[k]; ok {
			out[i].Series = append(out[i].Series, pt)
		}
	}
	return out, srows.Err()
}
