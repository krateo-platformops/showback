{{/*
The tenant "Costs" page for ONE tenant namespace, in two parts, each carried by its own GeneratingPolicy (so no policy expression grows past
what the page policy of the Cost showback page already is):
  - showback.costs.tenantRESTActions: the three RESTActions that read showback for that tenant only (their paths are the ones the guard
    policy admits, see _composition-paths.tpl); the AI credit is read at /call from GET /v1/credit, the credit state ConfigMap's one tenant entry;
  - showback.costs.tenantPage: the widgets, and the namespaced Role and RoleBinding that let the tenant's user read exactly those and the two
    RESTActions (never a ClusterRole).
Placeholders: __NS__ (the namespace) and __USER__ (the tenant: the namespace label's value).
Call: include "showback.costs.tenantRESTActions" | "showback.costs.tenantPage" (dict "ns" <namespace> "user" <user> "root" $)
*/}}

{{/* jq shared by both RESTActions' filters. */}}
{{- define "showback.costs.filterDefs" -}}
def sumcost: ([ .[] | select((.currency // "") == "USD") | (.cost // 0) ] | add // 0);
def r4: ((. * 10000 | round) / 10000);
def pick($m): ($m | tostring | if test("^[0-9]{4}-(0[1-9]|1[0-2])$") then . else (now | strftime("%Y-%m")) end);
{{- end }}

{{/*
Output of the list view: month, composition (the page's selected one, "" = the list), the AI credit (creditState: active | suspended | unmetered | error, with
creditPlan, creditReason, allowanceUsd and creditUsed of the credit window, null unless the tenant is metered), total (USD), aiUsed (USD of the gateway
LLM cost metric of the month), status (fresh|stale|unknown) with the class of the first stale feed, and lines: one per composition (current and, when it
cost something, ended), then the tenant-wide Charges, the AI usage and what is attributed to no composition, so the lines add up to the total.
For the tag section: tagKeys and tagPairs (the choices of the month), tagsError, and, while tags are selected, tagRows (per tag, service, metric and
currency), tagValues (per tag and currency) and tagTotals (per currency), all summed from the same whole ten-thousandths, so they add up to each other.
*/}}
{{- define "showback.costs.filterCosts" -}}
{{ include "showback.costs.filterDefs" . }}
{{ include "showback.costs.exportDefs" . }}
{{ include "showback.costs.tagDefs" . }}
{{ include "showback.usageSum" . }}
{{ include "showback.costs.tenantTagPrelude" . }} pick(.month // "") as $m | ((.composition // "") | tostring) as $c
| (($tk | length) + ($tf | length) > 0) as $tsel
| ([ (if $tsel then (.byTag.items // [])[] else empty end) | { service: (.blueprint // ""), metric: (.metric // ""), currency: (.currency // ""), tag: tl($tk | length), tagun: tun($tk | length), usage: .usage, usageUnit: .usageUnit, usageState: .usageState, c: ((.cost // 0) | c4) } ]
   | group_by([.tagun, .tag, .service, .metric, .currency]) | map(usum as $us | (map(.c) | add) as $c | .[0] | { service, metric, currency, tag, tagun, u: (if $us.us == "ok" then ($us.u | c4) else null end), uu: $us.uu, us: $us.us, c: $c }) | sort_by([.tagun, .tag, (0 - .c), .service, .metric])) as $trows
| (($trows | length) > 2000) as $tmany
| (if $tmany then [] else $trows end) as $tshown
| [ (.showback.items // [])[] ] as $rows | [ (.byComposition.items // [])[] ] as $tagged | [ (.compositions.items // [])[] ] as $ledger
| ($ledger | map({ key: .resource_id, value: . }) | from_entries) as $byid
| {{ .root.Values.portal.composition.platformBlueprints | default list | toJson }} as $platform
| ($rows | sumcost) as $total
| [ $rows[] | select(.blueprint == "_gateway" and .metric == "llm_cost_usd") ] as $ai
| ($ai | map(.quantity // 0) | add // 0) as $aiUsed
| ($ai | sumcost) as $aiCost
| (.credit // {}) as $cr
| (if (.creditError // null) != null then "error" else ((($cr.state // "unmetered") | tostring) | if . == "active" or . == "suspended" then . else "unmetered" end) end) as $cs
| (if $cs == "active" or $cs == "suspended" then $cr else {} end) as $metered
| ([ $rows[] | select(.metric == "charge") ] | sumcost) as $chargesAll
| ([ $tagged[] | select(.metric == "charge") ] | sumcost) as $chargesTagged
| ($tagged | group_by(.tagValue) | map(. as $g | $g[0].tagValue as $id | ($byid[$id] // {}) as $l | ($l.blueprint // $g[0].blueprint) as $b | { composition: $id, name: (($l.attributes // {}).name // $id), blueprint: $b, kind: (if ($platform | map(. == $b) | any) then "platform" else "composition" end), state: (if ($l.ended_at // null) != null then "ended" else "active" end), cost: ($g | sumcost) })) as $costed
| ($costed | map(.composition)) as $costedIds
| ([ $ledger[] | select(.ended_at == null) | select(.resource_id as $id | $costedIds | map(. == $id) | any | not) | .blueprint as $b | { composition: .resource_id, name: ((.attributes // {}).name // .resource_id), blueprint: $b, kind: (if ($platform | map(. == $b) | any) then "platform" else "composition" end), state: "active", cost: 0 } ]) as $idle
| (($costed + $idle) | sort_by([ (0 - .cost), .name ])) as $comps
| ($chargesAll - $chargesTagged) as $wide
| ($total - ($comps | map(.cost) | add // 0) - $wide - $aiCost) as $rest
| [ (.feeds.items // [])[] ] as $feeds
| false as $covwide
| [ $feeds[] | select(.stale) ] as $stale
| { month: $m, composition: $c, creditState: $cs, creditPlan: ($metered.plan // ""), creditReason: ($metered.reason // ""), allowanceUsd: ($metered.allowanceUsd // null), creditUsed: ($metered.spentUsd // null), total: ($total | r4), aiUsed: ($aiUsed | r4),
    status: (if ($feeds | length) == 0 then "unknown" elif ($stale | length) > 0 then "stale" else "fresh" end),
    staleClass: ($stale[0].class // ""), staleFeeds: ($stale | map(.feed) | unique),
    lines: (($comps | map(. + { cost: (.cost | r4) }))
      + (if ($wide | fabs) > 0.00005 then [{ composition: "", name: "Charges", blueprint: "", kind: "charges", state: "", cost: ($wide | r4) }] else [] end)
      + (if ($aiCost | fabs) > 0.00005 then [{ composition: "", name: "AI usage", blueprint: "", kind: "ai", state: "", cost: ($aiCost | r4) }] else [] end)
      + (if ($rest | fabs) > 0.00005 then [{ composition: "", name: "Not attributed to a composition", blueprint: "", kind: "other", state: "", cost: ($rest | r4) }] else [] end)),
    tagKeys: ([ (.tags.items // [])[] | (.key // "") | select(tagkey) ] | unique),
    tagPairs: ([ (.tags.items // [])[] | (.key // "") as $k | select($k != "") | (.values // [])[] | $k + ":" + ((.value // "") | tostring) | select(tagpair) ] | unique),
    tagsError: (if (.tagsError // null) != null then "choices" elif $tsel and (.byTagError // null) != null then "rows" else null end),
    tagSelected: $tsel, tagGrouped: (($tk | length) > 0), tagLimit: $bad, tagTooMany: $tmany,
    tagRows: $tshown,
    tagValues: (if ($tk | length) > 0 then ($tshown | group_by([.tagun, .tag, .currency]) | map({ tag: .[0].tag, tagun: .[0].tagun, currency: .[0].currency, c: (map(.c) | add) })) else [] end),
    tagTotals: ($tshown | group_by(.currency) | map({ currency: .[0].currency, c: (map(.c) | add) })),
    error: (.showbackError // .byCompositionError // .compositionsError // .feedsError),
    {{ include "showback.costs.coverageFields" . }} }
{{- end }}

{{/* Output of the detail view: the composition's name and state, its items of the month and its resources, current and ended. */}}
{{- define "showback.costs.filterComposition" -}}
{{ include "showback.costs.filterDefs" . }}
pick(.month // "") as $m | ((.composition // "") | tostring) as $c
| ((.compositions.items // []) | map(select(.resource_id == $c)) | (.[0] // {})) as $l
| [ (.items.items // [])[] ] as $items
| { month: $m, composition: $c, name: (($l.attributes // {}).name // $c), blueprint: ($l.blueprint // ($items[0].blueprint // "")),
    state: (if $l == {} then "unknown" elif ($l.ended_at // null) != null then "ended" else "active" end),
    total: ([ $items[] | select(.status == "priced") | .cost ] | add // 0 | r4),
    items: [ $items[] | { metric: .metric, class: (.class // ""), unit: (.unit // ""), currency: (.currency // ""), u: .usage, uu: (.usageUnit // ""), us: (.usageState // "unit-not-set"), price: .usagePrice, status: .status, cost: .cost } ],
    resources: [ (.resources.items // [])[] | select(.type == "managed-resource") | { id: .resource_id, name: ((.attributes // {}).name // .resource_id), metric: .metric, class: ((.attributes // {}).class // ""), quantity: (.quantity // 0), unit: (.unit // ""), ended: ((.ended_at // null) != null), estimated: (.ended_estimated // false), startedAt: (.started_at // ""), endedAt: (.ended_at // "") } ],
    error: (.itemsError // .resourcesError // .compositionsError) }
{{- end }}

{{/*
Output of the utilization view: the range (a preset), the composition the page selected ("" = the list), one row per metric of the tenant
(feed, unit, how many stored windows, and their average, peak and latest value) and one row per (composition, metric) of the tenant's
compositions, the selected composition's alone on the detail view. The numbers are the API's, shown to four decimals and not changed otherwise.
*/}}
{{- define "showback.costs.filterUtilization" -}}
{{ include "showback.costs.filterDefs" . }}
{{ include "showback.costs.rangePrelude" . | replace "\n" " " }} ((.composition // "") | tostring) as $c
| ((.compositions.items // []) | map({ key: .resource_id, value: ((.attributes // {}).name // .resource_id) }) | from_entries) as $names
| def row: { feed: (.feed // ""), metric: .metric, unit: (.unit // ""), windows: (.windows // 0), avg: (.avg | r4), peak: (.peak | r4), latest: (.latest | r4), latestAt: (.latestAt // "") };
  { range: $rg, ownDatesWait: ($rg == "custom" and $wf == "" and $wt == ""), composition: $c,
    metrics: [ (.utilization.items // [])[] | row ],
    compositions: [ (.byComposition.items // [])[] | select($c == "" or .composition == $c) | { composition: .composition, name: ($names[.composition] // .composition) } + row ],
    error: (.utilizationError // .byCompositionError // .compositionsError) }
{{- end }}

{{- define "showback.costs.tenantRESTActions" -}}
{{- $ns := .ns -}}
{{- $root := .root -}}
apiVersion: templates.krateo.io/v1
kind: RESTAction
metadata:
  name: showback-tenant-costs
  namespace: {{ $ns }}
  labels:
    krateo.io/showback-tenant: {{ .user | quote }}
    {{- include "showback.labels" $root | nindent 4 }}
spec:
  api:
    {{- range $n := list "rows" "byComposition" "compositions" "feeds" "credit" "coverage" "tags" "byTag" }}
    - name: {{ ternary "showback" $n (eq $n "rows") }}
      verb: GET
      continueOnError: true
      errorKey: {{ ternary "showback" $n (eq $n "rows") }}Error
      endpointRef:
        name: showback-endpoint
        namespace: {{ $root.Values.tenantView.namespace }}
      path: >-
        {{ include "showback.costs.path" $n | replace "__TENANT__" $.user }}
    {{- end }}
  filter: >-
    {{ include "showback.costs.filterCosts" (dict "root" $root) | replace "\n" " " }}
---
apiVersion: templates.krateo.io/v1
kind: RESTAction
metadata:
  name: showback-tenant-composition
  namespace: {{ $ns }}
  labels:
    krateo.io/showback-tenant: {{ .user | quote }}
    {{- include "showback.labels" $root | nindent 4 }}
spec:
  api:
    {{- range $n := list "items" "resources" "compositions" }}
    - name: {{ $n }}
      verb: GET
      continueOnError: true
      errorKey: {{ $n }}Error
      endpointRef:
        name: showback-endpoint
        namespace: {{ $root.Values.tenantView.namespace }}
      path: >-
        {{ include "showback.costs.path" $n | replace "__TENANT__" $.user }}
    {{- end }}
  filter: >-
    {{ include "showback.costs.filterComposition" (dict "root" $root) | replace "\n" " " }}
---
apiVersion: templates.krateo.io/v1
kind: RESTAction
metadata:
  name: showback-tenant-utilization
  namespace: {{ $ns }}
  labels:
    krateo.io/showback-tenant: {{ .user | quote }}
    {{- include "showback.labels" $root | nindent 4 }}
spec:
  api:
    {{- range $p := list (dict "n" "utilization" "p" "utilization") (dict "n" "byComposition" "p" "utilizationByComposition") (dict "n" "compositions" "p" "compositions") }}
    - name: {{ $p.n }}
      verb: GET
      continueOnError: true
      errorKey: {{ $p.n }}Error
      endpointRef:
        name: showback-endpoint
        namespace: {{ $root.Values.tenantView.namespace }}
      path: >-
        {{ include "showback.costs.path" $p.p | replace "__TENANT__" $.user }}
    {{- end }}
  filter: >-
    {{ include "showback.costs.filterUtilization" (dict "root" $root) | replace "\n" " " }}
{{- end }}

{{- define "showback.costs.tenantPage" -}}
{{- $ns := .ns -}}
{{- $root := .root -}}
{{ include "showback.costs.widgets" (dict "ns" $ns "root" $root) }}
---
apiVersion: rbac.authorization.k8s.io/v1
kind: Role
metadata:
  name: showback-costs-access
  namespace: {{ $ns }}
  labels:
    {{- include "showback.labels" $root | nindent 4 }}
rules:
  - apiGroups: ["widgets.templates.krateo.io"]
    resources: ["flexes"]
    verbs: ["list"]
  - apiGroups: ["widgets.templates.krateo.io"]
    resources: ["flexes"]
    resourceNames: ["page-costs", "costs-filters", "costs-util-section", "costs-util-comps-section", "costs-tags-section", "costs-tags-filters"]
    verbs: ["get"]
  - apiGroups: ["widgets.templates.krateo.io"]
    resources: ["pageheaders"]
    resourceNames: ["costs-header", "costs-detail-header"]
    verbs: ["get"]
  - apiGroups: ["widgets.templates.krateo.io"]
    resources: ["alerts"]
    resourceNames: ["costs-error-notice", "costs-tags-error", "costs-tags-limit", "costs-tags-narrow"]
    verbs: ["get"]
  - apiGroups: ["widgets.templates.krateo.io"]
    resources: ["selects"]
    resourceNames: ["costs-month", "costs-range", "costs-tags-key", "costs-tags-only"]
    verbs: ["get"]
  - apiGroups: ["widgets.templates.krateo.io"]
    resources: ["rangepickers"]
    resourceNames: ["costs-dates"]
    verbs: ["get"]
  - apiGroups: ["widgets.templates.krateo.io"]
    resources: ["paragraphs"]
    resourceNames: ["costs-heading-compositions", "costs-heading-items", "costs-heading-resources", "costs-heading-utilization", "costs-heading-utilization-compositions", "costs-own-dates-wait", "costs-coverage", "costs-coverage-unknown", "costs-coverage-failed", "costs-coverage-use", "costs-tags-note"]
    verbs: ["get"]
  - apiGroups: ["widgets.templates.krateo.io"]
    resources: ["rows"]
    resourceNames: ["costs-tiles"]
    verbs: ["get"]
  - apiGroups: ["widgets.templates.krateo.io"]
    resources: ["cards"]
    resourceNames: ["costs-card-total", "costs-card-ai", "costs-card-status"]
    verbs: ["get"]
  - apiGroups: ["widgets.templates.krateo.io"]
    resources: ["statistics"]
    resourceNames: ["costs-total", "costs-ai"]
    verbs: ["get"]
  - apiGroups: ["widgets.templates.krateo.io"]
    resources: ["progresses"]
    resourceNames: ["costs-ai-progress"]
    verbs: ["get"]
  - apiGroups: ["widgets.templates.krateo.io"]
    resources: ["tags"]
    resourceNames: ["costs-status"]
    verbs: ["get"]
  - apiGroups: ["widgets.templates.krateo.io"]
    resources: ["buttons"]
    resourceNames: ["costs-back"]
    verbs: ["get"]
  - apiGroups: ["widgets.templates.krateo.io"]
    resources: ["tables"]
    resourceNames: ["costs-compositions", "costs-items", "costs-resources", "costs-utilization", "costs-utilization-compositions", "costs-tags-totals", "costs-tags-values", "costs-tags-rows"]
    verbs: ["get"]
  - apiGroups: ["widgets.templates.krateo.io"]
    resources: ["results"]
    resourceNames: ["costs-empty"]
    verbs: ["get"]
  - apiGroups: ["templates.krateo.io"]
    resources: ["restactions"]
    resourceNames: ["showback-tenant-costs", "showback-tenant-composition", "showback-tenant-utilization"]
    verbs: ["get"]
---
apiVersion: rbac.authorization.k8s.io/v1
kind: RoleBinding
metadata:
  name: showback-costs-access
  namespace: {{ $ns }}
  labels:
    {{- include "showback.labels" $root | nindent 4 }}
roleRef:
  apiGroup: rbac.authorization.k8s.io
  kind: Role
  name: showback-costs-access
subjects:
  - apiGroup: rbac.authorization.k8s.io
    kind: User
    name: {{ .user | quote }}
{{- end }}
