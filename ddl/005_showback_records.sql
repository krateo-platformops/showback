-- Rated records: usage x price valid in the usage period.
-- ReplacingMergeTree on rated_at so a re-delivery/re-rate of a record_id
-- supersedes older rows. Readers that need exact per-record data must read
-- FINAL (the rollup refresh in ddl/009 and 011 does).
--
-- rated = 0 marks usage with no covering price period: cost is NULL (never a
-- silent zero) and the row is surfaced by the showback_unrated dead-letter
-- view (ddl/007) while being excluded from every rollup.
CREATE TABLE IF NOT EXISTS {{database}}.showback_records
(
    record_id     String,
    org           LowCardinality(String),
    tenant        LowCardinality(String),
    blueprint     LowCardinality(String),
    resource_id   String,
    metric        LowCardinality(String),
    quantity      Float64,
    unit          LowCardinality(String),
    unit_price    Float64,
    cost          Nullable(Float64),
    currency      LowCardinality(String),
    price_list_id String,
    rated         UInt8,
    window_start  DateTime64(3, 'UTC'),
    window_end    DateTime64(3, 'UTC'),
    tags          Map(LowCardinality(String), String),
    rated_at      DateTime64(3, 'UTC')
)
ENGINE = ReplacingMergeTree(rated_at)
PARTITION BY toYYYYMM(window_start)
ORDER BY (org, tenant, blueprint, metric, resource_id, window_start, record_id)
