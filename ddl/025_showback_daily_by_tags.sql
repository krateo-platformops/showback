-- Daily rollup by the FULL set of a record's own tags (the composition's tags that the ledger carries into a usage row), one row per
-- distinct tag map. Unlike ddl/010 (one row per key, each key a complete partitioning) this table is a PARTITION OF TOTAL SPEND: every
-- record is in exactly one row, so any sum over it, filtered or grouped by any keys, never counts a record twice, and a key a record does
-- not have simply reads as '' (untagged). Several tags at once (environment=prod AND owner=x), and the untagged remainder of every key, come
-- from this one table.
--
-- The platform's own keys (composition_id, blueprint_version, class, basis, registry, storage_class, sandbox_run_id, charge, charge_type, krateo.io/request-defaults,
-- and the marks of the usage collector: cmp.krateo.io/project-row, filled, ended, child)
-- are not tags of the owner and are left out of the map (the list is in ddl/026 and in store.ReservedTagNames and store.CollectorTagKeys; a test keeps them equal).
-- Plain MergeTree, content replaced atomically by the refreshable view (ddl/026), as ddl/008.
-- units: the units of the usage summed in the row (one, unless a metric was sent in several). level_hours: the sum of quantity x window length in
-- hours, NULL for a day that was rolled up before this column existed and whose raw rows are gone.
CREATE TABLE IF NOT EXISTS {{database}}.showback_daily_by_tags
(
    day       Date,
    org       LowCardinality(String),
    tenant    LowCardinality(String),
    blueprint LowCardinality(String),
    metric    LowCardinality(String),
    currency  LowCardinality(String),
    tags      Map(String, String),
    quantity  Float64,
    cost      Float64,
    units       Array(String),
    level_hours Nullable(Float64)
)
ENGINE = MergeTree
PARTITION BY toYYYYMM(day)
ORDER BY (org, tenant, blueprint, metric, currency, day)
