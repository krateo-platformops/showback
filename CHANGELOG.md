# Changelog

## Unreleased

### Changed (the default peers of the ingress rule)

- The default peers now include the collector's child-reader.

### Changed (a change of a tenant page writes each object once)

- **What.** The policies of the tenant pages (Cost showback, Costs, Budgets) generate the widgets with `synchronize` off. With it on, Kyverno wrote all widgets of a page again once for every widget of it, at each change and at each pass, in every tenant namespace.
- **Who may read a page** is a policy of its own now, with `synchronize` on: `showback-tenant-page-access`, `showback-tenant-costs-access`, `showback-tenant-budgets-access`. The Role and RoleBinding in a tenant namespace are named `showback-page-access`, `showback-costs-access`, `showback-budgets-access` (were `showback-*-reader`); what they allow is unchanged. Who the tenant is and whether access is blocked is read from the namespace when the Role is written; the chart gives Kyverno's background controller `get` on namespaces for it. These policies and `showback-tenant-charges` look at every namespace, not only at those with the tenant label. A blocked customer's cost roles are emptied and their bindings removed (namespace label `identity.krateo.io/access=none`), those for the charges too, and a binding that somebody deletes there stays away; without the label both are back. A binding made before the controller restarted can stay until it is deleted; it grants nothing. A namespace that is no longer a tenant's loses its access to the pages and to its charges: its Roles stay without rules, at once, or at the start of Kyverno's background controller. A namespace that never was a tenant's gets no object.
- **Different from before:** a deleted part of the page comes back with Kyverno's next pass, by default within an hour (before: at once). The same holds for an edited one. A tenant's user can do neither with this chart's rights. During that pass a new tenant's pages can take up to a minute (measured with about 190 namespaces: 48 seconds).
- **Before you upgrade:** nothing to set. A Job runs after every upgrade and removes the old Roles and RoleBindings once the new ones are there; it holds its rights (list and delete of those three names, get of the three new ones, get of namespaces) for the run only. **An upgrade takes at least 20 seconds longer.** The Job fails the upgrade when one is left after 4 minutes; its log names the object, what it waited for and what to do: `kubectl -n <release namespace> logs -l app.kubernetes.io/name=showback-access-cleanup --tail=5`. The users keep the page meanwhile. Run the upgrade again once the cause is gone; core-provider does that by itself and does not roll back.
- **Going back:** the earlier release makes the old names again; for some seconds in between a tenant's user may not read the pages. Check afterwards that no Role or RoleBinding `showback-*-access` is left.

### Changed (the usage collector's marks are not tags)

- **What.** The keys `cmp.krateo.io/project-row`, `cmp.krateo.io/filled`, `cmp.krateo.io/ended` and `cmp.krateo.io/child`, with which cmp-usage-collector marks its records, are left out of the tag catalogue and the per-tag-set rollup, so they are no choice on a Costs page, for a tenant and for an administrator. `cmp.krateo.io/openstack-project` stays: costs can be split by it. Records that carry the marks are accepted and rated as before; no sum changes.
- **Before you upgrade:** nothing. The first start recreates the per-tag-set rollup view; the table and every rolled-up day are kept. A saved read over several tags that names one of the four keys is refused; `/v1/showback` with a single `tagKey` answers as before. Going back keeps the recreated view.

### Added (a tenant splits its own costs by tag)

- **What.** The tenant Costs page has the two choices of the admin Costs tab, **Group by tag** and **Only this tag**, over the tenant's own tags of the month picked: the total per currency, one row per tag value with *Untagged* as a row of its own, and the rows behind them by service and metric. The values and *Untagged* add up to the total of the page. At most 5 tags at once and 2000 rows; past either the page says so and shows no cut list. The quantity of each row has its unit. A month without tags shows the page as it was. A failed read shows a notice in this section and leaves the rest of the page alone.
- **How.** Two more stages in `showback-tenant-costs`: `tags` (`GET /v1/tags`, the choices) and `byTag` (`GET /v1/showback` with the chosen tags). The tenant comes from the namespace's label, as in every other stage, and the guard policy admits exactly these two paths, for this RESTAction only.
- **What a tenant can read now:** its own tag keys and values. The reader is the one person the page's Role is bound to. Values are shown as they were written, so personal names don't belong in tags.
- **Before you upgrade:** nothing to set. The tenant's Role for the Costs page names eleven more widgets, `get` only, in the tenant's own namespace (reviewed in `hack/grants/tenant-grants.expected.yaml`); no new RESTAction and no ClusterRole. The frontend and frontend-crds floor is unchanged: the texts are the ones of the admin tab, and the average price has one sentence per unit (seven new keys `app.showback.usage.price-per-*`); an earlier frontend shows the English text. Going back to the previous chart removes the section from the page; its eleven widgets stay in the tenant's namespace, where nothing uses them.

### Added (the Costs pages show usage in core-hours and GiB-hours, with the unit)

- **What.** The Costs pages, the usage table and their export have a *Unit* column, and the quantity is what a person used: the hours of a level (core-hours, GiB-hours, instance-hours), the number of a counted thing, an amount in its currency. The page of one composition shows the average price per unit (`0.05 USD per core-hour`). Where a quantity cannot be given the page says why in its place; the cost is always shown.
- **Costs, prices, what is rated and what was stored don't change.** `GET /v1/showback` and `GET /v1/composition-items` keep every field and gain `usage`, `usageUnit`, `usageState` (and `usagePrice` on composition items).
- **New value `usageMetrics`**: which metrics are levels and which are counts. The default has every metric cmp-usage-collector sends; add those of your own sources. A metric of a MeterDefinition needs no entry.
- **Before you upgrade:** nothing. The three daily tables get two columns at the first start and every day within `retention.rawMonths` is filled by the refresh that follows; older days read "not available". 14 new text keys are in `hack/portal/usage-texts.json`; a frontend that does not have them yet shows the English text. No right changes.

### Fixed (a tag choice on the costs page could fail)

- **What.** On the admin Costs tab, *Group by tag* and *Only this tag* could end in the notice that the costs can't be read or, with another filter set, in an empty table. The address of the read now writes each tag parameter out, as snowplow expects it. Without a choice nothing changes.
- **Before you upgrade:** nothing. No value, right or text key changes.

### Changed (a crossed budget threshold shows on the portal's bell)

- **What.** The Kubernetes Event of a crossed budget threshold has the type `Warning` (was `Normal`). The portal's bell marks and lists warnings first; a `Normal` event was only a row for somebody who opened the list. Who can read it doesn't change: whoever may list events in the release namespace. The budget Alert matches the Event by its reason and is not affected.
- **Before you upgrade:** nothing. Events already written keep their type.

### Documentation (what 0.18.0 rates again)

- Since 0.18.0 the hourly derivation compares the ledger with the RATED hours. In the last 72 hours an hour that has usage and no rating, or a rating that states another quantity, other tags or another blueprint version than the ledger, is rated again, also with `rating.repairUnrated.enabled: false`. The amounts of such hours can rise or fall. Older hours are not touched.

### Added (the Costs pages say when part of the period was not measured)

- **What.** The tenant Costs page and the admin Costs tab show one line under the period filters when the compute feed did not measure part of the period ("Compute usage wasn’t measured for 10 minutes of this period, so the costs shown can be too low."; over two hours it says hours and minutes), a line when use is billed and some programs had no figure ("For 20 minutes of this period the use of some programs wasn’t measured; they are counted by what they reserve."), and a quieter line when the start of the period is before the first measurement. At most two lines: the quieter one is left out when the other two are both shown. Nothing is shown when there is nothing to say. It reads the coverage stage of `showback-tenant-costs` and `showback-costs-platform` (a stage of its own: a failed read never takes the cost page with it).
- **A failed read is not "0 missing".** When the coverage read fails, or its own figures say they are inconsistent, the page says it could not be worked out right now; the error's text is never shown. Across tenants the API serves at most 31 days: a longer range with no tenant picked shows neither line nor failure.
- **Before you upgrade:** the frontend and frontend-crds floor goes to **1.8.250**: this version cannot be installed with an earlier frontend. Six new text keys (`app.showback.costs.not-measured`, `-long`, `-unknown`, `-failed`, `app.showback.costs.use-not-measured`, `-long`) are in `hack/portal/costs-texts.json`; four new Paragraph widgets on each page and in the tenant Role (reviewed in `hack/grants/tenant-grants.expected.yaml`: four names on paragraphs, nothing else).
- **`GET /v1/coverage` also answers `useNotMeasuredSeconds`**, per tenant and in total: the measured time in which a collector bills by use and not every program had a figure (compute records tagged `basis` `some` or `none`, cmp-usage-collector 0.14.1). Those programs are counted by what they reserve. No cost changes, no table changes, and with an earlier collector the figure is 0.

### Changed (the Budgets pages: change, delete, create in a side panel, lists)

