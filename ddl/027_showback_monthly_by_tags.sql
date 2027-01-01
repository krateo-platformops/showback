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
    sum(cost)     AS cost,
    groupUniqArrayArray(d.units) AS units,
    -- a month with a day whose hours are not known has no hours: a partial sum would look like the whole
    if(countIf(isNull(d.level_hours)) > 0, NULL, sum(d.level_hours)) AS level_hours
FROM {{database}}.showback_daily_by_tags AS d
GROUP BY month, org, tenant, blueprint, metric, currency, tags
