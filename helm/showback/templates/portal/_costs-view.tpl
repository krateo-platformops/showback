{{/*
The "Costs" tab of the admin Showback page: the cost rows of ANY organization, tenant and service, over a day, a month or a freely chosen
range.

What it reads: GET /v1/showback with the admin's own JWT (exportJwt, as every platform stage here), always at daily grain over the window, so
that a range that does not start on a month's first day is exact; "Per month" groups the same daily rows by month in this filter. The window
is the page's Month select, or (when set, and winning) the RangePicker's dayFrom and dayTo (names of its own: the Utilization tab writes from and to, in seconds, and no tab reads what the other wrote) taken as the calendar days the person picked. The rollup's
own day is UTC. Nothing here widens what the API answers: the same token and the same RBAC on the RESTAction decide who sees the tab.

The export is the Table widget's own Export control (the frontend sends snowplow's POST /export for the table's own read, with the page's extras, so
the file holds exactly the rows of the selection; CSV, JSON and PDF; snowplow writes the CSV's formula guard, the audit event and the RBAC of /call).
The rows are computed once, as whole ten-thousandths (integers), and the table cells and the totals are written from those integers, so the cost
column of an export adds up to the total the page shows, to the last digit. The cost and quantity cells are DECIMAL cells whose decimalValue is a plain number written as text (the type the widget definitions declare:
"-1.5000", a point, no grouping), so a negative cost is a number. Amounts are plain numbers written as text. An export version whose formula guard (it prefixes text that starts with = + - @) does not recognise plain numbers puts an apostrophe in front of a negative amount in the CSV; JSON is not affected.
a cut would give a smaller sum than the page's, so the page says "narrow the selection".
*/}}


{{- define "showback.costs.maxTags" -}}5{{- end }}

{{/*
The query parameters of $tk and $tf, one term each. Written out and not joined in a loop: snowplow takes only the text written in a path (also in the
branch of an if) as part of the address, and escapes anything computed, such as a join, as ONE value. A joined "&tagKey=team" would end up inside the
value of the parameter before it.
*/}}
{{- define "showback.costs.tagQuery" -}}
{{- range $p := list (list "tagKey" "$tk") (list "tag" "$tf") }}{{ range $i := until (include "showback.costs.maxTags" $ | int) }}{{ if or $i (eq (index $p 0) "tag") }} + {{ end }}(if ({{ index $p 1 }} | length) > {{ $i }} then "&{{ index $p 0 }}=" + ({{ index $p 1 }}[{{ $i }}] | @uri) else "" end){{ end }}{{ end -}}
{{- end }}

