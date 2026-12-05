# Changelog

## Unreleased

### Breaking

- Write endpoints now require authentication. `POST /v1/usage`, `POST /v1/pricelists` and
  `POST /v1/admin/rerate` need `Authorization: Bearer <ServiceAccount token>` (audience
  `showback`, checked with a Kubernetes TokenReview), and the caller must be listed in the chart's
  `auth.writers` with the `sources` it may write (the whole batch is refused with `403` if any
  record's source is not listed; a record without a source counts as `adapter`) or with
  `admin: true` for price lists and re-rating. Read endpoints are unchanged. Every producer must
  be added to `auth.writers` before upgrading, or its writes get `401`/`403`. `auth.mode: off`
  restores the old behaviour for tests; it is not for production.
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
