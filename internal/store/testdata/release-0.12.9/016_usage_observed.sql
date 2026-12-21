-- The denominator of the unattributed contract: what a feed saw in a window BEFORE classification, written by
-- POST /v1/observed (feed compute | external | llm). See the `unattributed` view (ddl/017) for the numerator.
CREATE TABLE IF NOT EXISTS {{database}}.usage_observed
(
    feed         LowCardinality(String),
    tenant       LowCardinality(String),
    metric       LowCardinality(String),
    window_start DateTime64(3, 'UTC'),
    window_end   DateTime64(3, 'UTC'),
    quantity     Float64,
    unit         LowCardinality(String),
    source       LowCardinality(String),
    ingested_at  DateTime64(3, 'UTC') DEFAULT now64(3)
)
ENGINE = ReplacingMergeTree(ingested_at)
PARTITION BY toYYYYMM(window_start)
ORDER BY (feed, tenant, metric, window_start)