- **What.** The admin page is titled *All budgets*. Each row has a menu with *Change* (limit, thresholds, note, in a side panel) and *Delete* (after a confirmation); the *Create budget* button at the top right opens the form in a side panel instead of the form sitting below the table; organization, tenant and blueprint are picked from lists (four new RESTActions `showback-budgets-options-org|tenant|blueprint|currency`, a GET of the monthly overview as the signed-in person); the limit is a number field; money is grouped; *Complete* is plain text and only a gap is a coloured tag; a missing value shows "—"; *Used* comes right after the status; the form is one section (its name field is now `budgetName`); the create form starts with the currency when all the costs are in one (a fourth options RESTAction, `showback-budgets-options-currency`); a failed read shows one title and a *Try again* button that reads the page again (a GET of the page's own RESTAction, not a second visit to the page); the panels' buttons read *Create budget* and *Save*; the change panel shows the currency (it cannot be changed) in the help line of the limit; saving reads the budget again first and sends the version of THAT read, and goes on only if the limit, thresholds, note, scope and currency are as when the panel was opened (a status written meanwhile does not stop anybody): otherwise, or on a 409 between that read and the write, the person reads "This budget has changed since you opened this panel" and nothing is stored.
- **Before you upgrade:** nothing to switch on. The new Roles name the new widgets and RESTActions; the key `app.showback.budgets.admin.subtitle` changed its text and `app.showback.budgets.error.text` and `app.showback.budgets.form.heading` are no longer used. `app.showback.budgets.error.retry` and `app.showback.budgets.empty.admin` are no longer used (the retry button takes the common `app.common.action.retry`); three keys are new (`app.showback.budgets.edit.save`, `.edit.changed-meanwhile`, `.form.help.limit-in`). **The frontend and frontend-crds floor goes from 1.8.242 to 1.8.247** (the texts of the Budgets pages in both languages; what the pages do needs 1.8.243 only). A budget that is gone, a name already taken and a budget that is not accepted are each answered with a sentence of their own.

### Fixed (text of the two platform alerts)

- The alerts `showback-unattributed` and `showback-feed-stale` carry their text in `spec.description`. It was in `spec.message`, a field the Alert kind does not have, so it was not shown anywhere.

### Fixed (switching budget alerts off removes their Alerts)

- **Switching budget alerts off removes their Alerts.** The chart does it itself: a hook Job (`showback remove-budget-alerts`) runs after an upgrade with budgets or their alerts off, with a right that exists only for that run (list and delete Alerts in the release namespace). It deletes only Alerts that carry a Budget's UID label and fails the upgrade if one is still there after 4 minutes. It renders only where the Alert API is served and `compositionShowback.enabled` is true: switch budgets off before switching that off. An uninstall leaves the Alerts (nothing runs at an uninstall); the README says how to remove them. **Before you upgrade:** nothing; whoever installs the chart needs the right to create a Role with `list, delete` on `alerts.observability.krateo.io`.

### Changed (the log Alerts match the message of the line)

- The Alerts (unattributed, stale feed, stored usage without a rating) count the console lines whose `msg` is their marker; a line that only mentions the marker elsewhere is no longer counted.
- They now also fire when the release has another name: they no longer select by `ServiceName`, which carries it. `compositionShowback.alert.serviceName` is deprecated and has no effect; it is still accepted, so an existing setting does not break the update.

### Added (stored usage without a rating is found and rated)

- **Off by default. Switched on (`rating.repairUnrated.enabled: true`), the totals of past periods can rise**: stored usage that had no rating gets one.
- **What.** Switched on, stored usage without a rating is found and rated every 5 minutes (`showback.rating.missing`): the first pass after a start and one pass a day look at every row kept, the others at the last 72 hours. A row is named by its whole key, not by its record id alone. A row that has a rating is rated again only when the stored usage states something else, with the price list as it stands then. Budgets count rows without a rating as unrated.
- **Usage with no price** is rated once a price period that covers its time is loaded (only a period whose own validity includes that time). An amount already stated, zero included, is not changed. At most 10,000 rows per pass (`showback.rating.priced_later`).
- **Metrics.** `metrics.enabled: true` serves `GET /metrics` (numbers only) on a port of its own (9090), never on the API port; off by default. With `networkPolicy.ingress.enabled` only `metrics.peers` may connect.
- **Alert.** With the platform Alerts on (`compositionShowback.enabled` and `compositionShowback.alert.enabled`), an alert-provider Alert fires on `showback.rating.missing` and `showback.rating.repair_failed`.
- **Before you upgrade:** nothing changes unless `rating.repairUnrated.enabled` is set (default false). Before setting it, note that totals of past periods can rise; keep it off while a backup is being restored.

### Fixed (way-back instructions: delete only the 0.13.3 pod)

- `hack/way-back/README.md` step 3 said "delete the restarting 0.13.3 pod"; deleting every showback pod (for example by label) also restarts the newer pod that is still serving, and any start of 0.15.x or later drops the price dictionary again. The step now says to find the 0.13.3 pod by its image and delete it by name, and a new step 4 checks `EXISTS DICTIONARY showback.price_dict` (must be 1) before the way back counts as done. Text only: no chart, image or schema change.

### Added (coverage: how much of a period the compute feed measured)

- **Why.** A window the collector never measured leaves no row and no zero, so the customer's day is simply cheaper and nothing said so (the stale limits do not see a gap that closed).
- **What.** `GET /v1/coverage?from=&to=[&tenant=]` (in the OpenAPI document): per tenant `expected`, `measured`, `windowSeconds`, `missingSeconds`, and `unknownBefore` when the period starts before the oldest day the raw retention keeps. It counts the COMPUTE feed only (distinct window starts of `compute.cpu`); expected runs from the latest of `from`, the tenant's first window and the oldest day kept, to the earliest of `to`, now minus 15 minutes and, for a retired tenant, its last window. A changed window length is counted per length in seconds, on the grid of the smallest. The tenant starts at the earlier of its first heartbeat and its first measured window, a retired tenant ends at its newest measured window (the feed state's own `last_window_end` is never written). More measured than expected is never clipped: a `500` with a tenant named; across tenants that tenant is marked `inconsistent` and the others keep their figures. A tenant whose name returns later has the gap between its lives counted as missing (not solved here). Nothing is estimated; no cost changes. A tenant reads its own tenant without a token (as `/v1/feeds`); a read across tenants needs the admin token and at most 31 days.
- **Measured** (ClickHouse 26.10, 400 days, 200 tenants, 69 million rows): one tenant and a month 5-8 ms, 33 thousand rows, 2.5 MiB; all 200 tenants and a month about 0.2 s, 340 MiB.
- **The pages read it** in a stage of their own, `coverage` (continueOnError, its own `coverageError`, so a slow or failed read never takes the cost rows away): in `showback-tenant-costs` (the month window; the tenant guard admits that one exact path, tenant first and once) and in the admin Costs tab's `showback-costs-platform` (the same days as the cost read; a tenant picked is named; across tenants the API serves at most 31 days). The line that shows it is the page templates' own change.
- **Before you upgrade:** nothing: a new read, no migration.

### Changed (one more platform tag: `krateo.io/request-defaults`)

- **What.** The key `krateo.io/request-defaults` is one of the platform's own tag keys, like `basis` and `class`: a caller's tag cannot use it, and it is left out of the tag catalogue and the per-tag-set rollup.
- **A start recreates the per-tag-set rollup view when its filter lacks a reserved key.** The rollup table and every rolled-up day are kept; the view fills it again from the raw rows on its next refresh.
- **Before you upgrade:** a collector that writes this tag (`childReader.requestDefaults`) needs this release or later; an older showback lists it as a tag of the customer. Going back to the previous release keeps the recreated view, which filters one key more.

### Added (optional CA for the JWKS call)

- **What.** `AUTH_JWT_CA_FILE` (chart: `auth.jwt.caBundle {configMap, key}`) names a PEM file with a CA that is trusted **in addition to** the system roots when the JWKS is fetched over `https://`. TLS 1.2 or higher, verification is never skipped. The file is read again for every key-set fetch (connections are not kept alive for it), so a renewed CA is trusted without a restart. An unreadable file or one with no certificate refuses to start, naming the file; a file that turns bad later keeps the last good CA and is logged with the time since which it is unusable, again at most once an hour while it lasts. With the CA set, a redirect to anything but `https://` is refused (it names the target). The setting is refused with a JWKS URL that is not `https://`, with a PEM public key, and (in the chart) with an empty `jwksUrl`.
- **Side effect:** with the CA set, the JWKS call uses its own transport, which does not follow `HTTPS_PROXY`/`NO_PROXY` from the environment (without the CA the default client does, as before). The call goes to a Service inside the cluster.
- **Before you upgrade:** nothing changes unless `auth.jwt.caBundle.configMap` is set (default empty: the rendered Deployment is byte-identical to the previous chart, and plain `http://` to a cluster-local Service host works as before). Give the ConfigMap with the public CA certificate only, never the CA's Secret.

### Changed (Utilization: own dates are one more choice of the range Select)

- **Why.** The range Select and the date picker were two controls writing two different things (`range`, `from`/`to`) that fought over which one wins; choosing a preset after picking dates did nothing visible.
- **What.** The date picker (tenant Costs page, admin Utilization tab) no longer names `queryParamFrom`/`queryParamTo`: the frontend writes `range=custom` plus `from` and `to` in whole seconds since 1970. The range Select has a fifth option, **Own dates** (value `custom`, key `app.showback.common.own-dates`); its default is still the last day. The RESTActions read `from` and `to` only when `range` is `custom` (the seconds become RFC 3339 times) and the preset otherwise; one of the two alone, a `to` before the `from`, or letters are passed on and the API refuses them, as before. The admin Utilization tab has its own picker, `sba-util-dates`; the Costs tab keeps `sba-dates` (calendar days).
- **The two admin tabs no longer share names.** The Costs tab's picker (`sba-dates`) now writes `dayFrom` and `dayTo` (before: `from` and `to`, the names the Utilization tab uses for seconds); the Costs view reads those, so a value left in the address by one tab is never read by the other.
- **A line while the dates are missing.** `Own dates` chosen and no dates picked yet: a line above the tables says "Pick the dates; until then the last day is shown." (key `app.showback.common.own-dates-wait`).
- **Before you upgrade:** the tenant guard policy is unchanged in shape (one expression per path, the tenant pinned first, once). The key `app.showback.common.own-dates` is not in the frontend's catalogs yet (the text shows in English until it is). An address with `?from=...&to=...` in RFC 3339 and no `range` (an old bookmark), on either tab, now reads the preset or month; the Costs tab's old `from`/`to` are not read any more (its new names are `dayFrom`/`dayTo`).

### Added (response times: one OpenTelemetry server span per HTTP call)

- **Why.** Response times are measured for the platform's services; showback recorded no timing of its calls.
- **What.** With `otel.endpoint` set (default empty = off), one span per call with the route pattern, method and status code, service name `showback`;
  never a tenant, a query string or a person. `/healthz` and `/readyz` are not traced. New dependencies: the OpenTelemetry SDK and OTLP/HTTP trace exporter.
- **Fixed in the same change:** requests in flight are finished and spans are sent before the process ends (on a stop it waits for both, at most 10 seconds, below the 30 seconds Kubernetes gives a pod by default).
- **Before you upgrade:** nothing changes unless `otel.endpoint` is set.

### Changed (frontend floor 1.8.242)

- **Before you upgrade:** the frontend and frontend-crds floor of the chart (`krateo.io/requires-frontend`, `requires-frontend-crd`) goes from 1.8.236 to **1.8.242**, the first frontend whose translation files carry the texts of the Costs tab (`app.showback.costs.*`, Italian and English, with the translated "Untagged" cell). Below it the tab still works and shows its English texts. The installer refuses a pin below the floor.

### Fixed (the Costs tab: one number format, no empty Tag column)

- The totals table at the top wrote its cost as text ("46.0859" with a dot in every language) while the table below it is a decimal column that the portal formats in the person's language ("20,0000" in Italian): the totals are now decimal cells too.
- The **Tag column** and its cell are left out while nothing is grouped (it showed a dash in every row); with a grouping the column is there, with a cell in every row, so the export carries it.
- The **cost and its currency are the 2nd and 3rd column** of the Costs table (after the period), so on a phone, where the table scrolls sideways, the main figure is in view without scrolling. The table's own Export follows the table, so a CSV or JSON file carries the columns in the same order (Period, Cost, Currency, Organization, Tenant, Service, Metric, [Tag], Quantity); the API fields and query parameters are unchanged.
- **Before you upgrade:** a file exported before has the columns in the old order; nothing else.

### Added (the pages follow `tenancy.word`: tenant or organization)

- **Why.** On a main platform each customer is shown as an "Organization", but every showback page said "Tenant". The portal chart already has the value `tenancy.word` (`tenant`, the default, or `organization`); showback now reads the same value, with the same name and the same default.
- **What.** With `tenancy.word: organization` every visible text that names the customer says organization: the Tenants tab, the select and the column "Tenant", "All tenants", the page subtitle, the charges table and the Add charge form, "By composition (pick a tenant)". Only texts change: labels, object names, API fields and query parameters keep their names. Each text has a second translation key with the ending `-organization` and the English text beside it, chosen together by the helper `portal.tenancyKey` / `portal.tenancyText` (`templates/portal/_tenancy-word.tpl`, the same file as in the portal chart). An unknown word fails the render.
- **The Costs tab, a special case.** It has two filters: `org` (the fixed name the collector writes on every record of an installation) and `tenant` (the customer). With the word organization the customer filter, the column and the export heading say "Organization", and the `org` filter says "Platform" ("All platforms"). The API fields and query parameters do not change.
- **The alert messages** `-unattributed` and `-feed-stale` follow the word too ("tenant" / "An organization's feed").
- **Before you upgrade:** nothing; unset renders what it rendered before (`hack/portal/test-tenancy-word.py` checks that unset equals `tenancy.word: tenant`). Three `-organization` keys are not in the frontend catalogs yet and are in `hack/portal/tenancy-organization-texts.json` (English and Italian); until the frontend carries them the English text shows.

### Added (group the Costs tab by tag)

- **Group by tag** and **Only this tag** in the Costs tab of the admin page. One or several tags (at most 5): a Tag column, the value of the tag or
  "Untagged" (no value for that tag), `key=value` for several. The cells add up to the page total with or without a grouping; the table's own Export carries the Tag column.
