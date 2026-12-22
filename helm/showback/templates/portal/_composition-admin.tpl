{{/*
The admin "Showback" page, in the showback namespace: the tabs Tenants, Price list, Meter catalog and Charges, and the form that creates a
Charge. One RESTAction reads it all: showback for the tenants tab (month totals, feed freshness, unattributed usage of the last day) and
the showback.krateo.io resources straight from the Kubernetes API as the signed-in person (so what the page lists is what that
person's RBAC allows; the form creates a Charge as that person, and the Charge admission policies decide the rest).
Call: include "showback.costs.admin" $
*/}}

{{- define "showback.costs.adminFilter" -}}
{{ include "showback.costs.filterDefs" . }}
pick(.month // "") as $m
| [ (.overview.items // [])[] ] as $rows | [ (.feeds.items // [])[] ] as $feeds | [ (.unattributed.items // [])[] ] as $un
| ([ $rows[].tenant ] + [ $feeds[].tenant ] + [ $un[].tenant ] | unique | map(select(. != "" and . != "*"))) as $tenants
| { month: $m,
    tenants: [ $tenants[] | . as $t | [ $rows[] | select(.tenant == $t) ] as $r | [ $feeds[] | select(.tenant == $t and ((.retired // false) | not)) ] as $f | ($f | map(select(.stale))) as $s
      | { tenant: $t, cost: ($r | sumcost | r4), aiUsed: ([ $r[] | select(.blueprint == "_gateway" and .metric == "llm_cost_usd") | (.quantity // 0) ] | add // 0 | r4),
          status: (if ($f | length) == 0 then "unknown" elif ($s | length) > 0 then "stale" else "fresh" end), class: ($s[0].class // ""), staleFeeds: ($s | map(.feed) | unique),
          unattributed: ([ $un[] | select(.tenant == $t) ] | length) } ],
    pricelists: ([ (.pricelists.items // [])[] | { name: .metadata.name, currency: (.spec.currency // ""), validFrom: (.spec.validFrom // ""), rows: (.status.rows // ((.spec.prices // []) | length)), loaded: (.status.loaded // false) } ] | sort_by(.validFrom) | reverse),
    meters: [ (.meters.items // [])[] | { name: .metadata.name, metric: (.spec.metric // ""), unit: (.spec.unit // ""), resource: (((.spec.match.resource.group // "") | if . == "" then "core" else . end) + "/" + (.spec.match.resource.kind // "")), blueprints: ((.spec.match.blueprints // []) | join(", ")), watched: (.status.childrenWatched // 0), observed: (.status.objectsObserved // 0), ready: ([ (.status.conditions // [])[] | select(.type == "Ready") | .status ] | (.[0] // "Unknown")) } ],
    charges: ([ (.charges.items // [])[] | { namespace: .metadata.namespace, name: .metadata.name, composition: (.spec.composition // ""), description: (.spec.description // ""), type: (.spec.type // ""), amount: (.spec.amount // ""), currency: (.spec.currency // ""), validFrom: (.spec.validFrom // ""), validTo: (.spec.validTo // ""), createdBy: ((.metadata.annotations // {})["showback.krateo.io/created-by"] // ""), billedThrough: (.status.billedThrough // "") } ] | sort_by(.validFrom) | reverse),
    chargeTargets: ([ (.namespaces.items // [])[] | select(((.metadata.labels // {})["krateo.io/tenant-user"] // "") != "") | .metadata.name ] | sort),
    errors: [ .overviewError, .feedsError, .unattributedError, .pricelistsError, .metersError, .chargesError, .namespacesError ] | map(select(. != null)) }
{{- end }}

{{/*
The three showback stages below are `exportJwt: true`: snowplow forwards the requester's own authn JWT as the bearer, and showback answers a read
across tenants only for a token whose groups include an admin group (auth.adminGroups). Their endpoint is showback-endpoint, a Secret that holds
only the server URL. This RESTAction lives only in the showback namespace and RBAC on it (admins) gates who may open the page; the guard policy
refuses exportJwt elsewhere.
*/}}
{{- define "showback.costs.adminRESTAction" -}}
{{- $ns := .Values.tenantView.namespace -}}
apiVersion: templates.krateo.io/v1
kind: RESTAction
metadata:
  name: showback-composition-platform
  namespace: {{ $ns }}
  labels:
    {{- include "showback.labels" . | nindent 4 }}
spec:
  api:
    - name: overview
      verb: GET
      continueOnError: true
      errorKey: overviewError
      exportJwt: true
      endpointRef:
        name: showback-endpoint
        namespace: {{ $ns }}
      path: >-
        ${ {{ include "showback.costs.monthPrelude" . | replace "\n" " " }} "/v1/showback?granularity=monthly&from=" + $r[0] + "&to=" + $r[1] }
    - name: feeds
      verb: GET
      continueOnError: true
      errorKey: feedsError
      exportJwt: true
      endpointRef:
        name: showback-endpoint
        namespace: {{ $ns }}
      path: /v1/feeds
    - name: unattributed
      verb: GET
      continueOnError: true
      errorKey: unattributedError
      exportJwt: true
      endpointRef:
        name: showback-endpoint
        namespace: {{ $ns }}
      path: >-
        ${ "/v1/unattributed?from=" + ((now - 86400) | strftime("%Y-%m-%dT%H:%M:%SZ")) + "&to=" + (now | strftime("%Y-%m-%dT%H:%M:%SZ")) }
    # The resources below are read from the Kubernetes API as the signed-in person (no endpointRef).
    - name: pricelists
      verb: GET
      continueOnError: true
      errorKey: pricelistsError
      path: /apis/showback.krateo.io/v1alpha1/pricelists
    - name: meters
      verb: GET
      continueOnError: true
      errorKey: metersError
      path: /apis/showback.krateo.io/v1alpha1/meterdefinitions
    - name: charges
      verb: GET
      continueOnError: true
      errorKey: chargesError
      path: /apis/showback.krateo.io/v1alpha1/charges
    - name: namespaces
      verb: GET
      continueOnError: true
      errorKey: namespacesError
      path: /api/v1/namespaces?labelSelector=krateo.io%2Ftenant%3Dtrue
  filter: >-
    {{ include "showback.costs.adminFilter" . | replace "\n" " " }}
{{- end }}

{{/*
The utilization tab reads its own RESTAction (in the showback namespace, like the one above): a range (a preset) and optionally one tenant. The
summary is one row per (tenant, feed, metric) over every tenant, or over the tenant picked; with a tenant picked, the same by composition.
The two utilization stages are `exportJwt: true`: a read across tenants is the admin's, answered only for a token in an admin group. The
tenants offered are the tenant users of the tenant namespaces, read from the Kubernetes API as the signed-in person.
*/}}
{{- define "showback.costs.adminUtilFilter" -}}
{{ include "showback.costs.filterDefs" . }}
{{ include "showback.costs.rangePrelude" . | replace "\n" " " }} ((.tenant // "") | tostring | if . == "*" then "" else . end) as $t
| def row: { feed: (.feed // ""), metric: .metric, unit: (.unit // ""), windows: (.windows // 0), avg: (.avg | r4), peak: (.peak | r4), latest: (.latest | r4) };
  { range: $rg, tenant: $t,
    tenants: ([ (.namespaces.items // [])[] | ((.metadata.labels // {})["krateo.io/tenant-user"] // "") | select(. != "") ] | unique),
    metrics: [ (.utilization.items // [])[] | { tenant: .tenant } + row ],
    compositions: (if $t == "" then [] else [ (.byComposition.items // [])[] | { composition: .composition } + row ] end),
    errors: [ .utilizationError, (if $t == "" then null else .byCompositionError end), .namespacesError ] | map(select(. != null)) }
{{- end }}

{{- define "showback.costs.adminUtilRESTAction" -}}
{{- $ns := .Values.tenantView.namespace -}}
apiVersion: templates.krateo.io/v1
kind: RESTAction
metadata:
  name: showback-utilization-platform
  namespace: {{ $ns }}
  labels:
    {{- include "showback.labels" . | nindent 4 }}
spec:
  api:
    - name: utilization
      verb: GET
      continueOnError: true
      errorKey: utilizationError
      exportJwt: true
      endpointRef:
        name: showback-endpoint
        namespace: {{ $ns }}
      path: >-
        ${ {{ include "showback.costs.rangePrelude" . | replace "\n" " " }} ((.tenant // "") | tostring | if . == "*" then "" else . end) as $t | "/v1/utilization?series=false&" + $win + (if $t != "" then "&tenant=" + ($t | @uri) else "" end) }
    - name: byComposition
      verb: GET
      continueOnError: true
      errorKey: byCompositionError
      exportJwt: true
      endpointRef:
        name: showback-endpoint
        namespace: {{ $ns }}
      path: >-
        ${ {{ include "showback.costs.rangePrelude" . | replace "\n" " " }} ((.tenant // "") | tostring | if . == "*" then "" else . end) as $t | "/v1/utilization?series=false&" + $win + (if $t != "" then "&by=composition&tenant=" + ($t | @uri) else "" end) }
    - name: namespaces
      verb: GET
      continueOnError: true
      errorKey: namespacesError
      path: /api/v1/namespaces?labelSelector=krateo.io%2Ftenant%3Dtrue
  filter: >-
    {{ include "showback.costs.adminUtilFilter" . | replace "\n" " " }}
{{- end }}

{{- define "showback.costs.admin" -}}
{{- $root := . -}}
{{- $ns := .Values.tenantView.namespace -}}
{{- $nav := .Values.portal.composition.nav.platform -}}
{{- $ke := "[month]" -}}
{{- $keR := "[month, range, from, to, tenant]" -}}
{{- $keU := "[range, from, to, tenant]" -}}
{{- $defs := include "showback.costs.defs" . | replace "\n" " " -}}
{{ include "showback.costs.adminRESTAction" . }}
---
{{ include "showback.costs.adminUtilRESTAction" . }}
---
apiVersion: widgets.templates.krateo.io/v1beta1
kind: Flex
metadata:
  name: page-showback-admin
  namespace: {{ $ns }}
  annotations:
    krateo.io/nav-path: {{ $nav.path | quote }}
    krateo.io/nav-label: {{ $nav.label | quote }}
    krateo.io/nav-group: {{ $nav.group | quote }}
    krateo.io/nav-group-key: app.portal.nav-group.administration
    krateo.io/nav-label-key: app.showback.nav.showback
    krateo.io/nav-icon: {{ $nav.icon | quote }}
    krateo.io/nav-order: {{ $nav.order | quote }}
    krateo.io/filter-keys: "month,range,from,to,tenant"
    krateo.io/verbose: "true"
spec:
  keyExtras: {{ $keR }}
  widgetData:
    allowedResources: [pageheaders, flexes, tabs]
    vertical: true
    gap: middle
    items:
      - resourceRefId: header
      - resourceRefId: filters
      - resourceRefId: tabs
  resourcesRefs:
    items:
      - {id: header, apiVersion: widgets.templates.krateo.io/v1beta1, resource: pageheaders, verb: GET, name: sba-header, namespace: {{ $ns }}}
      - {id: filters, apiVersion: widgets.templates.krateo.io/v1beta1, resource: flexes, verb: GET, name: sba-filters, namespace: {{ $ns }}}
      - {id: tabs, apiVersion: widgets.templates.krateo.io/v1beta1, resource: tabs, verb: GET, name: sba-tabs, namespace: {{ $ns }}}
---
apiVersion: widgets.templates.krateo.io/v1beta1
kind: PageHeader
metadata:
  name: sba-header
  namespace: {{ $ns }}
spec:
  keyExtras: {{ $keR }}
  widgetData:
    title: {{ $nav.label | quote }}
    subtitle: Who spends what, the price list and meters behind it, and the charges added by hand.
  resourcesRefs:
    items: []
---
apiVersion: widgets.templates.krateo.io/v1beta1
kind: Flex
metadata:
  name: sba-filters
  namespace: {{ $ns }}
spec:
  keyExtras: {{ $ke }}
  widgetData:
    allowedResources: [selects]
    gap: middle
    wrap: true
    items:
      - resourceRefId: month
  resourcesRefs:
    items:
      - {id: month, apiVersion: widgets.templates.krateo.io/v1beta1, resource: selects, verb: GET, name: sba-month, namespace: {{ $ns }}}
---
apiVersion: widgets.templates.krateo.io/v1beta1
kind: Select
metadata:
  name: sba-month
  namespace: {{ $ns }}
spec:
  keyExtras: {{ $ke }}
  apiRef:
    name: showback-composition-platform
    namespace: {{ $ns }}
  widgetData:
    name: month
    prefix: Month
    placeholder: This month
    queryParam: month
    size: middle
    options: []
  widgetDataTemplate:
    - forPath: options
      expression: >-
        ${ {{ $defs }} (now | strftime("%Y-%m")) as $c | (($c[0:4] | tonumber) * 12 + ($c[5:7] | tonumber) - 1) as $t | [ range(0; 12) | ($t - .) as $k | (($k / 12 | floor | tostring) + "-" + (if ($k % 12) + 1 < 10 then "0" else "" end) + ((($k % 12) + 1) | tostring)) | { label: mlabel(.), value: . } ] }
    - forPath: defaultValue
      expression: '${ .month }'
  resourcesRefs:
    items: []
---
apiVersion: widgets.templates.krateo.io/v1beta1
kind: Tabs
metadata:
  name: sba-tabs
  namespace: {{ $ns }}
spec:
  keyExtras: {{ $ke }}
  widgetData:
    allowedResources: [flexes]
    type: line
    items:
      - {label: Tenants, resourceRefId: tenants}
      - {label: Price list, resourceRefId: prices}
      - {label: Meter catalog, resourceRefId: meters}
      - {label: Charges, resourceRefId: charges}
      - {label: Utilization, resourceRefId: utilization}
  resourcesRefs:
    items:
      - {id: tenants, apiVersion: widgets.templates.krateo.io/v1beta1, resource: flexes, verb: GET, name: sba-tab-tenants, namespace: {{ $ns }}}
      - {id: prices, apiVersion: widgets.templates.krateo.io/v1beta1, resource: flexes, verb: GET, name: sba-tab-prices, namespace: {{ $ns }}}
      - {id: meters, apiVersion: widgets.templates.krateo.io/v1beta1, resource: flexes, verb: GET, name: sba-tab-meters, namespace: {{ $ns }}}
      - {id: charges, apiVersion: widgets.templates.krateo.io/v1beta1, resource: flexes, verb: GET, name: sba-tab-charges, namespace: {{ $ns }}}
      - {id: utilization, apiVersion: widgets.templates.krateo.io/v1beta1, resource: flexes, verb: GET, name: sba-tab-utilization, namespace: {{ $ns }}}
{{- range $t := list (dict "n" "tenants" "w" "tables" "r" "sba-tenants") (dict "n" "prices" "w" "tables" "r" "sba-prices") (dict "n" "meters" "w" "tables" "r" "sba-meters") }}
---
apiVersion: widgets.templates.krateo.io/v1beta1
kind: Flex
metadata:
  name: sba-tab-{{ $t.n }}
  namespace: {{ $ns }}
spec:
  keyExtras: {{ $ke }}
  widgetData:
    allowedResources: [tables]
    vertical: true
    gap: middle
    items:
      - resourceRefId: table
  resourcesRefs:
    items:
      - {id: table, apiVersion: widgets.templates.krateo.io/v1beta1, resource: tables, verb: GET, name: {{ $t.r }}, namespace: {{ $ns }}}
{{- end }}
---
apiVersion: widgets.templates.krateo.io/v1beta1
kind: Flex
metadata:
  name: sba-tab-charges
  namespace: {{ $ns }}
spec:
  keyExtras: {{ $ke }}
  widgetData:
    allowedResources: [tables, paragraphs, forms]
    vertical: true
    gap: middle
    items:
      - resourceRefId: table
      - resourceRefId: heading
      - resourceRefId: form
  resourcesRefs:
    items:
      - {id: table, apiVersion: widgets.templates.krateo.io/v1beta1, resource: tables, verb: GET, name: sba-charges, namespace: {{ $ns }}}
      - {id: heading, apiVersion: widgets.templates.krateo.io/v1beta1, resource: paragraphs, verb: GET, name: sba-heading-add-charge, namespace: {{ $ns }}}
      - {id: form, apiVersion: widgets.templates.krateo.io/v1beta1, resource: forms, verb: GET, name: sba-add-charge, namespace: {{ $ns }}}
---
apiVersion: widgets.templates.krateo.io/v1beta1
kind: Paragraph
metadata:
  name: sba-heading-add-charge
  namespace: {{ $ns }}
spec:
  keyExtras: {{ $ke }}
  widgetData:
    text: Add charge
    level: 4
  resourcesRefs:
    items: []
---
apiVersion: widgets.templates.krateo.io/v1beta1
kind: Table
metadata:
  name: sba-tenants
  namespace: {{ $ns }}
spec:
  keyExtras: {{ $ke }}
  apiRef:
    name: showback-composition-platform
    namespace: {{ $ns }}
  widgetData:
    allowedResources: []
    size: middle
    pagination:
      defaultPageSize: 10
      hideOnSinglePage: true
    columns:
      - valueKey: tenant
        title: Tenant
      - valueKey: cost
        title: Month total (USD)
      - valueKey: ai
        title: AI credit used (USD)
      - valueKey: data
        title: Data
      - valueKey: unattributed
        title: Unattributed (last day)
    dataSource: []
  widgetDataTemplate:
    - forPath: dataSource
      expression: >-
        ${ {{ $defs }} [ (.tenants // [])[] | [
             cell("tenant"; .tenant),
             { valueKey: "cost", kind: "jsonSchemaType", type: "decimal", decimalValue: (.cost | fix2) },
             { valueKey: "ai", kind: "jsonSchemaType", type: "decimal", decimalValue: (.aiUsed | fix2) },
             { valueKey: "data", kind: "tag", stringValue: (if .status == "fresh" then "Fresh" elif .status == "stale" then "Stale: " + (if .class == "" then "silent" else .class end) + " (" + (.staleFeeds | join(", ")) + ")" else "Not reported" end), color: (if .status == "fresh" then "success" elif .status == "stale" then "warning" else "gray" end) },
             (if .unattributed > 0 then { valueKey: "unattributed", kind: "tag", stringValue: ((.unattributed | tostring) + (if .unattributed == 1 then " line" else " lines" end)), color: "warning" } else { valueKey: "unattributed", kind: "tag", stringValue: "None", color: "success" } end)
           ] ] }
  resourcesRefs:
    items: []
---
apiVersion: widgets.templates.krateo.io/v1beta1
kind: Table
metadata:
  name: sba-prices
  namespace: {{ $ns }}
spec:
  keyExtras: {{ $ke }}
  apiRef:
    name: showback-composition-platform
    namespace: {{ $ns }}
  widgetData:
    allowedResources: []
    size: middle
    pagination:
      defaultPageSize: 10
      hideOnSinglePage: true
    columns:
      - valueKey: name
        title: Price list
      - valueKey: currency
        title: Currency
      - valueKey: validFrom
        title: Valid from
      - valueKey: rows
        title: Prices
      - valueKey: loaded
        title: Loaded
    dataSource: []
  widgetDataTemplate:
    - forPath: dataSource
      expression: >-
        ${ {{ $defs }} [ (.pricelists // [])[] | [
             cell("name"; .name),
             cell("currency"; .currency),
             cell("validFrom"; (.validFrom[0:10])),
             cell("rows"; .rows),
             { valueKey: "loaded", kind: "tag", stringValue: (if .loaded then "Loaded" else "Not loaded" end), color: (if .loaded then "success" else "warning" end) }
           ] ] }
  resourcesRefs:
    items: []
---
apiVersion: widgets.templates.krateo.io/v1beta1
kind: Table
metadata:
  name: sba-meters
  namespace: {{ $ns }}
spec:
  keyExtras: {{ $ke }}
  apiRef:
    name: showback-composition-platform
    namespace: {{ $ns }}
  widgetData:
    allowedResources: []
    size: middle
    pagination:
      defaultPageSize: 10
      hideOnSinglePage: true
    columns:
      - valueKey: name
        title: Meter
      - valueKey: metric
        title: Metric
      - valueKey: unit
        title: Unit
      - valueKey: resource
        title: Resource
      - valueKey: blueprints
        title: Blueprints
      - valueKey: watched
        title: Children watched
      - valueKey: observed
        title: Objects observed
      - valueKey: ready
        title: Ready
    dataSource: []
  widgetDataTemplate:
    - forPath: dataSource
      expression: >-
        ${ {{ $defs }} [ (.meters // [])[] | [
             cell("name"; .name),
             cell("metric"; .metric),
             cell("unit"; .unit),
             cell("resource"; .resource),
             cell("blueprints"; (if .blueprints == "" then "any" else .blueprints end)),
             cell("watched"; .watched),
             cell("observed"; .observed),
             { valueKey: "ready", kind: "tag", stringValue: (if .ready == "True" then "Ready" elif .ready == "False" then "Not ready" else "Unknown" end), color: (if .ready == "True" then "success" elif .ready == "False" then "error" else "gray" end) }
           ] ] }
  resourcesRefs:
    items: []
---
apiVersion: widgets.templates.krateo.io/v1beta1
kind: Table
metadata:
  name: sba-charges
  namespace: {{ $ns }}
spec:
  keyExtras: {{ $ke }}
  apiRef:
    name: showback-composition-platform
    namespace: {{ $ns }}
  widgetData:
    allowedResources: []
    size: middle
    pagination:
      defaultPageSize: 10
      hideOnSinglePage: true
    columns:
      - valueKey: tenant
        title: Tenant namespace
      - valueKey: composition
        title: Composition
      - valueKey: description
        title: Description
      - valueKey: type
        title: Type
      - valueKey: amount
        title: Amount
      - valueKey: validFrom
        title: From
      - valueKey: validTo
        title: To
      - valueKey: createdBy
        title: Created by
      - valueKey: billedThrough
        title: Billed through
    dataSource: []
  widgetDataTemplate:
    - forPath: dataSource
      expression: >-
        ${ {{ $defs }} [ (.charges // [])[] | [
             cell("tenant"; .namespace),
             cell("composition"; (if .composition == "" then "whole tenant" else .composition end)),
             cell("description"; .description),
             cell("type"; .type),
             cell("amount"; (.amount + " " + .currency)),
             cell("validFrom"; .validFrom),
             cell("validTo"; .validTo),
             cell("createdBy"; .createdBy),
             cell("billedThrough"; .billedThrough)
           ] ] }
  resourcesRefs:
    items: []
---
apiVersion: widgets.templates.krateo.io/v1beta1
kind: Flex
metadata:
  name: sba-tab-utilization
  namespace: {{ $ns }}
spec:
  keyExtras: {{ $keU }}
  widgetData:
    allowedResources: [flexes, tables, paragraphs]
    vertical: true
    gap: middle
    items:
      - resourceRefId: filters
      - resourceRefId: tenants
      - resourceRefId: heading
      - resourceRefId: compositions
  resourcesRefs:
    items:
      - {id: filters, apiVersion: widgets.templates.krateo.io/v1beta1, resource: flexes, verb: GET, name: sba-util-filters, namespace: {{ $ns }}}
      - {id: tenants, apiVersion: widgets.templates.krateo.io/v1beta1, resource: tables, verb: GET, name: sba-util-tenants, namespace: {{ $ns }}}
      - {id: heading, apiVersion: widgets.templates.krateo.io/v1beta1, resource: paragraphs, verb: GET, name: sba-heading-util-compositions, namespace: {{ $ns }}}
      - {id: compositions, apiVersion: widgets.templates.krateo.io/v1beta1, resource: tables, verb: GET, name: sba-util-compositions, namespace: {{ $ns }}}
---
apiVersion: widgets.templates.krateo.io/v1beta1
kind: Flex
metadata:
  name: sba-util-filters
  namespace: {{ $ns }}
spec:
  keyExtras: {{ $keU }}
  widgetData:
    allowedResources: [selects, rangepickers]
    gap: middle
    wrap: true
    items:
      - resourceRefId: range
      - resourceRefId: dates
      - resourceRefId: tenant
  resourcesRefs:
    items:
      - {id: range, apiVersion: widgets.templates.krateo.io/v1beta1, resource: selects, verb: GET, name: sba-range, namespace: {{ $ns }}}
      - {id: dates, apiVersion: widgets.templates.krateo.io/v1beta1, resource: rangepickers, verb: GET, name: sba-dates, namespace: {{ $ns }}}
      - {id: tenant, apiVersion: widgets.templates.krateo.io/v1beta1, resource: selects, verb: GET, name: sba-tenant, namespace: {{ $ns }}}
---
apiVersion: widgets.templates.krateo.io/v1beta1
kind: Select
metadata:
  name: sba-range
  namespace: {{ $ns }}
spec:
  keyExtras: {{ $keU }}
  widgetData:
    name: range
    prefix: Range
    placeholder: Last day
    queryParam: range
    size: middle
    # NO defaultValue: a page may hold at most one URL-bound Select with a preset (the month's), see the README. The RESTAction reads a missing range as one day.
    options:
      - {label: Last hour, value: 1h}
      - {label: Last day, value: 1d}
      - {label: Last 7 days, value: 7d}
      - {label: Last 30 days, value: 30d}
  resourcesRefs:
    items: []
---
# A custom window (whole days, RFC 3339 in the viewer's zone) in ?from= and ?to=; when set it wins over the range Select. Needs frontend >= 1.8.221.
apiVersion: widgets.templates.krateo.io/v1beta1
kind: RangePicker
metadata:
  name: sba-dates
  namespace: {{ $ns }}
spec:
  keyExtras: {{ $keU }}
  widgetData:
    placeholder: [From, To]
    format: YYYY-MM-DD
    size: middle
    allowClear: true
    queryParamFrom: from
    queryParamTo: to
  resourcesRefs:
    items: []
---
apiVersion: widgets.templates.krateo.io/v1beta1
kind: Select
metadata:
  name: sba-tenant
  namespace: {{ $ns }}
spec:
  keyExtras: {{ $keU }}
  apiRef:
    name: showback-utilization-platform
    namespace: {{ $ns }}
  widgetData:
    name: tenant
    prefix: Tenant
    placeholder: All tenants
    queryParam: tenant
    allowClear: true
    size: middle
    options: []
  widgetDataTemplate:
    - forPath: options
      expression: '${ [ (.tenants // [])[] | { label: ., value: . } ] }'
  resourcesRefs:
    items: []
---
apiVersion: widgets.templates.krateo.io/v1beta1
kind: Paragraph
metadata:
  name: sba-heading-util-compositions
  namespace: {{ $ns }}
spec:
  keyExtras: {{ $keU }}
  widgetData:
    text: By composition (pick a tenant)
    level: 4
  resourcesRefs:
    items: []
---
apiVersion: widgets.templates.krateo.io/v1beta1
kind: Table
metadata:
  name: sba-util-tenants
  namespace: {{ $ns }}
spec:
  keyExtras: {{ $keU }}
  apiRef:
    name: showback-utilization-platform
    namespace: {{ $ns }}
  widgetData:
    allowedResources: []
    size: middle
    pagination:
      defaultPageSize: 10
      hideOnSinglePage: true
    columns:
      - valueKey: tenant
        title: Tenant
      - valueKey: metric
        title: Metric
      - valueKey: unit
        title: Unit
      - valueKey: avg
        title: Average
      - valueKey: peak
        title: Peak
      - valueKey: latest
        title: Latest
      - valueKey: windows
        title: Windows
    dataSource: []
  widgetDataTemplate:
    - forPath: dataSource
      expression: >-
        ${ {{ $defs }} [ (.metrics // [])[] | [
             cell("tenant"; .tenant),
             cell("metric"; .metric),
             cell("unit"; .unit),
             cell("avg"; .avg),
             cell("peak"; .peak),
             cell("latest"; .latest),
             cell("windows"; .windows)
           ] ] }
  resourcesRefs:
    items: []
---
apiVersion: widgets.templates.krateo.io/v1beta1
kind: Table
metadata:
  name: sba-util-compositions
  namespace: {{ $ns }}
spec:
  keyExtras: {{ $keU }}
  apiRef:
    name: showback-utilization-platform
    namespace: {{ $ns }}
  widgetData:
    allowedResources: []
    size: middle
    pagination:
      defaultPageSize: 10
      hideOnSinglePage: true
    columns:
      - valueKey: composition
        title: Composition
      - valueKey: metric
        title: Metric
      - valueKey: unit
        title: Unit
      - valueKey: avg
        title: Average
      - valueKey: peak
        title: Peak
      - valueKey: latest
        title: Latest
      - valueKey: windows
        title: Windows
    dataSource: []
  widgetDataTemplate:
    - forPath: dataSource
      expression: >-
        ${ {{ $defs }} [ (.compositions // [])[] | [
             cell("composition"; .composition),
             cell("metric"; .metric),
             cell("unit"; .unit),
             cell("avg"; .avg),
             cell("peak"; .peak),
             cell("latest"; .latest),
             cell("windows"; .windows)
           ] ] }
  resourcesRefs:
    items: []
---
{{- /*
The form creates a Charge in the namespace picked in the form, as the signed-in person: the frontend takes the name and namespace of the
POST from payload.metadata. A non-admin is refused by RBAC and by the Charge admission policy; the creator is stamped there, never typed.
The ref below only pins the resource (its namespace is a resolve-time placeholder: the first tenant namespace).
*/}}
apiVersion: widgets.templates.krateo.io/v1beta1
kind: Form
metadata:
  name: sba-add-charge
  namespace: {{ $ns }}
spec:
  keyExtras: {{ $ke }}
  apiRef:
    name: showback-composition-platform
    namespace: {{ $ns }}
  widgetData:
    schema:
      type: object
      required: [tenant, description, type, amount, validFrom, reason]
      properties:
        tenant:
          type: string
          description: Tenant namespace
          enum: []
        composition:
          type: string
          description: Composition name in the tenant's cluster (empty charges the whole tenant)
        description:
          type: string
          description: What the charge is for
        type:
          type: string
          description: Recurring is an amount per month, prorated by the hour; OneOff is billed once on the From date
          enum: [Recurring, OneOff]
          default: OneOff
        amount:
          type: string
          description: Amount, a decimal number (for example 12.50)
        currency:
          type: string
          description: Currency
          default: USD
        validFrom:
          type: string
          description: From, a date (YYYY-MM-DD). For a one-off charge, the charge date
        validTo:
          type: string
          description: To, a date (YYYY-MM-DD), optional
        reason:
          type: string
          description: Why the charge is made
    submitActionId: create-charge
    actions:
      rest:
        - id: create-charge
          resourceRefId: charge-to-post
          type: rest
          successMessage: '${ "Charge " + .response.metadata.name + " created in " + .response.metadata.namespace }'
          payloadToOverride:
            - name: metadata
              value: >-
                ${ { name: ("charge-" + (now | strftime("%Y%m%d%H%M%S"))), namespace: .json.tenant } }
            - name: spec
              value: >-
                ${ { composition: (.json.composition // ""), description: .json.description, type: .json.type, amount: (.json.amount | tostring), currency: (.json.currency // "USD"), validFrom: .json.validFrom, reason: .json.reason }
                + (if (.json.validTo // "") != "" then { validTo: .json.validTo } else {} end)
                + (if .json.type == "Recurring" then { per: "month" } else {} end) }
          headers:
            - "Content-Type: application/json"
  widgetDataTemplate:
    - forPath: schema.properties.tenant.enum
      expression: '${ .chargeTargets // [] }'
  resourcesRefsTemplate:
    - iterator: '${ (.chargeTargets // []) | .[:1] }'
      template:
        id: charge-to-post
        apiVersion: showback.krateo.io/v1alpha1
        namespace: ${ . }
        resource: charges
        verb: POST
{{- end }}
