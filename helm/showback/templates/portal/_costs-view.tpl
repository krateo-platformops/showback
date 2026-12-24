{{/*
The "Costs" tab of the admin Showback page: the cost rows of ANY organization, tenant and service, over a day, a month or a freely chosen
range.

What it reads: GET /v1/showback with the admin's own JWT (exportJwt, as every platform stage here), always at daily grain over the window, so
that a range that does not start on a month's first day is exact; "Per month" groups the same daily rows by month in this filter. The window
is the page's Month select, or (when set, and winning) the RangePicker's from and to taken as the calendar days the person picked. The rollup's
own day is UTC. Nothing here widens what the API answers: the same token and the same RBAC on the RESTAction decide who sees the tab.

The export is the Table widget's own Export control (the frontend sends snowplow's POST /export for the table's own read, with the page's extras, so
the file holds exactly the rows of the selection; CSV, JSON and PDF; snowplow writes the CSV's formula guard, the audit event and the RBAC of /call).
The rows are computed once, as whole ten-thousandths (integers), and the table cells and the totals are written from those integers, so the cost
column of an export adds up to the total the page shows, to the last digit. The cost and quantity cells are NUMBERS (decimal cells), so a negative
cost is a number and the CSV guard (which prefixes text cells that start with = + - @) leaves them alone. More than the cap (2000 rows) is not cut:
a cut would give a smaller sum than the page's, so the page says "narrow the selection".
*/}}


