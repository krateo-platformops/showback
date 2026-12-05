-- Dead-letter view: usage that no price period covered (rated = 0).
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
WHERE rated = 0