- **Fixed in the same change:** the quantity and cost cells of the Costs tab wrote `decimalValue` as a JSON number, which the published widget definitions refuse (they declare a string). They are now a plain number written as text (`1234.5000`, a point, no grouping), as on the Tenants tab. The tests now validate every resolved row against the definitions.
- **Before you upgrade:** nothing is required. A tab text without its translation shows its English text until the frontend takes `hack/portal/costs-texts.json` into its
  translation files. The Costs RESTAction gains a `tags` stage (`GET /v1/tags`, the admin's own JWT); the Role of the page names the new widgets.

### Added (a Costs tab with a selection and an export, and an OpenAPI document of the whole API)

- **Before you upgrade:** nothing is required. The chart's frontend floor (1.8.231) is unchanged; the export of the new tab is the Table widget's own Export control, which needs the portal frontend that ships it. Going back to the previous chart removes the tab and the route; nothing is stored.
- **Costs tab (admin Showback page).** Organization, tenant and service Selects, rows per day or per month, and the period: the page's Month select or a range of days (which wins). Read with the admin's own JWT through the new RESTAction `showback-costs-platform`; the API is always asked at daily grain and a month is the daily rows added in the page, so any range is exact. The Role of the page names the new widgets and the RESTAction (read-only, namespaced). More than 2000 rows are not cut: the page asks to narrow the selection, so the table, its export and the totals always agree. Tests: `hack/portal/test-costs-view.py`.
- **Export:** the rows table keeps the Table widget's Export control (CSV, JSON, PDF through snowplow's `POST /export`, with the selection, under the person's own rights and snowplow's formula guard); cost and quantity are decimal cells holding a plain number as text; an export version whose formula guard does not recognise plain numbers puts an apostrophe in front of a negative amount in the CSV.
- **`GET /openapi.json`**: the OpenAPI 3.1 description of every route (parameters, bodies, answers, and who may call it in `x-access`), embedded in the binary and served with no token (no data in it). The routes are one table; `routes_test.go` compares it with `internal/handlers/openapi.json` in both directions, refuses any registration outside the table, and carries planted controls. No route, rule or answer changed.

### Added (cost budgets: the `Budget` resource and its loop, part 1 of 3)

- **Why.** An administrator must be able to say "this tenant, blueprint, tag or organization should not cost more than this in a month" and see
  how far it is, for every cost showback rates, not only AI.
- **What.** A namespaced `Budget` CRD (scope org, tenant, blueprint or tag; month; a limit and currency; one to five thresholds in percent), a loop that
  evaluates every budget from the daily rollups every `compositionShowback.budgets.interval`, and a status with the spend, the thresholds
  reached (each recorded with the limit it was reached at; a change of the limit arms the thresholds that are out of reach again), the last twelve months and the conditions `Ready`, `PriceGap`, `DataStale`, `CurrencyMismatch`. Advisory only.
  An admin-only Kyverno policy (`compositionShowback.budgets.policies`, on with the loop) and the controllers' rights are in the chart.
- **Before you upgrade:** nothing changes unless `compositionShowback.budgets.enabled` is set (default false). The chart then needs Kyverno
  for the policy, as for Charges. The CRD is installed with the other three (kept on uninstall). Notices and the pages follow in later changes.

### Added (cost budgets: the Budgets pages and `GET /v1/budgets`, part 3 of 3)

- **What.** `GET /v1/budgets?tenant=<t>` answers the budgets whose scope is that tenant (no token, a tenant is required, `{"items":[]}` when it has none, the
  same for every tenant whether others have budgets or not). With `portal.composition.enabled` and `compositionShowback.budgets.enabled` the chart renders an admin
  Budgets page (every budget with where it stands, and a form that creates one) and, in every tenant namespace, a read-only Budgets page for the tenant's own budgets,
  through the generated RESTAction `showback-tenant-budgets` whose one path the guard policy pins to the tenant. Nav entries: `portal.composition.nav.budgets` and
  `portal.composition.nav.budgetsAdmin`.
- **Before you upgrade:** nothing changes unless both switches are on. The guard policy gains one allowed RESTAction name and path only with the budgets on.

### Added (cost budgets: notices, part 2 of 3)

