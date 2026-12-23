package store

import (
	"context"
	"fmt"
	"math"
	"regexp"
	"strconv"
	"time"
)

// One-minute utilization samples (ddl/021, ddl/022).
//
// A sample is what a feed saw in ONE minute: the same quantity a window row carries (cores, GiB, a count), time-weighted over the minute.
// It is a monitoring series. Nothing rates it: the rating view reads usage_records only, so a window is priced once per window whatever
// is stored here, and a sample is never a usage record. composition_id "" is the feed's total for the tenant (the denominator, like
// usage_observed); a composition's row is the sum over its resources, like usage_records read by composition.

// Sample is one row of POST /v1/samples.
type Sample struct {
	Feed          string    `json:"feed"`
	Tenant        string    `json:"tenant"`
	CompositionID string    `json:"composition_id,omitempty"`
	Metric        string    `json:"metric"`
	Unit          string    `json:"unit"`
	Minute        time.Time `json:"minute"`
	Quantity      float64   `json:"quantity"`
	// Source is the writer identity the row is posted under, authorized like a usage record's (auth.writers[].sources).
	Source string `json:"source"`
}

// Validate checks a sample.
func (m *Sample) Validate() error {
	switch {
	case !ValidFeed(m.Feed):
		return fmt.Errorf("feed must be compute, external or llm")
	case m.Tenant == "":
		return fmt.Errorf("tenant is required")
	case m.Metric == "":
		return fmt.Errorf("metric is required")
	case m.Source == "":
		return fmt.Errorf("source is required")
	case m.Minute.IsZero():
		return fmt.Errorf("minute is required")
	case !m.Minute.Equal(m.Minute.Truncate(time.Minute)):
		return fmt.Errorf("minute must start on a whole minute")
	case math.IsNaN(m.Quantity) || math.IsInf(m.Quantity, 0) || m.Quantity < 0:
		return fmt.Errorf("quantity must be a finite number >= 0")
	}
	return nil
}

// SamplesEnabled reports whether one-minute samples are kept at all (Config.SamplesDays > 0).
func (s *Store) SamplesEnabled() bool { return s.samplesDays > 0 }

// SamplesDays is the retention of the raw one-minute samples in days (0 = samples are off).
func (s *Store) SamplesDays() int { return s.samplesDays }

// InsertSamples stores samples; the sorting key makes a re-post of a minute a replacement.
func (s *Store) InsertSamples(ctx context.Context, rows []Sample) error {
	batch, err := s.conn.PrepareBatch(ctx, fmt.Sprintf(
		"INSERT INTO %s.usage_samples_1m (feed, tenant, composition_id, metric, unit, minute, quantity, source)", s.db))
	if err != nil {
		return err
	}
	for _, m := range rows {
		if err := batch.Append(m.Feed, m.Tenant, m.CompositionID, m.Metric, m.Unit, m.Minute.UTC(), m.Quantity, m.Source); err != nil {
			return err
		}
	}
	return batch.Send()
}

// HasSamples reports whether the tenant has a sample in [from, to).
func (s *Store) HasSamples(ctx context.Context, tenant string, from, to time.Time) (bool, error) {
	rows, err := s.conn.Query(ctx, fmt.Sprintf(
		`SELECT count() FROM (SELECT 1 FROM %s.usage_samples_1m WHERE tenant = ? AND minute >= toDateTime(?, 'UTC') AND minute < toDateTime(?, 'UTC') LIMIT 1)`, s.db),
		tenant, from.UTC().Format(sumTime), to.UTC().Format(sumTime))
	if err != nil {
		return false, err
	}
	defer rows.Close()
	var n uint64
	if rows.Next() {
		if err := rows.Scan(&n); err != nil {
			return false, err
		}
	}
	return n > 0, rows.Err()
}

var ttlDays = regexp.MustCompile(`(?s)\bTTL\b[^\n]*?toIntervalDay\((\d+)\)`)

// applySamplesTTL makes the retention of usage_samples_1m the configured one: MODIFY TTL only when the table's differs, one log line per
// change. With samples off (0 days) the table's TTL is removed, so rows already stored are not deleted by a setting that stopped
// the feed; nothing is ever dropped. The hourly rollup carries no TTL.
func (s *Store) applySamplesTTL(ctx context.Context) error {
	const t = "usage_samples_1m"
	q, ok, err := s.createQuery(ctx, t)
	if err != nil {
		return fmt.Errorf("021: reading %s: %w", t, err)
	}
	if !ok {
		return fmt.Errorf("021: table %s.%s does not exist", s.db, t)
	}
	cur := -1
	if m := ttlDays.FindStringSubmatch(q); m != nil {
		cur, _ = strconv.Atoi(m[1])
	}
	if s.samplesDays == cur || (s.samplesDays == 0 && cur == -1) {
		return nil
	}
	stmt := fmt.Sprintf("ALTER TABLE %s.%s MODIFY TTL minute + toIntervalDay(%d)", s.db, t, s.samplesDays)
	if s.samplesDays == 0 {
		stmt = fmt.Sprintf("ALTER TABLE %s.%s REMOVE TTL", s.db, t)
	}
	if err := s.conn.Exec(ctx, stmt); err != nil {
		return fmt.Errorf("021: %s: %w", t, err)
	}
	s.log.Info("samples retention applied", "table", t, "samplesDays", s.samplesDays)
	return nil
}