{{/* Whole ten-thousandths (integers, so sums are exact) and a number written with four decimals and a point. */}}
{{- define "showback.costs.exportDefs" -}}
def c4: ((. // 0) * 10000 | round);
def f4: (if . < 0 then "-" else "" end) + ((if . < 0 then -. else . end) as $n | (($n / 10000 | floor) | tostring) + "." + (($n % 10000 + 10000 | tostring)[1:]));
{{- end }}

{{/* The value of a Select of several tags, as a list; and the Tag column. Shared by the admin Costs tab and the tenant Costs page. */}}
{{- define "showback.costs.splitDef" -}}
{{- /* splitl: the Select widget (mode multiple) writes ONE query parameter, comma-joined, a backslash before a comma or backslash inside a value: split at the commas that are not escaped, undo the escape, drop empty parts. */}}
def splitl: ((. // "") | tostring) as $s | if $s == "" then [] else
  (reduce ($s | explode[]) as $c ({cur: [], out: [], esc: false};
     if .esc then .cur += [$c] | .esc = false
     elif $c == 92 then .esc = true
     elif $c == 44 then .out += [.cur] | .cur = []
     else .cur += [$c] end) | (.out + [.cur]) | map(implode) | map(select(. != ""))) end;
{{- end }}

{{- define "showback.costs.tagDefs" -}}
{{- /* tl: the Tag column of a row: the value of the tag grouped by, or "Untagged" (no value for that tag, a translated, grey cell: tun marks it, so a real value that reads "Untagged" is a different row); with several tags "key=value, key=–" (– for no value). */}}
def tl($n): if (.tags // null) != null then
    (.tags | to_entries | sort_by(.key) | map(if .value == "" then (if $n == 1 then "Untagged" else .key + "=–" end) else (if $n == 1 then .value else .key + "=" + .value end) end) | join(", "))
  elif (.tagKey // null) != null then (if (.untagged // false) then (if $n == 1 then "Untagged" else .tagKey + "=–" end) else (if $n == 1 then (.tagValue // "") else .tagKey + "=" + (.tagValue // "") end) end)
  else "" end;
def tun($n): $n == 1 and (if (.tags // null) != null then ([.tags[]] | .[0] == "") elif (.tagKey // null) != null then (.untagged // false) else false end);
{{- end }}

{{- define "showback.costs.tagCellDef" -}}
def tcell(r): if r.tagun then { valueKey: "tag", kind: "jsonSchemaType", type: "string", stringValue: "Untagged", stringValueKey: "app.showback.costs.untagged", color: "gray" } else cell("tag"; r.tag) end;
{{- end }}

{{- define "showback.costs.viewDefs" -}}
{{ include "showback.costs.exportDefs" . }}
def cell(k; v): { valueKey: k, kind: "jsonSchemaType", type: "string", stringValue: (v | tostring) };
def num(k; n): { valueKey: k, kind: "jsonSchemaType", type: "decimal", decimalValue: (n | f4) };
def isd: test("^[0-9]{4}-(0[1-9]|1[0-2])-(0[1-9]|[12][0-9]|3[01])$");
def nxt($m): ($m[0:4] | tonumber) as $y | ($m[5:7] | tonumber) as $n | (if $n == 12 then [$y + 1, 1] else [$y, $n + 1] end) | (.[0] | tostring) + "-" + (if .[1] < 10 then "0" else "" end) + (.[1] | tostring) + "-01";
def star: tostring | if . == "*" then "" else . end;
{{- include "showback.costs.splitDef" . }}
{{- include "showback.costs.tagDefs" . }}
{{ include "showback.costs.tagCellDef" . }}
{{- end }}

{{/* The window and the selection: sets $m, $w (from, to exclusive, as dates), $g, $o, $t, $b. Followed by a pipe where it is used. */}}
{{- define "showback.costs.viewPrelude" -}}
((.month // "") | tostring | if test("^[0-9]{4}-(0[1-9]|1[0-2])$") then . else (now | strftime("%Y-%m")) end) as $m
| ((.dayFrom // "") | tostring | .[0:10]) as $f0 | ((.dayTo // "") | tostring | .[0:10]) as $t0
| (if ($f0 | isd) and ($t0 | isd) and $f0 <= $t0 then [$f0, ((($t0 + "T00:00:00Z") | fromdateiso8601) + 86400 | strftime("%Y-%m-%d"))] else [($m + "-01"), nxt($m)] end) as $w
| ((.grain // "") | tostring | if . == "monthly" then "monthly" else "daily" end) as $g
| ((.org // "") | star) as $o | ((.tenant // "") | star) as $t | ((.blueprint // "") | star) as $b
| ((.tagKey // "") | splitl | unique) as $tk0 | ((.tag // "") | splitl | map(select(test("^[^:]+:."))) | unique) as $tf0
| ((($tk0 | length) > {{ include "showback.costs.maxTags" . }}) or (($tf0 | length) > {{ include "showback.costs.maxTags" . }})) as $bad
| (if $bad then [] else $tk0 end) as $tk | (if $bad then [] else $tf0 end) as $tf
{{- end }}

{{- define "showback.costs.viewFilter" -}}
{{ include "showback.costs.viewDefs" . }}
{{ include "showback.usageSum" . }}
{{ include "showback.costs.viewPrelude" . }}
| 2000 as $cap
| (($t == "") and ((($w[1] + "T00:00:00Z") | fromdateiso8601) - (($w[0] + "T00:00:00Z") | fromdateiso8601) > 2678400)) as $covwide
| ([ (.costs.items // [])[] | { period: (if $g == "monthly" then .period[0:7] else .period[0:10] end), organization: (.org // ""), tenant: (.tenant // ""), service: (.blueprint // ""), metric: (.metric // ""), currency: (.currency // ""), tag: tl($tk | length), tagun: tun($tk | length), usage: .usage, usageUnit: .usageUnit, usageState: .usageState, c: ((.cost // 0) | c4) } ]
   | group_by([.period, .organization, .tenant, .service, .metric, .currency, .tag, .tagun])
   | map(usum as $us | (map(.c) | add) as $c | .[0] | { period, organization, tenant, service, metric, currency, tag, tagun, u: (if $us.us == "ok" then ($us.u | c4) else null end), uu: $us.uu, us: $us.us, c: $c })) as $rows
| ($rows | length) as $n
| ($n > $cap) as $many
| (if $many or $bad then [] else $rows end) as $shown
| ([ $shown[] | .currency ] | unique) as $cur
| [ $cur[] | . as $k | { currency: $k, c: ([ $shown[] | select(.currency == $k) | .c ] | add) } ] as $totals
| { window: { from: $w[0], to: $w[1], granularity: $g },
    organization: $o, tenant: $t, service: $b,
    orgs: ([ (.overview.items // [])[] | (.org // "") | select(. != "") ] | unique),
    tenants: ([ (.overview.items // [])[] | (.tenant // "") | select(. != "" and . != "*") ] | unique),
    services: ([ (.overview.items // [])[] | (.blueprint // "") | select(. != "") ] | unique),
    tagKeys: ([ (.tags.items // [])[] | (.key // "") | select(. != "") ] | unique),
    tagPairs: ([ (.tags.items // [])[] | (.key // "") as $k | select($k != "") | (.values // [])[] | $k + ":" + ((.value // "") | tostring) ] | unique),
    grouped: (($tk | length) > 0), tagLimit: $bad,
    count: $n, cap: $cap, tooMany: $many,
    rows: $shown, totals: $totals,
    error: (.costsError // .overviewError // .tagsError),
    {{ include "showback.costs.coverageFields" . }} }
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
        ${ {{ include "showback.costs.viewDefs" . | replace "\n" " " }} {{ include "showback.costs.viewPrelude" . | replace "\n" " " }} | "/v1/showback?granularity=daily&from=" + $w[0] + "&to=" + $w[1] + (if $o != "" then "&org=" + ($o | @uri) else "" end) + (if $t != "" then "&tenant=" + ($t | @uri) else "" end) + (if $b != "" then "&blueprint=" + ($b | @uri) else "" end) + {{ include "showback.costs.tagQuery" . }} }
    - name: tags
      verb: GET
      continueOnError: true
      errorKey: tagsError
      exportJwt: true
      endpointRef:
        name: showback-endpoint
        namespace: {{ $ns }}
      path: >-
        ${ {{ include "showback.costs.viewDefs" . | replace "\n" " " }} {{ include "showback.costs.viewPrelude" . | replace "\n" " " }} | "/v1/tags?from=" + $w[0] + "&to=" + $w[1] + (if $o != "" then "&org=" + ($o | @uri) else "" end) + (if $t != "" then "&tenant=" + ($t | @uri) else "" end) + (if $b != "" then "&blueprint=" + ($b | @uri) else "" end) }
    # How much of the window the compute feed measured (GET /v1/coverage): a stage of its own, so a slow or failed read never takes the cost
    # rows away. The window is the same days as the cost read; across tenants the API serves at most 31 days (a longer range is its refusal,
    # in coverageError); a tenant picked in the filter is named.
    - name: coverage
      verb: GET
      continueOnError: true
      errorKey: coverageError
      exportJwt: true
      endpointRef:
        name: showback-endpoint
        namespace: {{ $ns }}
      path: >-
        ${ {{ include "showback.costs.viewDefs" . | replace "\n" " " }} {{ include "showback.costs.viewPrelude" . | replace "\n" " " }} | "/v1/coverage?from=" + $w[0] + "T00:00:00Z&to=" + $w[1] + "T00:00:00Z" + (if $t != "" then "&tenant=" + ($t | @uri) else "" end) }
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
{{- $kc := "[month, dayFrom, dayTo, tenant, org, blueprint, grain, tag, tagKey]" -}}
{{- $colsPlain := list
  (dict "valueKey" "period" "title" "Period" "titleKey" "app.showback.costs.col.period")
  (dict "valueKey" "cost" "title" "Cost" "titleKey" "app.showback.costs.col.cost" "numberFormat" "grouped")
  (dict "valueKey" "currency" "title" "Currency" "titleKey" "app.showback.costs.col.currency")
  (dict "valueKey" "organization" "title" (include "portal.tenancyText" (list $ "Organization" "Platform")) "titleKey" (include "portal.tenancyKey" (list $ "app.showback.costs.org")))
  (dict "valueKey" "tenant" "title" (include "portal.tenancyText" (list $ "Tenant" "Organization")) "titleKey" (include "portal.tenancyKey" (list $ "app.showback.common.tenant")))
  (dict "valueKey" "service" "title" "Service" "titleKey" "app.showback.costs.service")
  (dict "valueKey" "metric" "title" "Metric" "titleKey" "app.showback.costs.col.metric")
  (dict "valueKey" "quantity" "title" "Quantity" "titleKey" "app.showback.costs.col.quantity" "numberFormat" "grouped")
  (dict "valueKey" "unit" "title" "Unit" "titleKey" "app.showback.common.unit") -}}
{{- /* the cost and its currency come right after the period: on a phone the table scrolls sideways and the main figure must be in view without it */ -}}
{{- $colsAll := concat (slice $colsPlain 0 7) (list (dict "valueKey" "tag" "title" "Tag" "titleKey" "app.showback.costs.col.tag")) (slice $colsPlain 7) -}}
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
        ${ {{ include "showback.costs.coveragePlanDef" "sbc" | replace "\n" " " }} [ { resourceRefId: "filters" }, { resourceRefId: "note" } ] + (if .error == null then (covitems | map({ resourceRefId: .id })) else [] end)
           + (if .error != null then [ { resourceRefId: "errors" } ]
              elif .tagLimit then [ { resourceRefId: "taglimit" } ]
              elif .tooMany then [ { resourceRefId: "narrow" } ]
              else [ { resourceRefId: "totals" }, { resourceRefId: "rows" } ] end)
           + (if .grouped and .error == null and (.tagLimit | not) and (.tooMany | not) then [ { resourceRefId: "tagnote" } ] else [] end) }
  resourcesRefs:
    items:
      - {id: filters, apiVersion: widgets.templates.krateo.io/v1beta1, resource: flexes, verb: GET, name: sbc-filters, namespace: {{ $ns }}}
      - {id: note, apiVersion: widgets.templates.krateo.io/v1beta1, resource: paragraphs, verb: GET, name: sbc-note, namespace: {{ $ns }}}
      - {id: coverage, apiVersion: widgets.templates.krateo.io/v1beta1, resource: paragraphs, verb: GET, name: sbc-coverage, namespace: {{ $ns }}}
      - {id: coverage-unknown, apiVersion: widgets.templates.krateo.io/v1beta1, resource: paragraphs, verb: GET, name: sbc-coverage-unknown, namespace: {{ $ns }}}
      - {id: coverage-use, apiVersion: widgets.templates.krateo.io/v1beta1, resource: paragraphs, verb: GET, name: sbc-coverage-use, namespace: {{ $ns }}}
      - {id: coverage-failed, apiVersion: widgets.templates.krateo.io/v1beta1, resource: paragraphs, verb: GET, name: sbc-coverage-failed, namespace: {{ $ns }}}
      - {id: errors, apiVersion: widgets.templates.krateo.io/v1beta1, resource: alerts, verb: GET, name: sba-error-notice, namespace: {{ $ns }}}
      - {id: taglimit, apiVersion: widgets.templates.krateo.io/v1beta1, resource: alerts, verb: GET, name: sbc-taglimit, namespace: {{ $ns }}}
      - {id: tagnote, apiVersion: widgets.templates.krateo.io/v1beta1, resource: paragraphs, verb: GET, name: sbc-tagnote, namespace: {{ $ns }}}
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
      - resourceRefId: tagkey
      - resourceRefId: tagonly
      - resourceRefId: grain
      - resourceRefId: dates
  resourcesRefs:
    items:
      - {id: org, apiVersion: widgets.templates.krateo.io/v1beta1, resource: selects, verb: GET, name: sbc-org, namespace: {{ $ns }}}
      - {id: tenant, apiVersion: widgets.templates.krateo.io/v1beta1, resource: selects, verb: GET, name: sbc-tenant, namespace: {{ $ns }}}
      - {id: service, apiVersion: widgets.templates.krateo.io/v1beta1, resource: selects, verb: GET, name: sbc-service, namespace: {{ $ns }}}
      - {id: tagkey, apiVersion: widgets.templates.krateo.io/v1beta1, resource: selects, verb: GET, name: sbc-tagkey, namespace: {{ $ns }}}
      - {id: tagonly, apiVersion: widgets.templates.krateo.io/v1beta1, resource: selects, verb: GET, name: sbc-tagonly, namespace: {{ $ns }}}
      - {id: grain, apiVersion: widgets.templates.krateo.io/v1beta1, resource: selects, verb: GET, name: sbc-grain, namespace: {{ $ns }}}
      - {id: dates, apiVersion: widgets.templates.krateo.io/v1beta1, resource: rangepickers, verb: GET, name: sba-dates, namespace: {{ $ns }}}
{{- range $s := list (dict "n" "org" "param" "org" "prefix" (include "portal.tenancyText" (list $ "Organization" "Platform")) "pk" (include "portal.tenancyKey" (list $ "app.showback.costs.org")) "ph" (include "portal.tenancyText" (list $ "All organizations" "All platforms")) "phk" (include "portal.tenancyKey" (list $ "app.showback.costs.all-orgs")) "list" "orgs")
                      (dict "n" "tenant" "param" "tenant" "prefix" (include "portal.tenancyText" (list $ "Tenant" "Organization")) "pk" (include "portal.tenancyKey" (list $ "app.showback.filter.tenant")) "ph" (include "portal.tenancyText" (list $ "All tenants" "All organizations")) "phk" (include "portal.tenancyKey" (list $ "app.showback.usage.all-tenants")) "list" "tenants")
                      (dict "n" "service" "param" "blueprint" "prefix" "Service" "pk" "app.showback.costs.service" "ph" "All services" "phk" "app.showback.costs.all-services" "list" "services")
                      (dict "n" "tagkey" "param" "tagKey" "prefix" "Group by tag" "pk" "app.showback.costs.tag" "ph" "No grouping" "phk" "app.showback.costs.no-tag" "list" "tagKeys" "multiple" true)
                      (dict "n" "tagonly" "param" "tag" "prefix" "Only this tag" "pk" "app.showback.costs.only-tag" "ph" "All rows" "phk" "app.showback.costs.all-tags" "list" "tagPairs" "multiple" true) }}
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
    {{- if $s.multiple }}
    mode: multiple
    {{- end }}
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
    description: "{{ include "portal.tenancyText" (list $ "A cut list would not add up to the real total, so none is shown. Narrow the selection: one organization, tenant or service, a shorter range, or one row per month." "A cut list would not add up to the real total, so none is shown. Narrow the selection: one organization or service, a shorter range, or one row per month.") }}"
    descriptionKey: {{ include "portal.tenancyKey" (list $ "app.showback.costs.narrow.description") }}
  resourcesRefs:
    items: []
---
apiVersion: widgets.templates.krateo.io/v1beta1
kind: Alert
metadata:
  name: sbc-taglimit
  namespace: {{ $ns }}
spec:
  keyExtras: {{ $kc }}
  widgetData:
    type: warning
    showIcon: true
    title: Too many tags chosen
    titleKey: app.showback.costs.tag-limit.title
    description: At most {{ include "showback.costs.maxTags" . }} tags can be grouped or filtered at once. Remove some and apply again.
    descriptionKey: app.showback.costs.tag-limit.description
    descriptionParams:
      max: {{ include "showback.costs.maxTags" . }}
  resourcesRefs:
    items: []
---
apiVersion: widgets.templates.krateo.io/v1beta1
kind: Paragraph
metadata:
  name: sbc-tagnote
  namespace: {{ $ns }}
spec:
  keyExtras: {{ $kc }}
  widgetData:
    text: "Untagged means the row has no value for the tag chosen, not that it has no tag at all. With several tags, – stands for no value. Each tag in “Only this tag” must be a different tag; a row must have all of them."
    textKey: app.showback.costs.tag-note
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
        numberFormat: grouped
    dataSource: []
  widgetDataTemplate:
    - forPath: dataSource
      expression: >-
        ${ {{ $defs }} [ (.totals // [])[] | [ cell("currency"; .currency), num("cost"; .c) ] ] }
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
      - valueKey: cost
        title: Cost
        titleKey: app.showback.costs.col.cost
        numberFormat: grouped
      - valueKey: currency
        title: Currency
        titleKey: app.showback.costs.col.currency
      - valueKey: organization
        title: {{ include "portal.tenancyText" (list $ "Organization" "Platform") }}
        titleKey: {{ include "portal.tenancyKey" (list $ "app.showback.costs.org") }}
      - valueKey: tenant
        title: {{ include "portal.tenancyText" (list $ "Tenant" "Organization") }}
        titleKey: {{ include "portal.tenancyKey" (list $ "app.showback.common.tenant") }}
      - valueKey: service
        title: Service
        titleKey: app.showback.costs.service
      - valueKey: metric
        title: Metric
        titleKey: app.showback.costs.col.metric
      - valueKey: tag
        title: Tag
        titleKey: app.showback.costs.col.tag
      - valueKey: quantity
        title: Quantity
        titleKey: app.showback.costs.col.quantity
        numberFormat: grouped
      - valueKey: unit
        title: Unit
        titleKey: app.showback.common.unit
    dataSource: []
  widgetDataTemplate:
    - forPath: dataSource
      expression: >-
        ${ {{ $defs }} {{ include "showback.usageCells" . | replace "\n" " " }} (.grouped // false) as $grouped | ((.window.granularity // "") == "monthly") as $pm | [ (.rows // [])[] | [ cell("period"; .period), num("cost"; .c), cell("currency"; .currency), cell("organization"; .organization), cell("tenant"; .tenant), cell("service"; .service), cell("metric"; .metric), (if $grouped then tcell(.) else empty end), (if .us == "ok" then num("quantity"; .u) else uwhy("quantity"; $pm) end), uname("unit") ] ] }
    - forPath: columns
      expression: >-
        ${ if (.grouped // false) then {{ $colsAll | toJson }} else {{ $colsPlain | toJson }} end }
  resourcesRefs:
    items: []
---
{{ include "showback.costs.coverageWidgets" (dict "ns" $ns "ke" $kc "api" "showback-costs-platform" "prefix" "sbc") }}
{{- end }}
