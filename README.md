# showback

Agnostic showback/rating engine over ClickHouse: contract-emitted usage
records x versioned price lists, applied identically to every blueprint.

The engine is a **generic mechanism**. Actual tariffs, blueprint names and
metrics are external configuration owned by whoever assembles a platform on
top of it — this repo only ships placeholder examples.

## How it works

All rating happens **inside ClickHouse** (the same data plane already used
for observability); the Go service is a thin ingest/query layer plus
schema migration.

```
UsageRecord ──POST /v1/usage──▶ usage_records (ReplacingMergeTree, dedup by record_id)
                                    │  (insert-time materialized view, reading the
                                    │   versioned price_list through price_periods:
                                    │   temporal lookup on window_start)
                                    ▼
                             showback_records (ReplacingMergeTree; rated=0 ⇒ showback_unrated)
                                    │  refreshable MVs: periodic full recompute
                                    │  over showback_records FINAL, atomic swap
                                    ├──▶ showback_daily ──────▶ showback_monthly (view)
                                    └──▶ showback_daily_by_tag ▶ showback_monthly_by_tag (view)
                                         (tags map exploded; untagged = '' null bucket)
```

- **Versioned price list** (`ddl/002`): one row per `(blueprint, metric,
  valid_from)` validity period with **half-open** `[valid_from, valid_to)`
  semantics — a period ends exactly where the next one starts. A price change
  never mutates history: the open period is closed and a new period row is
  inserted. The `price_periods` view (`ddl/003`) deduplicates (`FINAL`) and
  exposes `valid_to - 1s` as the inclusive upper bound, so a window starting
  exactly at a change instant rates at the **new** price (boundaries at second
  granularity).
- **Rating** (`ddl/006`): a materialized view rates every inserted usage
  record with the price valid **in the usage period**, read from
  `price_periods` at the moment of the insert (most specific first: blueprint
  and class, blueprint, `*` and class, `*`; of the periods that cover the
  window the one with the latest `valid_from` wins), so historization holds
  across price changes and a price written just before a usage row applies to
  it at once. Nothing is loaded in advance and no object of the database
  connects anywhere, so none of them holds a credential. Usage with **no
  covering price period is never silently zero-rated**: it is written with
  `rated = 0` and `cost = NULL`, excluded from every rollup, and surfaced by
  the `showback_unrated` dead-letter view (`ddl/007`) — fix the tariff gap,
  then re-rate the window.
- **Per-tag showback** (`ddl/010-011`): the `tags` map is exploded per
  `(tag_key, tag_value)`; untagged usage lands in the `''` null bucket.
  **Contract: each `tag_key` is a complete partitioning of total spend** (a
  record with N tag keys appears under each of its N keys). Never sum rows
  across different tag keys — pin one `tagKey` per widget, or group by it.
- **Rollups** (`ddl/008-013`): the daily rollups are **refreshable
  materialized views** (ClickHouse ≥ 24.12) — every refresh recomputes the
  rollup from the **deduplicated** rated table (`FROM showback_records
  FINAL`) and atomically swaps it in. This makes re-delivery of a
  `recordId` idempotent end-to-end: an insert-time incremental rollup would
  sum the duplicate before the ReplacingMergeTree collapses it, permanently
  double-counting. Trade-off: rollups lag ingest by at most the refresh
  interval (5 min); `showback_records` stays near-real-time. Monthly rollups
  are plain views over daily.
- **Re-rating**: `POST /v1/admin/rerate?from=&to=` re-feeds deduplicated raw
  usage through the rating MV (newer `rated_at` supersedes), collapses
  superseded rows (`OPTIMIZE ... FINAL`), then forces and awaits an
  out-of-schedule rollup refresh — rollups are consistent when the call
  returns, with no DELETE mutations anywhere.

## API

