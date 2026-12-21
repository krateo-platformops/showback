-- Raw usage, contract-emitted by adapters (normalized UsageRecord shape).
-- ReplacingMergeTree on ingested_at makes re-delivery of the same record_id idempotent.
CREATE TABLE IF NOT EXISTS {{database}}.usage_records
(
    record_id    String,
    org          LowCardinality(String),
    tenant       LowCardinality(String),
    blueprint    LowCardinality(String),
    resource_id  String,
    metric       LowCardinality(String),
    quantity     Float64,
    unit         LowCardinality(String),
    window_start DateTime64(3, 'UTC'),
    window_end   DateTime64(3, 'UTC'),
    tags         Map(LowCardinality(String), String),
    source       LowCardinality(String) DEFAULT 'adapter',
    ingested_at  DateTime64(3, 'UTC') DEFAULT now64(3),
    -- Composition-level showback (migration 017 adds these to an existing table, appended last: so a new and a migrated table are identical).
    -- Not in the sorting key. '' = not attributed to a composition / no class; rows from before read ''.
    composition_id    String DEFAULT '',
    blueprint_version LowCardinality(String) DEFAULT '',
    class             LowCardinality(String) DEFAULT ''
)
ENGINE = ReplacingMergeTree(ingested_at)
PARTITION BY toYYYYMM(window_start)
ORDER BY (org, tenant, blueprint, metric, resource_id, window_start, record_id)