// RollupSamples rolls the CLOSED hours of usage_samples_1m up into usage_samples_1h and returns how many hours it covered. It covers
// [start, last closed hour), where start is two hours before the newest rolled hour (a late minute lands in an hour already rolled, and
// re-rolling replaces it) or, with nothing rolled yet, the oldest raw hour. Idempotent: the same call twice leaves the same rows.
func (s *Store) RollupSamples(ctx context.Context, now time.Time) (int, error) {
	if !s.SamplesEnabled() {
		return 0, nil
	}
	end := now.UTC().Truncate(time.Hour)
	var oldest, newest time.Time
	row := func(q string, dst *time.Time) error {
		rows, err := s.conn.Query(ctx, q)
		if err != nil {
			return err
		}
		defer rows.Close()
		if rows.Next() {
			var t time.Time
			if err := rows.Scan(&t); err != nil {
				return err
			}
			*dst = t.UTC()
		}
		return rows.Err()
	}
	// toStartOfHour of an empty table is the epoch: treated as none.
	if err := row(fmt.Sprintf("SELECT toStartOfHour(min(minute)) FROM %s.usage_samples_1m", s.db), &oldest); err != nil {
		return 0, err
	}
	if oldest.Unix() <= 0 {
		return 0, nil
	}
	if err := row(fmt.Sprintf("SELECT max(hour) FROM %s.usage_samples_1h", s.db), &newest); err != nil {
		return 0, err
	}
	start := oldest
	if newest.Unix() > 0 {
		if st := newest.Add(-2 * time.Hour); st.After(start) {
			start = st
		}
	}
	if !start.Before(end) {
		return 0, nil
	}
	// A metric posted in two units within one hour is never added together: only the minutes in the LATEST unit of the hour are rolled
	// (total, peak and minutes count those alone, so the missing minutes show in `minutes`). No conversion (the units are not all known) and
	// no refusal at ingest (one odd sample must not stall a feed); the change is logged, once per hour and metric.
	lo, hi := start.Format(sumTime), end.Format(sumTime)
	if err := s.warnUnitChanges(ctx, lo, hi); err != nil {
		return 0, err
	}
	err := s.conn.Exec(ctx, fmt.Sprintf(
		`INSERT INTO %[1]s.usage_samples_1h (feed, tenant, composition_id, metric, unit, hour, minutes, total, peak, latest, latest_at)
		 SELECT feed, tenant, composition_id, metric, any(unit), h, toUInt32(count()), sum(quantity), max(quantity), argMax(quantity, minute), max(minute)
		   FROM
		   (
		     SELECT feed, tenant, composition_id, metric, unit, minute, quantity, toStartOfHour(minute) AS h,
		            argMax(unit, minute) OVER (PARTITION BY feed, tenant, composition_id, metric, toStartOfHour(minute)) AS latest_unit
		       FROM %[1]s.usage_samples_1m FINAL
		      WHERE minute >= toDateTime(?, 'UTC') AND minute < toDateTime(?, 'UTC')
		   )
		  WHERE unit = latest_unit
		  GROUP BY feed, tenant, composition_id, metric, h`, s.db), lo, hi)
	if err != nil {
		return 0, err
	}
	return int(end.Sub(start) / time.Hour), nil
}

// warnUnitChanges logs each (hour, metric) of [lo, hi) whose minutes carry more than one unit, once per process.
func (s *Store) warnUnitChanges(ctx context.Context, lo, hi string) error {
	rows, err := s.conn.Query(ctx, fmt.Sprintf(
		`SELECT feed, tenant, composition_id, metric, toStartOfHour(minute) AS h, arraySort(groupUniqArray(unit)) AS units
		   FROM %s.usage_samples_1m FINAL WHERE minute >= toDateTime(?, 'UTC') AND minute < toDateTime(?, 'UTC')
		  GROUP BY feed, tenant, composition_id, metric, h HAVING uniqExact(unit) > 1`, s.db), lo, hi)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var feed, tenant, comp, metric string
		var h time.Time
		var units []string
		if err := rows.Scan(&feed, &tenant, &comp, &metric, &h, &units); err != nil {
			return err
		}
		key := feed + "|" + tenant + "|" + metric + "|" + h.UTC().Format(time.RFC3339)
		if _, seen := s.unitWarned.LoadOrStore(key, struct{}{}); !seen {
			s.log.Warn("a metric changed its unit within an hour: only the minutes in the latest unit are rolled up", "feed", feed, "tenant", tenant,
				"metric", metric, "hour", h.UTC().Format(time.RFC3339), "units", units)
		}
	}
	return rows.Err()
}
