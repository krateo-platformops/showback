-- Monthly per-tag view. Same consumer contract as ddl/010: never sum across
-- different tag_key values (each key is a complete partitioning of spend).
CREATE VIEW IF NOT EXISTS {{database}}.showback_monthly_by_tag
AS
SELECT
    toStartOfMonth(day) AS month,
    org,
    tenant,
    blueprint,
    metric,
    currency,
    tag_key,
    tag_value,
    sum(quantity) AS quantity,
    sum(cost)     AS cost,
    groupUniqArrayArray(d.units) AS units,
    -- a month with a day whose hours are not known has no hours: a partial sum would look like the whole
    if(countIf(isNull(d.level_hours)) > 0, NULL, sum(d.level_hours)) AS level_hours
FROM {{database}}.showback_daily_by_tag AS d
GROUP BY month, org, tenant, blueprint, metric, currency, tag_key, tag_value
