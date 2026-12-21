package store

// Migration 020: raw retention of usage_observed.
//
// usage_observed (the denominator of the unattributed contract, one row per feed window) is raw per-window data like usage_records, and
// had no TTL. It now expires with the same retention, by the same rule (the window start, so a late re-delivery does not extend a row's
// life), through the same idempotent step as migration 015 (applyRawTTL: MODIFY TTL only when the table's TTL differs, one log line
// per change, removed with a retention of 0).
//
// Nothing downstream depends on an expired observed row: the rating view reads usage_records only (ddl/006), the rollups read
// showback_records (ddl/009, ddl/011), and the unattributed view (ddl/017) reads usage_observed for the windows it is asked about, so a
// window past the retention simply has no row in it (its usage rows expire in the same period).

// ttlTables are the tables that carry the raw retention TTL. rawTables (the two that carry the usage columns) is not extended:
// migrations 017 and 019 add usage columns to it.
func ttlTables() []string {
	return append(append([]string{}, rawTables...), "usage_observed", "fence_candidates")
}
