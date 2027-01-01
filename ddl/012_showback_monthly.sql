-- Monthly rollup as a plain view over the daily rollup: always consistent with
-- daily, no extra storage, cheap because daily is already pre-aggregated.
CREATE VIEW IF NOT EXISTS {{database}}.showback_monthly
AS
SELECT
    toStartOfMonth(day) AS month,
    org,
    tenant,
    blueprint,
    metric,
    currency,
    sum(quantity) AS quantity,
    sum(cost)     AS cost,
    groupUniqArrayArray(d.units) AS units,
    -- a month with a day whose hours are not known has no hours: a partial sum would look like the whole
    if(countIf(isNull(d.level_hours)) > 0, NULL, sum(d.level_hours)) AS level_hours
FROM {{database}}.showback_daily AS d
GROUP BY month, org, tenant, blueprint, metric, currency
