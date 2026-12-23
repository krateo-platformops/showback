-- Monthly view over the daily per-tag-set rollup (ddl/025); the same partition of total spend, see there.
CREATE VIEW IF NOT EXISTS {{database}}.showback_monthly_by_tags
AS
SELECT
    toStartOfMonth(day) AS month,
    org,
    tenant,
    blueprint,
    metric,
    currency,
    tags,
    sum(quantity) AS quantity,
    sum(cost)     AS cost
FROM {{database}}.showback_daily_by_tags
GROUP BY month, org, tenant, blueprint, metric, currency, tags