- **What.** A crossed threshold is written as one Kubernetes Event (a fixed name per budget, period, threshold and notice number: a repeat after a
  crash is the same Event, a threshold armed again after a change of the limit is a new one) before it is recorded. With
  `compositionShowback.budgets.alerts.enabled` (default false) a Kyverno `GeneratingPolicy` creates one alert-provider `Alert` per threshold of each
  Budget, owned by the Budget, with no amount and no budget name in its texts. The controllers may create Events in the platform namespace (a Role). The Alert of a threshold taken out of a budget is deleted by showback (the Alerts carry the budget's UID and the threshold as labels; a Role allows `list` and `delete` on Alerts in the platform namespace, with the Alerts on).
- **Before you upgrade:** nothing changes with `budgets.enabled` false. With the Alerts on, the chart needs Kyverno (GeneratingPolicy) and the alert-provider
  CRDs, and fails the render without them. No mail: the portal and the API are the channels.

### Added (`GET /v1/capabilities` announces `resourceTags`)

- **What.** The capabilities document now also says `"resourceTags": true`: this showback stores the `tags` of a ledger revision (`POST /v1/resources`), returns them in `GET /v1/resources?open=true`, and derives the usage rows of the ledger with them. A writer that sends tags on its revisions (the usage collector's child reader with `tagResources`) waits for this entry before it starts.
- **Before you upgrade:** nothing changes for existing callers; an older showback does not list the entry, and such a writer stays not ready until it is upgraded.

### Added (optional encrypted connection to ClickHouse)

- **What.** `CLICKHOUSE_TLS`, `CLICKHOUSE_TLS_CA_FILE` and `CLICKHOUSE_TLS_SERVER_NAME` (chart: `clickhouse.tls.enabled`, `serverName`, `caBundle {configMap, key}`) turn on TLS for the connection to ClickHouse. The server certificate is always verified, against the system roots and, in addition, the given CA; the lowest version is TLS 1.2; the CA file is read again for every new connection, so a renewed CA needs no restart.
- **Off by default, and then nothing changes:** the chart renders byte for byte what it rendered before, and the program makes the connection it made before.
- **A CA file that goes bad later:** the last good CA stays in use and the problem is logged once; the connection is never made without the check. The chart mounts the ConfigMap as a directory so an update shows up in the pod.
- **Refused at start:** a CA file that is missing or holds no certificate, a CA file or server name with TLS off, and a `CLICKHOUSE_TLS` that is not `true` or `false`. A certificate that does not verify ends the start with the class `tls`.

### Changed

- **Error messages are reworded.**

### Added (`GET /v1/observed/sum`: read what a feed saw)

- **Why.** `POST /v1/observed` stores, per feed, tenant, metric and window, what a feed saw before classification (the denominator of the unattributed contract; the LLM usage writer also sends the number of calls it could not price as `llm_unpriced_requests`). Nothing could read those rows back one by one, so a caller that must say "N calls had no price" had no number to say it with.
- **What.** `GET /v1/observed/sum?tenant=<t>&metric=<m>&from=<RFC3339>&to=<RFC3339>[&feed=<compute|external|llm>]` returns `{"tenant","metric","feed","from","to","quantity","unit","rows"}`: the exact total of `usage_observed` read with `FINAL`, rows selected by their window start in `[from, to)`. A row delivered again counts once as its newest version; the pieces of one window are summed. A range with no row answers `200` with `quantity` 0 and `rows` 0 (so "none seen" is told from "could not read" by the status code). Different units in the range: `409`.
- **Same caller rule as `GET /v1/usage/sum`.** Authenticated (`401`), a listed reader (`403`) and allowed the metric BY NAME (`403`): a reader that is listed for `llm_cost_usd` only cannot read `llm_unpriced_requests`; list it under `auth.readers` with that metric (or `"*"`). Same parameter checks (RFC3339, `from` < `to`, at most 400 days, unknown or repeated parameters `400`); the optional filter here is `feed`, and `source` is not accepted.
- **Before you upgrade:** nothing changes for existing callers. A caller of an older showback gets `404` for this path.

### Added (cost by one or several tags, complete, with the remainder as "untagged")

- **Why.** A person must be able to choose one or more tags and get the aggregated and the detailed consumption, the part that carries no such tag included. Until now a record counted as untagged only when its tags were completely empty, so a record with other tags (a basis, a composition) was in no row of a key it did not have, and the rows of a key did not add up to the total.
- **One key: the remainder.** `GET /v1/showback?tagKey=<key>` now also returns, per period, tenant, blueprint, metric and currency, the **remainder**: the total minus the sum over the key's values, as a row of that key with `tagValue` empty and `"untagged": true` (a real tag value is never empty). The values plus the remainder are the total, for every grain. It is computed in the query from the existing rollups: no migration, history included. A `tagValue` pin, `tagKey=*` and `tagKey=untagged` behave as before.
- **Several tags.** `tag=<key>:<value>` (repeated, ANDed) selects and `tagKey` (repeated) groups: `?tag=environment:prod&tag=owner:x&tagKey=team&tagKey=owner`. They read a new rollup, `showback_daily_by_tags` (`ddl/025-027`, daily and monthly), that keeps one row per distinct set of the record's own tags, so **every record is in exactly one row**: any sum over it, filtered or grouped by any keys, counts a record once, and a key a record lacks reads as `""` (listed in `untaggedKeys`). The platform's own keys (`composition_id`, `blueprint_version`, `class`, `basis`, `registry`, `storage_class`, `sandbox_run_id`, `charge`, `charge_type`, `krateo.io/request-defaults`) are not in it. A start refreshes it from the raw rows still held; days older than the raw retention before this release had no per-set rows and are served by the single-key query only.
- **A bound, not a silent cut.** A multi-tag query that would return more than 50000 rows is refused with 400 (`too many rows: ... narrow the range, name a tenant or group by fewer keys`): a truncated list would not add up to the total. The rollup holds one row per distinct tag set of a (tenant, blueprint, metric, currency, day); a record's tags are its composition's, so the rows per day are bounded by the number of compositions times metrics, not by the combinations of the keys (200 compositions with 3 keys of any number of values: at most 200 sets per metric and day).
- **`GET /v1/tags`** lists the tag keys and values found in a range (`from`, `to`, `tenant`, ...) with the spend each carries: what a page offers as the choice. Read like `GET /v1/showback`.
- **The ledger carries tags.** A `POST /v1/resources` revision takes `tags` (a JSON object, string to string, absent when there are none). Showback refuses with 400 more than 16 entries, a key that is not 1 to 63 bytes of letters, digits and `. _ / -`, a value that is not 1 to 63 bytes of valid UTF-8 without control characters, and the reserved names above. A composition's own revision and each of its managed resources carry the composition's tags; a change of tags alone is a new revision (a new `revision_start`), like a change of attributes. `resource_revisions` gains the column `tags` (`ALTER TABLE ... ADD COLUMN IF NOT EXISTS` at every start: nothing is lost, a database restored from an older backup gets the column again at its next start, and the previous release, which names its columns, keeps working on the new table).
- **Derived rows keep the tags, and the id does not change.** The usage rows the ledger yields are stamped with the tags of their revision (the platform's own keys win), and `composition.created` takes the tags of the composition's first revision. **The id of a derived row never contains the tags**: it is byte for byte the id of the release before, so a late change of tags, a revision posted again with other tags, or a collector that starts to send tags replaces the row of its hour and never adds one beside it (a first design put the tags in the id: every hour after a late change was then counted twice, measured; `internal/store/derive_late_test.go`). When two intervals of one hour have different tags (a change at 10:30), the hour is one row with the whole quantity and the tags and the blueprint version of the latest interval of that hour (as for every column outside the id): totals are exact, the split of that single hour between two tag sets is not. `Derive` rewrites a row whose tags or blueprint version changed, not only one whose quantity changed.

### Added (a reviewed way back from 0.15.x to 0.13.3)

- **Before you upgrade:** nothing; this is a tool for going back. `hack/way-back/` holds a Job that recreates the price dictionary 0.13.3 needs, with the order to run it in (roll back first, then the Job, then delete the restarting pod; the other order is undone by any 0.15.x restart). The statement now ends with `SYSTEM RELOAD DICTIONARY`, so a dictionary that cannot read its prices fails at once. See `hack/way-back/README.md`.

### Changed (the tenant pages follow the access label)

- **Before you upgrade:** nothing to do. The three tenant policies that create a Role and a RoleBinding (`showback-tenant-page`, `showback-tenant-costs-page`, `showback-tenant-charges`) are replaced in place by `helm upgrade`; a tenant namespace without the label keeps its Role and RoleBinding (the page policy generates them again with the same names). The tenant pages follow the access label `identity.krateo.io/access`, like the other charts: a namespace that carries it with the exact value `none` gets no Role and no RoleBinding for its user, a label set later removes the ones the policies generated, and a label removed, or any other value (`None`, `NONE`, `full`), gives them back. The widgets stay. Kyverno must be 1.19 or later, as before.
- The Role and the RoleBinding are a `generate` entry of their own (`generator.Apply(object.metadata.name, variables.access)`), after the widgets (the `template`) in the two page policies, alone in the charges policy. A chart older than this one does not read the label: going back to it gives every tenant its Role and RoleBinding again.

### Fixed (a failed read was shown as "no costs"; texts that stayed English)

- **Before you upgrade:** nothing.
- When the costs (tenant Costs page) or the usage (Cost showback page) could not be read, the page said "No costs recorded yet" / "No usage recorded yet" (the platform page even "No price list is loaded yet"). A failed read now has its own heading and warning status (keys `app.showback.tenant.error.title`, `app.showback.usage.error.title`, `app.showback.usage.empty.error`); the English text stays as the fallback. The admin Showback page now tells a failed read too: an error notice in the tab whose read failed, in the place of its table (once, not also at the top) (keys `app.showback.admin.error.title`, `app.showback.admin.error.description`); a table that was not read no longer says "no rows". The Role of the admin page gains `alerts/sba-error-notice`.
- Sentences that name a month (empty state, "No priced rows for", "Total for", the detail subtitle) use new keys that end in `-month` (`app.showback.tenant.detail.subtitle-month`, `.subtitle-blueprint-month`, `app.showback.tenant.empty.subtitle-month`, `app.showback.tenant.total-for-month`, `app.showback.usage.empty.subtitle-month`, `app.showback.usage.no-priced-rows.title-month`); their `month` parameter is the milliseconds of the 15th of the month, 12:00 UTC, and the message formats it in the person's language (frontend 1.8.236). The English text stays as the fallback, so an older frontend shows the English month name, never a key or the number (tested).
- The date pickers no longer set a `placeholder`, so the frontend shows its own words in the person's language. Month options carry `labelKey: app.shared.date.month-year` with the month as a timestamp (frontend 1.8.236 and later; older frontends show the English label). The month inside sentences is still the English month name. Known: the sentence on a composition's page writes the amount with a decimal point (`20.00`), the tiles with the portal's number format.
- The usage tables of the Costs page (the usage and the usage by composition) now say when THEIR read failed, with a warning notice (keys `app.showback.tenant.util-error.title`, `app.showback.tenant.util-error.description`), instead of an empty table. New widgets `costs-util-section`, `costs-util-comps-section` and `costs-error-notice` (tenant Role by name; the Kyverno background grant and `tenant-grants.expected.yaml` gain the `alerts` kind).
- The numbers of the usage tables (average, peak, latest) are decimal cells like the costs, so the portal formats them in the person's language ("6,20" in Italian, not "6.2"); they show two decimals. A month that is empty, malformed or not a real month (`?month=`, `?month=abc`, `2026-13`) reads as this month in every sentence and label of the Costs page and the Cost showback page, one shared definition, also when a read has failed (tested).
- Column order: in the composition list and in the detail page the cost is the second column (Composition, Cost, Blueprint, State; Metric, Cost, Quantity, Unit, Unit price, Class), so it stays on screen on a phone.
- The AI credit tile and the detail subtitle carry the number as a parameter (`allowance`, `total`) and the messages format it (`{allowance, number, ::.00} USD`), so the limit reads "2.50 USD of 5.00 USD" in the same number format as the tiles, once the frontend catalogs carry the new messages (`app.showback.tenant.ai.*`, `app.showback.tenant.detail.subtitle*`). **Known limit:** until then the tile shows the old message ("USD of 5"); the English fallback text already reads "USD of 5.00 USD".

### Fixed (a revision sent again under another class left two usage rows per hour)

- **What.** The class is part of a usage row's `record_id`. When the ledger received one revision a second time under another class (same tenant, resource, metric and `revision_start`), the next pass wrote rows for the new class and left the earlier ones beside them, so every hour of the range counted twice. It can happen when a writer's clock steps back and a new revision reuses the old start, or when a revision is sent again after a missing acknowledgement and its class was edited in between.
- **Now.** A pass that has a candidate for the same resource, composition, metric and hour under a different id sets the stored row to 0. A real class change inside an hour keeps both rows, because it is a new revision with its own start. An hour without a candidate is never touched: a tenant whose feed has not reached it, and a lifecycle metric whose price period has ended, keep their rows.
- **Existing data.** Hours inside the lookback (`DERIVE_LOOKBACK`) correct themselves on the next pass, and their amounts FALL. Older ones need `POST /v1/admin/remeter?from&to`.

### Fixed (an hour in which a level or a version changes was counted too low)

- **Before you upgrade:** the amounts of the affected hours RISE (a level or version change inside an hour was counted too low). Affected hours within the lookback are rewritten once, by themselves, by the first passes after the upgrade; older ones need a Remeter (see "Existing data").
- **What.** The derivation yielded one candidate per ledger interval and hour, but a usage row's `record_id` holds neither the level nor the blueprint version, so an hour with several intervals had several candidates with ONE id. One survived in the ReplacingMergeTree: a disk that grows from 10 to 20 GiB at 10:30 was stored as 5 or 10 for the hour instead of 15, and a composition that changes blueprint version at 10:30 as `composition.active` 0.5 instead of 1.0. As the stored value never matched both candidates, every pass also wrote the hour again. Now exactly one candidate per `record_id`: the quantity is the sum over the intervals of the hour, and `blueprint_version` (and the unit) come from the latest interval of the hour. `composition.created` stays 1. Remeter uses the same candidates, so an hour with several intervals is not zeroed as stale, and it now re-rates exactly the whole hours it re-derived (before, the range as written). A managed resource may no longer be posted with the metric `composition.active` or `composition.created`: the revision is refused with a message (its rows would be added to the composition's hour). This matters to anyone with a writer of their own.
- **Existing data.** The next derivation pass rewrites a wrong hour by itself when it lies inside the lookback (`DERIVE_LOOKBACK`, 72 hours by default), because its stored quantity no longer equals the corrected sum. Older hours stay wrong until a remeter: `POST /v1/admin/remeter?from&to` over the range in which any resource or composition changed level or version (the first change is the first possibly wrong hour):
  `SELECT toStartOfHour(min(revision_start)), toStartOfHour(max(revision_start)) + INTERVAL 1 HOUR FROM (SELECT revision_start, row_number() OVER (PARTITION BY tenant, resource_id, metric ORDER BY revision_start) AS rn FROM <database>.resource_revisions FINAL) WHERE rn > 1`
  gives the finished `from` and `to` (the hour of the last change is included: Remeter works on whole hours, [from, to)). The same hour edges apply to a range you write yourself: end it after the hour of the last change. A change older than the raw data's retention (`RAW_RETENTION_MONTHS`, 13 months by default) cannot be corrected, the endpoint refuses it; start at the retention limit instead.
  Only hours with a change inside them were wrong; the others are rewritten with the same value or not at all. `TestDerive_WrongHourFromEarlierVersionIsCorrected` covers both ways.

### Fixed (hourly samples lost minutes when a metric changed its unit inside an hour)

- **Before you upgrade:** nothing.
- **What.** The hourly roll-up grouped by `unit`, but the table's key has none: a metric posted in two units within one hour wrote two rows with one key and one of them (with its minutes) was lost. Units are never added together: the roll-up now takes, per feed, tenant, composition, metric and hour, only the minutes in the LATEST unit of that hour; total, peak and `minutes` count those alone, so the missing minutes stay visible. There is no conversion and no refusal at ingest. The change is logged as a warning (metric, hour, both units), once per hour and metric and process. Hours already rolled are rewritten by the next roll for the last two hours only.

### Added (every text of the portal pages is translatable)

- Every text of every widget the chart renders (the Cost showback page for the platform and for a tenant, the tenant Costs page, the admin Showback page and its Add charge form) has its translation key beside it, with the English text kept as the fallback: `titleKey`, `subtitleKey`, `textKey`, `prefixKey`, `placeholderKey`, `suffixKey`, `labelKey`, `descriptionKey`, `subTitleKey`, table `columns[].titleKey`, and in a table cell `stringValueKey` (+ `stringValueParams`) for tags and for the words a cell shows. Keys are `app.showback.<area>.<what>`. A text with a value in it takes parameters (`{allowance}`, `{name}`, `{class}`, a plural `{count, plural, ...}`), written in jq beside the text, so the key and the English sentence always change together. Blueprint names and metric names stay as they are. The Add charge form's field texts moved from the schema's `description` to `fieldHelp` (with `textKey`), and its type values carry `optionLabels`.
- The pages need frontend and frontend-crds **1.8.231 or later** (`krateo.io/requires-frontend`, `requires-frontend-crd`): below it the API server drops the key fields and the pages stay in English.
- Month sentences (empty state, "No priced rows for", "Total for", the detail subtitle) are keyed with a `{month}` parameter that today carries the English month name; it becomes the portal's month token when the pinned frontend has it. Not yet keyed: the month Select's option labels, the per-day chart labels and the Period cell (they need the month token), and the RangePicker placeholder (no key field in the CRD). The Add charge form's field labels and help use the schema's `titleKey`/`descriptionKey`, and its success message a key without the Charge's name.
- `hack/portal/test-textkeys.py` fails for any text of any widget (static, written by a template, or built inside a jq cell) without its key, and lists the texts that cannot be keyed yet; each entry must still be needed. `hack/portal/test-rbac.py` walks everything each page can reach (static references, every widget a `resourcesRefsTemplate` can name in any branch, the RESTAction behind each `apiRef`) against the rules of the Role that opens the page, `resourceNames` included, and fails on a reference to an object nobody renders. Both have planted controls and run in CI.

### Fixed (a tab froze on the Costs page)

- **Before you upgrade:** nothing.
- **What.** The tenant Costs page and the admin Showback page had two URL-bound Selects with a preset (the month, and the range with `defaultValue: 1d`). On frontend 1.8.233 each took the other's parameter into its own request, was remounted and withdrew its preset, so the address flipped hundreds of times and the tab froze. The range Select now has no preset: a missing `range` is the last day (the RESTActions already read it so), and the placeholder says "Last day". Tests fail for a second preset on any page; README, "Rules for the portal pages".

### Added (a step for the ledger after a restore: `hack/restore/close-open-rows.sql`)

- **Why.** A backup of the database holds resource-ledger rows that were still open. Restored into a new cluster, they are ended only when the reader of a tenant of the same name first polls, and showback then derives hourly usage for the whole outage: measured, 116 rows and 10.73 EUR for 30 hours on a tenant of 0.37 EUR an hour; after 3 weeks the last 72 hours (26.64 EUR), and the rest by a remeter (186.11 EUR).
- **What.** `hack/restore/open-rows.sql` counts the open rows per tenant; `hack/restore/close-open-rows.sql` ends each at the time its feed last saw it (`feed_state.last_observed_at`), `ended_estimated = 1`, `source = 'restore-close'`. A recipe runs it between the restore of the database and the start of showback. Safe to run twice; with it nothing of the outage is billed, neither by the first pass nor by a remeter. `docs/restore.md` has the step, both known prices (about 70 seconds of usage before the backup, and the hours of a resource that kept running outside the cluster) and how to derive the last partial hour. `TestRestoreOpenRows_*` runs the files themselves, and CI fails if they do not run.

### Changed (prices are read from the price list; the price dictionary is gone, and with it a password in the stored definitions)

- **Why.** Up to release 0.14.0 the rating view looked prices up in a ClickHouse dictionary (`price_dict`) that read `price_periods` through its own connection, so the dictionary's definition carried showback's ClickHouse user and password. ClickHouse hides the password when it prints a definition, but keeps it in plain text in its metadata files and writes it into every `BACKUP` of the database. Nothing has been seen to go wrong; the change removes a place where a copy of the disk or of a backup would have carried the password. No table, view or dictionary showback creates holds a credential any more.
- **What changed.** The rating view (`ddl/006`) finds the price itself, in `price_periods`, at the moment a usage row is inserted: the same four levels in the same order (blueprint and class, blueprint, `*` and class, `*`), the same half-open periods, the period with the latest `valid_from` when several cover the window, the same unpriced row (`rated = 0`, no cost) when none does, and the same rules for charges, `otel` usage and zero-price tenants. The derivation of the two lifecycle metrics (`composition.active`, `composition.created`) reads `price_periods` the same way. `ddl/004_price_dict.sql` is removed, `SYSTEM RELOAD DICTIONARY` is no longer sent (after a price upsert and after closing periods), and the dictionary's `USER`/`PASSWORD` clause and the redaction that guarded it are gone from the code. The showback user's grants no longer need three privileges (below).
- **Every amount stays the same, measured.** `TestRating_SameAmountsAsTheDictionary` rates the same invented usage with the schema of release 0.14.0 (`testdata/release-0.14.0`, its `ddl/` as tagged, dictionary reloaded after every price change as the release did) and with the current one: 8 064 rows in two batches (3 blueprints x 4 metrics x 4 classes x 3 sources x 2 tenants, at 14 window starts on, just before and just after every boundary of the price list), and every rated row is identical, field by field (price period, rated flag, unit price, cost, currency, status). The price list has a price change in the middle (a window exactly at the change takes the new price, one a millisecond before the old), a gap closed at its start and open at its end, two overlapping periods of one key, all four fallback levels (one in another currency), usage nothing prices, `otel` usage, a zero-price tenant, charges, and a price written after the first usage followed by late windows. Absolute expectations pin 15 of the rows so that two equal wrong answers could not pass. `TestDerive_LifecycleFilterSameAsTheDictionary` does the same for the lifecycle filter (681 windows identical, with windows before a price, inside a gap and at its edges). Both ran against ClickHouse 26.10.3.7 (the version krateo-observability pins) and 26.11.25.11 (CI).
- **Settings of whoever inserts.** The view runs with the settings of the session that inserts. `TestRating_SameAmountsWithJoinUseNulls` and `TestDerive_LifecycleFilterWithJoinUseNulls` run the same usage and the same filter with `join_use_nulls = 1` and require the same rows (a miss of a join stays an empty list, not NULL, because an array cannot be NULL); both versions of ClickHouse above.
- **A price now applies at once.** With the dictionary a usage row inserted right after a price was written by any route other than the API (a direct insert, a restore) stayed unpriced until the dictionary reloaded (30 to 90 seconds); the row is rated by the price that is in the list when it is inserted (`TestRating_NewPriceAppliesAtOnce`).
- **Cost, measured** (ClickHouse 26.11, 3 million rows per side, the same on both): inserting 1 million rows in one insert took 4.5 to 4.8 s before and 5.0 to 5.1 s after (+7 to 11%), 10 inserts of 100 000 rows 3.9 to 4.0 s before and 4.2 s after, and 1 000 inserts of 1 000 rows 125 to 127 s before and 147 to 151 s after (about 20 ms more per small insert, on top of about 120 ms of round trip). The same with a price list of 40 periods and of 6 000. Reading a price is a lookup in the periods of the usage row's own keys at every insert, so the cost grows with the periods of those keys, not with the table.
- **The upgrade.** The start (`MIGRATE=true`) swaps the rating view's query in place (`ALTER TABLE ... MODIFY QUERY`, as for earlier changes, never a drop: a usage row is never without a view) and only then runs `DROP DICTIONARY IF EXISTS price_dict SYNC` (migration 024). It refuses to drop while the view still reads the dictionary. Each step is safe to repeat: a start that stops between the two finds the view current and drops the dictionary; one after the drop finds nothing to do. `TestUpgrade_RetiresThePriceDictionary` upgrades the estates of 0.12.9, 0.13.3 and 0.14.0 with rated rows in them, kills the first start right after the swap (a panic standing for the process dying), starts again while a feed writes a row every few milliseconds, and requires every row before, during and after to be rated exactly once at the price of its own window, no insert to fail, nothing recreated by a third start, and no stored definition to name the dictionary or contain the password. The same upgrade runs as the application user with only its grants (`prove-grants.sh`).
- **The Deployment is `Recreate`, always.** showback owns the schema and migrates it at start-up, so two releases must never run against one database at once: a release up to 0.14.0 that started during a rolling update would swap the view's query back to the dictionary one and create the dictionary again, with the password. The strategy is not a value (`values.yaml` and the template say why; `tests/strategy_test.yaml` pins it for one and several replicas). At an upgrade the pods stop and the new ones start; the data endpoints answer `503` or refuse the connection for the seconds that takes. Senders retry and lose nothing, and nothing is counted twice, because a usage record is idempotent by its record id: cmp-usage-collector keeps a failed window for its next poll (the child reader for up to three times its late limit, 30 minutes by default), and the `krateo-llm-usage-writer` job retries with a doubling delay and sends the last six windows again at every run.
- **Where the password was, and how that is shown.** `hack/clickhouse/prove-no-credential.sh` (CI job `grants`, against a ClickHouse with no `default` user, as the application user) searches the server's metadata directory and a real `BACKUP` of the database. It finds the password in both on the estate release 0.14.0 leaves (the control), and in neither after the new release started on that estate, after it started on a restore of that estate with the dictionary and on one without it (a platform that leaves the dictionary out of a backup), and on an empty database. A dropped dictionary's definition is gone at once (measured on both versions: the file is removed when `DROP DICTIONARY` returns, with or without `SYNC`; ClickHouse keeps a dropped table's definition in `metadata_dropped` for `database_atomic_delay_before_drop_table_sec`, 8 minutes by default, and the script searches that directory too). `TestStatementsHoldNoCredentialSlot` and `TestFreshStart_SendsNoCredential` show that no statement showback sends contains the configured password, or a `PASSWORD` clause. **A backup taken before the upgrade still holds the old password**: if one has left your control, change the showback user's password.
- **Going back does not work, and breaks nothing.** The previous release (up to 0.14.0), started on an upgraded database, first swaps its own query into the rating view, and that query names a dictionary that no longer exists: ClickHouse refuses it (`Dictionary (showback.price_dict) not found`), the start fails (a permanent start-up error, the pod restarts), and the database stays as this release left it, with the new view rating every row and no dictionary and no password. This was run with the real 0.14.0 binary, built from its tag, against the current one in turn on one database (uses of the password in the files and the rated rows counted after each start: 4 usage rows, 4 rated, none doubled). Rolling the chart back therefore leaves showback down until it is rolled forward again; senders keep retrying (see above). To run the previous release anyway, create its dictionary first with the statement of its `ddl/004_price_dict.sql` and the showback user's credentials in the source (that puts the password back in the definition) and start it; starting the new release again drops the dictionary again. `TestUpgrade_PreviousReleaseOnAMigratedDatabase` pins both.
- **Grants.** `hack/clickhouse/grants.sql` is generated from krateo-observability's chart and still lists `CREATE DICTIONARY`, `dictGet` and `SYSTEM RELOAD DICTIONARY ON *.*`, which only the dictionary needed. showback works with that list and with `hack/clickhouse/grants.smaller.sql` (the same without those three, and so scoped to `showback.*` alone); `prove-grants.sh` runs the whole lifecycle, including the upgrade of the 0.12.9 and 0.14.0 estates, with both, and removes the privileges of the smaller list one by one (each must be needed). `DROP DICTIONARY` stays for this release because the start drops the old dictionary. `check-observability-grants.py smaller` keeps the two files in step. The README's privilege list is the smaller one.

### Changed (BREAKING: `clickhouse.address` has no default)

- **Before you upgrade:** `clickhouse.address` (string, `host:port`) is now required. The chart used to default it to `clickhouse.observability.svc:9000`, a host this chart does not install; the render is now refused, naming the key, when it is unset or empty (`values.schema.json` and the template both say so). To keep today's behaviour set `clickhouse.address=clickhouse.observability.svc:9000`; for any other ClickHouse, its own `host:port`. Anything that renders the chart with defaults (a gate, a test) supplies it: the chart ships `helm/showback/ci/render-values.yaml` for that, and the CI steps, the portal render helpers and the unit tests use it.

### Changed (the grants proof also runs with the usage samples on)

- `TestGrants_Lifecycle` now also starts showback as the application user with exactly `hack/clickhouse/grants.sql` and `SAMPLES_RETENTION_DAYS=30`, twice (a first start, and the upgrade of the estate release 0.12.9 leaves), and then does everything the samples do: creates the sample tables and sets their retention TTL, writes samples and re-posts one (`POST /v1/samples`), reads them back as `GET /v1/utilization` does (per minute, per composition, and over the hourly rollup), runs the hourly rollup (idempotent), changes the retention, switches it off and on again, and checks that no sample reached the billing tables or the rating views. `prove-grants.sh` requires both of these parts to have run and passed (a skipped part is a failure), and still removes each privilege in turn. Result: no privilege was missing; the documented grants are what the samples need, and no privilege is needed by the samples alone.
- The README listed the grants without `ALTER MODIFY ORDER BY` and `ALTER VIEW MODIFY QUERY`, which `hack/clickhouse/grants.sql` has had since the upgrade proof; it now lists exactly the statement of `grants.sql`, and says what the samples need.

### Added (the reason of a refusal is logged)

- A request that showback refuses with `401` or `403` now logs why, as one structured field `reason` taken from a fixed set of machine-readable values (`no_token`, `token_rejected`, `jwt_not_configured`, `malformed_token`, `alg_not_allowed`, `key_set_unavailable`, `unknown_key`, `bad_signature`, `wrong_issuer`, `wrong_audience`, `no_expiry`, `expired`, `not_yet_valid`, `not_admin_group`, `not_a_person`, `delegated`, `not_admin_writer`, `not_reader`, `metric_not_readable`, `source_not_permitted`), each the branch of the code that refused. A refusal with no token or a rejected one, which logged nothing, now logs one line (`request refused`: path, status, reason). The token, the subject, the claims and the group names of a signed-in user are never logged; status codes and response bodies are unchanged. One test per reason, and a test that no part of the token, the subject or the groups reaches the log. showback exposes no metrics, so there is no label to add.

### Fixed (start on the estate of the previous release, as the application user)

- 0.13.0 to 0.13.2 crash-loop when they upgrade an existing estate with the privileges krateo-observability 0.1.110 gives `showback_app`: migration 019 (`usage_observed`'s sorting key, `MODIFY ORDER BY`) needs `ALTER ORDER BY`, and the in-place swap of the rating view's query (016) needs `ALTER VIEW MODIFY QUERY`; both were refused with "Not enough privileges". CI missed it because the grants test only started on an empty database and on two old snapshots, and the end-to-end jobs run as a user that can do anything. `TestGrants_Lifecycle` now also upgrades the estate that 0.12.9 leaves (its `ddl/` as tagged, `testdata/release-0.12.9`) as `showback_app` with exactly `hack/clickhouse/grants.sql`, and `prove-grants.sh` runs a planted control: with the statement of 0.1.110 (`grants.0.1.110.sql`) that upgrade must be refused on `ALTER ORDER BY`. Every release that changes the schema adds the snapshot of the release before it.
- `hack/clickhouse/grants.sql` now lists `ALTER ORDER BY` and `ALTER VIEW MODIFY QUERY` on `showback.*` (the privileges of every migration of 0.13.x: `ALTER ORDER BY` 019, `ALTER VIEW MODIFY QUERY` 016, `ALTER ADD COLUMN` 017/019, `ALTER MODIFY TTL` 015/020/021, `CREATE TABLE` for tables, views and the sample tables). `check-observability-grants.py` compares the statement the pinned krateo-observability chart (`hack/clickhouse/grants-source/SOURCE`: tag, commit, blob) gives `showback_app` with it, set for set. `grants.sql` is generated from that statement (`check-observability-grants.py write`), not copied; the check fetches the pinned file at its commit and verifies its git blob sha. The chart declares `krateo.io/requires-krateo-observability: ">= 0.1.111"`, the first chart release with both (observability tag 3.1.187), and CI keeps it equal to the pinned chart.

### Fixed (lease-epoch fencing)

- The migration backfills `fence_candidates` from `usage_records` (idempotent: min/max aggregates), so rows that never passed through the insert-time feed (an ATTACH or backup restore, a copied partition) are fenced too instead of silently not. Tests now also cover two Leases with two tenures each in one window (it fails when the Lease is dropped from the fence's grouping) and a zero-length span (it fails without the guard). Documented, not changed: the spans of two tenures use each sampler pod's own clock, and a renamed Lease is a different Lease.

### Added (lease-epoch fencing of billing)

- A usage record may carry its sampler's tenure of the sampling Lease: `piece_epoch` (optional, unsigned; the Lease's `leaseTransitions` when it acquired the Lease), `piece_lease` (`<namespace>/<name>`) and `piece_lease_at` (the Lease's creation time, Unix seconds), all three or none (400 otherwise). Migration 023 adds `piece_epoch Nullable(UInt32)`, `piece_lease String` and `piece_lease_at UInt32` to `usage_records` and `showback_records`, appended last, in no key; the rating view copies them; NULL / '' / 0 = a writer that sends none, rated as it always was. None is part of the record id. `GET /v1/capabilities` also answers `usagePieceEpoch: true`.
- Where pieces of one series and one window overlap, a piece is rated for the part of it that no piece of a HIGHER tenure of the same series and the same Lease covers (tenures are ordered by `(piece_lease_at, piece_epoch)`, so a recreated Lease is newer; epochs of two different Leases, for example the child reader's and the sandbox meter's, are never compared; a piece of one series never trims another): the newer epoch's piece is rated whole, the older one's quantity and cost are scaled by the share of its span nobody newer covers (a level held uniformly over the piece), and a piece fully covered is rated 0 (still a rated row, never a tariff gap). Rows with no epoch neither trim nor are trimmed.
- **The fence is in the read path, not a pass that rewrites rows.** Two views: `showback_fence` (the factor per record, only for windows with more than one tenure, computed from `usage_records`, which it reads only for the keys the small `fence_candidates` index (fed at insert, expiring with the raw retention) lists as having two tenures) and `showback_rated` (`showback_records` with the factor applied). The daily rollups (`mv_showback_daily`, `mv_showback_daily_by_tag`, and so the monthly views, budgets, cost pages and exports that read them) and the composition page (`CompositionItems`) read through it, so no reader can see an unfenced value, an overlap that arrives months late is fenced like any other (no horizon), and a re-post or a re-rate needs no extra step. Nothing fenced is stored. The rollup views are recreated by the migration (their tables and every accumulated day are kept). `usage_records` is the evidence and never changes; raw reads of it (`/v1/usage/sum`, utilization, unattributed) still sum every piece, by design.
- Two pieces of one series and one epoch that overlap must not happen: nothing is trimmed or summed silently; a read-only report every 5 minutes counts them and logs the marker `showback.fence.same_epoch_overlap`.
- Cost, measured (ClickHouse 26.10, 100 tenants x 26 series x 30 days = 22.7 million usage rows, 1% of the windows with a handover, same dataset for both columns): refreshing both rollups takes 4.3 s through the fence against 1.5 s reading `showback_records FINAL` directly (0.67 s daily + 0.88 s by tag); the composition page for one tenant over 30 days 110 ms against 19 ms. The cost that remains is the fence view's one pass over `usage_records FINAL` (22.7 M rows) for the handover windows, since a set of (source, Lease, window) keys cannot prune a table sorted by tenant first; `fence_candidates` itself is 8.7 thousand rows.

### Added (one-minute utilization samples, off by default)

- A non-billable one-minute series beside the five-minute windows. `usage_samples_1m` (migration 021) holds what a feed saw in a minute, per tenant and per composition, `usage_samples_1h` (022) its hourly rollup (minutes seen, mean, peak, newest), kept without a limit; the raw minutes are kept `samples.retentionDays` (30). Nothing rates a sample: the rating view reads `usage_records` only, so a window is still priced once per window. `POST /v1/samples` takes the rows (writer source authorized per row, a bad row refuses the batch, a re-post replaces the minute); `GET /v1/capabilities` answers `usageSamples`.
- `GET /v1/utilization` accepts `bucket=1m` and `source=samples|windows`. A tenant read over at most six hours with no bucket and no source is drawn at one point per minute when the tenant has samples in the range, and otherwise exactly as before; a bucket of an hour or more with `source=samples` reads the hourly rollup at any age; a one-minute bucket older than the raw minutes is `400`. The answer carries `source`. Chart: `samples.enabled` (false), `samples.retentionDays` (30, at least 1), rendered as `SAMPLES_RETENTION_DAYS` only when enabled, so the default render is unchanged.
- Measured with the shipped DDL on ClickHouse 26.10: 3.74 million rows a day (100 tenants, 26 series each) take 27.4 MiB, 7.7 bytes a row.

### Fixed (usage_observed had no raw retention)

- `usage_observed`, raw per-window data like `usage_records`, never expired. Migration 020 gives it the same TTL (`window_start` plus
  `retention.rawMonths` months, `RAW_RETENTION_MONTHS`), through the same idempotent step: applied only when the table's TTL differs from the
  configured value, one log line per change, removed with `0`. Rating and every rollup read other tables, and the `unattributed` view simply has
  no row for a window past the retention, so nothing derived changes. Existing observed rows older than the retention are deleted at the next merge.

### Added (pieces: a window sampled by two processes in turn is summed, not replaced)

- `GET /v1/capabilities` (public, like `/healthz`) answers `{"usagePieces": true}`: a writer that sends piece fields checks it at start and refuses to run against a showback that answers 404. This is the floor for cmp-usage-collector releases that post pieces.
- Usage records take optional `piece_start` and `piece_end` fields (inside the window; absent = starts/ends with the window), stored as columns of
  `usage_records` and `showback_records` (migration 019, appended last, not in a key; the epoch means absent) and copied by the rating view, whose query is
  replaced in place when it is still on the older definition (`ALTER TABLE ... MODIFY QUERY`, never a drop: the previous instance keeps
  ingesting during a rolling update, and a row inserted between a DROP and the CREATE would never be rated). They are fields, never tags: per-tag rollups show no piece key (tested). A piece that
  starts after its window has its own derived `record_id` when none is given; every reader already summed rows. `Rerate` keeps them.
- A rollout of a feed's sampler (the collector's host meter and child reader) hands a window from one pod to the next. Each posts the
  span it sampled as a piece of the window. Usage rows already coexisted (distinct `record_id`, which is in the sorting key) and were
  already summed by every reader. The **observed** denominator was keyed by the window alone, so a second piece replaced the first. New
  optional `piece_start` on `POST /v1/observed` rows (absent: the piece starts with its window; otherwise inside the window); migration 019 adds
  `usage_observed.piece_start` (appended last; the epoch means the piece that starts with its window) and appends it to the sorting key
  (old rows read as that), and recreates the `unattributed` view, which now sums the pieces of a window, as does `GET /v1/utilization`.
  A window posted as one piece is the row it always was. Needed by cmp-usage-collector releases that post pieces; an older showback would
  keep only the last piece of an observed window (the usage rows would still be complete), so roll showback first.

### Fixed (start-up waits for ClickHouse instead of crash-looping)

- When the cluster scaled up from zero the showback pod started before ClickHouse, the migration failed (`lookup <clickhouse service>: no such
  host`), the process exited and the pod sat in CrashLoopBackOff, whose backoff (up to 5 minutes) left an ingestion gap well past ClickHouse's own
  recovery. The HTTP server now starts first and the connection and migration are retried with a capped exponential backoff (1s doubling to 30s),
  each attempt logged at info level with its class (`dns`, `connection-refused`, `timeout`, `clickhouse-not-ready`). `/healthz` stays `200` and
  `/readyz` (and every data endpoint) is `503` until the schema is migrated; the derivation, checker and controller loops start only
  after that. Authentication failures and SQL errors in the embedded DDL are permanent and still exit non-zero at once.
- New `CLICKHOUSE_WAIT_TIMEOUT` (default `0`: wait indefinitely for transient errors). The chart's probes needed no change.
- A migration SQL error now keeps the ClickHouse exception code (still without the password), which the classifier reads.
- `hack/wait-e2e.sh` (run by the `image-smoke` job) starts showback first and ClickHouse 30s later and asserts `/readyz` becomes `200` with
  `RestartCount` 0.

- Third-party images are at their latest stable release, each pinned by version and digest: the Go builder (golang 1.27.5, Debian trixie), the distroless runtime base (static, Debian 13), ClickHouse 26.11.25.11 in CI and the end-to-end scripts, busybox 1.38.0 and curl 8.24.0 (also the default image of the price-list loader Job, `priceList.load.image`).
### Added (a custom from/to on the Utilization pages)

- The tenant Costs page and the admin Showback **Utilization** tab get a date range picker (the frontend's RangePicker, `queryParamFrom: from`,
  `queryParamTo: to`) next to the range Select, which keeps its presets. The picker writes `?from=` and `?to=` (whole days as RFC 3339 times in the
  viewer's zone); `showback-tenant-utilization` and `showback-utilization-platform` pass them to `GET /v1/utilization` unchanged (URL-encoded) and the
  page shows the API's error when it refuses them. The tenant stays fixed from the namespace: a `from` or `to` that carries `&tenant=...` is one
  encoded value, and the guard policy's pinned paths are unchanged in shape. New widgets `costs-dates` (tenant, in the Role by name) and `sba-dates`
  (admin); the Kyverno background grant and `tenant-grants.expected.yaml` gain the `rangepickers` kind and `costs-dates`.
- **Requires frontend and frontend-crds 1.8.221 or later** (the RangePicker `queryParamFrom` / `queryParamTo` fields): the chart's
  `krateo.io/requires-frontend` and `requires-frontend-crd` floors move from 1.8.194 to 1.8.221, so the installer refuses a pin below it, and
  `hack/portal/test-portal.py` validates every widget against the 1.8.221 CRDs.

### Changed (GET /v1/utilization: from and to win over range)

- A request with both `from` and `to` and also `range` used to be `400` ("give range or from and to, not both"). Now `from` and `to` win and `range`
  is ignored, because a page that keeps a preset Select next to a date picker sends both. `from` alone or `to` alone is still `400`, with or without
  `range`.

### Fixed (the AI cost tile never rendered: a fractional number in a Statistic value)

- The Statistic widgets `showback-ai-cost` (platform and tenant Cost showback pages), `costs-total` and `costs-ai` (tenant Costs page) wrote a JSON number
  into `value`. The frontend's Statistic CRD declares `value` as integer-or-string, so the portal's cache refused the widget whenever the amount had a
  fraction (`value in body must be of type integer,string: "number"`) and the tile never rendered. `value` is now the amount as a string with two decimals
  (`"1.75"`, `fix2`, the formatting the tables' cost cells already use), never rounded to an integer. The same source data is shown.
- The portal tests could not see this: the CRD validator ignored `x-kubernetes-int-or-string`. It now treats it as integer-or-string, and the tests
  resolve every Statistic over fractional, zero, missing, null and large inputs.

### Changed (tests: the tenant policy e2e compares with what the policies declare; tenant grants are reviewed in one file)

- `hack/kind/tenant-policy-budget-e2e.sh` step 4 asserted that what Kyverno generates for a tenant equals what the LAST RELEASE generated. That was right
  for the release that changed the carrier, and wrong as a standing check: every intended change to a tenant page failed it, and passing it meant hiding
  objects from the comparison. It now checks carrier fidelity: what Kyverno generated for two tenants equals, field for field, what this chart's own
  policies declare (their templates expanded offline as Kyverno renders them, the RESTAction literal evaluated, then passed through the apiserver in a
  server-side dry run so CRD defaulting applies to both sides). Nothing is excluded by name. Two planted controls (a reference for another user, a
  reference with one more verb in one Role rule) must fail in the same step. The budget negative control against the last release, and "a changed page
  template reaches every namespace", are unchanged.
- New check in the `grants` job: `hack/grants/check-tenant-grants.py` expands the Roles and RoleBindings every tenant policy generates and requires them
  to equal `hack/grants/tenant-grants.expected.yaml` exactly (every rule: apiGroups, resources, resourceNames, verbs). An intended permission change
  edits that file in the same pull request, where it is reviewed; an unintended one fails. A planted control (`--plant`, one extra `delete`) must fail.

### Added (utilization over a configurable range: GET /v1/utilization and the pages)

- `GET /v1/utilization?(range=1h|1d|7d|30d | from&to)[&tenant=<t>][&composition_id=<id> | by=composition][&bucket=5m|1h|1d][&series=true|false]`: per metric the
  average, peak and latest value of the windows already stored (`usage_observed` per `(tenant, feed, metric)`; `usage_records` per composition, the
  resources of a composition added per window), and, with a tenant named, the series per bucket (default 5 minutes up to a day, 1 hour up to a week,
  1 day beyond). The values are the stored windows' own: a missing window is absent, not zero, and nothing is smoothed. Refused with `400`: from not
  before to, a range over 400 days, a `from` older than the raw retention, more than 1000 buckets, an unknown preset, bucket or parameter. Guarded like
  the other per-tenant reads: one tenant named needs no token (the tenant RESTAction guard pins it), a read across tenants needs the admin's token
  (`401` without, `403` for a non-admin). No DDL.
- The tenant Costs page gets a *Utilization range* Select (the four presets) with a per-metric and a per-composition table (also on a composition's
  detail view); the admin Showback page gets a **Utilization** tab with the range and a tenant filter. New RESTActions `showback-tenant-utilization` (per
  tenant, admitted by the guard policy only against its pinned paths) and `showback-utilization-platform`. A chart is not on the pages yet. (A custom
  from/to is: see the entry above.)

### Fixed (a deleted tenant's feeds logged showback.feed.stale forever)

- The freshness check judged every `(feed, tenant)` that had ever sent a heartbeat. When a tenant's platform was deleted its feeds stopped, so the check
  logged `showback.feed.stale` for it at every run, for ever, and the stale Alert kept firing. A reader can now report the tenants that are alive:
  `POST /v1/roster` (`{"observed_at", "tenants": [...]}`, `ledger-reader` source, new table `tenant_roster`, `ddl/018`). The latest roster (newest
  `observed_at`) decides which tenants are expected: a feed whose tenant is absent from it is retired, so the check skips it and `GET /v1/feeds` returns
  `retired: true, stale: false` for it (the admin cost page no longer counts a retired tenant's feeds). A tenant that reappears in a later roster is
  expected again. **Compatible with older readers**: while no roster has ever been received nothing is retired and behaviour is unchanged. Retirement
  affects only the freshness expectation: usage history and feed rows are never deleted. Needs cmp-usage-collector with roster support to take effect.

### Retracted

- 0.12.4 is listed in `retracted-versions.yaml`: its chart was published but its container image `showback:0.12.4` never was (the anonymous manifest request returns 404), so a pin on it deploys a missing image. Use 0.12.5.

### Fixed (per-tenant pages not generated for all tenants: Kyverno's CEL cost budget)

- The GeneratingPolicies `showback-tenant-page`, `showback-tenant-costs`, `showback-tenant-costs-page` and `showback-tenant-charges` built the objects of a
  tenant with `json.unmarshal(r"""<JSON>""".replace("__NS__", ...).replace("__USER__", ...))`. Parsing and replacing over the 20 KB page cost about 277,000
  CEL units per namespace, and Kyverno's background controller charges every evaluation of one UpdateRequest (up to 100 namespaces: the existing tenants at
  policy creation, and again at every background scan, hourly by default) to ONE budget of 3,000,000 units. From the eleventh namespace of a request the
  controller logged `failed to evaluate policy: cel: per-request cost budget exceeded`, a deleted page object was not put back and a changed page (an
  upgrade) did not reach those tenants. The objects are now the `template` of the `generate` entry (`interpolate: cel`): Kyverno parses it once, copies the
  static tree per namespace and evaluates only the placeholders `((object.metadata.name))` and `((variables.tenant))`, as values, so a namespace or user can
  not add a field. About 120 units per namespace for the page (a full request of 100 namespaces uses under 1% of the budget; more tenants only mean more
  requests), 2,000 times less. What is generated is unchanged field for field (compared by the end-to-end job against the previous release's objects).
  **Needs Kyverno 1.19.0 or later** (CI runs Kyverno 3.9.2, application 1.19.2): an older Kyverno has no `generate[].template` and refuses the policy.
  Tested by `hack/kind/tenant-policy-budget-e2e.sh` (120 tenants, scan interval 1m, with the previous release's policies as the negative control that does log
  the budget error) and, per namespace, by `hack/guardtest/cost_test.go`.

### Fixed (guard: exportJwt on a RESTAction that does not call showback)

- The guard policy refused `exportJwt` in every RESTAction outside `tenantView.namespace`, so the first update of an unrelated RESTAction that forwards the
  requester's token to its own endpoint (the portal's event feed) was refused. The token may now leave a RESTAction outside the showback namespace only toward a
  literal `endpointRef` listed in the new `tenantView.exportJwtEndpoints` (default `krateo-system/sse-proxy-internal-endpoint`). Templated and unlisted refs, and the
  showback endpoint, stay refused. Evaluated as CEL over the rendered policy by `hack/guardtest`.

### Added (translation keys on the Cost showback nav entry)

- Every page root the chart emits (Cost showback, Costs, Showback admin; static and policy-generated) carries `krateo.io/nav-group-key:
  app.portal.nav-group.administration` and a `krateo.io/nav-label-key` (`app.showback.nav.cost-showback`, `app.showback.nav.costs`, `app.showback.nav.showback`)
  next to the literal `nav-group` and `nav-label`, which stay as the fallback. A test fails if any emitter has a `nav-label` without its key. Without them a
  localised sidebar shows the English label and opens a second "Administration" group. Annotations only, no values key.

### Added (severity on the platform Alerts)

- `compositionShowback.alert.unattributed.severity` (default `Low`) and `compositionShowback.alert.stale.severity` (default `Medium`) render as the
  Alert's `spec.severity` (`Critical`, `High`, `Medium` or `Low`, the alert-provider Alert CRD enum; needs alert-provider 0.2.94 or later). An incident
  the Alert opens copies it. Clear the value to render none.

### Added (startup warning for writer sources that look like typos)

- At start, showback logs one warning per `auth.writers[].sources` entry that is not a built-in source name (`gateway`, `ledger-reader`, `ledger`,
  `charge`, `host-meter`, `adapter`) but equals one once case and `-` `_` `.` and spaces are dropped, or is one edit away from it (`ledger_reader`,
  `Ledger-Reader`, `gatewy`), naming the writer, the configured value and the likely name. Sources stay open (a third-party adapter names its own)
  and nothing is refused: unrelated names such as `my-adapter` give no warning. The built-in list is `store.BuiltinSources()`; the reserved
  sources of `auth.ReservedSources` now reuse the same constants.

### BREAKING (AI credit: one source, the credit state ConfigMap)

- `portal.composition.aiCredit` (`allowances`, `defaultPlan`) is REMOVED, and with it the plan annotation logic (`llm.krateo.io/plan` of the tenant
  namespace): the tenant Costs page's "AI credit used" bar no longer takes its allowance from a deploy-time table. The chart now refuses the removed key
  (the values schema is closed). Anyone who set it: delete it. The allowance, plan, spend and state of a tenant come from the one place that already
  holds them, the credit state ConfigMap (`portal.composition.credit.configMap`, default `llm-credit-state` in `krateo-system`).
- The bar shows the enforcer's own spend over its own window (not the calendar month's gateway cost); a tenant with no entry, or a platform whose
  ConfigMap does not exist, shows "No AI credit limit"; a suspended tenant shows its reason.

### Added (GET /v1/credit)

- `GET /v1/credit?tenant=<t>`: that tenant's entry of the credit state ConfigMap, `{plan, state, reason?, allowanceUsd, spentUsd, windowStart,
  windowEnd, checkedAt}`; no entry or no ConfigMap is `{"state":"unmetered"}` (`200`, never an invented allowance); an entry that does not validate is `502`
  with nothing of it in the answer; unknown fields are ignored. Per tenant only (a read without `tenant` is `400`), no token, like the other tenant
  reads. New values `portal.composition.credit.configMap.{name,namespace}` and `.cacheTTL`; with the composition pages on, a Role and RoleBinding give
  showback's ServiceAccount get, list and watch on that one ConfigMap by name. The guard policy admits the new path for `showback-tenant-costs` only,
  pinned to the tenant. With the pages off the render is unchanged.

### BREAKING (JWKS URL scheme)

- `auth.jwt.jwksUrl` / `AUTH_JWT_JWKS_URL`: `http://` is accepted only for a cluster-local Service host (hostname ending in `.svc` or
  `.svc.cluster.local`, case-insensitive, any port); every other host needs `https://`. Enforced by the chart (schema pattern and a render-time
  failure with a clear message) and by the service, which refuses to start. A JWKS served over http from a non-Service host must move to https.

### BREAKING (reads across tenants need an admin's JWT)

- A read that names no tenant now needs the signed-in user's JWT (issued by the platform's authn, forwarded by snowplow on an `exportJwt` stage),
  verified against the issuer's key, that is a person's (`principal` is `human`, no `act` claim) and whose groups include one of `auth.adminGroups`: `GET /v1/showback`, `GET /v1/feeds`, `GET /v1/unattributed`
  without `tenant`, and `GET /v1/pricelists` (always across tenants). `401` without a token or with one that does not verify (signature, algorithm,
  issuer, audience, expiry); `403` for a valid token of anyone else, authn's own `service` token (what snowplow's background calls carry) and tokens with no principal or with `act` among them. A read that names exactly one tenant needs
  no token, as before; `tenant` given twice is `400`. The token is never logged or echoed. Anyone calling these without a tenant and without a
  token must send an admin's JWT or name the tenant.
- New values: `auth.adminGroups` and `auth.jwt` (`jwksUrl` or `publicKey`, `issuer`, optional `audience` (authn issues none), `groupsClaim`, `requirePrincipal`, `algorithms`, `jwksTTL`), none naming a
  cluster; the chart refuses a partial setting. The platform RESTActions (`showback-platform` and the new admin page) forward the requester's JWT
  (`exportJwt: true`) through `showback-endpoint`; the guard policy refuses `exportJwt` outside `tenantView.namespace`.

### Added (composition-level showback: portal pages)

- `portal.composition.enabled` (off by default; the default render is byte-identical): a tenant "Costs" page (month to date, AI credit used against
  the allowance, data status, the month's compositions with their cost, the child platform composition and a Charges line; a composition opens its
  items and its external resources, current and ended), generated in every tenant namespace by the GeneratingPolicies `showback-tenant-costs` and `showback-tenant-costs-page`; and an
  admin "Showback" page with the tabs Tenants, Price list, Meter catalog and Charges and the Add charge form that creates a `Charge`.
- The guard policy admits the two generated RESTActions `showback-tenant-costs` and `showback-tenant-composition` only against their own tenant-pinned
  paths (with the pages off the guard is unchanged).
- API (read, no token, strict parameters, like `GET /v1/showback`): `GET /v1/feeds`, `GET /v1/unattributed`, `GET /v1/composition-items`, and the modes
  `composition_id=<id>` and `type=composition` of `GET /v1/resources` (current and ended rows; `open=true` is unchanged and still the ledger reader's).
  `GET /v1/feeds` judges freshness by the checker's limits.

### Added (composition-level showback: derivation, checker, alerts)

- The derivation loop (`compositionShowback.derive`): hourly usage rows (source `ledger`) from the resource ledger, closed windows only, gated on
  each tenant's `external` feed watermark (only heartbeats `ok` advance it), 72 hour lookback by default, deterministic record ids, only new or
  changed windows written. Lifecycle metrics `composition.created` and `composition.active`, only where a price covers them.
- `POST /v1/admin/remeter?from&to` (admin writers): re-derive a range, zero its stale derived windows, re-rate it.
- The checker loop (`compositionShowback.checker`): log lines with the markers `showback.unattributed.nonzero` and `showback.feed.stale`; two chart
  `Alert` objects (`compositionShowback.alert`) count them.
- Env: `DERIVE_ENABLED`, `DERIVE_INTERVAL`, `DERIVE_GRACE`, `DERIVE_LOOKBACK`, `CHECKER_ENABLED`, `CHECKER_STALE_COMPUTE`, `CHECKER_STALE_EXTERNAL`,
  `CHECKER_STALE_LLM`, `CHECKER_NEVER_AFTER`.

### Added (composition-level showback: the showback.krateo.io resources)

- `compositionShowback.enabled` (new values block, off by default; the default render is unchanged): installs the CRDs `MeterDefinition` and
  `PriceList` (cluster) and `Charge` (namespaced), runs their controllers in the service, and grants it the RBAC they need.
  `PriceList` is loaded into the price table (a newer list closes the periods of earlier ones per `(blueprint, metric, class)`, status
  `loaded`/`rows`/`Ready`); `Charge` is billed hour by hour (Recurring: the amount per calendar month prorated by the hour; OneOff: once) into usage
  rows of source `charge` with status `billedThrough`; `MeterDefinition` is validated (the collector consumes it and owns its status counts).
- `compositionShowback.charges.policies.enabled` (needs Kyverno): admins-only writes of a Charge, the creator stamped into
  `showback.krateo.io/created-by` from the request, and a namespaced read Role per tenant namespace. `compositionShowback.admin.groups` binds the
  admin ClusterRole.
- Env: `CONTROLLERS_ENABLED`, `CONTROLLERS_RESYNC`, `SHOWBACK_ORG`.

### Added (composition-level showback: schema and API)

- Usage records gain the optional fields `composition_id`, `blueprint_version` and `class` (new columns on `usage_records` and `showback_records`, copied
  by the rating view, stamped as tags). A record that names none of them is stored, identified (`record_id`) and rated exactly as before; naming a
  composition or a class appends `composition_id|class` to the id.
- `price_list` is keyed by class: the price a window rates at is the first covering period of `(blueprint, metric, class)`, `(blueprint, metric, "")`,
  `("*", metric, class)`, `("*", metric, "")`. Entries of `POST /v1/pricelists` take an optional `class`; `GET /v1/pricelists` returns it. Migration 017
  rebuilds `price_list` with `class` in its sorting key (every existing price becomes class `""`, the copy is count-checked before the swap, as in
  migration 014), adds the three columns with `ALTER TABLE ... ADD COLUMN IF NOT EXISTS`, and recreates the rating view. The ClickHouse user needs the
  extra privilege `ALTER ADD COLUMN` (`hack/clickhouse/grants.sql`). Rated rows keep their rating until `POST /v1/admin/rerate`.
- Usage with `source = 'charge'` is priced at 1 per unit of its currency with no price list row (the rows of a Charge, written by showback itself).
- The resource ledger, observed denominators and feed heartbeats: tables `resource_revisions`, `usage_observed`, `feed_state`, the `unattributed` view,
  and `POST /v1/resources`, `GET /v1/resources?open=true`, `POST /v1/observed`, `POST /v1/heartbeat` (writer source `ledger-reader`).
- `GET /v1/usage/sum` and the `llm_cost_usd` rows (record ids, shape, unit) are unchanged; a golden test pins them across the migration.

### Added (zero-price tenants)

- `rating.zeroPriceTenants` (a NEW values key, array of tenant names, default `[sandbox-test]`; env `ZERO_PRICE_TENANTS`, comma-separated, default
  `sandbox-test`, set but empty = none): usage of a listed tenant is never priced, whatever its source. It is rated as showback only (cost 0,
  `rating_status` `showback_only`, quantity kept), like in-child telemetry: visible per blueprint at no cost, not a tariff gap, and added to no
  tenant's spend or to the total of billable spend. This is how blueprint sandbox test runs are metered (tenant `sandbox-test`); before, a test run of a
  priced blueprint was rated at the normal rate, since pricing is by (blueprint, metric). Tags need no change: an extra key such as `sandbox_run_id`
  sums into one per-blueprint line, and is only split by run under `tagKey=sandbox_run_id`. A tenant page is pinned to its own tenant, so it never
  reads `sandbox-test`; the platform page lists it as "Measured, not billed".
- The rating view embeds the list: a start with another list drops and recreates it (`showback_records` is kept; rows rated before keep their
  rating until `POST /v1/admin/rerate` re-rates the window). A list value that is not letters, digits, `.`, `_` or `-` is refused.
- The default chart render gains one env var, `ZERO_PRICE_TENANTS: sandbox-test` (the helm-unittest snapshot is updated).

### Added (portal page, off by default)

- `portal.enabled`: the Cost showback page (sidebar group Administration), as the approved mockup draws it. A platform page
  in the `tenantView.namespace` namespace reads the new RESTAction `showback-platform` (read-only GET `/v1/showback`,
  `/v1/pricelists`; month, tenant, blueprint and metric from the request, `_gateway` rows first) and is readable by
  `portal.admin.groups` (default `admins`) through a namespaced Role. A tenant variant, bound to the generated
  `showback-tenant` RESTAction, is generated into EVERY tenant namespace (label `krateo.io/tenant=true` and a non-empty
  `krateo.io/tenant-user`), including tenants onboarded after install, by the GeneratingPolicy `showback-tenant-page`
  (synchronize on), with a namespaced Role and RoleBinding for that tenant's user. `portal.tenant.namespaces` and
  `portal.tenant.users` are deprecated: an explicit override, rendered by Helm instead, for a namespace whose label cannot
  be read. The grants Kyverno's controllers need (RESTActions with `tenantView`; with `portal` also the page's ten widget kinds, roles and
  rolebindings) ship with the chart as ClusterRoles aggregated into Kyverno's background and reports controllers
  (`rbac.aggregateToKyverno`, default true, a NEW boolean values key; never bound to a tenant). Risk: ClusterRole aggregation cannot be
  namespace-scoped, so Kyverno's background controller may create, update and delete Roles and RoleBindings (and the page's widgets) in
  EVERY namespace; `rbac.aggregateToKyverno=false` opts out, at the cost of no tenant pages (and no generated RESTActions). Needs `tenantView.enabled`
  and frontend 1.8.194 or later (`krateo.io/requires-frontend`, `requires-frontend-crd`). `hack/portal/test-portal.py` validates every widget
  against those CRDs.

