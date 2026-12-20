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
    class             LowCardinality(String) DEFAULT '',
    -- Pieces (migration 019 adds these to an existing table, appended last). The span of the window this row covers when one process
    -- sampled only part of it (a rollout hands the sampling over). Not in the sorting key, and a field, never a tag. The epoch means
    -- "starts with its window" (piece_start) and "ends with its window" (piece_end): every row from before, and every window one process
    -- covered end to end, reads that. Readers sum rows, so nothing reads these but an operator.
    piece_start       DateTime64(3, 'UTC'),
    piece_end         DateTime64(3, 'UTC')
)
ENGINE = ReplacingMergeTree(ingested_at)
PARTITION BY toYYYYMM(window_start)
ORDER BY (org, tenant, blueprint, metric, resource_id, window_start, record_id)
