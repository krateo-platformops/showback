package store

import (
	"context"
	"fmt"
	"time"
)

// DeriveParams selects the hourly windows to derive from the ledger: those that start in [From, To), hour-aligned by Derive. A window of
// a tenant is derived only when the feed's watermark has passed its end by Grace: feed_state (external, tenant) must hold a
// last_observed_at (status ok) at or after window end + Grace, so a stalled feed never reads as zero and a window is never derived from a
// snapshot that predates it.
type DeriveParams struct {
	From, To time.Time
	Grace    time.Duration
}

// DeriveResult counts what a pass wrote.
type DeriveResult struct {
	// Written is the number of usage rows inserted: new windows, and windows whose quantity changed.
	Written uint64
}

const chTime = "2006-01-02 15:04:05"

// derivedColumns are the usage_records columns a derived row fills, in the order of the candidate SELECT.
const derivedColumns = "record_id, org, tenant, blueprint, resource_id, metric, quantity, unit, window_start, window_end, tags, source, composition_id, blueprint_version, class"

// deriveCandidates is a SELECT of every usage row the ledger yields for the windows [lo, hi) of tenants whose watermark allows them, as it
// would be stored (derivedColumns):
//
//   - managed-resource: per revision interval [max(revision_start, started_at), min(next revision's start, ended_at, +inf)) and per hour W
//     it overlaps, quantity = level x overlap seconds / 3600, the class from the revision's `class` attribute;
//   - composition.active: the same for a composition at level 1;
//   - composition.created: quantity 1 in the hour the composition started.
//
// The row is the unit of record_id, which holds no level and no blueprint_version: one row per record_id, however many ledger intervals
// the hour has. Its quantity is the SUM over the intervals (a disk that grows from 10 to 20 GiB at 10:30 is 15 for the hour; a composition
// that changes version at 10:30 is 1.0, not 0.5), and the columns outside the id (blueprint_version, unit) come from the latest interval
// of the hour (argMax by its start). Without this the hour had several candidates with one id, a ReplacingMergeTree kept one of them,
// and each pass wrote the hour again because the stored value never matched both.
//
// The two lifecycle metrics exist only where a price period covers them (a price for the blueprint or for "*", read from price_periods at
// the time of the pass): no price row, no fee, and no tariff-gap row either. record_id is the id UsageRecord computes for the row (source ledger), so a row has the same id whoever writes it.
func (s *Store) deriveCandidates(lo, hi time.Time, grace time.Duration) string {
	const inf = "toDateTime64('2106-01-01 00:00:00', 3, 'UTC')"
	loU, hiU := lo.UTC().Unix(), hi.UTC().Unix()
	return fmt.Sprintf(`
SELECT
  record_id, org, tenant, blueprint, resource_id, metric, q_sum AS quantity, unit_last AS unit, window_start, window_end,
  mapConcat(tags_last, mapFilter((k, v) -> v != '', map('composition_id', composition_id, 'blueprint_version', version_last, 'class', class))) AS tags,
  'ledger' AS source, composition_id, version_last AS blueprint_version, class
FROM
(
SELECT
  substring(lower(hex(SHA256(concat('ledger', char(0), org, char(0), tenant, char(0), blueprint, char(0), resource_id, char(0), metric, char(0),
    formatDateTime(window_start, '%%Y-%%m-%%dT%%H:%%i:%%SZ', 'UTC'), char(0),
    if(composition_id != '' OR class != '', concat(composition_id, char(0), class, char(0)), ''))))), 1, 32) AS record_id,
  org, tenant, blueprint, resource_id, metric, sum(quantity) AS q_sum, argMax(unit, s_u) AS unit_last, window_start, window_end,
  composition_id, argMax(blueprint_version, s_u) AS version_last, argMax(rtags, s_u) AS tags_last, class
FROM
(
  SELECT org, tenant, blueprint, resource_id, metric, unit, composition_id, blueprint_version, class, rtags, s_u,
         toDateTime64(wsu, 3, 'UTC') AS window_start, toDateTime64(wsu + 3600, 3, 'UTC') AS window_end,
         if(kind = 'created', 1., level * (least(e_u, toFloat64(wsu) + 3600) - greatest(s_u, toFloat64(wsu))) / 3600) AS quantity
  FROM
  (
    SELECT org, tenant, blueprint, blueprint_version, resource_id, if(type = 'composition', 'composition', unit) AS unit, 'interval' AS kind, level, s_u, e_u,
           if(type = 'composition', 'composition.active', metric) AS metric,
           if(type = 'composition', resource_id, composition_id) AS composition_id, class, rtags,
           arrayJoin(range(
             toUInt64(intDiv(toUInt64(greatest(s_u, %[3]d)), 3600) * 3600),
             toUInt64(ceil(least(e_u, %[4]d))), 3600)) AS wsu
    FROM
    (
      SELECT tenant, org, composition_id, resource_id, type, blueprint, blueprint_version, metric, unit,
             if(type = 'composition', 1., quantity) AS level,
             if(type = 'managed-resource', attributes['class'], '') AS class, tags AS rtags,
             toUnixTimestamp64Milli(greatest(revision_start, started_at)) / 1000. AS s_u,
             toUnixTimestamp64Milli(least(if(next_start = toDateTime64(0, 3, 'UTC'), %[1]s, next_start), ifNull(ended_at, %[1]s))) / 1000. AS e_u
      FROM
      (
        SELECT *, leadInFrame(revision_start) OVER (PARTITION BY tenant, resource_id, metric ORDER BY revision_start ASC ROWS BETWEEN CURRENT ROW AND UNBOUNDED FOLLOWING) AS next_start
        FROM %[2]s.resource_revisions FINAL
      )
    )
    WHERE e_u > s_u

    UNION ALL

    SELECT org, tenant, blueprint, blueprint_version, resource_id, 'composition' AS unit, 'created' AS kind, 1. AS level, 0. AS s_u, 0. AS e_u,
           'composition.created' AS metric, resource_id AS composition_id, '' AS class, rtags,
           toUInt64(intDiv(toUInt64(started_u), 3600) * 3600) AS wsu
    FROM
    (
      SELECT tenant, any(org) AS org, resource_id, argMin(blueprint, revision_start) AS blueprint, argMin(blueprint_version, revision_start) AS blueprint_version,
             argMin(tags, revision_start) AS rtags,
             min(toUnixTimestamp64Milli(started_at)) / 1000. AS started_u
      FROM %[2]s.resource_revisions FINAL
      WHERE type = 'composition'
      GROUP BY tenant, resource_id
    )
    WHERE started_u >= %[3]d AND started_u < %[4]d
  ) AS w
  INNER JOIN
  (
    SELECT tenant, toUnixTimestamp64Milli(last_observed_at) / 1000. AS watermark
    FROM %[2]s.feed_state FINAL
    WHERE feed = 'external' AND last_observed_at > toDateTime64(0, 3, 'UTC')
  ) AS wm USING (tenant)
  LEFT JOIN
  (
    SELECT blueprint AS pb, metric AS pm, groupArray((valid_from, valid_to_incl)) AS own
    FROM %[2]s.price_periods WHERE class = '' GROUP BY pb, pm
  ) AS po ON w.blueprint = po.pb AND w.metric = po.pm
  LEFT JOIN
  (
    SELECT metric AS am, groupArray((valid_from, valid_to_incl)) AS any_bp
    FROM %[2]s.price_periods WHERE blueprint = '*' AND class = '' GROUP BY am
  ) AS pa ON w.metric = pa.am
  WHERE wsu >= %[3]d AND wsu < %[4]d AND wsu + 3600 + %[5]d <= wm.watermark
    AND (metric NOT IN ('composition.active', 'composition.created')
         OR arrayExists(p -> p.1 <= toDateTime(wsu) AND toDateTime(wsu) <= p.2, own)
         OR arrayExists(p -> p.1 <= toDateTime(wsu) AND toDateTime(wsu) <= p.2, any_bp))
)
GROUP BY org, tenant, blueprint, resource_id, metric, window_start, window_end, composition_id, class
)`, inf, s.db, loU, hiU, int64(grace.Seconds()))
}

