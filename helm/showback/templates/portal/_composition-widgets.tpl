{{/*
The widgets of the tenant Costs page. One page root (page-costs) with two views on the same route: the month's compositions (the list),
and, when the query carries ?composition=<id>, that composition's items and resources. Every field is one the widget CRDs declare at the
floor in Chart.yaml; hack/portal/test-portal.py checks that against the published frontend-crds.
Call: include "showback.costs.widgets" (dict "ns" <namespace> "root" $)
*/}}
{{/* The jq definitions the widgets use (a trimmed set of showback.portal.defs: every widget carries its own copy, and the generated policy carries them all). */}}
{{- define "showback.costs.defs" -}}
def mname: ["January","February","March","April","May","June","July","August","September","October","November","December"];
def mm($m): if ($m | type) == "string" and ($m | test("^[0-9]{4}-(0[1-9]|1[0-2])$")) then $m else (now | strftime("%Y-%m")) end;
def mlabel($m): mm($m) as $x | mname[($x[5:7] | tonumber) - 1] + " " + $x[0:4];
def mms($m): ((mm($m) + "-01T00:00:00Z" | fromdateiso8601) + 14 * 86400 + 43200) * 1000;
def cell(k; v): { valueKey: k, kind: "jsonSchemaType", type: "string", stringValue: (v | tostring) };
def money: ((. * 10000 | round) / 10000);
def fix2: (. * 100 | round) as $c | (($c / 100 | floor) | tostring) + "." + (($c % 100) | tostring | if length < 2 then "0" + . else . end);
def dec(k; v): { valueKey: k, kind: "jsonSchemaType", type: "decimal", decimalValue: ((v // 0) | fix2) };
{{- end }}

{{/* What the page's coverage line reads, written into the answer of showback-tenant-costs and showback-costs-platform (GET /v1/coverage, a stage of its own).
   coverage: the seconds of the period the compute feed did not measure, and the day before which it is not known (RFC 3339, "" when known).
   coverageError: set when the read failed OR the answer says its own figures are inconsistent (an inconsistent answer is not "0 missing"); null otherwise. It never
   carries the error's text. coverage.useNotMeasuredSeconds: the measured seconds in which not every program had a use figure (billed by use): those
   programs are counted by what they reserve. $covwide (admin Costs tab, no tenant picked, more than 31 days) is a range the API refuses by design: no line and no failure notice. */}}
{{- define "showback.costs.coverageFields" -}}
coverage: { missingSeconds: ((.coverage.missingSeconds // 0) | if type == "number" then . else 0 end), useNotMeasuredSeconds: ((.coverage.useNotMeasuredSeconds // 0) | if type == "number" then . else 0 end), unknownBefore: ((.coverage.unknownBefore // "") | tostring) },
    coverageError: (if $covwide then null elif (.coverageError // null) != null or ((.coverage.inconsistent // false) == true) or ([ (.coverage.tenants // [])[] | select(.inconsistent // false) ] | length) > 0 then "failed" else null end)
{{- end }}

{{/* The items of the coverage lines, for a page plan, two at most: the failure line alone, or the line for the unmeasured minutes, the line for the minutes counted on what
   is reserved, and the quieter line for the unknown start (left out when the other two are both shown). */}}
{{- define "showback.costs.coveragePlanDef" -}}
def covitems: (if (.coverageError // null) != null then [ { id: "coverage-failed", resource: "paragraphs", name: "{{ . }}-coverage-failed" } ]
  else (if (.coverage.missingSeconds // 0) > 0 then [ { id: "coverage", resource: "paragraphs", name: "{{ . }}-coverage" } ] else [] end)
    + (if (.coverage.useNotMeasuredSeconds // 0) > 0 then [ { id: "coverage-use", resource: "paragraphs", name: "{{ . }}-coverage-use" } ] else [] end)
    + (if ((.coverage.unknownBefore // "") != "") and (((.coverage.missingSeconds // 0) > 0 and (.coverage.useNotMeasuredSeconds // 0) > 0) | not) then [ { id: "coverage-unknown", resource: "paragraphs", name: "{{ . }}-coverage-unknown" } ] else [] end) end);
{{- end }}

{{/* The four lines, for the tenant Costs page (prefix costs) and the admin Costs tab (prefix sbc). Call with ns, ke (key extras), api (RESTAction), prefix. */}}
{{- define "showback.costs.coverageWidgets" -}}
apiVersion: widgets.templates.krateo.io/v1beta1
kind: Paragraph
metadata:
  name: {{ .prefix }}-coverage
  namespace: {{ .ns }}
spec:
  keyExtras: {{ .ke }}
  apiRef:
    name: {{ .api }}
    namespace: {{ .ns }}
  widgetData:
    text: Compute usage wasn’t measured for part of this period, so the costs shown can be too low.
    textKey: app.showback.costs.not-measured
    type: warning
  widgetDataTemplate:
    # n minutes up to two hours, then hours and minutes; the English text is the fallback of every key
    - forPath: text
      expression: >-
        ${ (((.coverage.missingSeconds // 0) / 60) | round) as $n | if $n > 120 then "Compute usage wasn’t measured for " + (($n / 60 | floor) | tostring) + " h " + (($n % 60) | tostring) + " min of this period, so the costs shown can be too low." else "Compute usage wasn’t measured for " + ($n | tostring) + (if $n == 1 then " minute" else " minutes" end) + " of this period, so the costs shown can be too low." end }
    - forPath: textKey
      expression: '${ (((.coverage.missingSeconds // 0) / 60) | round) as $n | if $n > 120 then "app.showback.costs.not-measured-long" else "app.showback.costs.not-measured" end }'
    - forPath: textParams
      expression: '${ (((.coverage.missingSeconds // 0) / 60) | round) as $n | if $n > 120 then { h: ($n / 60 | floor), m: ($n % 60) } else { n: $n } end }'
  resourcesRefs:
    items: []
---
apiVersion: widgets.templates.krateo.io/v1beta1
kind: Paragraph
metadata:
  name: {{ .prefix }}-coverage-unknown
  namespace: {{ .ns }}
spec:
  keyExtras: {{ .ke }}
  apiRef:
    name: {{ .api }}
    namespace: {{ .ns }}
  widgetData:
    text: Before the start of this period it isn’t known whether compute usage was measured.
    textKey: app.showback.costs.not-measured-unknown
    type: secondary
  widgetDataTemplate:
    - forPath: text
      expression: '${ "Before " + ((.coverage.unknownBefore // "") | .[0:10]) + " it isn’t known whether compute usage was measured." }'
    - forPath: textKey
      expression: '${ "app.showback.costs.not-measured-unknown" }'
    - forPath: textParams
      expression: '${ { date: (((.coverage.unknownBefore // "") | .[0:10] + "T00:00:00Z" | fromdateiso8601) * 1000) } }'
  resourcesRefs:
    items: []
---
apiVersion: widgets.templates.krateo.io/v1beta1
kind: Paragraph
metadata:
  name: {{ .prefix }}-coverage-use
  namespace: {{ .ns }}
spec:
  keyExtras: {{ .ke }}
  apiRef:
    name: {{ .api }}
    namespace: {{ .ns }}
  widgetData:
    text: For part of this period the use of some programs wasn’t measured; they are counted by what they reserve.
    textKey: app.showback.costs.use-not-measured
    type: secondary
  widgetDataTemplate:
    - forPath: text
      expression: >-
        ${ (((.coverage.useNotMeasuredSeconds // 0) / 60) | round) as $n | (if $n > 120 then (($n / 60 | floor) | tostring) + " h " + (($n % 60) | tostring) + " min" else ($n | tostring) + (if $n == 1 then " minute" else " minutes" end) end) as $d | "For " + $d + " of this period the use of some programs wasn’t measured; they are counted by what they reserve." }
    - forPath: textKey
      expression: '${ (((.coverage.useNotMeasuredSeconds // 0) / 60) | round) as $n | if $n > 120 then "app.showback.costs.use-not-measured-long" else "app.showback.costs.use-not-measured" end }'
    - forPath: textParams
      expression: '${ (((.coverage.useNotMeasuredSeconds // 0) / 60) | round) as $n | if $n > 120 then { h: ($n / 60 | floor), m: ($n % 60) } else { n: $n } end }'
  resourcesRefs:
    items: []
---
apiVersion: widgets.templates.krateo.io/v1beta1
kind: Paragraph
metadata:
  name: {{ .prefix }}-coverage-failed
  namespace: {{ .ns }}
spec:
  keyExtras: {{ .ke }}
  widgetData:
    text: It couldn’t be worked out right now whether compute usage was measured for this period.
    textKey: app.showback.costs.not-measured-failed
    type: warning
  resourcesRefs:
    items: []
{{- end }}

{{/*
The tag section of the tenant Costs page: the same two choices as the admin Costs tab ("Group by tag", "Only this tag") over the tenant's own tags of
the month, and, once a tag is chosen, the total per currency, one row per tag value ("Untagged" a row of its own) and the rows behind them. The page
root shows the section only when the month has tags (or they could not be read), so a tenant without tags sees the page without it.
Texts: the keys of the admin tab. Call with ns and ke (the key extras).
*/}}
{{- define "showback.costs.tagWidgets" -}}
{{- $ns := .ns -}}
{{- $ke := .ke -}}
{{- $defs := printf "%s\n%s\n%s" (include "showback.costs.exportDefs" .) "def cell(k; v): { valueKey: k, kind: \"jsonSchemaType\", type: \"string\", stringValue: (v | tostring) };\ndef num(k; n): { valueKey: k, kind: \"jsonSchemaType\", type: \"decimal\", decimalValue: (n | f4) };" (include "showback.costs.tagCellDef" .) | replace "\n" " " -}}
{{- $tag := dict "valueKey" "tag" "title" "Tag" "titleKey" "app.showback.costs.col.tag" -}}
{{- $cost := dict "valueKey" "cost" "title" "Cost" "titleKey" "app.showback.costs.col.cost" "numberFormat" "grouped" -}}
{{- $currency := dict "valueKey" "currency" "title" "Currency" "titleKey" "app.showback.costs.col.currency" -}}
{{- $rest := list
  (dict "valueKey" "service" "title" "Service" "titleKey" "app.showback.costs.service")
  (dict "valueKey" "metric" "title" "Metric" "titleKey" "app.showback.costs.col.metric")
  (dict "valueKey" "quantity" "title" "Quantity" "titleKey" "app.showback.costs.col.quantity" "numberFormat" "grouped")
  (dict "valueKey" "unit" "title" "Unit" "titleKey" "app.showback.common.unit") -}}
{{- $plain := concat (list $cost $currency) $rest -}}
apiVersion: widgets.templates.krateo.io/v1beta1
kind: Flex
metadata:
  name: costs-tags-section
  namespace: {{ $ns }}
spec:
  keyExtras: {{ $ke }}
  apiRef:
    name: showback-tenant-costs
    namespace: {{ $ns }}
  widgetData:
    allowedResources: [flexes, tables, paragraphs, alerts]
    vertical: true
    gap: middle
    items: []
  widgetDataTemplate:
    # a failed read: the notice instead of a table that would say "no rows" for data that was not read; too many rows: no table
    - forPath: items
      expression: >-
        ${ (if .tagsError == "choices" then [ "errors" ] else [ "filters" ] + (if .tagsError != null then [ "errors" ] elif .tagLimit then [ "limit" ] elif .tagTooMany then [ "narrow" ]
           elif .tagSelected then [ "totals" ] + (if .tagGrouped then [ "values" ] else [] end) + [ "rows" ] + (if .tagGrouped then [ "note" ] else [] end) else [] end) end) | map({ resourceRefId: . }) }
  resourcesRefs:
    items:
      {{- range $r := list (list "filters" "flexes" "filters") (list "errors" "alerts" "error") (list "limit" "alerts" "limit") (list "narrow" "alerts" "narrow") (list "totals" "tables" "totals") (list "values" "tables" "values") (list "rows" "tables" "rows") (list "note" "paragraphs" "note") }}
      - {id: {{ index $r 0 }}, apiVersion: widgets.templates.krateo.io/v1beta1, resource: {{ index $r 1 }}, verb: GET, name: costs-tags-{{ index $r 2 }}, namespace: {{ $ns }}}
      {{- end }}
---
apiVersion: widgets.templates.krateo.io/v1beta1
kind: Flex
metadata:
  name: costs-tags-filters
  namespace: {{ $ns }}
spec:
  keyExtras: {{ $ke }}
  widgetData:
    allowedResources: [selects]
    gap: middle
    wrap: true
    items:
      - resourceRefId: key
      - resourceRefId: only
  resourcesRefs:
    items:
      - {id: key, apiVersion: widgets.templates.krateo.io/v1beta1, resource: selects, verb: GET, name: costs-tags-key, namespace: {{ $ns }}}
      - {id: only, apiVersion: widgets.templates.krateo.io/v1beta1, resource: selects, verb: GET, name: costs-tags-only, namespace: {{ $ns }}}
{{- range $s := list (dict "n" "key" "param" "tagKey" "prefix" "Group by tag" "pk" "app.showback.costs.tag" "ph" "No grouping" "phk" "app.showback.costs.no-tag" "list" "tagKeys")
                      (dict "n" "only" "param" "tag" "prefix" "Only this tag" "pk" "app.showback.costs.only-tag" "ph" "All rows" "phk" "app.showback.costs.all-tags" "list" "tagPairs") }}
---
apiVersion: widgets.templates.krateo.io/v1beta1
kind: Select
metadata:
  name: costs-tags-{{ $s.n }}
  namespace: {{ $ns }}
spec:
  keyExtras: {{ $ke }}
  apiRef:
    name: showback-tenant-costs
    namespace: {{ $ns }}
  widgetData:
    name: {{ $s.param }}
    prefix: {{ $s.prefix }}
    prefixKey: {{ $s.pk }}
    placeholder: {{ $s.ph }}
    placeholderKey: {{ $s.phk }}
    queryParam: {{ $s.param }}
    mode: multiple
    allowClear: true
    size: middle
    options: []
  widgetDataTemplate:
    - forPath: options
      expression: '${ [ (.{{ $s.list }} // [])[] | { label: ., value: . } ] }'
  resourcesRefs:
    items: []
{{- end }}
{{- range $a := list (dict "n" "error" "type" "error" "title" "Some of this data can't be read right now" "tk" "app.showback.admin.error.title" "d" "What could not be read is not shown below as empty. Try again in a few minutes." "dk" "app.showback.admin.error.description")
                      (dict "n" "limit" "type" "warning" "title" "Too many tags chosen" "tk" "app.showback.costs.tag-limit.title" "d" (printf "At most %s tags can be grouped or filtered at once. Remove some and apply again." (include "showback.costs.maxTags" .)) "dk" "app.showback.costs.tag-limit.description" "max" true)
                      (dict "n" "narrow" "type" "warning" "title" "Too many rows to show or export" "tk" "app.showback.costs.narrow.title") }}
---
apiVersion: widgets.templates.krateo.io/v1beta1
kind: Alert
metadata:
  name: costs-tags-{{ $a.n }}
  namespace: {{ $ns }}
spec:
  keyExtras: {{ $ke }}
  widgetData:
    type: {{ $a.type }}
    showIcon: true
    title: {{ $a.title | quote }}
    titleKey: {{ $a.tk }}
    {{- if $a.d }}
    description: {{ $a.d | quote }}
    descriptionKey: {{ $a.dk }}
    {{- end }}
    {{- if $a.max }}
    descriptionParams:
      max: {{ include "showback.costs.maxTags" $ }}
    {{- end }}
  resourcesRefs:
    items: []
{{- end }}
---
apiVersion: widgets.templates.krateo.io/v1beta1
kind: Paragraph
metadata:
  name: costs-tags-note
  namespace: {{ $ns }}
spec:
  keyExtras: {{ $ke }}
  widgetData:
    text: "Untagged means the row has no value for the tag chosen, not that it has no tag at all. With several tags, – stands for no value. Each tag in “Only this tag” must be a different tag; a row must have all of them."
    textKey: app.showback.costs.tag-note
  resourcesRefs:
    items: []
{{- range $t := list
  (dict "n" "totals" "list" "tagTotals" "cols" (list $currency (dict "valueKey" "cost" "title" "Total of the rows below" "titleKey" "app.showback.costs.col.total" "numberFormat" "grouped")) "row" "cell(\"currency\"; .currency), num(\"cost\"; .c)")
  (dict "n" "values" "list" "tagValues" "cols" (list $tag $cost $currency) "row" "tcell(.), num(\"cost\"; .c), cell(\"currency\"; .currency)")
  (dict "n" "rows" "list" "tagRows" "cols" $plain "row" "(if $grouped then tcell(.) else empty end), num(\"cost\"; .c), cell(\"currency\"; .currency), cell(\"service\"; .service), cell(\"metric\"; .metric), (if .us == \"ok\" then num(\"quantity\"; .u) else uwhy(\"quantity\"; true) end), uname(\"unit\")" "grouped" (concat (list $tag) $plain)) }}
---
apiVersion: widgets.templates.krateo.io/v1beta1
kind: Table
metadata:
  name: costs-tags-{{ $t.n }}
  namespace: {{ $ns }}
spec:
  keyExtras: {{ $ke }}
  apiRef:
    name: showback-tenant-costs
    namespace: {{ $ns }}
  widgetData:
    allowedResources: []
    size: middle
    pagination:
      defaultPageSize: 20
      hideOnSinglePage: true
    columns:
      {{- toYaml $t.cols | nindent 6 }}
    dataSource: []
  widgetDataTemplate:
    - forPath: dataSource
      expression: >-
        ${ {{ $defs }} {{ if eq $t.n "rows" }}{{ include "showback.usageCells" . | replace "\n" " " }} {{ end }}(.tagGrouped // false) as $grouped | [ (.{{ $t.list }} // [])[] | [ {{ $t.row }} ] ] }
    {{- if $t.grouped }}
    - forPath: columns
      expression: >-
        ${ if (.tagGrouped // false) then {{ $t.grouped | toJson }} else {{ $t.cols | toJson }} end }
    {{- end }}
  resourcesRefs:
    items: []
{{- end }}
{{- end }}

{{- define "showback.costs.plan" -}}
{{ include "showback.costs.coveragePlanDef" "costs" }}
def util: [ { id: "util", resource: "flexes", name: "costs-util-section" } ];
def tagsec: if (.tagsError // null) != null or ((.tagKeys // []) | length) > 0 then [ { id: "tags", resource: "flexes", name: "costs-tags-section" } ] else [] end;
def plan: if (.composition // "") != "" then [ { id: "detail-header", resource: "pageheaders", name: "costs-detail-header" }, { id: "filters", resource: "flexes", name: "costs-filters" }, { id: "back", resource: "buttons", name: "costs-back" }, { id: "items-heading", resource: "paragraphs", name: "costs-heading-items" }, { id: "items", resource: "tables", name: "costs-items" }, { id: "resources-heading", resource: "paragraphs", name: "costs-heading-resources" }, { id: "resources", resource: "tables", name: "costs-resources" }, { id: "util-comps", resource: "flexes", name: "costs-util-comps-section" } ]
  else [ { id: "header", resource: "pageheaders", name: "costs-header" }, { id: "filters", resource: "flexes", name: "costs-filters" } ]
    + covitems
    + (if (.lines | length) > 0 then [ { id: "tiles", resource: "rows", name: "costs-tiles" }, { id: "heading", resource: "paragraphs", name: "costs-heading-compositions" }, { id: "compositions", resource: "tables", name: "costs-compositions" } ] + tagsec else [ { id: "empty", resource: "results", name: "costs-empty" } ] end)
    + util end;
{{- end }}

{{- define "showback.costs.widgets" -}}
{{- $ns := .ns -}}
{{- $root := .root -}}
{{- $nav := $root.Values.portal.composition.nav.tenant -}}
{{- $ke := "[month, composition]" -}}
{{- $keR := "[month, composition, range, from, to]" -}}
{{- $keU := "[range, from, to, composition]" -}}
{{- $keT := "[month, composition, tagKey, tag]" -}}
{{- $keP := "[month, composition, range, from, to, tagKey, tag]" -}}
{{- $defs := include "showback.costs.defs" . | replace "\n" " " -}}
{{- $plan := include "showback.costs.plan" . | replace "\n" " " -}}
apiVersion: widgets.templates.krateo.io/v1beta1
kind: Flex
metadata:
  name: page-costs
  namespace: {{ $ns }}
  annotations:
    krateo.io/nav-path: {{ $nav.path | quote }}
    krateo.io/nav-label: {{ $nav.label | quote }}
    krateo.io/nav-group: {{ $nav.group | quote }}
    krateo.io/nav-group-key: app.portal.nav-group.administration
    krateo.io/nav-label-key: app.showback.nav.costs
    krateo.io/nav-icon: {{ $nav.icon | quote }}
    krateo.io/nav-order: {{ $nav.order | quote }}
    krateo.io/filter-keys: "month,composition,range,from,to,tagKey,tag"
    krateo.io/verbose: "true"
spec:
  keyExtras: {{ $keP }}
  apiRef:
    name: showback-tenant-costs
    namespace: {{ $ns }}
  widgetData:
    allowedResources: [pageheaders, flexes, paragraphs, rows, tables, results, buttons]
    vertical: true
    gap: middle
    items: []
  widgetDataTemplate:
    - forPath: items
      expression: >-
        ${ {{ $plan }} plan | map({ resourceRefId: .id }) }
  resourcesRefs:
    items: []
  resourcesRefsTemplate:
    - iterator: >-
        ${ {{ $plan }} plan }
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
  name: costs-header
  namespace: {{ $ns }}
spec:
  keyExtras: {{ $ke }}
  widgetData:
    title: {{ $nav.label | quote }}
    {{- if eq $nav.label "Costs" }}
    titleKey: app.showback.nav.costs
    {{- end }}
    subtitle: What your compositions cost this month.
    subtitleKey: app.showback.tenant.subtitle
  resourcesRefs:
    items: []
---
apiVersion: widgets.templates.krateo.io/v1beta1
kind: PageHeader
metadata:
  name: costs-detail-header
  namespace: {{ $ns }}
spec:
  keyExtras: {{ $ke }}
  apiRef:
    name: showback-tenant-composition
    namespace: {{ $ns }}
  widgetData:
    title: Composition
    titleKey: app.showback.common.composition
    subtitle: ""
  widgetDataTemplate:
    - forPath: title
      expression: '${ {{ $defs }} .name + (if .state == "ended" then " (ended)" else "" end) }'
    - forPath: titleKey
      expression: '${ if .state == "ended" then "app.showback.tenant.detail.title-ended" else "app.showback.tenant.detail.title" end }'
    - forPath: titleParams
      expression: '${ { name: .name } }'
    - forPath: subtitle
      expression: '${ {{ $defs }} (if .blueprint != "" then "Blueprint " + .blueprint + ". " else "" end) + "Cost for " + mlabel(.month) + ": " + (.total | fix2) + " USD." }'
    # the -month keys take the month as milliseconds (the 15th, 12:00 UTC) and format it in the message; the English text above is the fallback, so a frontend without them shows a readable month, never the number.
    - forPath: subtitleKey
      expression: '${ if .blueprint != "" then "app.showback.tenant.detail.subtitle-blueprint-month" else "app.showback.tenant.detail.subtitle-month" end }'
    - forPath: subtitleParams
      expression: '${ {{ $defs }} { month: mms(.month), total: ((.total * 100 | round) / 100), blueprint: .blueprint } }'
  resourcesRefs:
    items: []
---
apiVersion: widgets.templates.krateo.io/v1beta1
kind: Flex
metadata:
  name: costs-filters
  namespace: {{ $ns }}
spec:
  keyExtras: {{ $keR }}
  widgetData:
    allowedResources: [selects, rangepickers]
    gap: middle
    wrap: true
    items:
      - resourceRefId: month
      - resourceRefId: range
      - resourceRefId: dates
  resourcesRefs:
    items:
      - {id: month, apiVersion: widgets.templates.krateo.io/v1beta1, resource: selects, verb: GET, name: costs-month, namespace: {{ $ns }}}
      - {id: range, apiVersion: widgets.templates.krateo.io/v1beta1, resource: selects, verb: GET, name: costs-range, namespace: {{ $ns }}}
      - {id: dates, apiVersion: widgets.templates.krateo.io/v1beta1, resource: rangepickers, verb: GET, name: costs-dates, namespace: {{ $ns }}}
---
apiVersion: widgets.templates.krateo.io/v1beta1
kind: Select
metadata:
  name: costs-month
  namespace: {{ $ns }}
spec:
  keyExtras: {{ $ke }}
  apiRef:
    name: showback-tenant-costs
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
        ${ {{ $defs }} (now | strftime("%Y-%m")) as $c | (($c[0:4] | tonumber) * 12 + ($c[5:7] | tonumber) - 1) as $t | [ range(0; 12) | ($t - .) as $k | (($k / 12 | floor | tostring) + "-" + (if ($k % 12) + 1 < 10 then "0" else "" end) + ((($k % 12) + 1) | tostring)) | { label: mlabel(.), value: . } + (if . == "*" then {} else { labelKey: "app.shared.date.month-year", labelParams: { month: mms(.) } } end) ] }
    - forPath: defaultValue
      expression: '${ .month }'
  resourcesRefs:
    items: []
---
apiVersion: widgets.templates.krateo.io/v1beta1
kind: Row
metadata:
  name: costs-tiles
  namespace: {{ $ns }}
spec:
  keyExtras: {{ $ke }}
  widgetData:
    allowedResources: [cards]
    alignment: stretch
    items:
      - {resourceRefId: total, size: 8, xs: 24, md: 8}
      - {resourceRefId: ai, size: 8, xs: 24, md: 8}
      - {resourceRefId: status, size: 8, xs: 24, md: 8}
  resourcesRefs:
    items:
      - {id: total, apiVersion: widgets.templates.krateo.io/v1beta1, resource: cards, verb: GET, name: costs-card-total, namespace: {{ $ns }}}
      - {id: ai, apiVersion: widgets.templates.krateo.io/v1beta1, resource: cards, verb: GET, name: costs-card-ai, namespace: {{ $ns }}}
      - {id: status, apiVersion: widgets.templates.krateo.io/v1beta1, resource: cards, verb: GET, name: costs-card-status, namespace: {{ $ns }}}
---
apiVersion: widgets.templates.krateo.io/v1beta1
kind: Card
metadata:
  name: costs-card-total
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
      - {id: stat, apiVersion: widgets.templates.krateo.io/v1beta1, resource: statistics, verb: GET, name: costs-total, namespace: {{ $ns }}}
---
apiVersion: widgets.templates.krateo.io/v1beta1
kind: Card
metadata:
  name: costs-card-ai
  namespace: {{ $ns }}
spec:
  keyExtras: {{ $ke }}
  apiRef:
    name: showback-tenant-costs
    namespace: {{ $ns }}
  widgetData:
    variant: outlined
    allowedResources: [statistics, progresses]
    items:
      - resourceRefId: stat
  widgetDataTemplate:
    - forPath: items
      expression: '${ [ { resourceRefId: "stat" } ] + (if .creditState == "active" or .creditState == "suspended" then [ { resourceRefId: "bar" } ] else [] end) }'
  resourcesRefs:
    items:
      - {id: stat, apiVersion: widgets.templates.krateo.io/v1beta1, resource: statistics, verb: GET, name: costs-ai, namespace: {{ $ns }}}
      - {id: bar, apiVersion: widgets.templates.krateo.io/v1beta1, resource: progresses, verb: GET, name: costs-ai-progress, namespace: {{ $ns }}}
---
apiVersion: widgets.templates.krateo.io/v1beta1
kind: Card
metadata:
  name: costs-card-status
  namespace: {{ $ns }}
spec:
  keyExtras: {{ $ke }}
  widgetData:
    variant: outlined
    title: Data status
    titleKey: app.showback.tenant.status.title
    allowedResources: [tags]
    items:
      - resourceRefId: chip
  resourcesRefs:
    items:
      - {id: chip, apiVersion: widgets.templates.krateo.io/v1beta1, resource: tags, verb: GET, name: costs-status, namespace: {{ $ns }}}
---
apiVersion: widgets.templates.krateo.io/v1beta1
kind: Statistic
metadata:
  name: costs-total
  namespace: {{ $ns }}
spec:
  keyExtras: {{ $ke }}
  apiRef:
    name: showback-tenant-costs
    namespace: {{ $ns }}
  widgetData:
    title: Month to date
    titleKey: app.showback.tenant.month-to-date
    precision: 2
    suffix: USD
    value: 0
  widgetDataTemplate:
    - forPath: title
      expression: '${ {{ $defs }} if .month == (now | strftime("%Y-%m")) then "Month to date" else "Total for " + mlabel(.month) end }'
    - forPath: titleKey
      expression: '${ if .month == (now | strftime("%Y-%m")) then "app.showback.tenant.month-to-date" else "app.showback.tenant.total-for-month" end }'
    # the -month keys take the month as milliseconds (the 15th, 12:00 UTC) and format it in the message; the English text above is the fallback, so a frontend without them shows a readable month, never the number.
    - forPath: titleParams
      expression: '${ {{ $defs }} { month: mms(.month) } }'
    - forPath: value
      expression: '${ {{ $defs }} (.total // 0) | fix2 }'
  resourcesRefs:
    items: []
---
apiVersion: widgets.templates.krateo.io/v1beta1
kind: Statistic
metadata:
  name: costs-ai
  namespace: {{ $ns }}
spec:
  keyExtras: {{ $ke }}
  apiRef:
    name: showback-tenant-costs
    namespace: {{ $ns }}
  widgetData:
    title: AI credit used
    titleKey: app.showback.tenant.ai.title
    precision: 2
    suffix: USD
    value: 0
  widgetDataTemplate:
    - forPath: value
      expression: '${ {{ $defs }} (if .creditState == "active" or .creditState == "suspended" then (.creditUsed // 0) else (.aiUsed // 0) end) | fix2 }'
    - forPath: suffix
      expression: >-
        ${ {{ $defs }} def why: if . == "trial_exhausted" then "trial credit used up" elif . == "monthly_limit" then "monthly limit reached" else . end;
        if .creditState == "active" then "USD of " + ((.allowanceUsd // 0) | fix2) + " USD"
        elif .creditState == "suspended" then "USD of " + ((.allowanceUsd // 0) | fix2) + " USD - suspended" + (if (.creditReason // "") != "" then " (" + (.creditReason | why) + ")" else "" end)
        elif .creditState == "error" then "USD - AI credit unavailable"
        else "USD - No AI credit limit" end }
    - forPath: suffixKey
      expression: >-
        ${ if .creditState == "active" then "app.showback.tenant.ai.of"
        elif .creditState == "suspended" then (if (.creditReason // "") == "" then "app.showback.tenant.ai.suspended" elif .creditReason == "trial_exhausted" then "app.showback.tenant.ai.suspended-trial" elif .creditReason == "monthly_limit" then "app.showback.tenant.ai.suspended-monthly" else "app.showback.tenant.ai.suspended-reason" end)
        elif .creditState == "error" then "app.showback.tenant.ai.unavailable"
        else "app.showback.tenant.ai.unlimited" end }
    - forPath: suffixParams
      expression: '${ { allowance: (.allowanceUsd // 0), reason: (.creditReason // "") } }'
  resourcesRefs:
    items: []
---
apiVersion: widgets.templates.krateo.io/v1beta1
kind: Progress
metadata:
  name: costs-ai-progress
  namespace: {{ $ns }}
spec:
  keyExtras: {{ $ke }}
  apiRef:
    name: showback-tenant-costs
    namespace: {{ $ns }}
  widgetData:
    type: line
    percent: 0
    showInfo: true
    status: normal
  widgetDataTemplate:
    - forPath: percent
      expression: '${ if (.allowanceUsd // 0) > 0 then ((.creditUsed // 0) * 100 / .allowanceUsd | floor | if . > 100 then 100 else . end) elif .creditState == "suspended" then 100 else 0 end }'
    - forPath: status
      expression: '${ if .creditState == "suspended" or ((.allowanceUsd // 0) > 0 and (.creditUsed // 0) >= .allowanceUsd) then "exception" else "normal" end }'
  resourcesRefs:
    items: []
---
apiVersion: widgets.templates.krateo.io/v1beta1
kind: Tag
metadata:
  name: costs-status
  namespace: {{ $ns }}
spec:
  keyExtras: {{ $ke }}
  apiRef:
    name: showback-tenant-costs
    namespace: {{ $ns }}
  widgetData:
    label: Checking
    labelKey: app.showback.tenant.data.checking
    color: gray
    variant: outlined
  widgetDataTemplate:
    - forPath: label
      expression: >-
        ${ if .status == "fresh" then "Up to date" elif .status == "stale" then "Out of date" + (if (.staleClass // "") != "" then " (" + .staleClass + ")" else "" end) else "No data reported yet" end }
    - forPath: labelKey
      expression: >-
        ${ if .status == "fresh" then "app.showback.tenant.data.fresh" elif .status == "stale" then (if (.staleClass // "") != "" then "app.showback.tenant.data.stale-class" else "app.showback.tenant.data.stale" end) else "app.showback.tenant.data.unknown" end }
    - forPath: labelParams
      expression: '${ { class: (.staleClass // "") } }'
    - forPath: color
      expression: '${ if .status == "fresh" then "success" elif .status == "stale" then "warning" else "gray" end }'
  resourcesRefs:
    items: []
---
apiVersion: widgets.templates.krateo.io/v1beta1
kind: Paragraph
metadata:
  name: costs-heading-compositions
  namespace: {{ $ns }}
spec:
  keyExtras: {{ $ke }}
  widgetData:
    text: Compositions
    textKey: app.showback.tenant.heading.compositions
    level: 4
  resourcesRefs:
    items: []
---
apiVersion: widgets.templates.krateo.io/v1beta1
kind: Table
metadata:
  name: costs-compositions
  namespace: {{ $ns }}
spec:
  keyExtras: {{ $ke }}
  apiRef:
    name: showback-tenant-costs
    namespace: {{ $ns }}
  widgetData:
    allowedResources: []
    size: middle
    rowNavigateTo: "{{ $nav.path }}?month={month}&composition={composition}"
    pagination:
      defaultPageSize: 10
      hideOnSinglePage: true
    columns:
      - valueKey: name
        title: Composition
        titleKey: app.showback.common.composition
      - valueKey: cost
        title: Cost (USD)
        titleKey: app.showback.tenant.col.cost-usd
      - valueKey: blueprint
        title: Blueprint
        titleKey: app.showback.common.blueprint
      - valueKey: state
        title: State
        titleKey: app.showback.common.state
    dataSource: []
  widgetDataTemplate:
    - forPath: dataSource
      expression: >-
        ${ {{ $defs }} .month as $m | [ (.lines // [])[] | [
             cell("composition"; .composition),
             cell("month"; $m),
             (if .kind == "charges" then cell("name"; .name) + { stringValueKey: "app.showback.tenant.line.charges" } elif .kind == "ai" then cell("name"; .name) + { stringValueKey: "app.showback.tenant.line.ai" } elif .kind == "other" then cell("name"; .name) + { stringValueKey: "app.showback.tenant.line.other" } else cell("name"; .name) end),
             (if .kind == "platform" then cell("blueprint"; (.blueprint + " (platform)")) + { stringValueKey: "app.showback.tenant.platform-blueprint", stringValueParams: { blueprint: .blueprint } } else cell("blueprint"; .blueprint) end),
             (if .state == "" then cell("state"; "") else { valueKey: "state", kind: "tag", stringValue: (if .state == "ended" then "Ended" else "Active" end), stringValueKey: (if .state == "ended" then "app.showback.common.ended" else "app.showback.common.active" end), color: (if .state == "ended" then "gray" else "success" end) } end),
             { valueKey: "cost", kind: "jsonSchemaType", type: "decimal", decimalValue: (.cost | fix2) }
           ] ] }
  resourcesRefs:
    items: []
---
apiVersion: widgets.templates.krateo.io/v1beta1
kind: Result
metadata:
  name: costs-empty
  namespace: {{ $ns }}
spec:
  keyExtras: {{ $ke }}
  apiRef:
    name: showback-tenant-costs
    namespace: {{ $ns }}
  widgetData:
    status: info
    title: No costs recorded yet
    titleKey: app.showback.tenant.empty.title
    subTitle: Costs appear here within about an hour of the first metered activity.
  widgetDataTemplate:
    # A failed read is not "no costs": its own heading, status and key.
    - forPath: title
      expression: '${ if (.error // "") != "" then "Costs can''t be read right now" else "No costs recorded yet" end }'
    - forPath: titleKey
      expression: '${ if (.error // "") != "" then "app.showback.tenant.error.title" else "app.showback.tenant.empty.title" end }'
    - forPath: status
      expression: '${ if (.error // "") != "" then "warning" else "info" end }'
    - forPath: subTitle
      expression: >-
        ${ {{ $defs }} if (.error // "") != "" then "The costs could not be read right now. Try again in a few minutes." else "Nothing has been recorded for " + mlabel(.month) + ". Costs appear here within about an hour of the first metered activity." end }
    # the -month keys take the month as milliseconds (the 15th, 12:00 UTC) and format it in the message; the English text above is the fallback, so a frontend without them shows a readable month, never the number.
    - forPath: subTitleKey
      expression: '${ if (.error // "") != "" then "app.showback.tenant.empty.error" else "app.showback.tenant.empty.subtitle-month" end }'
    - forPath: subTitleParams
      expression: '${ {{ $defs }} { month: mms(.month) } }'
  resourcesRefs:
    items: []
---
apiVersion: widgets.templates.krateo.io/v1beta1
kind: Button
metadata:
  name: costs-back
  namespace: {{ $ns }}
spec:
  keyExtras: {{ $ke }}
  widgetData:
    label: Back to costs
    labelKey: app.showback.tenant.back
    type: link
    icon: fa-arrow-left
    clickActionId: back
    actions:
      navigate:
        - id: back
          type: navigate
          path: {{ $nav.path | quote }}
  resourcesRefs:
    items: []
---
apiVersion: widgets.templates.krateo.io/v1beta1
kind: Paragraph
metadata:
  name: costs-heading-items
  namespace: {{ $ns }}
spec:
  keyExtras: {{ $ke }}
  widgetData:
    text: Items
    textKey: app.showback.tenant.heading.items
    level: 4
  resourcesRefs:
    items: []
---
apiVersion: widgets.templates.krateo.io/v1beta1
kind: Paragraph
metadata:
  name: costs-heading-resources
  namespace: {{ $ns }}
spec:
  keyExtras: {{ $ke }}
  widgetData:
    text: External resources
    textKey: app.showback.tenant.heading.resources
    level: 4
  resourcesRefs:
    items: []
---
apiVersion: widgets.templates.krateo.io/v1beta1
kind: Table
metadata:
  name: costs-items
  namespace: {{ $ns }}
spec:
  keyExtras: {{ $ke }}
  apiRef:
    name: showback-tenant-composition
    namespace: {{ $ns }}
  widgetData:
    allowedResources: []
    size: middle
    pagination:
      defaultPageSize: 10
      hideOnSinglePage: true
    columns:
      - valueKey: metric
        title: Metric
        titleKey: app.showback.common.metric
      - valueKey: cost
        title: Cost
        titleKey: app.showback.common.cost
      - valueKey: quantity
        title: Quantity
        titleKey: app.showback.common.quantity
      - valueKey: unit
        title: Unit
        titleKey: app.showback.common.unit
      - valueKey: unitPrice
        title: Average price
        titleKey: app.showback.usage.average-price
      - valueKey: class
        title: Class
        titleKey: app.showback.common.class
    dataSource: []
  widgetDataTemplate:
    - forPath: dataSource
      expression: >-
        ${ {{ $defs }} {{ include "showback.usageCells" . | replace "\n" " " }} ({ "core-hours": "app.showback.usage.price-per-core-hours", "GiB-hours": "app.showback.usage.price-per-gib-hours", "MiB-hours": "app.showback.usage.price-per-mib-hours", "instance-hours": "app.showback.usage.price-per-instance-hours", "floating-IP-hours": "app.showback.usage.price-per-floating-ip-hours", "composition-hours": "app.showback.usage.price-per-composition-hours", "compositions": "app.showback.usage.price-per-compositions" }) as $priceKeys | [ (.items // [])[] | [
             cell("metric"; .metric),
             cell("class"; (.class // "")),
             (if .us == "ok" then { valueKey: "quantity", kind: "jsonSchemaType", type: "decimal", decimalValue: (.u | money | tostring) } else uwhy("quantity"; true) end),
             uname("unit"),
             (if .status == "showback_only" then cell("unitPrice"; "")
              elif .status != "priced" then cell("unitPrice"; "") + { stringValue: "No price set", stringValueKey: "app.showback.tenant.not-priced", color: "gray" }
              elif .price == null then cell("unitPrice"; "") + { stringValue: "not available", stringValueKey: "app.showback.usage.price-not-available", color: "gray" }
              elif .uu == .currency then cell("unitPrice"; "")
              else (.uu | sub("s$"; "")) as $one | (.price | uprice) as $p | cell("unitPrice"; $p + " " + .currency + " per " + $one) + (if ($p | startswith("<")) then {} elif $priceKeys[.uu] then { stringValueKey: $priceKeys[.uu], stringValueParams: { price: $p, currency: .currency } } else { stringValueKey: "app.showback.usage.price-per", stringValueParams: { price: $p, currency: .currency, unit: $one } } end) end),
             (if .status == "priced" then { valueKey: "cost", kind: "jsonSchemaType", type: "decimal", decimalValue: (.cost | fix2) }
              elif .status == "showback_only" then { valueKey: "cost", kind: "tag", stringValue: "Measured, not billed", stringValueKey: "app.showback.common.not-billed", color: "info" }
              else { valueKey: "cost", kind: "tag", stringValue: "No price set", stringValueKey: "app.showback.tenant.not-priced", color: "warning" } end)
           ] ] }
  resourcesRefs:
    items: []
---
apiVersion: widgets.templates.krateo.io/v1beta1
kind: Table
metadata:
  name: costs-resources
  namespace: {{ $ns }}
spec:
  keyExtras: {{ $ke }}
  apiRef:
    name: showback-tenant-composition
    namespace: {{ $ns }}
  widgetData:
    allowedResources: []
    size: middle
    pagination:
      defaultPageSize: 10
      hideOnSinglePage: true
    columns:
      - valueKey: name
        title: Resource
        titleKey: app.showback.common.resource
      - valueKey: metric
        title: Metric
        titleKey: app.showback.common.metric
      - valueKey: class
        title: Class
        titleKey: app.showback.common.class
      - valueKey: quantity
        title: Quantity
        titleKey: app.showback.common.quantity
      - valueKey: state
        title: State
        titleKey: app.showback.common.state
      - valueKey: started
        title: Started
        titleKey: app.showback.tenant.col.started
      - valueKey: ended
        title: Ended
        titleKey: app.showback.common.ended
    dataSource: []
  widgetDataTemplate:
    - forPath: dataSource
      expression: >-
        ${ {{ $defs }} [ (.resources // [])[] | [
             cell("name"; .name),
             cell("metric"; .metric),
             cell("class"; .class),
             cell("quantity"; ((.quantity | money | tostring) + " " + .unit)),
             { valueKey: "state", kind: "tag", stringValue: (if .ended then "Ended" else "Current" end), stringValueKey: (if .ended then "app.showback.common.ended" else "app.showback.common.current" end), color: (if .ended then "gray" else "success" end) },
             cell("started"; (.startedAt[0:10])),
             (if .ended and .estimated then cell("ended"; ((.endedAt[0:10]) + " (estimated)")) + { stringValueKey: "app.showback.tenant.ended-estimated", stringValueParams: { date: (.endedAt[0:10]) } } else cell("ended"; (if .ended then (.endedAt[0:10]) else "" end)) end)
           ] ] }
  resourcesRefs:
    items: []
---
apiVersion: widgets.templates.krateo.io/v1beta1
kind: Select
metadata:
  name: costs-range
  namespace: {{ $ns }}
spec:
  keyExtras: {{ $keU }}
  widgetData:
    name: range
    prefix: Utilization range
    prefixKey: app.showback.tenant.range.prefix
    placeholder: Last day
    placeholderKey: app.showback.common.last-day
    queryParam: range
    size: middle
    # NO defaultValue: a page may hold at most one URL-bound Select with a preset (the month's), see the README. The RESTAction reads a missing range as one day.
    options:
      - {label: Last hour, labelKey: app.showback.common.last-hour, value: 1h}
      - {label: Last day, labelKey: app.showback.common.last-day, value: 1d}
      - {label: Last 7 days, labelKey: app.showback.common.last-7-days, value: 7d}
      - {label: Last 30 days, labelKey: app.showback.common.last-30-days, value: 30d}
      - {label: Own dates, labelKey: app.showback.common.own-dates, value: custom}
  resourcesRefs:
    items: []
---
# A custom window (whole days) for the range Select's option "Own dates": the picker names no query parameter, so it writes range=custom and from and to in whole seconds (the RESTAction converts them).
apiVersion: widgets.templates.krateo.io/v1beta1
kind: RangePicker
metadata:
  name: costs-dates
  namespace: {{ $ns }}
spec:
  keyExtras: {{ $keU }}
  widgetData:
    # no placeholder: the frontend's own words, in the person's language
    format: YYYY-MM-DD
    size: middle
    allowClear: true
  resourcesRefs:
    items: []
---
apiVersion: widgets.templates.krateo.io/v1beta1
kind: Paragraph
metadata:
  name: costs-heading-utilization
  namespace: {{ $ns }}
spec:
  keyExtras: {{ $keU }}
  widgetData:
    text: Utilization
    textKey: app.showback.common.utilization
    level: 4
  resourcesRefs:
    items: []
---
apiVersion: widgets.templates.krateo.io/v1beta1
kind: Paragraph
metadata:
  name: costs-own-dates-wait
  namespace: {{ $ns }}
spec:
  keyExtras: {{ $keU }}
  widgetData:
    text: Pick the dates; until then the last day is shown.
    textKey: app.showback.common.own-dates-wait
  resourcesRefs:
    items: []
---
apiVersion: widgets.templates.krateo.io/v1beta1
kind: Paragraph
metadata:
  name: costs-heading-utilization-compositions
  namespace: {{ $ns }}
spec:
  keyExtras: {{ $keU }}
  widgetData:
    text: Utilization by composition
    textKey: app.showback.tenant.heading.utilization-compositions
    level: 4
  resourcesRefs:
    items: []
---
{{ include "showback.costs.tagWidgets" (dict "ns" $ns "ke" $keT) }}
---
apiVersion: widgets.templates.krateo.io/v1beta1
kind: Flex
metadata:
  name: costs-util-section
  namespace: {{ $ns }}
spec:
  keyExtras: {{ $keU }}
  apiRef:
    name: showback-tenant-utilization
    namespace: {{ $ns }}
  widgetData:
    allowedResources: [paragraphs, tables, alerts]
    vertical: true
    gap: middle
    items: []
  widgetDataTemplate:
    # a failed read of the samples: the notice instead of the tables (a table that was not read must not say "no rows")
    - forPath: items
      expression: '${ if (.error // "") != "" then [ { resourceRefId: "errors" } ] else (if (.ownDatesWait // false) then [ { resourceRefId: "wait" } ] else [] end) + [ { resourceRefId: "heading" }, { resourceRefId: "table" }, { resourceRefId: "comps-heading" }, { resourceRefId: "comps" } ] end }'
  resourcesRefs:
    items:
      - {id: heading, apiVersion: widgets.templates.krateo.io/v1beta1, resource: paragraphs, verb: GET, name: costs-heading-utilization, namespace: {{ $ns }}}
      - {id: wait, apiVersion: widgets.templates.krateo.io/v1beta1, resource: paragraphs, verb: GET, name: costs-own-dates-wait, namespace: {{ $ns }}}
      - {id: table, apiVersion: widgets.templates.krateo.io/v1beta1, resource: tables, verb: GET, name: costs-utilization, namespace: {{ $ns }}}
      - {id: comps-heading, apiVersion: widgets.templates.krateo.io/v1beta1, resource: paragraphs, verb: GET, name: costs-heading-utilization-compositions, namespace: {{ $ns }}}
      - {id: comps, apiVersion: widgets.templates.krateo.io/v1beta1, resource: tables, verb: GET, name: costs-utilization-compositions, namespace: {{ $ns }}}
      - {id: errors, apiVersion: widgets.templates.krateo.io/v1beta1, resource: alerts, verb: GET, name: costs-error-notice, namespace: {{ $ns }}}
---
apiVersion: widgets.templates.krateo.io/v1beta1
kind: Flex
metadata:
  name: costs-util-comps-section
  namespace: {{ $ns }}
spec:
  keyExtras: {{ $keU }}
  apiRef:
    name: showback-tenant-utilization
    namespace: {{ $ns }}
  widgetData:
    allowedResources: [paragraphs, tables, alerts]
    vertical: true
    gap: middle
    items: []
  widgetDataTemplate:
    # a failed read of the samples: the notice instead of the tables (a table that was not read must not say "no rows")
    - forPath: items
      expression: '${ if (.error // "") != "" then [ { resourceRefId: "errors" } ] else (if (.ownDatesWait // false) then [ { resourceRefId: "wait" } ] else [] end) + [ { resourceRefId: "comps-heading" }, { resourceRefId: "comps" } ] end }'
  resourcesRefs:
    items:
      - {id: wait, apiVersion: widgets.templates.krateo.io/v1beta1, resource: paragraphs, verb: GET, name: costs-own-dates-wait, namespace: {{ $ns }}}
      - {id: comps-heading, apiVersion: widgets.templates.krateo.io/v1beta1, resource: paragraphs, verb: GET, name: costs-heading-utilization-compositions, namespace: {{ $ns }}}
      - {id: comps, apiVersion: widgets.templates.krateo.io/v1beta1, resource: tables, verb: GET, name: costs-utilization-compositions, namespace: {{ $ns }}}
      - {id: errors, apiVersion: widgets.templates.krateo.io/v1beta1, resource: alerts, verb: GET, name: costs-error-notice, namespace: {{ $ns }}}
---
apiVersion: widgets.templates.krateo.io/v1beta1
kind: Alert
metadata:
  name: costs-error-notice
  namespace: {{ $ns }}
spec:
  keyExtras: {{ $keU }}
  widgetData:
    type: error
    showIcon: true
    title: Utilization can't be read right now
    titleKey: app.showback.tenant.util-error.title
    description: What could not be read is not shown as empty. Try again in a few minutes.
    descriptionKey: app.showback.tenant.util-error.description
  resourcesRefs:
    items: []
---
apiVersion: widgets.templates.krateo.io/v1beta1
kind: Table
metadata:
  name: costs-utilization
  namespace: {{ $ns }}
spec:
  keyExtras: {{ $keU }}
  apiRef:
    name: showback-tenant-utilization
    namespace: {{ $ns }}
  widgetData:
    allowedResources: []
    size: middle
    pagination:
      defaultPageSize: 10
      hideOnSinglePage: true
    columns:
      - valueKey: metric
        title: Metric
        titleKey: app.showback.common.metric
      - valueKey: unit
        title: Unit
        titleKey: app.showback.common.unit
      - valueKey: avg
        title: Average
        titleKey: app.showback.common.average
      - valueKey: peak
        title: Peak
        titleKey: app.showback.common.peak
      - valueKey: latest
        title: Latest
        titleKey: app.showback.common.latest
      - valueKey: windows
        title: Windows
        titleKey: app.showback.common.windows
    dataSource: []
  widgetDataTemplate:
    - forPath: dataSource
      expression: >-
        ${ {{ $defs }} [ (.metrics // [])[] | [
             cell("metric"; .metric),
             cell("unit"; .unit),
             dec("avg"; .avg),
             dec("peak"; .peak),
             dec("latest"; .latest),
             cell("windows"; .windows)
           ] ] }
  resourcesRefs:
    items: []
---
apiVersion: widgets.templates.krateo.io/v1beta1
kind: Table
metadata:
  name: costs-utilization-compositions
  namespace: {{ $ns }}
spec:
  keyExtras: {{ $keU }}
  apiRef:
    name: showback-tenant-utilization
    namespace: {{ $ns }}
  widgetData:
    allowedResources: []
    size: middle
    pagination:
      defaultPageSize: 10
      hideOnSinglePage: true
    columns:
      - valueKey: name
        title: Composition
        titleKey: app.showback.common.composition
      - valueKey: metric
        title: Metric
        titleKey: app.showback.common.metric
      - valueKey: unit
        title: Unit
        titleKey: app.showback.common.unit
      - valueKey: avg
        title: Average
        titleKey: app.showback.common.average
      - valueKey: peak
        title: Peak
        titleKey: app.showback.common.peak
      - valueKey: latest
        title: Latest
        titleKey: app.showback.common.latest
      - valueKey: windows
        title: Windows
        titleKey: app.showback.common.windows
    dataSource: []
  widgetDataTemplate:
    - forPath: dataSource
      expression: >-
        ${ {{ $defs }} [ (.compositions // [])[] | [
             cell("name"; .name),
             cell("metric"; .metric),
             cell("unit"; .unit),
             dec("avg"; .avg),
             dec("peak"; .peak),
             dec("latest"; .latest),
             cell("windows"; .windows)
           ] ] }
  resourcesRefs:
    items: []
---
{{ include "showback.costs.coverageWidgets" (dict "ns" $ns "ke" $keR "api" "showback-tenant-costs" "prefix" "costs") }}
{{- end }}
