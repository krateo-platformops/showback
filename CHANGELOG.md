# Changelog

## Unreleased

### Breaking

- The `service` field is renamed `blueprint`: in the `POST /v1/usage` and `POST /v1/pricelists`
  payloads, in the `GET /v1/showback` query parameter and response rows, and in the ClickHouse
  columns of `usage_records`, `price_list`, `price_periods`, `price_dict`, `showback_records`,
  `showback_unrated`, `showback_daily`, `showback_daily_by_tag`, `showback_monthly` and
  `showback_monthly_by_tag`. There is no alias: a payload carrying `service` is answered `400`
  naming `blueprint`, and so is `?service=`. Update every producer (and every reader of the
  rollups) before upgrading.
- Migration 014 rebuilds the tables that have `service` in their sorting key on the first start
  with `MIGRATE=true`; see the README. `record_id` values do not change.

### Added

- In-child telemetry is showback only: usage with `source = 'otel'` is never priced. It is rated
  `showback_only` (cost 0, no price, not in `showback_unrated`), and its quantity stays in the
  rollups. New column `showback_records.rating_status` (`rated`, `unpriced`, `showback_only`).
- A test against a real ClickHouse of the migration (estate with rows, empty estate, second run).
