-- Versioned price list: one row per (blueprint, metric, valid_from) validity period.
-- A price change never mutates history: the open period is closed (valid_to set)
-- and a new period row is inserted. ReplacingMergeTree on updated_at lets the
-- "close the open period" step be a plain re-insert of the same key.
CREATE TABLE IF NOT EXISTS {{database}}.price_list
(
    price_list_id String,
    blueprint     LowCardinality(String),
    metric        LowCardinality(String),
    unit          LowCardinality(String),
    unit_price    Float64,
    currency      LowCardinality(String) DEFAULT 'EUR',
    valid_from    DateTime('UTC'),
    valid_to      DateTime('UTC') DEFAULT toDateTime('2106-02-07 06:28:15', 'UTC'),
    updated_at    DateTime64(3, 'UTC') DEFAULT now64(3)
)
ENGINE = ReplacingMergeTree(updated_at)
ORDER BY (blueprint, metric, valid_from)