### Added (optional platform pieces, all off by default)

- `networkPolicy.ingress`: a NetworkPolicy admitting only listed peers (namespace AND pod label) to the API.
  `peers` carries the Krateo platform set; `extraPeers` adds to it (arrays replace in Helm, so setting
  `peers` replaces the set).
- `tenantView`: the snowplow Endpoint Secret, a Kyverno GeneratingPolicy that creates the RESTAction
  `showback-tenant` in every tenant namespace (pinned to the tenant label) and a ValidatingPolicy that refuses any
  other RESTAction reaching showback. Fails the render when `policies.kyverno.io/v1` is not served.
- `priceList.load`: a Job that POSTs a price list (an existing ConfigMap, or inline) with an admin writer
  ServiceAccount the chart authorizes. The Job is named after a hash of what it runs, so a changed list is a new Job.
- With the defaults the chart renders byte-identically to 0.5.0 (pinned by a helm-unittest snapshot).

### Added (0.5.0)

- Raw retention: `usage_records` and `showback_records` expire `retention.rawMonths` months (default
  13, chart value and `RAW_RETENTION_MONTHS`; integer, `0` = no TTL, keep forever) after the row's
  window start. The daily rollups (`showback_daily`, `showback_daily_by_tag`) are kept forever. The
  start-up migration (015) sets the TTL with `ALTER TABLE ... MODIFY TTL` on new and existing
  estates, idempotently, and recreates the two refreshable rollup views so a refresh keeps the days
  whose raw rows have expired instead of erasing them (the rollup tables are not touched).
