-- Near-real-time rating: every usage insert is rated with the price valid at
-- window_start (temporal join via the range dictionary). Historization holds
-- across price changes because the lookup key is the usage period, not now().
--
-- Coverage sentinel: price_list_id is required to be non-empty on ingest, so
-- dictGet returning '' means no price period covers window_start. Such rows
-- are written with rated = 0 and cost = NULL (dead-letter, see ddl/007)
-- instead of being silently zero-rated by the dictionary attribute default.
CREATE MATERIALIZED VIEW IF NOT EXISTS {{database}}.mv_usage_to_showback
TO {{database}}.showback_records
AS
SELECT
    record_id,
    org,
    tenant,
    blueprint,
    resource_id,
    metric,
    quantity,
    unit,
    dictGet('{{database}}.price_dict', 'price_list_id', (blueprint, metric), toDateTime(window_start)) AS price_list_id,
    price_list_id != ''                                                                             AS rated,
    if(rated = 1, dictGet('{{database}}.price_dict', 'unit_price', (blueprint, metric), toDateTime(window_start)), 0) AS unit_price,
    if(rated = 1, quantity * unit_price, NULL)                                                      AS cost,
    if(rated = 1, dictGet('{{database}}.price_dict', 'currency', (blueprint, metric), toDateTime(window_start)), '')  AS currency,
    window_start,
    window_end,
    tags,
    now64(3) AS rated_at
FROM {{database}}.usage_records
