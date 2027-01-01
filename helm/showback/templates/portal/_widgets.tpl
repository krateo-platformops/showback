{{/*
The Cost showback page set, rendered twice from the same templates:
  - mode "platform": the platform admin page, in the showback namespace, reading the RESTAction showback-platform;
  - mode "tenant":   the tenant page, in a tenant namespace, reading the generated RESTAction showback-tenant.
Every field below is one the widget CRDs declare at the floor in Chart.yaml (krateo.io/requires-frontend-crd);
hack/test-portal.py checks that against the published frontend-crds.

Call: include "showback.portal.set" (dict "ns" <namespace> "mode" "platform|tenant" "root" $)
*/}}

{{- define "showback.portal.keyExtras" -}}
{{- if eq . "platform" }}[projects, month, tenant]{{ else }}[projects, month]{{ end -}}
{{- end }}

{{/* jq prelude shared by the widgetDataTemplate expressions. `.` is the RESTAction output. */}}
{{- define "showback.portal.defs" -}}
def mname: ["January","February","March","April","May","June","July","August","September","October","November","December"];
def mm($m): if ($m | type) == "string" and ($m | test("^[0-9]{4}-(0[1-9]|1[0-2])$")) then $m else (now | strftime("%Y-%m")) end;
def mlabel($m): if $m == "*" then "all months" else mm($m) as $x | mname[($x[5:7] | tonumber) - 1] + " " + $x[0:4] end;
def mms($m): ((mm($m) + "-01T00:00:00Z" | fromdateiso8601) + 14 * 86400 + 43200) * 1000;
def rows: (.items // []);
def isai: (.blueprint == "_gateway" and .metric == "llm_cost_usd");
def unbilled: ((.cost // 0) == 0 and ((.currency // "") == ""));
def cell(k; v): { valueKey: k, kind: "jsonSchemaType", type: "string", stringValue: (v | tostring) };
def money: ((. * 10000 | round) / 10000);
def fix2: (. * 100 | round) as $c | (($c / 100 | floor) | tostring) + "." + (($c % 100) | tostring | if length < 2 then "0" + . else . end);
def mshort: ["Jan","Feb","Mar","Apr","May","Jun","Jul","Aug","Sep","Oct","Nov","Dec"];
def plabel: mshort[(.[5:7] | tonumber) - 1] + " " + .[0:4];
{{- end }}

{{/* The state of the page body, from the item count (and, for the platform page, the price list). */}}
{{- define "showback.portal.state" -}}
{{- if eq . "platform" -}}
def st: if (rows | length) > 0 then "data" elif (.error // "") != "" then "empty" elif (.prices // 0) == 0 then "noprice" else "empty" end;
{{- else -}}
def st: if (rows | length) > 0 then "data" else "empty" end;
{{- end -}}
{{- end }}

{{/* The widgets shown in each state, in order: [ {id, resource, name} ]. The chart is drawn only when there are priced USD rows. */}}
{{- define "showback.portal.plan" -}}
[ { id: "header", resource: "pageheaders", name: "showback-header" }, { id: "filters", resource: "flexes", name: "showback-filters" } ]
+ (if st == "data" then [ { id: "month-heading", resource: "paragraphs", name: "showback-heading-month" }, { id: "tiles", resource: "rows", name: "showback-tiles" } ]
     + (if ([ rows[] | select(.currency == "USD" and (unbilled | not)) ] | length) > 0 then [ { id: "chart-heading", resource: "paragraphs", name: "showback-heading-chart" }, { id: "chart", resource: "barcharts", name: "showback-cost-chart" } ] else [] end)
     + [ { id: "usage-heading", resource: "paragraphs", name: "showback-heading-usage" }, { id: "usage", resource: "tables", name: "showback-usage" } ]
   {{- if eq . "platform" }}
   elif st == "noprice" then [ { id: "no-price", resource: "alerts", name: "showback-no-price" }, { id: "no-priced-rows", resource: "results", name: "showback-no-priced-rows" } ]
   {{- end }}
   else [ { id: "empty", resource: "results", name: "showback-empty" } ] end)
{{- end }}

{{- define "showback.portal.set" -}}
{{- $ns := .ns -}}
{{- $mode := .mode -}}
{{- $root := .root -}}
{{- $ra := ternary "showback-platform" "showback-tenant" (eq $mode "platform") -}}
{{- $ke := include "showback.portal.keyExtras" $mode -}}
{{- $nav := $root.Values.portal.nav -}}
{{- $defs := include "showback.portal.defs" . | replace "\n" " " -}}
{{- $state := include "showback.portal.state" $mode | replace "\n" " " -}}
{{- $plan := include "showback.portal.plan" $mode | replace "\n" " " -}}
apiVersion: widgets.templates.krateo.io/v1beta1
kind: Flex
metadata:
  name: page-showback
  namespace: {{ $ns }}
  annotations:
    krateo.io/nav-path: {{ $nav.path | quote }}
    krateo.io/nav-label: {{ $nav.label | quote }}
    krateo.io/nav-group: {{ $nav.group | quote }}
    krateo.io/nav-group-key: app.portal.nav-group.administration
    krateo.io/nav-label-key: app.showback.nav.cost-showback
    krateo.io/nav-icon: {{ $nav.icon | quote }}
    krateo.io/nav-order: {{ $nav.order | quote }}
    krateo.io/filter-keys: {{ trimAll "[]" $ke | replace " " "" | quote }}
    krateo.io/verbose: "true"
spec:
  keyExtras: {{ $ke }}
  apiRef:
    name: {{ $ra }}
    namespace: {{ $ns }}
  widgetData:
    allowedResources: [pageheaders, flexes, paragraphs, rows, barcharts, tables, alerts, results]
    vertical: true
    gap: middle
    items: []
  widgetDataTemplate:
    - forPath: items
      expression: >-
        ${ {{ $defs }} {{ $state }} {{ $plan }} | map({ resourceRefId: .id }) }
  resourcesRefs:
    items: []
  resourcesRefsTemplate:
    - iterator: >-
        ${ {{ $defs }} {{ $state }} {{ $plan }} }
      template:
        id: ${ .id }
        apiVersion: widgets.templates.krateo.io/v1beta1
        resource: ${ .resource }
        name: ${ .name }
        namespace: {{ $ns }}
        verb: GET
---
apiVersion: widgets.templates.krateo.io/v1beta1
kind: PageHeader
metadata:
  name: showback-header
  namespace: {{ $ns }}
spec:
  keyExtras: {{ $ke }}
  widgetData:
    title: {{ $nav.label | quote }}
    {{- if eq $nav.label "Cost showback" }}
    titleKey: app.showback.nav.cost-showback
    {{- end }}
    subtitle: {{ include "portal.tenancyText" (list $root "What each tenant and blueprint used and what it cost, by month." "What each organization and blueprint used and what it cost, by month.") }}
    subtitleKey: {{ include "portal.tenancyKey" (list $root "app.showback.usage.subtitle") }}
  resourcesRefs:
    items: []
---
apiVersion: widgets.templates.krateo.io/v1beta1
kind: Flex
metadata:
  name: showback-filters
  namespace: {{ $ns }}
spec:
  keyExtras: {{ $ke }}
  widgetData:
    allowedResources: [selects]
    gap: middle
    wrap: true
    items:
      - resourceRefId: month
      {{- if eq $mode "platform" }}
      - resourceRefId: tenant
      {{- end }}
  resourcesRefs:
    items:
      - {id: month, apiVersion: widgets.templates.krateo.io/v1beta1, resource: selects, verb: GET, name: showback-month, namespace: {{ $ns }}}
      {{- if eq $mode "platform" }}
      - {id: tenant, apiVersion: widgets.templates.krateo.io/v1beta1, resource: selects, verb: GET, name: showback-tenant-filter, namespace: {{ $ns }}}
      {{- end }}
---
apiVersion: widgets.templates.krateo.io/v1beta1
kind: Select
metadata:
  name: showback-month
  namespace: {{ $ns }}
spec:
  keyExtras: {{ $ke }}
  apiRef:
    name: {{ $ra }}
    namespace: {{ $ns }}
  widgetData:
    name: month
    prefix: Month
    prefixKey: app.showback.common.month
    placeholder: This month
    placeholderKey: app.showback.common.this-month
    queryParam: month
    size: middle
    options: []
  widgetDataTemplate:
    - forPath: options
      expression: >-
        ${ {{ $defs }} {{ if eq $mode "platform" }}[ (.months // [])[] | { label: mlabel(.), value: . } + (if . == "*" then {} else { labelKey: "app.shared.date.month-year", labelParams: { month: mms(.) } } end) ]{{ else }}(now | strftime("%Y-%m")) as $c | (($c[0:4] | tonumber) * 12 + ($c[5:7] | tonumber) - 1) as $t | [ range(0; 12) | ($t - .) as $k | (($k / 12 | floor | tostring) + "-" + (if ($k % 12) + 1 < 10 then "0" else "" end) + ((($k % 12) + 1) | tostring)) | { label: mlabel(.), value: . } + (if . == "*" then {} else { labelKey: "app.shared.date.month-year", labelParams: { month: mms(.) } } end) ]{{ end }} }
    - forPath: defaultValue
      expression: '${ .month }'
  resourcesRefs:
    items: []
{{- if eq $mode "platform" }}
---
apiVersion: widgets.templates.krateo.io/v1beta1
kind: Select
metadata:
  name: showback-tenant-filter
  namespace: {{ $ns }}
spec:
  keyExtras: {{ $ke }}
  apiRef:
    name: {{ $ra }}
    namespace: {{ $ns }}
  widgetData:
    name: tenant
    prefix: {{ include "portal.tenancyText" (list $root "Tenant" "Organization") }}
    prefixKey: {{ include "portal.tenancyKey" (list $root "app.showback.filter.tenant") }}
    queryParam: tenant
    placeholder: {{ include "portal.tenancyText" (list $root "All tenants" "All organizations") }}
    placeholderKey: {{ include "portal.tenancyKey" (list $root "app.showback.usage.all-tenants") }}
    allowClear: true
    size: middle
    options: []
  widgetDataTemplate:
    - forPath: options
      expression: '${ [ (.tenants // [])[] | { label: ., value: . } ] }'
  resourcesRefs:
    items: []
{{- end }}
---
apiVersion: widgets.templates.krateo.io/v1beta1
kind: Paragraph
metadata:
  name: showback-heading-month
  namespace: {{ $ns }}
spec:
  keyExtras: {{ $ke }}
  widgetData:
    text: This month
    textKey: app.showback.common.this-month
    level: 4
  resourcesRefs:
    items: []
---
apiVersion: widgets.templates.krateo.io/v1beta1
kind: Paragraph
metadata:
  name: showback-heading-chart
  namespace: {{ $ns }}
spec:
  keyExtras: {{ $ke }}
  widgetData:
    text: Cost by blueprint per day, USD
    textKey: app.showback.usage.heading-chart
    level: 4
  resourcesRefs:
    items: []
---
apiVersion: widgets.templates.krateo.io/v1beta1
kind: BarChart
metadata:
  name: showback-cost-chart
  namespace: {{ $ns }}
spec:
  keyExtras: {{ $ke }}
  apiRef:
    name: {{ $ra }}
    namespace: {{ $ns }}
  widgetData:
    xField: day
    yField: cost
    colorField: blueprint
    stack: true
    legend: true
    height: 240
    data: []
  widgetDataTemplate:
    - forPath: data
      expression: >-
        ${ {{ $defs }} [ rows[] | select(.currency == "USD" and (unbilled | not)) | { day: .day, blueprint: .blueprint, cost: (.cost | money) } ] }
  resourcesRefs:
    items: []
---
apiVersion: widgets.templates.krateo.io/v1beta1
kind: Paragraph
metadata:
  name: showback-heading-usage
  namespace: {{ $ns }}
spec:
  keyExtras: {{ $ke }}
  widgetData:
    text: Usage and cost
    textKey: app.showback.usage.heading-usage
    level: 4
  resourcesRefs:
    items: []
---
apiVersion: widgets.templates.krateo.io/v1beta1
kind: Row
metadata:
  name: showback-tiles
  namespace: {{ $ns }}
spec:
  keyExtras: {{ $ke }}
  widgetData:
    allowedResources: [cards]
    alignment: stretch
    items:
      - {resourceRefId: ai-cost, size: 12, xs: 24, md: 12}
      - {resourceRefId: not-billed, size: 12, xs: 24, md: 12}
  resourcesRefs:
    items:
      - {id: ai-cost, apiVersion: widgets.templates.krateo.io/v1beta1, resource: cards, verb: GET, name: showback-card-ai-cost, namespace: {{ $ns }}}
      - {id: not-billed, apiVersion: widgets.templates.krateo.io/v1beta1, resource: cards, verb: GET, name: showback-card-not-billed, namespace: {{ $ns }}}
---
apiVersion: widgets.templates.krateo.io/v1beta1
kind: Card
metadata:
  name: showback-card-ai-cost
  namespace: {{ $ns }}
spec:
  keyExtras: {{ $ke }}
  widgetData:
    variant: outlined
    allowedResources: [statistics]
    items:
      - resourceRefId: stat
  resourcesRefs:
    items:
      - {id: stat, apiVersion: widgets.templates.krateo.io/v1beta1, resource: statistics, verb: GET, name: showback-ai-cost, namespace: {{ $ns }}}
---
apiVersion: widgets.templates.krateo.io/v1beta1
kind: Card
metadata:
  name: showback-card-not-billed
  namespace: {{ $ns }}
spec:
  keyExtras: {{ $ke }}
  widgetData:
    variant: outlined
    allowedResources: [statistics]
    items:
      - resourceRefId: stat
  resourcesRefs:
    items:
      - {id: stat, apiVersion: widgets.templates.krateo.io/v1beta1, resource: statistics, verb: GET, name: showback-not-billed, namespace: {{ $ns }}}
---
{{- $scope := "rows" }}
apiVersion: widgets.templates.krateo.io/v1beta1
kind: Statistic
metadata:
  name: showback-ai-cost
  namespace: {{ $ns }}
spec:
  keyExtras: {{ $ke }}
  apiRef:
    name: {{ $ra }}
    namespace: {{ $ns }}
  widgetData:
    title: AI cost
    titleKey: app.showback.usage.ai-cost.title
    precision: 2
    suffix: USD
    value: 0
  widgetDataTemplate:
    - forPath: value
      expression: >-
        ${ {{ $defs }} ([ {{ $scope }}[] | select(isai and .currency == "USD") | .cost ] | add // 0) | fix2 }
  resourcesRefs:
    items: []
---
apiVersion: widgets.templates.krateo.io/v1beta1
kind: Statistic
metadata:
  name: showback-not-billed
  namespace: {{ $ns }}
spec:
  keyExtras: {{ $ke }}
  apiRef:
    name: {{ $ra }}
    namespace: {{ $ns }}
  widgetData:
    title: Measured, not billed
    titleKey: app.showback.common.not-billed
    suffix: metrics
    suffixKey: app.showback.usage.not-billed.metrics
    value: 0
  widgetDataTemplate:
    - forPath: value
      expression: >-
        ${ {{ $defs }} [ {{ $scope }}[] | select(unbilled) | .metric ] | unique | length }
    - forPath: suffix
      expression: >-
        ${ {{ $defs }} ([ {{ $scope }}[] | select(unbilled) | .metric ] | unique | length) as $n | if $n == 1 then "metric" else "metrics" end }
    - forPath: suffixKey
      expression: >-
        ${ {{ $defs }} ([ {{ $scope }}[] | select(unbilled) | .metric ] | unique | length) as $n | if $n == 1 then "app.showback.usage.not-billed.metric" else "app.showback.usage.not-billed.metrics" end }
  resourcesRefs:
    items: []
---
apiVersion: widgets.templates.krateo.io/v1beta1
kind: Table
metadata:
  name: showback-usage
  namespace: {{ $ns }}
spec:
  keyExtras: {{ $ke }}
  apiRef:
    name: {{ $ra }}
    namespace: {{ $ns }}
  widgetData:
    allowedResources: []
    size: middle
    pagination:
      defaultPageSize: 10
      hideOnSinglePage: true
    columns:
      {{- if eq $mode "platform" }}
      - valueKey: tenant
        title: {{ include "portal.tenancyText" (list $root "Tenant" "Organization") }}
        titleKey: {{ include "portal.tenancyKey" (list $root "app.showback.common.tenant") }}
      {{- end }}
      - valueKey: blueprint
        title: Blueprint
        titleKey: app.showback.common.blueprint
      - valueKey: metric
        title: Metric
        titleKey: app.showback.common.metric
      - valueKey: period
        title: Period
        titleKey: app.showback.common.period
      - valueKey: quantity
        title: Quantity
        titleKey: app.showback.common.quantity
        numberFormat: grouped
      - valueKey: unit
        title: Unit
        titleKey: app.showback.common.unit
      - valueKey: cost
        title: Cost
        titleKey: app.showback.common.cost
      - valueKey: currency
        title: Currency
        titleKey: app.showback.common.currency
    dataSource: []
  widgetDataTemplate:
    - forPath: dataSource
      expression: >-
        ${ {{ $defs }} {{ include "showback.usageCells" . | replace "\n" " " }} [ (.rows // [])[] | [
        {{- if eq $mode "platform" }}
             cell("tenant"; .tenant),
        {{- end }}
             cell("blueprint"; .blueprint),
             cell("metric"; .metric),
             cell("period"; (.period | plabel)),
             (if .us == "ok" then cell("quantity"; .u) else uwhy("quantity"; true) end),
             uname("unit"),
             (if unbilled then { valueKey: "cost", kind: "tag", stringValue: "Measured, not billed", stringValueKey: "app.showback.common.not-billed", color: "info" } else { valueKey: "cost", kind: "jsonSchemaType", type: "decimal", decimalValue: (.cost | fix2) } end),
             cell("currency"; (.currency // ""))
           ] ] }
  resourcesRefs:
    items: []
---
apiVersion: widgets.templates.krateo.io/v1beta1
kind: Result
metadata:
  name: showback-empty
  namespace: {{ $ns }}
spec:
  keyExtras: {{ $ke }}
  apiRef:
    name: {{ $ra }}
    namespace: {{ $ns }}
  widgetData:
    status: info
    title: No usage recorded yet
    titleKey: app.showback.usage.empty.title
    subTitle: Usage appears here within about five minutes of the first metered activity.
  widgetDataTemplate:
    # A failed read is not "no usage": its own heading, status and key.
    - forPath: title
      expression: '${ if (.error // "") != "" then "Usage can''t be read right now" else "No usage recorded yet" end }'
    - forPath: titleKey
      expression: '${ if (.error // "") != "" then "app.showback.usage.error.title" else "app.showback.usage.empty.title" end }'
    - forPath: status
      expression: '${ if (.error // "") != "" then "warning" else "info" end }'
    - forPath: subTitle
      expression: >-
        ${ {{ $defs }} if (.error // "") != "" then "The usage could not be read right now. Try again in a few minutes." else "Usage appears here within about five minutes of the first metered activity. Nothing has been recorded for " + mlabel(.month) + "." end }
    # the -month keys take the month as milliseconds (the 15th, 12:00 UTC) and format it in the message; the English text above is the fallback, so a frontend without them shows a readable month, never the number.
    - forPath: subTitleKey
      expression: '${ if (.error // "") != "" then "app.showback.usage.empty.error" else (if (.month // "" | test("^[0-9]{4}-[0-9]{2}$")) then "app.showback.usage.empty.subtitle-month" else "app.showback.usage.empty.subtitle" end) end }'
    - forPath: subTitleParams
      expression: '${ {{ $defs }} { month: (if (.month // "" | test("^[0-9]{4}-[0-9]{2}$")) then mms(.month) else mlabel(.month) end) } }'
  resourcesRefs:
    items: []
{{- if eq $mode "platform" }}
---
apiVersion: widgets.templates.krateo.io/v1beta1
kind: Alert
metadata:
  name: showback-no-price
  namespace: {{ $ns }}
spec:
  keyExtras: {{ $ke }}
  widgetData:
    type: info
    showIcon: true
    title: No price list is loaded yet
    titleKey: app.showback.usage.no-price.title
    description: Usage is being recorded, but cost is not calculated until a price list covers it. Cost columns stay empty until then. Ask a platform administrator to load a price list.
    descriptionKey: app.showback.usage.no-price.description
  resourcesRefs:
    items: []
---
apiVersion: widgets.templates.krateo.io/v1beta1
kind: Result
metadata:
  name: showback-no-priced-rows
  namespace: {{ $ns }}
spec:
  keyExtras: {{ $ke }}
  apiRef:
    name: {{ $ra }}
    namespace: {{ $ns }}
  widgetData:
    status: info
    title: No priced rows
    subTitle: Rows appear here once a price list covers the usage.
    subTitleKey: app.showback.usage.no-priced-rows.subtitle
  widgetDataTemplate:
    - forPath: title
      expression: '${ {{ $defs }} "No priced rows for " + mlabel(.month) }'
    # the -month keys take the month as milliseconds (the 15th, 12:00 UTC) and format it in the message; the English text above is the fallback, so a frontend without them shows a readable month, never the number.
    - forPath: titleKey
      expression: '${ if (.month // "" | test("^[0-9]{4}-[0-9]{2}$")) then "app.showback.usage.no-priced-rows.title-month" else "app.showback.usage.no-priced-rows.title" end }'
    - forPath: titleParams
      expression: '${ {{ $defs }} { month: (if (.month // "" | test("^[0-9]{4}-[0-9]{2}$")) then mms(.month) else mlabel(.month) end) } }'
  resourcesRefs:
    items: []
{{- end }}
{{- end }}