// What counts as already derived is what is rated (showback_records).
//
// Derive turns the ledger into hourly usage rows for the closed windows that start in [From, To). It inserts only what is new or changed
// (a window already derived with the same quantity is not written again), so a pass that finds nothing new writes nothing. The rows are
// rated by the rating view on insert. Windows of a tenant whose feed has not reached them are skipped: the next pass derives them when
// it does. Deterministic record ids make every pass idempotent.
func (s *Store) Derive(ctx context.Context, p DeriveParams) (DeriveResult, error) {
	lo, hi := p.From.UTC().Truncate(time.Hour), p.To.UTC().Truncate(time.Hour)
	if !hi.After(lo) {
		return DeriveResult{}, nil
	}
	cand := s.deriveCandidates(lo, hi, p.Grace)
	count := fmt.Sprintf("SELECT count() FROM %s.usage_records FINAL WHERE source = 'ledger'", s.db)
	var before, after uint64
	if err := s.conn.QueryRow(ctx, count).Scan(&before); err != nil {
		return DeriveResult{}, err
	}
	// "x.record_id = ''": a LEFT JOIN yields the default for a window with no stored row.
	insert := fmt.Sprintf(`INSERT INTO %[1]s.usage_records (%[2]s)
SELECT c.record_id, c.org, c.tenant, c.blueprint, c.resource_id, c.metric, c.quantity, c.unit, c.window_start, c.window_end, c.tags, c.source, c.composition_id, c.blueprint_version, c.class
FROM (%[3]s) AS c
LEFT JOIN
(
  SELECT record_id, quantity AS stored, tags AS stored_tags, blueprint_version AS stored_bv FROM %[1]s.showback_records FINAL
  WHERE window_start >= toDateTime64('%[4]s', 3, 'UTC') AND window_start < toDateTime64('%[5]s', 3, 'UTC')
) AS x ON x.record_id = c.record_id
WHERE x.record_id = '' OR abs(x.stored - c.quantity) > 1e-9 OR x.stored_tags != c.tags OR x.stored_bv != c.blueprint_version`, s.db, derivedColumns, cand, lo.Format(chTime), hi.Format(chTime))
	if err := s.conn.Exec(ctx, insert); err != nil {
		return DeriveResult{}, fmt.Errorf("deriving ledger windows: %w", err)
	}
	// A revision sent again under another class has another record_id (the class is part of the id) for the same resource and hour. Where this
	// pass has a candidate for that resource, metric, composition and hour under a DIFFERENT id, a stored row whose own id is no candidate is
	// superseded: it is set to 0 (usage rows cannot be deleted). A real class change inside the hour keeps both ids, because both are
	// candidates. Only hours with candidates are touched, so a tenant whose feed has not reached the hour, or a lifecycle hour that lost
	// its price, keeps its rows.
	supersede := fmt.Sprintf(`INSERT INTO %[1]s.usage_records (%[2]s)
SELECT record_id, org, tenant, blueprint, resource_id, metric, 0, unit, window_start, window_end, tags, source, composition_id, blueprint_version, class
FROM %[1]s.usage_records FINAL
WHERE source = 'ledger' AND quantity > 0
  AND window_start >= toDateTime64('%[4]s', 3, 'UTC') AND window_start < toDateTime64('%[5]s', 3, 'UTC')
  AND record_id NOT IN (SELECT record_id FROM (%[3]s))
  AND (org, tenant, blueprint, resource_id, composition_id, metric, window_start) IN
      (SELECT org, tenant, blueprint, resource_id, composition_id, metric, window_start FROM (%[3]s))`, s.db, derivedColumns, cand, lo.Format(chTime), hi.Format(chTime))
	if err := s.conn.Exec(ctx, supersede); err != nil {
		return DeriveResult{}, fmt.Errorf("superseding ledger rows of an earlier class: %w", err)
	}
	if err := s.conn.QueryRow(ctx, count).Scan(&after); err != nil {
		return DeriveResult{}, err
	}
	// `after - before` counts new record ids; changed quantities replace in place, so they are not counted. The caller logs a count to
	// show life, not to account.
	res := DeriveResult{}
	if after > before {
		res.Written = after - before
	}
	return res, nil
}

