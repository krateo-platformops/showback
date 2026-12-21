-- Dead-letter view: usage that no price period covered (rating_status = 'unpriced').
-- Showback-only usage (source 'otel') is unrated by design, not a tariff gap, so it is not here.
-- Operators watch this to detect tariff gaps; fixing them is
-- "add the missing price period, then POST /v1/admin/rerate for the window".
CREATE VIEW IF NOT EXISTS {{database}}.showback_unrated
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
    window_start,
    window_end,
    tags,
    rated_at
FROM {{database}}.showback_records FINAL
WHERE rated = 0 AND rating_status != 'showback_only'
