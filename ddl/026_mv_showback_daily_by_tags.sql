-- Refreshable rollup into showback_daily_by_tags: same dedup-aware, retention-aware recompute as ddl/011 (live days recomputed from
-- showback_rated, every other day carried over from the table), grouped by the record's tags without the platform's own keys.
CREATE MATERIALIZED VIEW IF NOT EXISTS {{database}}.mv_showback_daily_by_tags
REFRESH EVERY 5 MINUTE
TO {{database}}.showback_daily_by_tags
AS
WITH if({{raw_months}} = 0, toDate('1970-01-02'), toDate(now() - INTERVAL {{raw_months}} MONTH) + 1) AS live_from
SELECT day, org, tenant, blueprint, metric, currency, utags AS tags, quantity, cost, units, level_hours
FROM
(
    SELECT
        toDate(window_start) AS day,
        org,
        tenant,
        blueprint,
        metric,
        currency,
        -- keys in sorted order: GROUP BY over a Map compares it in stored order, so the same tags in another order would be two rows
        CAST(arraySort(t -> t.1, arrayFilter(t -> NOT has(['basis', 'composition_id', 'blueprint_version', 'registry', 'storage_class', 'class', 'sandbox_run_id', 'charge', 'charge_type', 'krateo.io/request-defaults', 'cmp.krateo.io/project-row', 'cmp.krateo.io/filled', 'cmp.krateo.io/ended', 'cmp.krateo.io/child'], t.1), arrayZip(mapKeys(tags), mapValues(tags)))), 'Map(String, String)') AS utags,
        sum(quantity)             AS quantity,
        sum(assumeNotNull(cost))  AS cost,
        groupUniqArray(toString(r.unit)) AS units,
        CAST(sum(r.quantity * (toUnixTimestamp64Milli(r.window_end) - toUnixTimestamp64Milli(r.window_start)) / 3600000), 'Nullable(Float64)') AS level_hours
    FROM {{database}}.showback_rated AS r
    WHERE window_start >= toDateTime64(live_from, 3, 'UTC') AND (rated = 1 OR rating_status = 'showback_only')
    GROUP BY day, org, tenant, blueprint, metric, currency, utags

    UNION ALL

    SELECT day, org, tenant, blueprint, metric, currency, tags, quantity, cost, units, level_hours
    FROM {{database}}.showback_daily_by_tags
    WHERE day NOT IN (SELECT DISTINCT toDate(window_start) FROM {{database}}.showback_records WHERE window_start >= toDateTime64(live_from, 3, 'UTC'))
)
