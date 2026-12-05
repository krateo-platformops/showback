-- Per-tag refreshable rollup: same dedup-aware full-recompute strategy as
-- ddl/009 (FROM ... FINAL, rated = 1, atomic swap into the target).
-- The tags map is exploded per (tag_key, tag_value); records with no tags
-- fall into the empty-key null bucket so untagged spend stays visible.
CREATE MATERIALIZED VIEW IF NOT EXISTS {{database}}.mv_showback_daily_by_tag
REFRESH EVERY 5 MINUTE
TO {{database}}.showback_daily_by_tag
AS
SELECT
    toDate(window_start) AS day,
    org,
    tenant,
    blueprint,
    metric,
    currency,
    tag.1 AS tag_key,
    tag.2 AS tag_value,
    sum(quantity)             AS quantity,
    sum(assumeNotNull(cost))  AS cost
FROM {{database}}.showback_records FINAL
ARRAY JOIN if(empty(tags), [('', '')], arrayZip(mapKeys(tags), mapValues(tags))) AS tag
WHERE rated = 1 OR rating_status = 'showback_only'
GROUP BY day, org, tenant, blueprint, metric, currency, tag_key, tag_value
