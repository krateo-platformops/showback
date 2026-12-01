-- Raw usage, contract-emitted by service adapters (normalized UsageRecord shape).
-- ReplacingMergeTree on ingested_at makes re-delivery of the same record_id idempotent.
CREATE TABLE IF NOT EXISTS {{database}}.usage_records
(
    record_id    String,
    org          LowCardinality(String),
    tenant       LowCardinality(String),
    service      LowCardinality(String),
    resource_id  String,
    metric       LowCardinality(String),
    quantity     Float64,
    unit         LowCardinality(String),
    window_start DateTime64(3, 'UTC'),
    window_end   DateTime64(3, 'UTC'),
    tags         Map(LowCardinality(String), String),
    source       LowCardinality(String) DEFAULT 'adapter',
    ingested_at  DateTime64(3, 'UTC') DEFAULT now64(3)
)
ENGINE = ReplacingMergeTree(ingested_at)
PARTITION BY toYYYYMM(window_start)
ORDER BY (org, tenant, service, metric, resource_id, window_start, record_id)
