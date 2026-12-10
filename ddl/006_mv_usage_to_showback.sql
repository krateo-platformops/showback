-- Near-real-time rating: every usage insert is rated with the price valid at
-- window_start (temporal join via the range dictionary). Historization holds
-- across price changes because the lookup key is the usage period, not now().
--
-- Coverage sentinel: price_list_id is required to be non-empty on ingest, so
-- dictGet returning '' means no price period covers window_start. Such rows
-- are written with rated = 0 and cost = NULL (dead-letter, see ddl/007)
-- instead of being silently zero-rated by the dictionary attribute default.
--
-- Usage with source = 'otel' is showback only: it is never priced, whatever the price list
-- holds for its (blueprint, metric). It is written with rated = 0, no price, cost 0 and
-- rating_status 'showback_only' (never NULL, so it is not mistaken for a tariff gap), and
-- the rollups keep its quantity. Every other source is priced as before.
--
-- The same holds for a zero-price tenant (rating.zeroPriceTenants, default sandbox-test: the tenant that blueprint
-- sandbox test runs are metered under): whatever its source, its rows are never priced, never NULL, kept and listed at
-- cost 0 with rating_status 'showback_only', so they never add to any tenant's spend. Pricing is by (blueprint, metric),
-- not by tenant, so a test run of a priced blueprint would otherwise be billed at the normal rate. The list is baked in
-- at creation; a start with another list drops and recreates this view (showback_records is kept, see migrate_016.go),
-- and POST /v1/admin/rerate re-rates a window under the current list.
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
    if(source = 'otel' OR has(CAST({{zero_price_tenants}}, 'Array(String)'), tenant), '', dictGet('{{database}}.price_dict', 'price_list_id', (blueprint, metric), toDateTime(window_start))) AS price_list_id,
    price_list_id != ''                                                                             AS rated,
    if(rated = 1, dictGet('{{database}}.price_dict', 'unit_price', (blueprint, metric), toDateTime(window_start)), 0) AS unit_price,
    if(rated = 1, quantity * unit_price, if(source = 'otel' OR has(CAST({{zero_price_tenants}}, 'Array(String)'), tenant), 0, NULL))                                AS cost,
    if(rated = 1, dictGet('{{database}}.price_dict', 'currency', (blueprint, metric), toDateTime(window_start)), '')  AS currency,
    multiIf(source = 'otel' OR has(CAST({{zero_price_tenants}}, 'Array(String)'), tenant), 'showback_only', rated = 1, 'rated', 'unpriced')                         AS rating_status,
    window_start,
    window_end,
    tags,
    now64(3) AS rated_at
FROM {{database}}.usage_records