- `POST /v1/admin/rerate` answers `400` for a range starting before the raw retention instead of
  silently re-rating nothing.
- The ClickHouse user needs one more privilege, `ALTER MODIFY TTL ON showback.*` (see the README
  section "ClickHouse user"); without it start-up fails on the TTL step. Grant it before upgrading.

### Breaking

- The default `recordId` now includes the record's source: it is a hash of `(source, org, tenant,
  blueprint, resourceId, metric, windowStart)`, so two sources can never collide on one window. A
  re-send from one source is still the same record. Ids of rows written before 0.4.0 differ from the
  ids the same records get now, so such rows will not deduplicate against new ones (no estate has
  showback tables today; one that does should re-send nothing across the upgrade). A producer that
  computes the id itself must put the source first.

### Added

- Blueprint names starting with `_` are documented as reserved for platform use (`_platform`,
  `_unattributed`, `_gateway`); validation is unchanged.
- `GET /v1/usage/sum?tenant=&metric=&from=&to=[&source=]`: the exact total of raw usage over a
  range, independent of pricing, as `{tenant, metric, source, from, to, quantity, unit, records}`.
  It reads `usage_records` with `FINAL` (a window delivered again counts once, its newest version),
  filters on the record's window start in `[from, to)` with millisecond precision, and counts unpriced
  usage like any other. `tenant`, `metric`, `from` and `to` (RFC3339) are required, `from` must be
  before `to`, the range is at most 400 days, unknown or repeated parameters are `400`; records in
  different units answer `409`. Every value is a bound query argument.
- The endpoint is authenticated from the start: a valid ServiceAccount token (`401` otherwise) of a
  user listed in the chart's new `auth.readers` (`403` otherwise), with the metrics it may sum
  (`metrics: [llm_cost_usd]`, or `"*"`). The other read endpoints are unchanged.
- The ClickHouse privileges showback needs are documented as one `GRANT` statement
  (`hack/clickhouse/grants.sql`, README "ClickHouse user"), proven minimal-sufficient in CI against a
  ClickHouse with no `default` user.

### Fixed

- The price dictionary read its source table as ClickHouse `default`, with no credentials, so a
  ClickHouse that closes that user broke pricing. It now connects with showback's configured
  username and password. The dictionary is `CREATE OR REPLACE`d at start, so an existing one picks
  the credentials up (and a rotated password) on the next start. The password is never logged.

> Release as 0.4.0 (a minor release: new endpoint, new values, a changed dictionary definition).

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