| Method | Path | Description |
|---|---|---|
| `POST` | `/v1/usage` | Ingest UsageRecords (object or array). Idempotent: `recordId` defaults to a deterministic hash of the usage window **and its source** (`source`, org, tenant, blueprint, resource, metric, window start), so two sources never collide on one window. |
| `POST` | `/v1/pricelists` | Upsert price periods; closes overlapping open periods. The next usage row is rated with them. |
| `GET` | `/v1/pricelists` | List price periods. Needs a reader token (see [Read authorization](#read-authorization-breaking-since-the-composition-level-pages)). |
| `GET` | `/v1/tags` | The tag keys and values found in a range (`from`, `to`, `tenant`, `blueprint`, `metric`), with the spend each carries. Read like `/v1/showback`. The platform's own keys are not in it (the marks of the usage collector, `cmp.krateo.io/project-row`, `filled`, `ended` and `child`, among them), and a read over several tags refuses them; `/v1/showback` with one of them as its single `tagKey` still answers; `cmp.krateo.io/openstack-project` is in it. |
| `GET` | `/v1/showback` | Query rollups; name one `tenant` or send a reader token. Params: `org`, `tenant`, `blueprint`, `metric`, `from`, `to`, `granularity=daily\|monthly`, `tagKey` (`*` = all keys, `untagged` = null bucket), `tagValue`. With `tagKey=*` never sum the returned rows across different `tagKey` values (each key is a complete partitioning of spend). With one `tagKey` the rows are that key's values plus its remainder (`untagged: true`, empty `tagValue`): together the total. Several tags: `tag=key:value` (repeated, ANDed) and `tagKey` (repeated, group by) read a rollup where each record is in one row (`tags`, `untaggedKeys`), so any sum is exact. Each row also says what was used as a person reads it: `usage` and `usageUnit` (see [Usage as people read it](#usage-as-people-read-it)). |
| `POST` | `/v1/admin/rerate` | Recompute a window (`from`, `to` required). |
| `POST` | `/v1/admin/remeter` | Re-derive the ledger windows of a range (`from`, `to` required), then re-rate it. Admin writers only. See [Derivation](#derivation-and-the-checker). |
| `POST` | `/v1/resources` | Post resource-ledger revisions (`{"revisions": [...]}`), source `ledger-reader`. See [Composition-level showback](#composition-level-showback). |
| `GET` | `/v1/resources?tenant=<t>&open=true` | The open ledger rows of a tenant (`{"items": [...]}`), readable by the `ledger-reader` writer. |
| `GET` | `/v1/resources?tenant=<t>&composition_id=<id>` | Page read: one composition's own resource and every resource it owns, current **and ended** (newest revision of each). `type=composition` instead of `composition_id` lists the tenant's compositions. `tenant` is required, once. No token, `tenant` required (see Read authorization). |
| `GET` | `/v1/composition-items?tenant=<t>&composition_id=<id>&from&to` | Page read: what one composition amounted to over `[from, to)` (RFC3339 or `YYYY-MM-DD`, at most 400 days): per `(metric, class)` the quantity, `unitPrice`, `cost` and a `status` (`priced`, `unpriced` with `cost: null`, or `showback_only`). Read from the deduplicated rated records. |
| `GET` | `/v1/feeds[?tenant=<t>]` | Page read: the freshness of every feed of the tenant (every tenant when none is named, with a reader token): `stale`, the failure `class` (`unreachable`, `unauthorized`, `forbidden_kind`, `no_credential`, `never_observed` or `silent`), `lastObservedAt`, `ageSeconds`, `limitSeconds`. Judged by the checker's limits (`CHECKER_STALE_*`, `CHECKER_NEVER_AFTER`), so the page and the alert agree. |
| `GET` | `/v1/coverage?from=&to=[&tenant=<t>]` | Page read: how much of the period the **compute** feed measured (the external ledger is event based and the llm feed per call: no windows to miss). `measured` = distinct window starts of `compute.cpu`; `expected` = the window slots from the latest of `from`, the tenant's first window and the oldest day the raw retention keeps, to the earliest of `to` and now minus 15 minutes (a retired tenant: its last window); `missingSeconds` = expected minus measured. The tenant starts at the earlier of its first heartbeat and its first measured window; a retired tenant ends at its newest measured window (so a gap right before the removal is not seen; and a tenant whose name comes back later has the gap between its two lives counted as missing: not solved here). A changed window length is counted per length in seconds on the grid of the smallest. Before the oldest day kept `unknownBefore` names the day and nothing is counted; more measured than expected is never clipped: a `500` with a tenant named, and across tenants that tenant alone is marked `inconsistent` without figures while the others keep theirs. Nothing is estimated and no cost changes. `useNotMeasuredSeconds` (per tenant and in total) is measured time in which use is billed and not every program had a figure: windows with a `compute.cpu` record tagged `basis` `some` or `none`, each counted once; 0 where nothing tags them so. Without a tenant (admin token) the range is at most 31 days. |
| `GET` | `/v1/unattributed?from&to[&tenant=<t>]` | Page read: the lines of the unattributed view over the closed windows of `[from, to)` (RFC3339, at most 7 days) where what a feed observed and what was attributed differ by more than float noise. |
| `GET` | `/v1/utilization?(range=1h\|1d\|7d\|30d \| from&to)[&tenant=<t>][&composition_id=<id> \| by=composition][&bucket=1m\|5m\|1h\|1d][&source=windows\|samples][&series=true\|false]` | Page read: utilization over a range, see [Utilization](#utilization). Per metric the average, peak and latest of the stored windows, and (with a tenant named) the series per bucket. A tenant named: no token (the tenant RESTAction guard pins it). No tenant: the signed-in admin's token. |
| `GET` | `/v1/credit?tenant=<t>` | Page read: the tenant's AI credit from the credit state ConfigMap (`CREDIT_STATE_NAMESPACE`, `CREDIT_STATE_NAME`, `CREDIT_STATE_CACHE_TTL` (10s); the chart sets them with `portal.composition`): `{plan, state, reason?, allowanceUsd, spentUsd, windowStart, windowEnd, checkedAt}`, `state` being `active` or `suspended` (any state the enforcer writes that is not `active` reads as suspended). The tenant is the tenant label's value or the namespace name. No entry, or no ConfigMap: `{"state":"unmetered"}` with `200` (no credit applies). An entry that is not valid JSON of the documented types: `502`, with nothing of it in the answer. Unknown fields are ignored. Per tenant only (`tenant` is required, once, `400` otherwise) and, like the other tenant reads, no token: the tenant RESTAction guard pins the path. `503` when no ConfigMap is configured. |
| `POST` | `/v1/observed` | Post observed denominators (`{"rows": [...]}`), source `ledger-reader`. |
| `POST` | `/v1/heartbeat` | Report a feed's state for a tenant, source `ledger-reader`; only `ok` advances the watermark. |
| `GET` | `/openapi.json` | The OpenAPI 3.1 description of every route of this API (see [OpenAPI](#openapi)). Public, like `/healthz`: it lists routes and parameters and holds no data. |
| `GET` | `/healthz`, `/readyz` | Probes. `/healthz` is `200` as soon as the process serves, also while it waits for ClickHouse (liveness: a pod that is correctly waiting is not killed). `/readyz` is `503` until ClickHouse answers and the schema is migrated, and again if ClickHouse stops answering. Until then every other endpoint answers `503`. See [Start-up](#start-up). |

Snowplow widgets consume `GET /v1/showback` through a `RESTAction`
(see `examples/restaction-showback-monthly.yaml`).

Write endpoints (`POST /v1/usage`, `POST /v1/pricelists`, `POST /v1/admin/rerate`, `POST /v1/resources`, `POST /v1/observed`, `POST /v1/heartbeat`, and the read `GET /v1/resources`) require a
ServiceAccount token and a matching writer entry: see [Write authorization](#write-authorization).
### Read authorization (breaking since the composition-level pages)

A read that names **exactly one tenant** (`tenant=<name>`, given once) needs no token, as before: the guard policy pins a tenant's own RESTAction to
its tenant, and `networkPolicy.ingress` restricts who can open a connection. A read that names **no tenant** (`tenant` absent or empty) reads every
tenant, and now needs the **signed-in user's JWT**, the one the platform's authn issued, as `Authorization: Bearer`. showback verifies its signature
against the issuer's published key and answers only when the token is a **person's** (`principal` is `human`, no `act` claim) and its groups include one of
`auth.adminGroups`. This covers `GET /v1/showback`,
`GET /v1/feeds`, `GET /v1/unattributed` and `GET /v1/pricelists` (the price list belongs to no tenant, so it is always a read across tenants).
Without a token, or with one that does not verify (wrong signature, an algorithm that is not allowed, never `none`; another issuer or audience;
expired or not yet valid), the answer is `401`; with a valid token of a user in no admin group, or that is not a person's (below), it is `403`; `tenant` given twice is `400`, with or
without a token. `GET /v1/composition-items` and the composition modes of `GET /v1/resources` always require `tenant`;
`GET /v1/resources?...&open=true` is the `ledger-reader` writer's alone; `GET /v1/usage/sum` is unchanged. `auth.mode=off` (tests only) checks nothing.
With `auth.adminGroups` and `auth.jwt` unset (the default) nobody reads across tenants.

**Breaking** for anyone calling `GET /v1/showback`, `/v1/feeds`, `/v1/unattributed` or `/v1/pricelists` without a tenant and without a token: send an
admin's JWT, or name the tenant. A ServiceAccount token is not accepted for a read across tenants. The sample RESTAction in `examples/` reads
across tenants and needs `exportJwt: true` for that reason.

Configuration, with no default that names a cluster (`auth.jwt` and `auth.adminGroups` in the chart; the service reads `AUTH_JWT_JWKS_URL` or
`AUTH_JWT_PUBLIC_KEY` (exactly one), `AUTH_JWT_ISSUER`, `AUTH_JWT_AUDIENCE` (optional), `AUTH_JWT_GROUPS_CLAIM` (default `groups`),
`AUTH_JWT_REQUIRE_PRINCIPAL` (default `human`), `AUTH_JWT_ALGS` (default `["RS256"]`; RS256, RS384, RS512), `AUTH_JWT_JWKS_TTL` (default 5m) and
`AUTH_ADMIN_GROUPS`; the chart refuses a partial setting). For the platform's authn: the algorithm is RS256 and the header carries a `kid`; the JWKS is
at `/.well-known/jwks.json` on authn's service port (`auth.jwt.jwksUrl` is a value you set; http is accepted only for a cluster-local Service host, e.g. `http://authn.krateo-system.svc:8082/.well-known/jwks.json`); `issuer` is `krateo.io`
(set it in your values, it is not a default in the code); the groups claim is `groups`, an array of strings.

- **Audience is optional.** authn issues tokens with no `aud`. With `auth.jwt.audience` empty (authn's case) the claim is not checked at all; when set,
  the token must carry it, and a token without it or with another is refused.
- **Principal.** authn's `principal` claim is `human` for a person's sign-in, `service` for authn's own token to snowplow (exactly what snowplow's
  background calls, a prewarm for instance, carry), and `agent`, `controller` or `service` for ServiceAccount logins; it is absent on tokens from authn
  before 0.39.0. A read across tenants requires `principal == auth.jwt.requirePrincipal` (default `human`) **and** an admin group: a `service` token with
  admin groups, a token with no principal, and an agent are `403`. `requirePrincipal: ""` turns the check off.
- **Delegation.** A token with an `act` claim (an agent acting on a user's behalf) is refused (`403`) for reads across tenants, whatever its principal and
  groups: delegation does not carry admin-wide cost reads.

A JWKS URL must be `https://`, or `http://` only when its hostname ends in `.svc` or `.svc.cluster.local` (case-insensitive, exact suffix: `evil.svc.example.com` is refused, the port is free); the chart refuses anything else at render and the service refuses to start. The JWKS is fetched, cached, refetched for an unknown key id at most every 30 seconds, and the last good set keeps verifying through an
outage of the key endpoint. The JWT is the requester's, and valid at snowplow until it expires: showback never logs it (nor anything derived from it,
the subject included), stores it or puts any part of it in an error or a response.

**A CA for the JWKS call (optional).** For an `https://` JWKS URL whose certificate comes from a private CA, `auth.jwt.caBundle` (`configMap`, `key`, default `ca.crt`; the same shape as identity-lifecycle's `authn.caBundle`) names a ConfigMap in the release namespace that holds that CA. Give the **public CA certificate only** (for example the ConfigMap a trust-manager Bundle publishes), never a Secret and never the CA's own Secret, which holds the private key. The service trusts the system roots **plus** that CA (`AUTH_JWT_CA_FILE`; TLS 1.2 or higher; verification is never skipped, and a redirect to anything but `https://` is refused) and reads the file again for every key-set fetch, so a renewed CA is picked up without a restart once the mounted ConfigMap has been updated (about a minute). An unreadable file or one without a certificate stops the service at start with a message naming the file; if it goes bad later, the last good CA stays in use and the problem is logged with the time since which it is unusable, again at most once an hour while it lasts. The chart refuses a `caBundle` with a `jwksUrl` that is not `https://`, and mounts it as a directory (a single-file mount would never show a replaced ConfigMap). With a CA set the call uses its own transport, which does not follow `HTTPS_PROXY`/`NO_PROXY` from the environment (without a CA the default client does); it is meant for a Service inside the cluster. Empty (the default) renders exactly what it rendered before.

**The platform pages.** The RESTActions in `tenantView.namespace` (`showback-platform` and the admin page's) have `exportJwt: true` on their showback
stages and call showback through `showback-endpoint`, an Endpoint Secret that holds only the server URL: snowplow then forwards the requester's own
authn JWT, unchanged. A call snowplow makes in the background (a prewarm) carries snowplow's own identity or no token, and is refused: that identity
is in no admin group (`403` or `401`), and snowplow keeps its good cached answer. The response is fetched with the requester's token, but cached
and gated by snowplow's RBAC on the RESTAction, which only platform admins can read. The guard policy refuses `exportJwt` in any RESTAction outside
`tenantView.namespace`, except on a stage whose `endpointRef` is a literal `namespace/name` listed in `tenantView.exportJwtEndpoints` (default: the portal's
event feed, `krateo-system/sse-proxy-internal-endpoint`, which authorizes with the caller's own token); a templated ref, an unlisted one and the showback endpoint are refused. Nothing else is rendered for this: no ServiceAccount, no token Secret.

The page reads (`GET /v1/feeds`, `GET /v1/unattributed`, `GET /v1/composition-items` and the composition modes of `GET /v1/resources`) have strict
parameters (nothing unknown, each given once, so a second `tenant` can never be smuggled in behind the pinned one). A tenant's page reaches them only
through a RESTAction in its own namespace that the guard policy pins to its tenant
([The composition-level pages](#the-composition-level-pages-portalcomposition)).

### OpenAPI

`GET /openapi.json` answers the description of the whole HTTP API: every route, its query parameters, the body of a write, the answers and, in
`x-access`, who may call it (`public`, `tenant`, `tenant-or-admin-token`, `admin-token`, `reader`, `writer`, `admin-writer`, `ledger-reader`,
`tenant-or-ledger-reader`: the words are defined in `internal/handlers/routes.go` and mean what the sections above say). The document is
`internal/handlers/openapi.json`, embedded in the binary. It describes what the code does; it changes no rule. It needs no token, like `/healthz`,
because it names routes and parameters and no tenant's data; like every route except the probes it answers `503` while the service waits for ClickHouse.

The routes are one table (`routes.go`), and that table is the only place a route is registered. `routes_test.go` compares it with the document in
both directions (a route in the code and not in the document fails, an operation in the document and not in the code fails, and so does a
different `x-access` word), refuses any call of `HandleFunc` or `Handle` outside it, and carries planted controls: an extra route in the table, an
extra operation in the document, a route removed from either side and a second registration beside the table must each be reported. Adding a route
therefore means adding its row and its operation in the same change.

### Reserved blueprint names

Blueprint names starting with `_` are reserved for platform use: `_platform` and `_unattributed`
(host metering that belongs to no blueprint) and `_gateway` (LLM gateway spend). A Helm chart name
cannot start with `_`, so these never collide with a real blueprint. showback does not enforce this:
validation is unchanged (an empty blueprint is rejected, any other value is accepted), so the
convention is the producers' to keep.

### Raw usage sum

`GET /v1/usage/sum?tenant=<t>&metric=<m>&from=<RFC3339>&to=<RFC3339>[&source=<s>]` returns the
exact total of raw usage, independent of pricing (a usage cap reads it, where the priced rollups
would round to whole days, lag by up to five minutes, and read an unpriced metric as zero):

```json
{"tenant":"acme","metric":"llm_cost_usd","source":"gateway","from":"2026-01-01T00:00:00Z","to":"2026-01-02T00:00:00Z","quantity":2.25,"unit":"usd","records":3}
```

- Summed over `usage_records` read with `FINAL`: a record delivered again (same `recordId`) counts
  once, as its newest version. Records are selected by their window start in `[from, to)`
  (millisecond precision); usage without a price counts like any other.
- `tenant`, `metric`, `from`, `to` are required; `source` is optional (empty = every source).
  `from`/`to` are RFC3339, `from` < `to`, at most 400 days apart. Unknown or repeated parameters are
  `400`. If the records of the range have different units there is no single total: `409`.
- **Authenticated from the start**, like the writes: `401` without a valid token, `403` for a user not
  listed in `auth.readers` or asking for a metric it is not listed for:

```yaml
auth:
  readers:
    - user: system:serviceaccount:<ns>:<sa>
      metrics: [llm_cost_usd]      # or ["*"]
```

The other read endpoints (`GET /v1/showback`, `GET /v1/pricelists`) are unchanged.

### Observed sum

`GET /v1/observed/sum?tenant=<t>&metric=<m>&from=<RFC3339>&to=<RFC3339>[&feed=<compute|external|llm>]` returns the exact total of the observed rows
(`usage_observed`, what a feed saw in each window before classification: see `POST /v1/observed`), for example the number of LLM calls that had no price:

```json
{"tenant":"acme","metric":"llm_unpriced_requests","feed":"llm","from":"2026-01-01T00:00:00Z","to":"2026-01-02T00:00:00Z","quantity":3,"unit":"requests","rows":2}
```

- Read with `FINAL`: a row sent again (same feed, tenant, metric, window and piece) counts once, as its newest version; the pieces of one window are summed.
  Rows are selected by their window start in `[from, to)`. No row in the range is `200` with `quantity` 0 and `rows` 0; different units is `409`.
- The caller rule and the parameter checks are those of `GET /v1/usage/sum` (`401`, `403` for a user that is not a reader or may not read the metric,
  `400` for anything unknown, repeated or out of range); the metric is checked by name, so list `llm_unpriced_requests` under `auth.readers`. The optional filter is `feed`.
- The rows are kept for the raw retention of `usage_observed` (migration 020); an older range sums only what is left.

### Why a request was refused

Every refusal (a `401` or a `403`, on a write, on `GET /v1/usage/sum`, on a read across tenants) is logged at warning level with one structured field,
`reason`, a value of this fixed set, so that an operator can tell a client that sends no token from one whose token expired without seeing the token.
The status code and the response body do not change and do not name it. The log line also carries the request path (and, on the write and
`usage/sum` refusals that already did, the writer's user name and the source or metric). It never carries the token, the subject, an e-mail address, a
claim or a group name of a signed-in user.

`401`: `no_token`, `token_rejected` (the cluster's TokenReview did not authenticate it for the audience), `jwt_not_configured` (a read across tenants,
with `auth.jwt` or `auth.adminGroups` unset), `malformed_token`, `alg_not_allowed`, `key_set_unavailable`, `unknown_key`, `bad_signature`,
`wrong_issuer`, `wrong_audience`, `no_expiry`, `expired`, `not_yet_valid`.
`403`: `not_admin_group` (a person in none of the admin groups), `not_a_person` (the `principal` claim is not the required one), `delegated` (an `act`
claim: someone acts on the subject's behalf), `not_admin_writer`, `not_reader`, `metric_not_readable`, `source_not_permitted`.

### Write authorization

Every write needs `Authorization: Bearer <token>`, a ServiceAccount token issued for the
audience `showback` (a projected token, `audience: showback`). showback validates it with a
Kubernetes `TokenReview` (the chart binds the built-in `system:auth-delegator` ClusterRole to
its ServiceAccount) and caches a positive answer for at most 60 s, keyed by the token's hash.
Tokens are never logged.

- no token, an invalid one, or one for another audience: `401`
- the API server cannot be asked: `503` (retryable, not a verdict)
- authenticated but not allowed: `403`

What a caller may write comes from a static map in the chart values:

```yaml
auth:
  writers:
    - user: system:serviceaccount:krateo-system:cmp-usage-collector
      sources: [cmp-usage-collector]
      admin: false
    - user: system:serviceaccount:krateo-system:ops
      admin: true
```

- `POST /v1/usage`: the `source` of every record must be in the caller's `sources`, or the whole
  batch is refused with `403` naming the first offending source and nothing is stored. A record
  without a `source` is stored as `adapter`, so it needs `adapter` in the list like any other.
- `POST /v1/pricelists` and `POST /v1/admin/rerate` need `admin: true`.
- `POST /v1/resources`, `GET /v1/resources`, `POST /v1/observed` and `POST /v1/heartbeat` need the source `ledger-reader` in the caller's `sources`
  (the rows carry no `source` of their own; showback stamps it).
- The sources `ledger` (rows derived from the resource ledger) and `charge` (rows of a Charge) are written by showback itself: a writer entry
  that lists them is refused at start (and by the chart's schema), so no HTTP caller can write them.
- A source in `sources` that is not a built-in name (`gateway`, `ledger-reader`, `host-meter`, `adapter`) but looks like a typo of one (`ledger_reader`,
  `Ledger-Reader`, `gatewy`) is logged as a warning at start, naming the writer and the likely name. Sources stay open and nothing is refused.
- A caller not listed is `403` everywhere. An empty `writers` list refuses every write.

`auth.mode` is `enforce` (default) or `off`. `off` switches authentication and authorization off
for the write endpoints; it exists for the tests' legacy path only and is **not for production**:
any pod that can reach the Service could then write any source, blueprint or tenant.
Env: `AUTH_MODE`, `AUTH_AUDIENCE` (`showback`), `AUTH_CACHE_TTL` (`60s`, max `60s`),
`AUTH_WRITERS` (JSON array of `{user, sources, admin}`; the chart renders it).

### Price list format

`POST /v1/pricelists` takes one price entry or an array of them. Unknown fields are
rejected (`400`), so a misspelt field cannot load as a zero price.

| Field | Required | Meaning |
|---|---|---|
| `priceListId` | yes | Which price list version this period belongs to. |
| `blueprint`, `metric` | yes | The usage this price rates: matched against `UsageRecord.blueprint` and `.metric`. `blueprint` `*` prices the metric for every blueprint. |
| `class` | no | The class this price applies to (matched against `UsageRecord.class`); omitted or `""` is the metric's default price. See [Class-aware pricing](#class-aware-pricing). |
| `unit` | yes | Free text, stored and listed, never used in rating. Write it as what one `unitPrice` buys. |
| `unitPrice` | yes | `>= 0`. Each usage record costs `quantity × unitPrice`: the price is per record, so for a metric sampled every 5 minutes it is the price of one unit held for 5 minutes. |
| `currency` | no | Default `EUR`. Rollups are per currency. |
| `validFrom` | yes | RFC3339. The period is half-open, `[validFrom, validTo)`. |
| `validTo` | no | RFC3339, after `validFrom`. Omitted means open-ended. |

Posting a period whose `validFrom` falls inside an open period of the same
`(blueprint, metric, class)` closes that one at the new `validFrom`. Posting an existing
`(blueprint, metric, class, validFrom)` again replaces it, including its `validTo`: to make
re-posting a whole price history idempotent, give every period but the last its `validTo`.

### Usage as people read it

`quantity` is what rating multiplies by the price. The pages, their export and the API fields `usage`, `usageUnit` and `usageState` say what was used:

- **A level** (cores, GiB, a running server) is shown as hours: every record counts as its quantity times the length of its window, so 2 cores held
  for 3 hours are 6 core-hours, whatever the sampling interval. A piece of a window counts with the whole window's length, because its quantity is
  already its share of it.
- **A counted thing** (requests, an amount of money) is the sum itself, with its unit.
- Which of the two a metric is comes from `usageMetrics` in the values. It has every metric cmp-usage-collector sends; add the metrics of your own
  sources. A metric a MeterDefinition measures is a level and needs no entry.

`usageState` is `ok`, or says why there is no `usage`, and the page writes it in the quantity's place. The cost is shown in every case.

| `usageState` | On the page | When |
|---|---|---|
| `unit-not-set` | unit not set | the metric is not in `usageMetrics` and not in the resource ledger, or its records carry no unit |
| `mixed-units` | different units | the records carry several units, which are never added |
| `not-available` | not available for this day (a month: not complete for this month) | the hours were not kept for a day whose raw records have expired (`retention.rawMonths`); a month with such a day shows no partial sum |

The page of one composition shows the **average price**: the cost divided by the usage of the period, for example `0.05 USD per core-hour`. It is an
average because a price can change within the period. `GET /v1/composition-items` has it as `usagePrice`; `unitPrice` stays the cost per stored quantity.

### Class-aware pricing

**Pieces of a window.** A usage record may carry `piece_start` and `piece_end` (optional; RFC 3339, inside the window): the span of the window
it covers when one process sampled only part of it (a rollout hands the sampling over from one pod to the next). `quantity` is the integral over
the span divided by the whole window length, the `record_id` differs per piece (so a piece is its own row and a re-post of it replaces it), and
every reader sums rows, so the pieces of a window add up to its value. Absent means "starts with its window" (`piece_start`) and "ends with it"
(`piece_end`); both are stored as columns of `usage_records` and `showback_records` (the epoch for absent), never as tags, so per-tag rollups show
no piece key. A record without them is exactly what it was. `GET /v1/capabilities` (public) answers `{"usagePieces": true}`; a showback that predates pieces answers 404, which is how a writer learns it must not send them. `POST /v1/observed` rows take `piece_start` for the same reason.

**Lease epoch.** A usage record may carry its sampler's tenure of the sampling Lease: `piece_epoch` (the Lease's `leaseTransitions` when the sampler acquired it), `piece_lease` (`<namespace>/<name>`) and `piece_lease_at` (the Lease's creation time, Unix seconds); the three are sent together or not at all. Where two pieces of one series (same org, tenant, source, blueprint, resource, metric, composition and class) and one window overlap (a holder frozen past the lease duration finishing a poll after its successor took over), the piece of the lower tenure is rated only for the part no higher tenure covers; the higher one is rated whole, and a fully covered piece is rated 0. Tenures are ordered by `(piece_lease_at, piece_epoch)`, so a Lease deleted and recreated (count back at 0) is newer than the one before, and are compared only within one `piece_lease`: two meters that hold different Leases (the child reader and the sandbox meter) never trim each other, and a piece of one series never trims another. The fence is applied when rated rows are read (views `showback_fence` and `showback_rated`; the rollups and the composition page read through them), never at insert and never stored, so there is no window in which a reader sees an unfenced value and no horizon; a small index (`fence_candidates`, fed at insert) names the windows that have more than one tenure so the view reads `usage_records` only for those. `usage_records` keeps every piece as posted; `showback_unrated` lists tariff gaps from the stored rows on purpose. `GET /v1/capabilities` answers `usagePieceEpoch: true`; a writer that sends an epoch must refuse to start against a showback that does not. Two documented properties: the spans of two tenures come from each sampler pod's own clock (the order comes from the API server), so a successor whose clock is behind by more than the handover gap makes the older piece lose that much of its level (a 1 s skew on a 5-minute window is 0.33% of one window per handover; keep the nodes on NTP); and a Lease that changes name or namespace is a different Lease, so a frozen holder of the old name is not fenced by the new one. `fence_candidates` is filled at insert and backfilled by the migration from the usage rows that carry a tenure, so rows restored from a backup are fenced too.

A usage record may carry a `class` (for example a database size), a `composition_id` and a `blueprint_version` (all optional; JSON
`composition_id`, `blueprint_version`, `class`, with `compositionId` and `blueprintVersion` accepted as spellings). Rating resolves the price valid at
`window_start`, **most specific first**:

1. `(blueprint, metric, class)`
2. `(blueprint, metric, "")`
3. `("*", metric, class)`
4. `("*", metric, "")`

Nothing covering at any level is the unpriced sentinel as before (`rated = 0`, `cost NULL`, `showback_unrated`): a class nobody priced is a visible
tariff gap, never a silent zero. A record without a class looks up class `""` at every level, so rows from before the class existed rate as they did.
`record_id` defaults to the hash it always had; `composition_id` and `class` are appended to it (both, in that order) only when at least one is
non-empty. The three fields are copied to the rated row and stamped as the tags `composition_id`, `blueprint_version` and `class` (never over a tag
the writer set), so the per-tag rollups serve "cost by composition" (`tagKey=composition_id`) with no change to the tenant view.

Usage with `source = 'charge'` (a charge of a tenant, written by showback itself) is its own price: the quantity is the amount in the currency named
by `unit`, at unit price 1.

### Composition-level showback

The resource ledger, the observed denominators and the feed heartbeats are the inputs of composition-level showback. All three are written by one
writer identity (source `ledger-reader`, normally the child reader of `cmp-usage-collector`) and stored in ClickHouse:

- `resource_revisions` (`ddl/014`): typed resources (`composition`, `managed-resource`) with `started_at`, `ended_at` and one revision row per attribute
  change. A close is the same key posted again with `ended_at` (and `ended_estimated` when the end was inferred). `POST /v1/resources` takes
  `{"revisions": [{tenant, org?, composition_id, resource_id, type, blueprint, blueprint_version, metric, attributes, quantity, unit, started_at,
  revision_start, ended_at, ended_estimated}]}`; `metric` is `""` for a composition. `GET /v1/resources?tenant=<t>&open=true` returns the newest
  revision of every resource of the tenant that has not ended, as `{"items": [...]}`, which is what a reader diffs its snapshot against.
- `usage_observed` (`ddl/016`): what a feed saw in a window before classification (`feed` `compute`, `external` or `llm`).
  `POST /v1/observed` takes `{"rows": [{feed, tenant, metric, window_start, window_end, quantity, unit, piece_start?}]}`.
  **Pieces of a window.** When two processes sample disjoint spans of one window (a rollout hands the sampling from one pod to the
  next), each posts its span with its own `piece_start` (inside the window; absent means `window_start`), `quantity` being the integral
  over its span divided by the whole window length. The rows of a window are **summed** by the `unattributed` view and by
  `GET /v1/utilization`; posting the same piece again replaces it. A window posted as one piece, with or without `piece_start =
  window_start`, is the single row it always was. Usage rows need nothing new: their `record_id` is in the sorting key, so two pieces
  with two ids are two rows, and every reader (rollups, `unattributed`, utilization, `GET /v1/usage/sum`) already sums rows.
- `feed_state` (`ddl/015`): one row per `(feed, tenant)`. `POST /v1/heartbeat` takes `{feed, tenant, observed_at, status, detail?}`; `status` is `ok`,
  `unreachable`, `unauthorized`, `forbidden_kind`, `no_credential` or `never_observed`. **Only `ok` advances the watermark** (`last_observed_at`, never
  backwards); any other status keeps it and records why the feed is not advancing.
- `tenant_roster` (`ddl/018`): one row, the tenants a reader found alive in its latest complete listing. `POST /v1/roster` takes
  `{"observed_at": ..., "tenants": [...]}` (an empty list is a valid, complete listing of no tenant; the newest `observed_at` wins whatever the order of
  arrival). A `(feed, tenant)` whose tenant is absent from the latest roster is **retired**: the freshness check logs no `showback.feed.stale` for it and
  `GET /v1/feeds` reports it `retired: true, stale: false`. A tenant that appears in a later roster is expected again. Before any roster has been received
  nothing is retired (a reader that does not post one behaves as before). Ingested usage and the feed rows are never deleted. Same writer source as
  heartbeats (`ledger-reader`).
- the `unattributed` view (`ddl/017`): per `(feed, tenant, metric, window)`, observed minus attributed. Compute: the sum of `host-meter` rows that
  name a composition; external: the managed-resources of the metric alive in the window whose composition is a known composition resource; llm: the
  `gateway` rows of the tenant (an observed row of tenant `*` is the gateway's total across tenants).

Batches are bounded (20,000 rows), unknown fields are refused, and nothing is stored from a request that fails validation.

### Derivation and the checker

Two loops in the service (enabled by `compositionShowback.derive` and `.checker` in the chart; env `DERIVE_ENABLED`, `DERIVE_INTERVAL` (5m),
`DERIVE_GRACE` (2m), `DERIVE_LOOKBACK` (72h), `CHECKER_ENABLED`, `CHECKER_STALE_COMPUTE`/`_EXTERNAL`/`_LLM` (15m/10m/15m), `CHECKER_NEVER_AFTER` (15m)):

- **Derivation.** Every pass turns the ledger into ordinary usage rows, one per `(resource, metric, hour, class)`, for the closed hourly windows of
  the lookback (source `ledger`, deterministic `record_id`, stamped with the composition tags). Quantity is the level over the hour:
  `quantity x overlap seconds / 3600`, so a resource alive from 10:20 to 10:50 yields 0.5 for the 10:00 window, one created at 10:20 and still
  alive yields 0.667 and then 1.0, and a class change at 10:30 yields two rows for the hour, each at its own class. A resource's intervals run from
  `max(revision_start, started_at)` to the next revision's start or `ended_at`. **A window of a tenant is derived only when the tenant's
  `external` feed watermark (`feed_state.last_observed_at`, advanced by heartbeats `ok` only) has passed its end by the grace**: a stalled feed derives nothing
  (never a zero row) and its windows are back-filled when it resumes, within the lookback. A pass writes only windows that are new or whose
  quantity changed, so the steady state writes the hour that just closed. The rows are rated by the rating view on insert.
- **Lifecycle metrics.** `composition.created` (quantity 1 in the hour a composition started) and `composition.active` (level 1 while it is open) are
  derived from the `composition` resources, **only where a price period covers them** (a price for the blueprint, or for `*`, class `""`): no price
  row, no fee, and no tariff-gap row either.
- **`POST /v1/admin/remeter?from&to`** (admin writers) re-derives the range with no lookback limit (after a ledger correction, or an outage longer
  than the lookback), sets to zero the derived rows of a reachable window that no longer have a candidate (a corrected, earlier end), and re-rates
  the range as `rerate` does. The two lifecycle metrics are not zeroed. It refuses a range older than the raw retention.
- **Checker.** Every minute it logs `showback.feed.stale` for each feed with no heartbeat `ok` within its limit (a feed that never completed a
  snapshot: `neverAfter` after it first reported), with the failure class the reader last reported (`unreachable`, `unauthorized`, `forbidden_kind`,
  `no_credential`, `never_observed`, or `silent`); a stale feed logs at every check, once at the transition and every minute after. Every five minutes
  it logs `showback.unattributed.nonzero` for each `(feed, tenant, metric, window)` of the closed windows of the last two hours whose observed and
  attributed amounts differ by more than float noise (relative 1e-9; counts are exact), with both amounts.
- **Alerts** (`compositionShowback.alert`, on by default with the block; needs the alert-provider CRDs): two `observability.krateo.io/v1alpha1`
  `Alert` objects count those markers (`Body LIKE '%marker%'`, threshold at least 1 because the comparison is `>=`), in `alert.namespace` for the log
  service `alert.serviceName`.

### Cost budgets (the `Budget` resource)

A `Budget` (`showback.krateo.io/v1alpha1`, namespaced, in the platform namespace) is an **advisory** limit on the cost showback rates in one
calendar month (UTC), for one organization, one tenant, one blueprint or one tag, with one to five thresholds in percent of the limit. It
blocks nothing. Switch the loop on with `compositionShowback.budgets.enabled` (needs `compositionShowback.enabled` for the CRD).

```yaml
apiVersion: showback.krateo.io/v1alpha1
kind: Budget
metadata: {name: web-april, namespace: krateo-system}
spec:
  scope: {kind: tenant, name: acme}      # org | tenant | blueprint (name), or tag (tagKey and tagValue, no name)
  limit: "1200"                          # a decimal greater than zero, in the currency below
  currency: EUR                          # only cost rated in this currency counts; it cannot be changed later
  thresholds: [50, 80, 100]              # one to five percentages, ascending, 1 to 1000
```

- **Who writes it.** Platform administrators only, and only in the platform namespace: a Kyverno policy refuses everyone else, and a budget
  anywhere else is marked `NotHonoured` and counts nothing. The scope and the currency cannot be changed after creation (create a new
  budget). The refusals use fixed texts and never repeat what was typed.
- **What it counts.** The daily rollups, `showback_daily` (org, tenant, blueprint) or `showback_daily_by_tag` with the budget's own tag key
  and value pinned, so a record that carries several tags is counted once. It reads rated cost only, in the budget's currency.
- **When.** Every `budgets.interval` (5 minutes). The rollups refresh every 5 minutes, so a threshold is recorded about 10 to 15 minutes after
  the usage row is rated. Cost that is derived from the resource ledger is rated per closed hour plus the derivation grace, so it can be an
  hour or more later.
- **Status.** `spent`, `percentUsed`, the thresholds reached (`crossed`, each once per month with its time), the last twelve finished months
  (`history`), and the conditions `Ready`, `PriceGap` (usage with no price exists in the scope: the spend is a lower bound, never read as
  "under budget"), `DataStale` (a feed of the scope has not reported recently) and `CurrencyMismatch` (cost in another currency exists and is not added).
- **Marks.** A threshold reached is recorded once per month, with the limit it was reached at, and a re-rate that lowers the spend never
  withdraws or repeats it. Editing the budget re-arms it: a threshold that is no longer in the spec drops out; after a change of the
  limit, a threshold that the spend no longer reaches at the new limit drops out and is noticed again when it is reached, while one still
  reached stays and is not noticed twice. A threshold first reached later (a late row, a lowered limit, a threshold added) is recorded
  then. Every notice has a number of its own within the month, so a threshold noticed a second time is a new notice. At the turn of the
  month the month that ended is evaluated one last time and archived in `history`; a notice for it that cannot be sent is kept in
  `status.previous` and tried again every pass beside the new month, which is evaluated all the same. Rows that arrive for a finished
  month after that are not noticed.
- **Who reads a budget.** Administrators write budgets and read them with `kubectl` or the API. A tenant has no right on the object, which
  lives in the platform namespace; the portal page of part 3 shows a tenant the budgets of its own tenant (scope tenant, its name) through
  showback's own read, filtered to the caller's tenant. A budget does not notify a tenant: the notices (Events and Alerts) are for the administrators, and the tenant's page only
  shows where its budgets stand.
- **Removing the chart or going back.** The `Budget` CRD is kept when the chart is uninstalled (as the other showback CRDs), so the
  budgets and their status stay in the cluster and come back with the chart. They are deleted only if the CRD itself is deleted (for
  example `kubectl delete crd budgets.showback.krateo.io`): to keep them, never delete the CRD, and export them first with
  `kubectl get budgets -A -o yaml`. A release without the Budget resource (going back to an older chart) leaves the CRD and the objects
  in place, unused and unevaluated.
- **Where it runs.** On the platform whose showback holds the cost, which is the main platform. A customer platform (a child) runs no
  showback of its own: its cost is read into the main platform's showback by a read-only identity, so its budgets are budgets of the main
  platform (scope tenant, or a tag). Nothing is evaluated inside a child.
- **Notices.** A crossed threshold is written down first as one Kubernetes Event in the platform namespace (reason
  `BudgetThresholdCrossed`; annotations `showback.krateo.io/threshold` and `showback.krateo.io/period`; the involved object is the Budget),
  then recorded in the status. The Event's name is a function of the Budget's UID, the period, the threshold and the notice number, so a
  repeat after a crash is the same Event and a threshold noticed again after it was armed again is a new one. The text names the budget,
  the threshold and the period, never an amount. The platform's log shipper carries Events into the log store.
- **Alerts (`compositionShowback.budgets.alerts.enabled`, off by default).** A Kyverno `GeneratingPolicy` creates, for each threshold of
  each Budget, one alert-provider `Alert` in the platform namespace, owned by the Budget (it goes with it). Its query holds the Budget's
  UID and the threshold number and nothing a person typed; its texts name no budget and no amount (the budget is in the annotation
  `showback.krateo.io/budget`). It sums a constant over the Events of that Budget and threshold in its window (`alerts.interval`, 5m by default; HyperDX evaluates each completed window, so a firing comes up to one window after the Event, plus a few minutes for the alerting stack to pick the Alert up), severity `Low`
  (configurable), `maintenancePolicy: Ignore`; it opens no Incident. There is one Alert per threshold, so a second threshold crossed the
  same day is a firing of its own and never waits for the first to clear (an Alert over log rows cannot be grouped: `groupBy` belongs to
  metric Alerts). The Alert goes back to OK when the Event leaves its window, and log rows live seven days: whether a budget IS over a
  threshold is always the Budget's own status, and the pages read that. Needs Kyverno, the alert-provider CRDs, a log shipper that
  carries Events, and the rights the chart grants (`rbac.aggregateToKyverno`).
- **Switching off.** With budgets or their alerts switched off the chart removes the budget Alerts itself, after the policy is gone, in a hook Job whose right (list and delete Alerts of the release namespace) exists only for that run; the upgrade fails if one is still there after 4 minutes. Kyverno logs a refused delete at that moment: it is expected. Switch budgets off before `compositionShowback.enabled`, without which the Job is not rendered.
- **Uninstalling leaves the budget Alerts.** Nothing of the chart runs at an uninstall (a delete hook can keep a namespace from being deleted).
  The Budgets stay too (their CRD is kept), so the Alerts stay with them. Remove them with
  `kubectl -n <showback namespace> delete alerts.observability.krateo.io -l showback.krateo.io/budget-uid`, after the uninstall or before it
  with budgets switched off. Deleting the whole namespace removes them with it.
- **A threshold taken out of a budget.** The Alert disappears shortly after the threshold is removed (at the next pass, at most one budget interval later, and then alert-provider takes it out of the alerting stack before it is gone from the cluster). Kyverno's generate rule only knows the current list, so it never removes the Alert of a threshold
  that is no longer there. showback does: each pass, for each budget, it deletes the Alerts that carry the budget's UID in the label
  `showback.krateo.io/budget-uid` and a `showback.krateo.io/threshold` label that is not in the spec. It touches no other Alert, needs only
  `list` and `delete` on Alerts in the platform namespace (a Role, with the Alerts on), and does nothing without the Alert CRD. A failed
  delete is logged and tried again on the next pass; it never stops the budget's evaluation. An Alert Kyverno created before this version has no labels
  and stays until its budget is deleted (it goes with it).
- **Where a firing goes.** The portal and the API (the Alert's state, the Budget's status and the Events). There is no mail path in the
  platform and none is added here: where HyperDX sends a firing is the alerting stack's setting.
- **A limit.** One Alert per threshold means up to five Alerts per budget. Above about 100 budgets (500 Alerts) the cost of the Alert side
  has not been measured: measure before going there.
- **Pages (with `portal.composition.enabled` and `compositionShowback.budgets.enabled`).** Two pages; the tenant one is read-only:
  - *All budgets* (admins, in the showback namespace, `portal.composition.nav.budgetsAdmin`): every Budget of the platform namespace (status first, then Used, Spent, Limit and Currency, then what it counts and its name in two columns, translated) with the thresholds reached and two marks (status: not evaluated, within, threshold reached, limit reached; data: Complete as plain text, and a coloured tag only for a gap: some usage without a price, cost in another currency that is not counted, feed late; a value that is not there shows "—"), read from the Kubernetes API as the signed-in person. Money columns are grouped (9.000,00 in Italian, 9,000.00 in English). Each row has a menu: *Change* (a side panel with the limit, the thresholds and the note, the currency shown but fixed; what a budget counts and its name are fixed when it is created. Saving reads the budget again first and sends the version of that read; it stops, nothing stored, if what a person can change is no longer as when the panel was opened, and the API server refuses with 409 a change made between the read and the write. Needs frontend 1.8.243) and *Delete* (after a confirmation). A second save right after the first, or a status update while the confirmation is open, can also be stopped with a message that the budget has changed since you opened the panel: nothing is overwritten; close the panel, open it again and save. The button *Create budget* at the top right opens the form in a side panel, with the currency filled in when all the costs are in one currency. All of it is done as the signed-in person: the CRD's own rules and the admin-only policy refuse what is wrong, with their fixed texts. The organization, tenant and blueprint of a new budget are picked from a list of the names that already have costs (a name with no costs yet can also be typed); a tag key and value are typed. The limit is a number field. A failed read shows one line, "Budgets can’t be read right now", and a *Try again* button.
  - *Budgets* (a tenant, in its own namespace, `portal.composition.nav.budgets`): the tenant's OWN budgets, read-only. Budgets are admin objects in the
    platform namespace and a tenant has no right there, so the page reads `GET /v1/budgets?tenant=<t>`: the budgets whose scope is that tenant (a budget
    of an organization, a blueprint or a tag is for the admins), with limit, currency, period, spent (a decimal string), percent used, thresholds, the
    thresholds reached and when, `priceGap`, `dataStale`, `evaluated`; never the description, never a tag, never another tenant. A tenant with no budget
    gets `{"items":[]}`, the same answer whether other budgets exist or not. Like `/v1/credit`, the read carries no token: the generated RESTAction
    `showback-tenant-budgets` has ONE path, `/v1/budgets?tenant=<the tenant of the namespace label>`, which the guard policy admits for that tenant only
    (another tenant's name, no tenant, two tenants and any other query are refused).
- **Not in this release.** Mail. The status is the record.

### In-child telemetry is showback only (`source = 'otel'`)

Only records that come from outside the child are priced. A usage record whose `source` is `otel`
(telemetry measured inside the child) is **showback only and never priced**, whatever the price
list holds for its `(blueprint, metric)`. The rating view (`ddl/006`) writes it to
`showback_records` with `rated = 0`, no `price_list_id`, `unit_price` 0, `cost` 0 and
`rating_status = 'showback_only'` (cost is 0, never NULL, so it cannot be mistaken for a tariff
gap). It is not in `showback_unrated` (that view lists `rating_status = 'unpriced'`, the real
tariff gaps), and it stays visible: the daily, monthly and per-tag rollups keep its quantity,
with cost 0 and an empty currency. Every other source (`adapter`, the default, and any other
name) is priced as before. Re-rating a window (`POST /v1/admin/rerate`) and retroactive price
changes keep this, because the decision is made from the usage row's `source` each time.
`showback_records.rating_status` (`rated`, `unpriced`, `showback_only`) is new; rows rated before
it existed get `rated` or `unpriced` from their `rated` flag.

### Zero-price tenants (`sandbox-test`)

Pricing is by (blueprint, metric), not by tenant. A tenant listed in the chart's `rating.zeroPriceTenants`
(env `ZERO_PRICE_TENANTS`, comma-separated; default `sandbox-test`, the tenant blueprint sandbox test runs are
metered under) is never priced, whatever the `source` of its records: they are rated exactly like in-child
telemetry above (`rating_status = 'showback_only'`, cost 0, quantity kept). They stay visible per blueprint, are
not a tariff gap (not in `showback_unrated`), and add nothing to any tenant's spend or to the total of billable
spend. Tags are not special: a `sandbox_run_id` tag is one more key, so runs of one blueprint sum into one
per-blueprint line, and appear per run only under `tagKey=sandbox_run_id`. The list is baked into the rating
view: a start with another list recreates the view (rated rows are kept), and `POST /v1/admin/rerate` re-rates a
past window under the new list. Names are letters, digits, `.`, `_` and `-`. Set it empty to price every tenant.

### Breaking change: `service` is now `blueprint`

The usage field `service` was always the blueprint's name, and is now called `blueprint` everywhere:
the `POST /v1/usage` and `POST /v1/pricelists` payloads, the `blueprint` query parameter and
response field of `GET /v1/showback`, and the ClickHouse columns. There is no alias: a payload
that still carries `service` is refused with `400` (`field "service" was renamed to "blueprint"`),
and so is a `?service=` query parameter. Producers must be updated before showback is.

Upgrading an existing database is automatic and idempotent (`MIGRATE=true`, the default):
migration 014 rebuilds `usage_records`, `price_list`, `showback_records`, `showback_daily` and
`showback_daily_by_tag` (the column is in their sorting key, so it cannot be renamed in place).
For each table it creates the new table from the same DDL file a new estate uses, copies every
row, compares row counts, swaps the two with `EXCHANGE TABLES`, and drops the old table only
once the new one holds at least its rows. The views and the rating materialized view are dropped first and recreated by the regular DDL pass. `record_id` is copied, never
recomputed: its hash input and byte layout are unchanged, so records stay deduplicated across the
upgrade. A database without the old column (new, empty or already migrated) is not touched.
Usage POSTed between the views being dropped and recreated is stored but not rated; run
`POST /v1/admin/rerate` for that window if writers were not stopped.

## Start-up

showback may start before ClickHouse (a cluster scaling up from zero starts both at once). It does not exit and crash-loop: the HTTP
server comes up first and the schema migration is retried until ClickHouse answers, with a capped exponential backoff (1s doubling to
30s). Each failed attempt is logged at info level with its class (`dns`, `connection-refused`, `timeout`, `clickhouse-not-ready`).

- While waiting, `/healthz` is `200` and `/readyz` is `503`; the data endpoints answer `503`. The derivation, checker and
  controller loops start only after the migration succeeded.
- **Transient** errors are waited out: DNS not found, connection refused or reset, timeouts, ClickHouse not-ready codes. With
  `CLICKHOUSE_WAIT_TIMEOUT` set, the process exits non-zero when the wait exceeds it; unset (`0`) it waits indefinitely.
- **Permanent** errors exit non-zero at once with the error: authentication failure, a SQL error in the embedded DDL, and any error
  that is not recognised, so a misconfiguration is not hidden behind endless retries.
- The chart's probes already fit this (liveness `/healthz`, readiness `/readyz`); it needs no value.
- The Deployment's strategy is `Recreate`, whatever `replicaCount` is (it is not a value): showback owns the schema and migrates it at start-up, so two
  releases never run against one database at once. At an upgrade the pods stop, then the new ones start; for the seconds that takes (the migration of the
  release that retired the price dictionary: a swap of one query and a drop) the data endpoints answer `503` or refuse the connection. A sender retries
  and loses nothing, and nothing is counted twice, because every usage record is idempotent by its record id: cmp-usage-collector keeps a failed window
  for the next poll (the child reader up to three times its late limit, 30 minutes by default), and the `krateo-llm-usage-writer` job retries with a
  doubling delay and sends the last six windows again at every run.
- `hack/wait-e2e.sh` proves it on every PR: showback starts, ClickHouse 30s later, and showback becomes ready with `RestartCount` 0.

## Run

```sh
export CLICKHOUSE_ADDR=localhost:9000     # native protocol
export CLICKHOUSE_DATABASE=showback
go run .                                  # migrates schema, listens on :8080

# seed a placeholder price list (real tariffs are external input)
curl -X POST localhost:8080/v1/pricelists -d @examples/pricelist-placeholder.json
curl -X POST localhost:8080/v1/usage      -d @examples/usage-record.json
# rollups refresh every 5 min; force one immediately with a no-op rerate,
# then query a single tag key (see the per-tag contract above)
curl 'localhost:8080/v1/showback?granularity=daily&tagKey=project'
```

### Encrypted connection to ClickHouse (optional)

Off by default; with it off nothing changes. To encrypt the connection, point `CLICKHOUSE_ADDR` at the server's secure native port and set:

| Variable | Meaning |
|---|---|
| `CLICKHOUSE_TLS` | `true` turns TLS on. Anything else than `true` or `false` is refused at start, so a typo cannot leave the connection plain. |
| `CLICKHOUSE_TLS_CA_FILE` | A PEM file with a CA to trust **in addition to** the system roots. Empty: the system roots only. |
| `CLICKHOUSE_TLS_SERVER_NAME` | The name the server certificate must carry. Empty: the host of `CLICKHOUSE_ADDR`. |

The server certificate is always verified (there is no setting that skips it) and the lowest protocol version is TLS 1.2. At start the program
refuses, with a message that names the file, a CA file that is missing, unreadable or holds no certificate, and a CA file or server name set
while TLS is off. A certificate that does not verify (unknown CA, wrong name) is a permanent start-up error of class `tls`: the program does not
wait for it. The CA file is read again for every new connection, so a renewed CA (for instance a ConfigMap that is updated in place) is trusted
at the next connection with no rebuild and no restart; a connection that is already open keeps the trust it was opened with until the driver
closes it: the driver's connection lifetime, `ConnMaxLifetime`, one hour by default (a connection older than that is not used again). If the file is unreadable or holds no certificate at that later moment, the last good CA stays in use (the check is never dropped) and the problem is logged once per distinct problem. The chart mounts the ConfigMap as a directory (no `subPath`), which is what lets Kubernetes update the file in place. In the chart: `clickhouse.tls.enabled`, `clickhouse.tls.serverName` and `clickhouse.tls.caBundle {configMap, key}`.

Requires **ClickHouse ≥ 24.12** (refreshable materialized views). Migrations also replace the rating view's query in place with `ALTER TABLE ... MODIFY QUERY` on a view with a `TO` table, which needs no setting from ClickHouse 23.11 (up to 23.10 it required the experimental `allow_experimental_alter_materialized_view_structure`; showback sends none).

## Response times (OpenTelemetry spans)

Showback records one OpenTelemetry server span per HTTP call, so the response time of every route can be measured. Off by default: it starts
only when an OTLP/HTTP endpoint is set (`otel.endpoint` in the chart, the key and shape authn's chart uses; the service reads
`OTEL_EXPORTER_OTLP_ENDPOINT`, or `OTEL_EXPORTER_OTLP_TRACES_ENDPOINT`). A base address is enough (`http://<collector>:4318`: the exporter
appends `/v1/traces`).

- **What a span holds, and nothing more:** the name `METHOD route`, `http.request.method`, `http.route`, `http.response.status_code`, and the
  service name `showback`. The route is the registered PATTERN (`/v1/showback`), never the address with its parameters; a call that matches
  no route is `unmatched`; an unknown method is `_OTHER`. No query string (it holds the tenant), no header, no tenant, composition id or
  person. A 5xx response marks the span as an error.
- **Every call is recorded**, whatever the caller's `traceparent` says (a caller that sends "not sampled" does not make its calls disappear from the response times: the spans exist to measure). The caller's trace id and span parent are kept, so a call can be followed from the caller.
- **Not traced:** `/healthz`, `/readyz` and `/metrics`. A call refused while ClickHouse is still being waited for is traced like any other.
- **A failure to start tracing is logged and never stops the service.** Spans are flushed on shutdown.
- **Tests.** Against a stand-in collector the batch arrives at `/v1/traces` and contains the route pattern while a tenant's name, an invented
  path and an invented method appear nowhere in the bytes sent (with a control that the capture sees the route); against a real
  OpenTelemetry collector (`hack/telemetry/real-collector.sh`) the span arrives and the same holds for what the collector wrote.

## Retention

Raw rows are kept for a configurable time, the daily rollups forever.

| Table | Kind | Kept |
|---|---|---|
| `usage_records` | raw | `retention.rawMonths` (default 13) |
| `showback_records` | raw (rated copy of usage) | `retention.rawMonths` |
| `usage_observed` | raw (what a feed saw per window) | `retention.rawMonths` |
| `showback_daily`, `showback_daily_by_tag`, `showback_daily_by_tags` | rollup | forever (no TTL) |
| `showback_monthly`, `showback_monthly_by_tag`, `showback_unrated` | views | derived, no storage of their own |
| `price_list` and the `price_periods` view | configuration | forever |

- The TTL counts from the row's `window_start`, not from ingestion: a row is deleted `rawMonths`
  months after the usage window it describes. `retention.rawMonths` (env `RAW_RETENTION_MONTHS`) is
  an integer, at least 0; **`0` means no TTL: raw is kept forever**.
- The start-up migration applies it with `ALTER TABLE ... MODIFY TTL` (or `REMOVE TTL` for 0) on the
  three raw tables, on a new estate and an existing one alike, and only when the table does not already
  carry that value, so a restart does not rewrite the data. Changing the value and restarting
  re-applies it. With `migrate: false` nothing is applied. ClickHouse deletes expired rows during
  background merges, so they disappear some time after they expire, not at that instant.
  Lowering the value deletes more; raising it cannot bring back rows already deleted.
- The rollups are refreshed views over the raw tables, and a plain refresh would erase every day
  whose raw rows were deleted. The two refreshable views therefore recompute only the live days (those
  whose raw rows are all still inside the retention) and carry every earlier day over from the rollup
  table itself, so the daily history outlives the raw rows. They embed the retention, so a start with
  another value recreates the two views (the rollup tables, and their history, are kept).
- `POST /v1/admin/rerate` answers `400` for a range that starts before the retention (`from` older
  than `rawMonths` months ago): the raw rows are gone, re-rating would silently do nothing.
  With `0` no range is refused. Daily rollups of days older than the raw retention are not
  re-rated by any means; they keep the cost they had when the raw rows were deleted.
- `GET /v1/usage/sum` reads `usage_records`, so a range older than the retention sums only what is left.
- Rows older than the retention cannot be re-rated, and their per-window detail (including the observed denominator of the unattributed contract) is gone; the daily totals stay.
- Nothing derived depends on an expired `usage_observed` row: rating reads `usage_records`, the rollups read `showback_records`, and the `unattributed` view just has no row for a window past the retention.

## Utilization

`GET /v1/utilization` answers "what is stored of each metric over a range", from the windows showback already stores and nothing else: an
average, a peak and the latest value per metric, and a series bucketed for the range.

**Query.** `range` (a preset: `1h`, `1d`, `7d`, `30d`, ending now) or both `from` and `to` (RFC3339, `from` before `to`, at most
400 days). When `from` and `to` are both given they win over `range`, which is then ignored (a page that keeps a preset Select next to a date picker
sends both); `from` without `to`, or `to` without `from`, is `400`, and so is none of the three. `bucket` is `5m`, `1h` or `1d`; unset, it is `5m` for a range up to a day, `1h` up to a week and `1d` beyond. At most 1000 buckets
(range / bucket) are served, whether or not the series is asked for: a range that holds more is `400` (use a larger bucket or a shorter range).
A `from` older than the raw retention (`retention.rawMonths`, when not 0) is `400`: the rows it names have been deleted, so the answer would be
silently partial. Unknown or repeated parameters are `400`, and so is an empty `tenant`.

**What is read.**

| Query | Table | One item per |
|---|---|---|
| none of `composition_id`, `by` | `usage_observed` (what each feed saw per window, before classification) | `(tenant, feed, metric, unit)` |
| `tenant` and `composition_id=<id>` | `usage_records` that name that composition | `(composition, metric, unit)` |
| `tenant` and `by=composition` | the same, every composition of the tenant | `(composition, metric, unit)` |

No new table or DDL: both are sorted by `(.., metric, window_start)` and partitioned by month, so a range read prunes to its months, and a tenant's
rows are read with a `tenant =` filter. (`usage_observed` expires with the same retention, so the retention check above applies to it too, for one rule.)

**Values.** Over the stored windows that **start** in `[from, to)`: `windows` is how many there are, `avg` their mean, `peak` their maximum,
`latest` the value of the newest and `latestAt` its start. A window nobody stored is absent, never zero, and nothing is interpolated or smoothed:
the average is over windows, not over bucket averages, and a bucket's `avg`, `peak` and `latest` are the same three over the windows that start
in it (a 5-minute bucket of a 5-minute window is that window's own value). Buckets are aligned to the epoch (an hour bucket starts on the hour, a
day bucket at UTC midnight). For a composition, the quantities of its resources in the same window are added into the composition's value for
that window first (a composition has several resources); `usage_records` is read deduplicated (`FINAL`), as are the observed rows, so a re-posted
window counts once with its newest value. The gateway's `*` total is not a tenant and is left out of a read across tenants.

**Answer.** `{"from", "to", "bucketSeconds", "items": [{"tenant", "composition"?, "feed"?, "metric", "unit", "windows", "avg", "peak", "latest",
"latestAt", "series"?: [{"start", "windows", "avg", "peak", "latest"}]}]}`. `series` is returned when a tenant is named (and not `by=composition`)
unless `series=false`; a read across tenants returns the summary only (`series=true` without a tenant is `400`, to bound the answer).

**Who may read.** Like the other per-tenant reads: a read that names one `tenant` needs no token (the tenant RESTAction guard allow-lists the exact
path, so a tenant's page can only name its own tenant); a read across tenants (no `tenant`) needs the signed-in admin's token, as `GET /v1/feeds`
does: `401` without a token or with one that does not verify, `403` for a user that is not an admin. `composition_id` and `by` need a `tenant`.

**Pages.** The tenant **Costs** page has a *Utilization range* Select (last hour, day, 7 days, 30 days; `?range=`; no range in the address means the last day, the Select has no preset of its own) and, next to it, a
date range picker for own dates (the picker names no query parameter: picking dates writes `?range=custom` plus `?from=` and `?to=` in whole seconds since 1970, and the Select then reads *Own dates*; `from` and `to` count only when `range` is `custom`, so choosing a preset in the Select reads the preset even while the dates are still in the address; clearing the picker returns to the preset), a table per
metric (average, peak, latest, windows) and a table per composition; a composition's detail view shows that composition's rows. The admin
**Showback** page has a **Utilization** tab with the same range Select and date picker and a tenant Select (clear it for every tenant), a row per tenant and
metric, and, once a tenant is picked, its compositions. Both read through their own RESTAction (`showback-tenant-utilization` in each tenant
namespace, pinned by the guard policy like the other two; `showback-utilization-platform` in the showback namespace, which forwards the admin's
token). Values are shown to four decimals; the API's are exact. For `range=custom` the RESTActions turn the seconds into the RFC 3339 times
the API expects (a value of up to ten digits; anything else is passed on as it is, so the API refuses it) and pass them on
(URL-encoded, so a value can never add a parameter: the tenant stays the one fixed from the namespace, once, in the path the guard policy pins) and
the API validates them (RFC 3339, `from` before `to`, at most 400 days, not older than the raw retention); its error is what the page shows. The date
picker is the RangePicker widget without `queryParamFrom` and `queryParamTo`: a picker that names no parameter writes `range=custom` plus `from` and `to` in whole seconds since 1970 (the frontend does that, confirmed by its maintainers), and the chart’s floor is **frontend and frontend-crds 1.8.245** (the chart's `krateo.io/requires-frontend` and `requires-frontend-crd` annotations, which the installer enforces as a floor on the pin; 1.8.245 also repairs the tab that was lost when the address changes, which is recommended and not a floor). Until a person has picked both dates, *Own dates* shows the last day with a line above the tables that says so. The admin **Costs** tab has its own date picker, which writes `dayFrom` and `dayTo` (RFC 3339, read as whole days) and so shares no name with the Utilization tab: whoever picks dates in one tab and changes to the other finds the other's dates untouched and unread, in both directions (a test keeps values of each in the address and reads the other tab). The picker of the Costs tab needs the frontend's 1.8.221 CRD (older, it prunes the two names and writes seconds that the Costs tab does not read). **Not in the pages yet:** a chart of the series
(the API serves it).


### One-minute samples

The stored windows are five minutes, because a window is what rating prices (the price list prices one window). A finer series is therefore a
second, **non-billable** store beside them: `usage_samples_1m` (migration ddl/021) holds what a feed saw in one minute, per tenant
(`composition_id` empty = the feed's total, as `usage_observed` is for a window) and per composition (the sum over its resources), and nothing
rates it: the rating view reads `usage_records` only. A feed posts it with `POST /v1/samples` (`{"rows":[{feed, tenant, composition_id, metric,
unit, minute, quantity, source}]}`; `minute` on a whole minute, `source` one of the writer's `auth.writers[].sources`; the batch is refused whole on a
bad row; a re-post of a minute replaces it). `GET /v1/capabilities` answers `usageSamples: true` when samples are on, so a writer can refuse to
run against a showback that predates them.

**Off by default** (`samples.enabled`). On, the raw minutes are kept `samples.retentionDays` (30), and a rollup loop folds every closed hour into
`usage_samples_1h` (minutes seen, their mean, their peak and the newest value), re-rolling the last two hours on every pass so a late minute is
folded in; the hourly rows are never expired, so a range older than the raw minutes is still answered at an hour or a day.

`GET /v1/utilization` gains, all optional: `bucket=1m` (reads the samples; at most 1000 buckets, so about 16 hours), and `source=samples|windows`.
A request that names no bucket and no source and asks for a tenant over at most six hours is drawn at one point per minute **when that tenant has
samples in the range**; otherwise it is the stored windows exactly as before (a feed that is off never turns a page empty). `source=samples` with
a bucket of an hour or more reads the hourly rollup, at any age. A `from` older than the raw minutes with a bucket under an hour is `400`, naming
`bucket=1h`. The answer carries `source` (`samples` or `windows`) next to `bucketSeconds`, so a page says what it drew. With samples off, `bucket=1m`
and `source=samples` are `400` and `POST /v1/samples` is `503`.

Measured (ClickHouse 26.10, the DDL as shipped, synthetic but varying values, 100 tenants x 26 series each, one day): 3.74 million rows, 27.4 MiB
on disk, 7.7 bytes a row. Thirty days of that is about 0.8 GiB; the cost is linear in tenants and series.

## ClickHouse user

showback connects with the username and password in its configuration (`clickhouse.username`,
`clickhouse.password` or `clickhouse.existingSecret`), and with them only: nothing it stores in ClickHouse connects anywhere, so no
table, view or dictionary carries a credential. (Up to release 0.14.0 a price dictionary did: its definition held this user and password,
in the server's metadata files and in every `BACKUP` of the database. Starting the new release drops it, see the CHANGELOG; a backup taken
before still holds the old password, so rotate it if such a backup left your control.) The user needs exactly these
privileges, in one statement (a users.d user reads only its first grants item), scoped to showback's database (`clickhouse.database`,
`showback` by default; with another name, change the `ON` clause):

```sql
GRANT CREATE DATABASE, CREATE TABLE, DROP TABLE, DROP DICTIONARY, SELECT, INSERT, OPTIMIZE, ALTER MODIFY TTL, ALTER ADD COLUMN, ALTER MODIFY ORDER BY, ALTER VIEW MODIFY QUERY, SYSTEM VIEWS ON showback.*
```

That is `hack/clickhouse/grants.smaller.sql`. The statement krateo-observability gives `showback_app` today (`hack/clickhouse/grants.sql`, generated from its
chart) still lists three privileges only the price dictionary needed: `CREATE DICTIONARY`, `dictGet` and `SYSTEM RELOAD DICTIONARY ON *.*` (the one
grant ClickHouse only gives globally). showback works with that list and with the smaller one; both are proven (below). `DROP DICTIONARY` stays for
this release, because the start drops the dictionary an older release left; it can go in the release after every estate has been through this one.

What each is for: `CREATE DATABASE/TABLE` (the start-up migration, including the
views, which ClickHouse creates under `CREATE TABLE`), `DROP TABLE` (the one-time rename migration rebuilds tables and recreates
the views; it also covers views), `DROP DICTIONARY` (the start drops the price dictionary of release 0.14.0 and before), `INSERT` (usage, price
periods, the rename copy), `SELECT` (reads, and the rating chain: a view reads with the rights of the one who inserts), `OPTIMIZE` (`POST /v1/admin/rerate`),
`ALTER MODIFY TTL` (the start-up migration sets or
removes the raw retention TTL: see Retention), `ALTER ADD COLUMN` (the start-up migration adds the composition columns to an existing
estate), `ALTER MODIFY ORDER BY` (the start-up migration that changes the sorting key of `usage_observed`), `ALTER VIEW MODIFY QUERY` (the in-place swap of
the rating view's query), `SYSTEM VIEWS` (the rollup refresh in re-rating). The one-minute usage samples (`SAMPLES_RETENTION_DAYS` above 0) need nothing
more: their tables are created with `CREATE TABLE`, written and read with `INSERT` and `SELECT` (the hourly rollup is an `INSERT ... SELECT`), and their
retention is set, changed and removed with `ALTER MODIFY TTL`. `hack/clickhouse/prove-grants.sh` (CI job `grants`) proves it: against a ClickHouse
with no `default` user the whole lifecycle passes with these privileges and with the longer list of `hack/clickhouse/grants.sql`, with the usage samples off and on (a first start and the upgrade of the
estates of releases 0.12.9 and 0.14.0, writing and reading samples, rolling them up, changing and switching off their retention), and fails with any one
of the smaller list removed (`CREATE VIEW` and `DROP VIEW` were in the first list and the proof showed them
unneeded, so they are not granted).

### No credential in the database

`hack/clickhouse/prove-no-credential.sh` (CI job `grants`) looks where a credential would be written: the metadata files of the server and a real `BACKUP`
of the database. Against the estate release 0.14.0 leaves it finds the application user's password in both (the control: a search that finds nothing
proves nothing); after the new release starts on that estate, on a restore of it (with and without its dictionary, as a platform that leaves the dictionary
out of a backup would make it) and on an empty database, it finds it in neither. A dropped dictionary's definition is removed when the `DROP DICTIONARY` returns,
with or without `SYNC` (measured; ClickHouse keeps a dropped *table*'s definition in `metadata_dropped` for `database_atomic_delay_before_drop_table_sec`, 8 minutes
by default, and the script searches that directory too). A backup taken before the upgrade still holds the old password.

**Going back.** The previous release (0.14.0 and before) cannot start on an upgraded database: it swaps its own query into the rating view first, that query
names the dictionary, and ClickHouse refuses it (`Dictionary ... not found`). The database stays as the new release left it. To run the previous release anyway,
create its dictionary first with the statement of its `ddl/004_price_dict.sql` and the showback user's credentials in the source (which puts the password back in
the definition); starting the new release again drops it again.
`TestStatementsHoldNoCredentialSlot` and `TestFreshStart_SendsNoCredential` prove that no statement showback sends contains the configured password.

### Tenant grants

The tenant policies create Roles and RoleBindings in every tenant namespace. Every rule they grant (apiGroups, resources, resourceNames, verbs) is listed in
`hack/grants/tenant-grants.expected.yaml`, and CI (job `grants`, `hack/grants/check-tenant-grants.py`) requires the policies' expanded Roles to equal it
exactly. Changing a tenant permission means editing that file in the same pull request (`--write` regenerates it); review the diff as a grant to every tenant.
`hack/kind/tenant-policy-budget-e2e.sh` is a different question: it checks that Kyverno generates what the policies declare, not whether the content is right.

## Deploy

Helm chart in `chart/showback` (values validated by
`values.schema.json`):

```sh
helm install showback helm/showback \
  --set clickhouse.address=<clickhouse-host>:9000
```

## Configuration

| Env | Default | Description |
|---|---|---|
| `CLICKHOUSE_ADDR` | `localhost:9000` | ClickHouse native address |
| `CLICKHOUSE_DATABASE` | `showback` | Database (created on migrate) |
| `CLICKHOUSE_USERNAME` | `default` | User |
| `CLICKHOUSE_PASSWORD` | — | Password (Secret-mounted in the chart) |
| `RAW_RETENTION_MONTHS` | `13` | Months raw rows are kept (chart: `retention.rawMonths`); `0` keeps them forever: see Retention |
| `ZERO_PRICE_TENANTS` | `sandbox-test` | Comma-separated tenants whose usage is never priced (chart: `rating.zeroPriceTenants`); set but empty means none: see Zero-price tenants |
| `MIGRATE` | `true` | Apply embedded DDL at startup |
| `CLICKHOUSE_WAIT_TIMEOUT` | `0` | Longest the start-up waits for ClickHouse (a Go duration); `0` waits indefinitely for transient errors: see [Start-up](#start-up) |
| `PORT` | `8080` | HTTP port |
| `AUTH_MODE` | `enforce` | `enforce` or `off` (tests only): see Write authorization |
| `AUTH_AUDIENCE` | `showback` | Audience a caller's token must be issued for |
| `AUTH_CACHE_TTL` | `60s` | Positive TokenReview cache (capped at 60s) |
| `AUTH_WRITERS` | `[]` | JSON: `[{"user","sources","admin"}]` |
| `AUTH_READERS` | `[]` | JSON: `[{"user","metrics"}]`, who may call `GET /v1/usage/sum` |

Notes: quantities/costs are `Float64` (showback, not billing-grade
accounting). The rating view reads `price_periods`/`price_list` with the rights of the
user that inserts the usage. Watch the
`showback_unrated` view for usage no price period covers (tariff gaps):
add the missing period, then `POST /v1/admin/rerate` for the window.

## Optional platform pieces (Helm chart)

Three blocks of `helm/showback/values.yaml`, all off by default (the default render is unchanged):

- `networkPolicy.ingress`: only the listed peers may open a connection to the API. `peers` is the Krateo platform
  set; add with `extraPeers`. Needs a CNI that enforces NetworkPolicy.
- `tenantView`: needs Kyverno serving `policies.kyverno.io/v1`. The chart ships the grants for Kyverno's background controller
  (create/update/patch/delete RESTActions) and reports controller (read them) as aggregated ClusterRoles
  (`rbac.aggregateToKyverno`, default true). One release per cluster (the policies and ClusterRoles have fixed names).
  **Kyverno 1.19.0 or later**: the per-tenant policies (`showback-tenant-page`, `showback-tenant-costs`,
  `showback-tenant-costs-page`, `showback-tenant-charges`) carry the objects of a tenant as the `template` of a `generate` entry
  (`interpolate: cel`), not as a JSON string parsed in CEL. Kyverno charges every CEL evaluation of one background request (up to
  100 namespaces) to one budget of 3,000,000 units, and parsing the page cost about 277,000 units per namespace, so from the
  eleventh namespace of a request nothing was generated or put back. A template is parsed once, and per namespace only its
  placeholders (`((object.metadata.name))`, `((variables.tenant))`) are evaluated: about 120 units for the page. Older Kyverno
  refuses the policy (no `template` field) instead of generating less.
- `priceList.load`: one POST of a price list. Give `configMapName` (key `pricelist.json`, in the release
  namespace) or `inline`. A changed list or `revision` is a new Job; the old one is pruned.


### Composition-level showback resources (`compositionShowback`)

Off by default (the default render is unchanged). `compositionShowback.enabled` installs three CRDs (group `showback.krateo.io`, version
`v1alpha1`, as templates so an upgrade updates them; kept on uninstall because they hold billing records; `crds.install: false` leaves them
to you), runs their controllers inside the service (`CONTROLLERS_ENABLED`, `CONTROLLERS_RESYNC`, `SHOWBACK_ORG`), and grants the service
account what they need: get/list/watch the three kinds, patch their status, get namespaces. Admins (`compositionShowback.admin.groups`,
default `admins`) get a ClusterRole/ClusterRoleBinding to create, change and delete them; tenants are never bound by this chart's RBAC.

| Kind | Scope | What it is | What showback does |
|---|---|---|---|
| `MeterDefinition` | cluster | Which child objects are metered and how: `metric`, `unit`, `match.resource` (group, kind), optional `match.blueprints` and `match.where` (equality on dotted paths), optional `class` (`from` paths with an optional `map`, and a `default`), `quantity` (a `value`, or a `path` with `factor`, `offset`, `mutate` none\|ceil\|floor\|numbool), `attributes`. | Validates it (the OpenAPI schema, plus path syntax and the quantity rules) and writes the `Ready` condition. It does **not** write `status.childrenWatched` and `status.objectsObserved`: the collector, which consumes the definition, owns them (showback patches the conditions only). |
| `PriceList` | cluster | `currency`, `validFrom`, `prices[]` of `blueprint` (`*` = any), `metric`, optional `class`, `unitPrice` (a decimal string), `per`. | Loads it into the price table (ids `pricelist/<name>`): rating takes the most specific match, and for each `(blueprint, metric, class)` a list with a later `validFrom` closes the periods of the earlier ones from its own `validFrom`. Status: `loaded`, `rows`, `Ready`. An invalid list loads nothing and keeps what it loaded before; two lists pricing the same key at the same `validFrom` conflict (the first by name wins). Deleting a list, or a row from it, closes its periods now; history is never deleted. `POST /v1/pricelists` stays as the path the controller uses, and for periods loaded through it. |
| `Charge` | namespaced, in the tenant namespace | `composition` (a composition name, empty = the whole tenant), `description`, `type` `Recurring`\|`OneOff`, `amount` (decimal string), `currency`, `per: month` (Recurring), `validFrom` and `validTo` (dates), `reason`. | Bills it into usage rows (source `charge`, metric `charge`, resource `<namespace>/<name>`, blueprint the composition's or `_tenant`, class `""`), rated at 1 per currency unit. **Recurring** = the amount per calendar month (UTC), prorated by the hour: each closed hour is `amount / hours in its month`, so a whole month sums to the amount; it starts at 00:00 UTC of `validFrom`, is back-dated, and ends at 00:00 UTC of `validTo` (**exclusive**) or never. **OneOff** = one row, the first hour of `validFrom`, once. The tenant is the `krateo.io/tenant-user` label of the namespace (no label: `NoTenant`, nothing billed). A `composition` is looked up by name in the ledger (not found yet: `CompositionNotFound`, retried at the next resync). Status: `billedThrough` (the UTC date of the newest hour billed) and `Ready`. Rows already billed are never withdrawn: an edit re-bills the windows under the same ids (the newest wins), a shortened or deleted charge keeps what it billed. |

Optional, with Kyverno (`policies.kyverno.io/v1` `ValidatingPolicy`, `MutatingPolicy` and `GeneratingPolicy` must be served or the render fails):
`compositionShowback.charges.policies.enabled`.

- `showback-charge-admin-only` (ValidatingPolicy): only a user in `compositionShowback.admin.groups` (or `system:masters`) creates, updates or deletes
  a Charge, whatever RBAC says; the namespace and garbage-collector controllers may delete (or deleting a tenant namespace would hang on its
  Charges); `showback.krateo.io/created-by` cannot change after creation.
- `showback-charge-created-by` (MutatingPolicy): on create, stamps `showback.krateo.io/created-by` from `request.userInfo.username`, over any value
  the object carried.
- `showback-tenant-charges` (GeneratingPolicy): in every tenant namespace (label `krateo.io/tenant=true` and a non-empty `krateo.io/tenant-user`) a
  Role `showback-charges-reader` (get and list on `charges`) and a RoleBinding to the user of the label: a tenant reads the Charges of its own
  namespace only, never a ClusterRole. In a namespace with the label `identity.krateo.io/access=none` this Role and the Roles of the tenant pages
  have no rules and no RoleBinding, so the user reads nothing there; without the label both are back. A RoleBinding that somebody deletes in such a
  namespace stays away. A binding made before the controller restarted can stay until it is deleted; it grants nothing.
  The same Roles stay without rules in a namespace that is no
  longer a tenant's. The grants Kyverno's background controller needs ship with the chart (`rbac.aggregateToKyverno`).

The service reads the resources with a dynamic client; with more than one replica the controllers run in each (idempotent writes).

### The Cost showback portal page (`portal`)

A fourth block, off by default. It needs the portal's widget CRDs (frontend-crds 1.8.231 or later, the chart's
`krateo.io/requires-frontend-crd`) and `tenantView.enabled`.

- Platform page (sidebar: Administration, "Cost showback"): month and tenant filters, the AI cost (USD) and
  measured-not-billed tiles, a USD cost-by-blueprint chart per day, and the usage table. It lives in
  `tenantView.namespace` and reads the RESTAction `showback-platform` (read-only GET `/v1/showback` and
  `/v1/pricelists`), which the guard policy allows because of that namespace. `portal.admin.groups` (default `admins`)
  read it through a namespaced Role; `system:*` groups and `*` are refused.
- Tenant page: the same page without the tenant filter, bound to the generated `showback-tenant` RESTAction, which now
  also takes a `month` (`YYYY-MM`, turned into `from`/`to`, daily). With no month, no `from`/`to` and no `granularity` it
  answers for the current month; a query that names `from`, `to` or `granularity` behaves as before. The guard policy checks
  the same path text, so a tenant still reaches only its own rows.
- Tenant page, for every tenant: the GeneratingPolicy `showback-tenant-page` (cluster-scoped, rendered when `portal.enabled`)
  watches namespaces labelled `krateo.io/tenant=true` with a non-empty `krateo.io/tenant-user` label, the same selector as the
  RESTAction policy, and generates in each the page widgets. A second one, `showback-tenant-page-access`, generates a namespaced Role
  and RoleBinding (both named `showback-page-access`) that let that tenant's user (the label's value) read exactly the page's widgets and the one
  RESTAction, and nothing else (never a ClusterRole). Tenants that exist at install are covered (`generateExisting`) and so are
  tenants onboarded later: nobody edits values. The access policies look at every namespace
  and decide by what it is at that moment: one that has lost the label keeps the Role without rules, one that never was a tenant's gets nothing (three
  reads per policy). `synchronize` is on for the Role, the RoleBinding and the RESTAction: a deleted or
  edited one is put back at once. It is off for the widgets, because with it Kyverno writes all widgets of a page again once for every
  widget. A deleted part of the page comes back with Kyverno's next pass, by default within an hour; so does an edited one (`BACKGROUND_SCAN_INTERVAL` of its background controller, one hour by
  default), or as soon as its namespace changes.
  **How long a pass takes** depends mostly on Kyverno's own limit of requests to the API server (`clientRateLimitQPS` of the background controller, 100 a
  second by default). A pass writes about 100 objects per tenant namespace with every page on, with two requests each: about 2 seconds
  per namespace at the default, so about 4 minutes for 120 namespaces (calculated). Measured with 122 to 124 namespaces and a limit of 200: 124 to
  143 seconds, 93 objects per namespace. A pass must end before the next one begins, and a new namespace waits behind a pass that is running:
  during the hourly check a new area's pages can take up to a minute, and a change of `identity.krateo.io/access` up to a minute and a half (measured with about
  190 namespaces, 68 of them tenants': 48 and 65 seconds; at other times 2 seconds and less).
  A changed page reaches every tenant at the next `helm upgrade`, and the page goes with its
  namespace. After an uninstall the widgets stay in the tenant namespaces; nobody can read them, because the Role goes. The objects are
  rendered from the same template as the static path (`showback.portal.tenantObjects`), so they cannot drift.
  The grants Kyverno's controllers need ship with the chart (`rbac.aggregateToKyverno`, default true): ClusterRoles labelled
  `rbac.kyverno.io/aggregate-to-background-controller` (create/update/patch/delete on the RESTAction and, with `portal`, on exactly the
  ten widget kinds of the page, `roles` and `rolebindings`, and `get` on `namespaces`: who the tenant is and whether access is blocked is read when the
  Role is written; to create the tenant Role the controller must hold what it grants, which
  these cover) and `aggregate-to-reports-controller` (read RESTActions). They are for Kyverno's own controllers, never bound to a
  tenant. Set it false only when the Kyverno install values carry the same grants.
- **After an upgrade a Job removes the old access objects.** Up to 0.18.3 the Role and RoleBinding of each tenant page were named
  `showback-page-reader`, `showback-costs-reader` and `showback-budgets-reader` and came from the page's own policy. The Job `<release>-access-cleanup`
  deletes them once the new ones are there (at once in a namespace with `identity.krateo.io/access=none`), and only those with Kyverno's label of that
  policy. It runs after every upgrade for at least 20 seconds and fails the upgrade when something is left after 4 minutes: the
  Job's log names each object, what it waited for and what to do, and the users keep the page meanwhile. Once the cause is gone, run the upgrade again;
  core-provider repeats a failed upgrade by itself and does not roll back (its status names only the Job that failed, read the details with
  `kubectl -n <release namespace> logs -l app.kubernetes.io/name=showback-access-cleanup --tail=5`). Its rights exist for the run only. Going back to an earlier release: its policies make the old names again and Kyverno removes the
  new ones with their policies; for some seconds in between a
  tenant's user may not read the pages. Check afterwards that no Role or RoleBinding `showback-*-access` is left.
- `portal.tenant.namespaces` and `portal.tenant.users` are DEPRECATED and kept only as an explicit override: a listed namespace
  is rendered by Helm (the same objects, the user read from its label at install or given in `users`; the render fails when it
  cannot tell who the user is) and the policy skips it, for a namespace whose label cannot be read. Leave them empty.

### The composition-level pages (`portal.composition`)

A fifth block, off by default (with it off the chart renders exactly what it rendered before: the default render is byte-identical). It needs
`portal.enabled`, `tenantView.enabled` and `compositionShowback.enabled` (the admin page lists the resources that block installs) and Kyverno, and the
frontend-crds floor of the chart (the widgets used are all declared there).

- **Tenant "Costs" page** (sidebar `/costs`, generated in every tenant namespace by three GeneratingPolicies, `showback-tenant-costs` (the RESTActions), `showback-tenant-costs-page` (the widgets, `synchronize` off as for the page above) and `showback-tenant-costs-access` (a namespaced
  Role and RoleBinding `showback-costs-access` for that tenant's user only): month to date, the AI credit used against the allowance (a bar), a data
  status chip (up to date, or out of date with the failure class of the feed, or "no data reported yet"), and a table of the month's compositions with
  their blueprint, state and cost, including the tenant's child platform composition (`portal.composition.platformBlueprints`), then the tenant-wide
  **Charges** line, the AI usage and anything attributed to no composition, so the lines add up to the total. A click on a composition opens, on the same
  route (`/costs?composition=<id>`), its **items** (metric, class, quantity, unit price, cost; a line nobody priced reads "No price set", never zero) and
  its **external resources**, current and ended (an end that was inferred, not observed, reads "estimated"). The month picker covers the last twelve months.
- **AI credit.** One source: the ConfigMap the credit enforcer (the trial-reaper) writes, `portal.composition.credit.configMap` (default
  `llm-credit-state` in `krateo-system`, the names its contract documents). It has one data key per tenant namespace and, as the value, a JSON object
  with the plan, the state (`active` or `suspended`, with a `reason`), the allowance and the spend over the plan's window. The bar reads that entry
  through `GET /v1/credit` (a fifth stage of the tenant RESTAction, pinned to the tenant like the others): the used amount and the allowance are the
  enforcer's own, over its own window, so the bar and the suspension can never disagree. A tenant with no entry (a plan that is not metered), or a
  platform where the ConfigMap does not exist yet, shows **No AI credit limit**: no allowance is ever invented. A suspended tenant shows the bar full
  and its reason (`trial_exhausted`: "trial credit used up", `monthly_limit`: "monthly limit reached"). An unreadable entry shows "AI credit
  unavailable" and nothing else on the page is affected. The chart keeps no table of plans or amounts; the **BREAKING** removal of
  `portal.composition.aiCredit` (and of the `llm.krateo.io/plan` annotation it read) is in the CHANGELOG. The chart grants showback's ServiceAccount
  get, list and watch on that one ConfigMap by name (a Role in its namespace) and nothing else; reads are cached `portal.composition.credit.cacheTTL`
  (default 10s). The tile beside the bar, when no credit applies, is the month's gateway `llm_cost_usd` (read through `GET /v1/showback`).
- **Admin "Showback" page** (sidebar `/showback-admin`, in `tenantView.namespace`, readable by `portal.admin.groups` through a namespaced Role):
  tabs **Tenants** (month total, AI credit used, a data chip with the failure class and the stale feeds, an unattributed chip counting the lines of the
  last day), **Price list** (the `PriceList` resources), **Meter catalog** (the `MeterDefinition` resources with `childrenWatched`, `objectsObserved`
  and Ready) and **Charges** (the `Charge` resources of every tenant namespace, with their creator and `billedThrough`), and the **Add charge** form,
  which creates a `Charge` in the chosen tenant namespace. The resource tabs and the form run **as the signed-in person**: they are read and created
  with that person's own RBAC (`compositionShowback.admin.groups` hold it) and the Charge admission policies, so a non-admin sees the page chrome and
  is refused. The creator is never typed: Kyverno stamps it from the request (`compositionShowback.charges.policies.enabled`).
- **The coverage line** (tenant Costs page widgets `costs-coverage*`, admin Costs tab `sbc-coverage*`; the `coverage` stage of `showback-tenant-costs` and `showback-costs-platform`, `GET /v1/coverage`). Lines under the period filters, two at most, only when there is something to say. When `missingSeconds` is above zero: "Compute usage was not measured for n minutes of this period, so the costs shown can be too low." (hours and minutes above 120 minutes). When `useNotMeasuredSeconds` is above zero: "For n minutes of this period the use of some programs wasn't measured; they are counted by what they reserve." And a quieter line when `unknownBefore` is set, left out when the other two are both shown. A failed read, or an answer that calls its own figures inconsistent, shows "It could not be worked out right now whether compute usage was measured for this period." instead; it is never "0 minutes", never carries the error's text, and never blanks the cost page. On the admin tab, a range of more than 31 days with no tenant picked is refused by the API by design: no line and no failure line. The Tenants tab has no coverage stage and no line.
- **Costs tab of the admin page** (`showback-costs-platform`, widgets `sbc-*`, same namespace and Role): the cost rows of **any organization, tenant and
  service** over a **day, a month or a freely chosen range**. The Month select at the top gives the period; a range of days picked in the date picker of
  the tab wins over it (pick one day twice for a single day), the days being UTC days as the rollups are. **Rows: per day or per month** (a month is
  the daily rows added in the page, so a range that does not start on the 1st is exact). Organization, tenant and service are Selects whose options are
  the ones found in the data; a value is `@uri`-encoded and can never add a parameter. The read is the admin's own JWT (`exportJwt`), so nobody reads more
  than through `GET /v1/showback` before. Totals are per currency, never added across currencies.
  **Group by tag** (one or several, at most 5) adds a Tag column: the value of the tag, or "Untagged" where the row has no value for **that** tag (not "has no tag
  at all"); with several tags each cell reads `key=value`, a dash for no value. The "Untagged" cell of a single tag is a translated (`stringValueKey`), muted cell. The rows of a grouping add up to the same total as without it, so the export carries the Tag column
  and the same sum. **Only this tag** keeps the rows that carry `key:value` for every choice (one value per tag). The two choices are Selects that write one
  comma-joined parameter; the RESTAction splits it at the commas that are not escaped and sends `tagKey` and `tag` as repeated, encoded parameters, so a value
  can never add another parameter. The choices come from `GET /v1/tags` over the same window and selection. The texts of the tab are in
  `hack/portal/costs-texts.json` (key, English, Italian) for the frontend's translation files.
- **The tenant's own costs by tag** (tenant Costs page, widgets `costs-tags-*`, stages `tags` and `byTag` of `showback-tenant-costs`): the same two choices over the
  tenant's own tags of the month, then the total per currency, one row per tag value (*Untagged* is a row of its own; several tags read `key=value, key=–`) and the rows by
  service and metric. All three tables are summed from the same whole ten-thousandths, and the values with *Untagged* add up to the month's total. The section is there only
  when the month has tags, or when they could not be read (then it holds a notice). The API's own words `*` and `untagged` are not taken as tag keys on this page.
  Tag values are free text and are shown as they were written, to the one person the namespace belongs to (Role `showback-costs-access`): **personal names don't belong in tags**.
  Known limit: the *Month to date* tile adds up the amounts in USD only, as before; the tag tables show one total per currency, so they equal the tile when the prices are in USD.
  `hack/kind/platform-e2e.sh` (step 11) checks it with two tenants that use the same key with different values.
- **Export of that view** (CSV, JSON or PDF) is the **Export control of the Table widget** that the chart does not replace: the frontend sends snowplow's
  `POST /export` for the table's own read with the page's selection (`extras`), so the file holds exactly the rows of the selection, read with the
  signed-in person's rights (an export never returns more than the same `/call`), and snowplow writes the audit event and the formula guard (text cells that
  start with `=`, `+`, `-`, `@`, tab or CR get a leading apostrophe). The tab's rows table is `exportable` (not switched off) and its cost and quantity cells
  are decimal cells holding a plain number written as text (`-1.5000`, the type the widget definitions declare). An export version whose formula guard does not recognise plain numbers puts an apostrophe in front of a negative amount in the CSV (JSON is not affected); see https://github.com/krateo-platformops/snowplow/issues/2008. The table and the totals are written from the same whole ten-thousandths, so the cost
  column of the file adds up to the total the page shows, to the last digit. More than **2000 rows** are neither shown nor exported: a cut list would not
  add up to the total, so the page says "narrow the selection". The tenant page's tables carry the same control, so a tenant exports its own list and no
  more (the RESTAction of that page reads that one tenant). The page needs the portal frontend version that ships the Table export (1.8.232 or later).
  `hack/portal/test-costs-view.py` runs the filter over invented rows (two currencies, negative cost, formula-like names, per-day and per-month, 2000
  and 2001 rows) and checks the sums and the notices.
- **Isolation.** The tenant page reads showback through three generated RESTActions, `showback-tenant-costs`, `showback-tenant-composition` and `showback-tenant-utilization`, in the
  tenant's namespace. The guard policy admits each of them only with every stage's `path` equal to one of an allow-list of paths with the tenant
  spliced in from the namespace label, the tenant first and once, every request extra `@uri`-encoded or matched against a fixed pattern. The
  generating policy and the guard include the same template (`showback.costs.path`), so the two cannot drift; the existing `showback-tenant` rule is
  unchanged. A tenant can therefore read only its own rows, feeds and ledger, and never another tenant's, through the page or by writing its own RESTAction.
- Kyverno's background controller also needs the widget kinds `progresses`, `tags` and `buttons` (added to the aggregated ClusterRole when this
  block is on). The deprecated `portal.tenant.namespaces` override does not cover these pages.

### After a restore

A restored ledger comes back with rows that are still open; `hack/restore/close-open-rows.sql` ends them at the time their feed last saw them, before showback starts, so that a tenant is not billed for the outage. See `docs/restore.md`.


## Rules for the portal pages

The pages are drawn by the portal's frontend, whose handling of Selects that are bound to the address has limits. A page that does not respect them can freeze the browser tab (measured on a
production build of frontend 1.8.233: the address flipped hundreds of times in half a minute and the page stopped answering).

1. Put `defaultValue` on at most one Select per page that is bound to the address (`queryParam`) while the platform may run a frontend older than 1.8.235. With two or more, such a frontend can keep
   re-reading the page's data without end when the address has no parameters. From frontend 1.8.235 on, several are safe; a chart that relies on it must require `krateo.io/requires-frontend: ">= 1.8.235"`.
2. Never rely on a parameter being in the address. A RESTAction must give every parameter it reads a default of its own, the same one the page shows, and treat `*` as "all", because clearing a Select with a
   default writes `*`.
3. A Select with several choices writes them into one parameter, separated by commas. From frontend 1.8.235 on, a comma inside a value is written as `\,` and a backslash as `\\`. A RESTAction that splits such
   a parameter must undo that; values without a comma are written exactly as before.

On the pages of this chart the month Select keeps its preset (this month, from the page's own answer). The range Select of the Costs page and of the admin page has none: no `range`, `*` or an unknown value is the
last day, decided by the RESTAction, and the placeholder says so ("Last day"). `*` as the month means all months, `*` as the tenant means all tenants (admin page only).

`hack/portal/portal_lib.py` (`presets`) counts the presets of every rendered page and `test-portal.py` / `test-composition.py` fail for a second one (with planted
counter-examples). The limit may be relaxed from frontend 1.8.235, which repairs the remounting.