{{/* Whole ten-thousandths (integers, so sums are exact) and a number written with four decimals and a point. */}}
{{- define "showback.costs.exportDefs" -}}
def c4: ((. // 0) * 10000 | round);
def f4: (if . < 0 then "-" else "" end) + ((if . < 0 then -. else . end) as $n | (($n / 10000 | floor) | tostring) + "." + ((($n % 10000) | tostring) | ("0000" + .)[-4:]));
{{- end }}

{{- define "showback.costs.viewDefs" -}}
{{ include "showback.costs.exportDefs" . }}
def cell(k; v): { valueKey: k, kind: "jsonSchemaType", type: "string", stringValue: (v | tostring) };
def num(k; n): { valueKey: k, kind: "jsonSchemaType", type: "decimal", decimalValue: (n / 10000) };
def isd: test("^[0-9]{4}-(0[1-9]|1[0-2])-(0[1-9]|[12][0-9]|3[01])$");
def nxt($m): ($m[0:4] | tonumber) as $y | ($m[5:7] | tonumber) as $n | (if $n == 12 then [$y + 1, 1] else [$y, $n + 1] end) | (.[0] | tostring) + "-" + (if .[1] < 10 then "0" else "" end) + (.[1] | tostring) + "-01";
def star: tostring | if . == "*" then "" else . end;
{{- end }}

{{/* The window and the selection: sets $m, $w (from, to exclusive, as dates), $g, $o, $t, $b. Followed by a pipe where it is used. */}}
{{- define "showback.costs.viewPrelude" -}}
((.month // "") | tostring | if test("^[0-9]{4}-(0[1-9]|1[0-2])$") then . else (now | strftime("%Y-%m")) end) as $m
| ((.from // "") | tostring | .[0:10]) as $f0 | ((.to // "") | tostring | .[0:10]) as $t0
| (if ($f0 | isd) and ($t0 | isd) and $f0 <= $t0 then [$f0, ((($t0 + "T00:00:00Z") | fromdateiso8601) + 86400 | strftime("%Y-%m-%d"))] else [($m + "-01"), nxt($m)] end) as $w
| ((.grain // "") | tostring | if . == "monthly" then "monthly" else "daily" end) as $g
| ((.org // "") | star) as $o | ((.tenant // "") | star) as $t | ((.blueprint // "") | star) as $b
{{- end }}

{{- define "showback.costs.viewFilter" -}}
{{ include "showback.costs.viewDefs" . }}
{{ include "showback.costs.viewPrelude" . }}
| 2000 as $cap
| ([ (.costs.items // [])[] | { period: (if $g == "monthly" then .period[0:7] else .period[0:10] end), organization: (.org // ""), tenant: (.tenant // ""), service: (.blueprint // ""), metric: (.metric // ""), currency: (.currency // ""), q: ((.quantity // 0) | c4), c: ((.cost // 0) | c4) } ]
   | group_by([.period, .organization, .tenant, .service, .metric, .currency])
   | map(.[0] + { q: (map(.q) | add), c: (map(.c) | add) })) as $rows
| ($rows | length) as $n
| ($n > $cap) as $many
| (if $many then [] else $rows end) as $shown
| ([ $shown[] | .currency ] | unique) as $cur
| [ $cur[] | . as $k | { currency: $k, c: ([ $shown[] | select(.currency == $k) | .c ] | add) } ] as $totals
| { window: { from: $w[0], to: $w[1], granularity: $g },
    organization: $o, tenant: $t, service: $b,
    orgs: ([ (.overview.items // [])[] | (.org // "") | select(. != "") ] | unique),
    tenants: ([ (.overview.items // [])[] | (.tenant // "") | select(. != "" and . != "*") ] | unique),
    services: ([ (.overview.items // [])[] | (.blueprint // "") | select(. != "") ] | unique),
    count: $n, cap: $cap, tooMany: $many,
    rows: $shown, totals: $totals,
    error: (.costsError // .overviewError) }
{{- end }}

{{- define "showback.costs.viewRESTAction" -}}
{{- $ns := .Values.tenantView.namespace -}}
apiVersion: templates.krateo.io/v1
kind: RESTAction
metadata:
  name: showback-costs-platform
  namespace: {{ $ns }}
  labels:
    {{- include "showback.labels" . | nindent 4 }}
spec:
  api:
    - name: costs
      verb: GET
      continueOnError: true
      errorKey: costsError
      exportJwt: true
      endpointRef:
        name: showback-endpoint
        namespace: {{ $ns }}
      path: >-
        ${ {{ include "showback.costs.viewDefs" . | replace "\n" " " }} {{ include "showback.costs.viewPrelude" . | replace "\n" " " }} | "/v1/showback?granularity=daily&from=" + $w[0] + "&to=" + $w[1] + (if $o != "" then "&org=" + ($o | @uri) else "" end) + (if $t != "" then "&tenant=" + ($t | @uri) else "" end) + (if $b != "" then "&blueprint=" + ($b | @uri) else "" end) }
    - name: overview
      verb: GET
      continueOnError: true
      errorKey: overviewError
      exportJwt: true
      endpointRef:
        name: showback-endpoint
        namespace: {{ $ns }}
      path: /v1/showback?granularity=monthly
  filter: >-
    {{ include "showback.costs.viewFilter" . | replace "\n" " " }}
{{- end }}

{{- define "showback.costs.view" -}}
{{- $ns := .Values.tenantView.namespace -}}
{{- $defs := include "showback.costs.viewDefs" . | replace "\n" " " -}}
{{- $kc := "[month, from, to, tenant, org, blueprint, grain]" -}}
{{ include "showback.costs.viewRESTAction" . }}
---
apiVersion: widgets.templates.krateo.io/v1beta1
kind: Flex
metadata:
  name: sbc-tab
  namespace: {{ $ns }}
spec:
  keyExtras: {{ $kc }}
  apiRef:
    name: showback-costs-platform
    namespace: {{ $ns }}
  widgetData:
    allowedResources: [flexes, tables, paragraphs, alerts]
    vertical: true
    gap: middle
    items: []
  widgetDataTemplate:
    # a failed read: the notice instead of a table that would say "no rows" for data that was not read; too many rows: no table, no file
    - forPath: items
      expression: >-
        ${ [ { resourceRefId: "filters" }, { resourceRefId: "note" } ]
           + (if .error != null then [ { resourceRefId: "errors" } ]
              elif .tooMany then [ { resourceRefId: "narrow" } ]
              else [ { resourceRefId: "totals" }, { resourceRefId: "rows" } ] end) }
  resourcesRefs:
    items:
      - {id: filters, apiVersion: widgets.templates.krateo.io/v1beta1, resource: flexes, verb: GET, name: sbc-filters, namespace: {{ $ns }}}
      - {id: note, apiVersion: widgets.templates.krateo.io/v1beta1, resource: paragraphs, verb: GET, name: sbc-note, namespace: {{ $ns }}}
      - {id: errors, apiVersion: widgets.templates.krateo.io/v1beta1, resource: alerts, verb: GET, name: sba-error-notice, namespace: {{ $ns }}}
      - {id: narrow, apiVersion: widgets.templates.krateo.io/v1beta1, resource: alerts, verb: GET, name: sbc-narrow, namespace: {{ $ns }}}
      - {id: totals, apiVersion: widgets.templates.krateo.io/v1beta1, resource: tables, verb: GET, name: sbc-totals, namespace: {{ $ns }}}
      - {id: rows, apiVersion: widgets.templates.krateo.io/v1beta1, resource: tables, verb: GET, name: sbc-rows, namespace: {{ $ns }}}
---
apiVersion: widgets.templates.krateo.io/v1beta1
kind: Flex
metadata:
  name: sbc-filters
  namespace: {{ $ns }}
spec:
  keyExtras: {{ $kc }}
  widgetData:
    allowedResources: [selects, rangepickers]
    gap: middle
    wrap: true
    items:
      - resourceRefId: org
      - resourceRefId: tenant
      - resourceRefId: service
      - resourceRefId: grain
      - resourceRefId: dates
  resourcesRefs:
    items:
      - {id: org, apiVersion: widgets.templates.krateo.io/v1beta1, resource: selects, verb: GET, name: sbc-org, namespace: {{ $ns }}}
      - {id: tenant, apiVersion: widgets.templates.krateo.io/v1beta1, resource: selects, verb: GET, name: sbc-tenant, namespace: {{ $ns }}}
      - {id: service, apiVersion: widgets.templates.krateo.io/v1beta1, resource: selects, verb: GET, name: sbc-service, namespace: {{ $ns }}}
      - {id: grain, apiVersion: widgets.templates.krateo.io/v1beta1, resource: selects, verb: GET, name: sbc-grain, namespace: {{ $ns }}}
      - {id: dates, apiVersion: widgets.templates.krateo.io/v1beta1, resource: rangepickers, verb: GET, name: sba-dates, namespace: {{ $ns }}}
{{- range $s := list (dict "n" "org" "param" "org" "prefix" "Organization" "pk" "app.showback.costs.org" "ph" "All organizations" "phk" "app.showback.costs.all-orgs" "list" "orgs")
                      (dict "n" "tenant" "param" "tenant" "prefix" "Tenant" "pk" "app.showback.filter.tenant" "ph" "All tenants" "phk" "app.showback.usage.all-tenants" "list" "tenants")
                      (dict "n" "service" "param" "blueprint" "prefix" "Service" "pk" "app.showback.costs.service" "ph" "All services" "phk" "app.showback.costs.all-services" "list" "services") }}
---
apiVersion: widgets.templates.krateo.io/v1beta1
kind: Select
metadata:
  name: sbc-{{ $s.n }}
  namespace: {{ $ns }}
spec:
  keyExtras: {{ $kc }}
  apiRef:
    name: showback-costs-platform
    namespace: {{ $ns }}
  widgetData:
    name: {{ $s.param }}
    prefix: {{ $s.prefix }}
    prefixKey: {{ $s.pk }}
    placeholder: {{ $s.ph }}
    placeholderKey: {{ $s.phk }}
    queryParam: {{ $s.param }}
    allowClear: true
    size: middle
    options: []
  widgetDataTemplate:
    - forPath: options
      expression: '${ [ (.{{ $s.list }} // [])[] | { label: ., value: . } ] }'
  resourcesRefs:
    items: []
{{- end }}
---
apiVersion: widgets.templates.krateo.io/v1beta1
kind: Select
metadata:
  name: sbc-grain
  namespace: {{ $ns }}
spec:
  keyExtras: {{ $kc }}
  widgetData:
    name: grain
    prefix: Rows
    prefixKey: app.showback.costs.grain
    placeholder: Per day
    placeholderKey: app.showback.costs.per-day
    queryParam: grain
    size: middle
    # NO defaultValue: a page may hold at most one URL-bound Select with a preset (the month's). A missing grain is read as per day.
    options:
      - {label: Per day, labelKey: app.showback.costs.per-day, value: daily}
      - {label: Per month, labelKey: app.showback.costs.per-month, value: monthly}
  resourcesRefs:
    items: []
---
apiVersion: widgets.templates.krateo.io/v1beta1
kind: Paragraph
metadata:
  name: sbc-note
  namespace: {{ $ns }}
spec:
  keyExtras: {{ $kc }}
  widgetData:
    text: The month at the top sets the period. A range of days chosen here wins over it; pick one day twice for a single day. Days are UTC days.
    textKey: app.showback.costs.note
  resourcesRefs:
    items: []
---
apiVersion: widgets.templates.krateo.io/v1beta1
kind: Alert
metadata:
  name: sbc-narrow
  namespace: {{ $ns }}
spec:
  keyExtras: {{ $kc }}
  widgetData:
    type: warning
    showIcon: true
    title: Too many rows to show or export
    titleKey: app.showback.costs.narrow.title
    description: "A cut list would not add up to the real total, so none is shown. Narrow the selection: one organization, tenant or service, a shorter range, or one row per month."
    descriptionKey: app.showback.costs.narrow.description
  resourcesRefs:
    items: []
---
apiVersion: widgets.templates.krateo.io/v1beta1
kind: Table
metadata:
  name: sbc-totals
  namespace: {{ $ns }}
spec:
  keyExtras: {{ $kc }}
  apiRef:
    name: showback-costs-platform
    namespace: {{ $ns }}
  widgetData:
    allowedResources: []
    size: middle
    pagination:
      hideOnSinglePage: true
    columns:
      - valueKey: currency
        title: Currency
        titleKey: app.showback.costs.col.currency
      - valueKey: cost
        title: Total of the rows below
        titleKey: app.showback.costs.col.total
    dataSource: []
  widgetDataTemplate:
    - forPath: dataSource
      expression: >-
        ${ {{ $defs }} [ (.totals // [])[] | [ cell("currency"; .currency), cell("cost"; (.c | f4)) ] ] }
  resourcesRefs:
    items: []
---
apiVersion: widgets.templates.krateo.io/v1beta1
kind: Table
metadata:
  name: sbc-rows
  namespace: {{ $ns }}
spec:
  keyExtras: {{ $kc }}
  apiRef:
    name: showback-costs-platform
    namespace: {{ $ns }}
  widgetData:
    allowedResources: []
    size: middle
    pagination:
      defaultPageSize: 20
      hideOnSinglePage: true
    columns:
      - valueKey: period
        title: Period
        titleKey: app.showback.costs.col.period
      - valueKey: organization
        title: Organization
        titleKey: app.showback.costs.org
      - valueKey: tenant
        title: Tenant
        titleKey: app.showback.common.tenant
      - valueKey: service
        title: Service
        titleKey: app.showback.costs.service
      - valueKey: metric
        title: Metric
        titleKey: app.showback.costs.col.metric
      - valueKey: quantity
        title: Quantity
        titleKey: app.showback.costs.col.quantity
      - valueKey: cost
        title: Cost
        titleKey: app.showback.costs.col.cost
      - valueKey: currency
        title: Currency
        titleKey: app.showback.costs.col.currency
    dataSource: []
  widgetDataTemplate:
    - forPath: dataSource
      expression: >-
        ${ {{ $defs }} [ (.rows // [])[] | [ cell("period"; .period), cell("organization"; .organization), cell("tenant"; .tenant), cell("service"; .service), cell("metric"; .metric), num("quantity"; .q), num("cost"; .c), cell("currency"; .currency) ] ] }
  resourcesRefs:
    items: []
{{- end }}
