-- Dedup-aware daily rollup: a REFRESHABLE materialized view (ClickHouse
-- >= 24.12) that periodically recomputes the whole rollup from the
-- DEDUPLICATED rated table (FINAL) and atomically swaps it into
-- showback_daily.
--
-- Why refreshable instead of an insert-time incremental MV: re-delivery of a
-- record_id inserts a second physical row into showback_records; the
-- ReplacingMergeTree collapses it only at merge time, but an insert-time MV
-- has already summed both copies into the rollup and SummingMergeTree keeps
-- summing forever -> permanent double count. Reading FROM ... FINAL at
-- refresh time sums exactly one (the newest) version of every record_id.
--
-- rated = 1 filter: uncovered usage (dead-letter, ddl/007) must not
-- contribute a fake zero cost to totals. Showback-only usage (source 'otel', cost 0, no
-- currency) is kept: its quantity is the point of showing it.
--
-- Freshness: rollups lag ingest by at most the refresh interval;
-- /v1/admin/rerate forces an immediate out-of-schedule refresh.
CREATE MATERIALIZED VIEW IF NOT EXISTS {{database}}.mv_showback_daily
REFRESH EVERY 5 MINUTE
TO {{database}}.showback_daily
AS
SELECT
    toDate(window_start) AS day,
    org,
    tenant,
    blueprint,
    metric,
    currency,
    sum(quantity)             AS quantity,
    sum(assumeNotNull(cost))  AS cost
FROM {{database}}.showback_records FINAL
WHERE rated = 1 OR rating_status = 'showback_only'
GROUP BY day, org, tenant, blueprint, metric, currency