// Remeter re-derives the ledger windows in [from, to) after a ledger correction or an outage longer than the derivation lookback, then
// re-rates the range. Beyond what Derive does, it sets to 0 the derived rows of a reachable window that no longer have a candidate
// (a resource whose end was corrected to an earlier time): usage rows cannot be deleted, a zero row supersedes the stale one. The two
// lifecycle metrics are not zeroed (a window that lost its price must not become a tariff-gap row); a correction of a composition's start
// leaves its stale lifecycle windows until the next price period closes them.
func (s *Store) Remeter(ctx context.Context, from, to time.Time) (DeriveResult, error) {
	grace := s.deriveGrace
	lo, hi := from.UTC().Truncate(time.Hour), to.UTC().Truncate(time.Hour)
	res, err := s.Derive(ctx, DeriveParams{From: lo, To: hi, Grace: grace})
	if err != nil {
		return res, err
	}
	if hi.After(lo) {
		cand := s.deriveCandidates(lo, hi, grace)
		zero := fmt.Sprintf(`INSERT INTO %[1]s.usage_records (%[2]s)
SELECT record_id, org, tenant, blueprint, resource_id, metric, 0, unit, window_start, window_end, tags, source, composition_id, blueprint_version, class
FROM %[1]s.usage_records FINAL
WHERE source = 'ledger' AND quantity > 0
  AND window_start >= toDateTime64('%[4]s', 3, 'UTC') AND window_start < toDateTime64('%[5]s', 3, 'UTC')
  AND metric NOT IN ('composition.active', 'composition.created')
  AND record_id NOT IN (SELECT record_id FROM (%[3]s))
  AND tenant IN (
    SELECT tenant FROM %[1]s.feed_state FINAL
    WHERE feed = 'external' AND last_observed_at > toDateTime64(0, 3, 'UTC')
      AND toUnixTimestamp64Milli(last_observed_at) / 1000. >= toUnixTimestamp64Milli(toDateTime64('%[5]s', 3, 'UTC')) / 1000. + %[6]d)`,
			s.db, derivedColumns, cand, lo.Format(chTime), hi.Format(chTime), int64(grace.Seconds()))
		// A window is zeroed only when its tenant's watermark has passed the END of the whole range (a coarse, safe gate): a tenant that is
		// still catching up keeps its rows until its windows are derivable again.
		if err := s.conn.Exec(ctx, zero); err != nil {
			return res, fmt.Errorf("zeroing stale ledger windows: %w", err)
		}
	}
	// The cut range, not the one asked for: the hours Derive recalculated are the hours that are rerated.
	if err := s.Rerate(ctx, lo, hi); err != nil {
		return res, err
	}
	return res, nil
}
