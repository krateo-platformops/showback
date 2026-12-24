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
    errors: [ .overviewError, .feedsError, .unattributedError, .pricelistsError, .metersError, .chargesError, .namespacesError ] | map(select(. != null)),
    failed: { tenants: ((.overviewError // .feedsError // .unattributedError) != null), prices: (.pricelistsError != null), meters: (.metersError != null), charges: ((.chargesError // .namespacesError) != null) } }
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

{{/*
The tag tab: what each value of one tag key costs in the month (the key is the page's `tag` filter), and the remainder no value of that key
explains, as the row "No tag" (showback returns it as a row of the key with `untagged` set: total minus the sum over the values, so the rows
add up to the total). The keys offered come from /v1/tags (the tags found in the month; the platform's own keys are not in it). Both stages
are `exportJwt: true`: a read across tenants is the admin's, answered only for a token in an admin group. Tag values can be a person's name,
so this is admin-only: no tenant RESTAction may reach /v1/tags or a tagKey other than composition_id.
*/}}
{{- define "showback.costs.adminTagsFilter" -}}
{{ include "showback.costs.filterDefs" . }}
pick(.month // "") as $m | ((.tag // "") | tostring) as $k
| [ (.byTag.items // [])[] | select((.currency // "") == "USD") ] as $rows
| [ ($rows | map(select((.untagged // false) | not)) | group_by(.tagValue // "")[] | { value: (.[0].tagValue // ""), untagged: false, cost: (map(.cost // 0) | add // 0 | r4) }),
    ($rows | map(select(.untagged // false)) | if length == 0 then empty else { value: "", untagged: true, cost: (map(.cost // 0) | add // 0 | r4) } end) ] as $groups
| ($groups | map(.cost) | add // 0) as $sum
| { month: $m, tag: $k,
    keys: [ (.catalogue.items // [])[] | .key ],
    rows: [ $groups[] | . + { share: (if $sum > 0 then ((.cost / $sum * 10000 | round) / 100) else 0 end) } ],
    errors: [ .catalogueError, .byTagError ] | map(select(. != null)) }
{{- end }}

{{- define "showback.costs.adminTagsRESTAction" -}}
{{- $ns := .Values.tenantView.namespace -}}
apiVersion: templates.krateo.io/v1
kind: RESTAction
metadata:
  name: showback-tags-platform
  namespace: {{ $ns }}
  labels:
    {{- include "showback.labels" . | nindent 4 }}
spec:
  api:
    - name: catalogue
      verb: GET
      continueOnError: true
      errorKey: catalogueError
      exportJwt: true
      endpointRef:
        name: showback-endpoint
        namespace: {{ $ns }}
      path: >-
        ${ {{ include "showback.costs.monthPrelude" . | replace "\n" " " }} "/v1/tags?from=" + $r[0] + "&to=" + $r[1] }
    - name: byTag
      verb: GET
      continueOnError: true
      errorKey: byTagError
      exportJwt: true
      endpointRef:
        name: showback-endpoint
        namespace: {{ $ns }}
      path: >-
        ${ {{ include "showback.costs.monthPrelude" . | replace "\n" " " }} ((.tag // "") | tostring) as $k | "/v1/showback?granularity=monthly&from=" + $r[0] + "&to=" + $r[1] + (if $k != "" then "&tagKey=" + ($k | @uri) else "" end) }
  filter: >-
    {{ include "showback.costs.adminTagsFilter" . | replace "\n" " " }}
{{- end }}

{{- define "showback.costs.admin" -}}
{{- $root := . -}}
{{- $ns := .Values.tenantView.namespace -}}
{{- $nav := .Values.portal.composition.nav.platform -}}
{{- $ke := "[month]" -}}
{{- $keR := "[month, range, from, to, tenant]" -}}
{{- $keU := "[range, from, to, tenant]" -}}
{{- $keT := "[month, tag]" -}}
{{- $defs := include "showback.costs.defs" . | replace "\n" " " -}}
{{ include "showback.costs.adminRESTAction" . }}
---
{{ include "showback.costs.adminUtilRESTAction" . }}
---
{{ include "showback.costs.adminTagsRESTAction" . }}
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
    krateo.io/filter-keys: "month,range,from,to,tenant,tag"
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
kind: Alert
metadata:
  name: sba-error-notice
  namespace: {{ $ns }}
spec:
  keyExtras: {{ $ke }}
  widgetData:
    type: error
    showIcon: true
    title: Some of this data can't be read right now
    titleKey: app.showback.admin.error.title
    description: What could not be read is not shown below as empty. Try again in a few minutes.
    descriptionKey: app.showback.admin.error.description
  resourcesRefs:
    items: []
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
    {{- if eq $nav.label "Showback" }}
    titleKey: app.showback.nav.showback
    {{- end }}
    subtitle: Who spends what, the price list and meters behind it, and the charges added by hand.
    subtitleKey: app.showback.admin.subtitle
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
      - {label: Tenants, labelKey: app.showback.admin.tab.tenants, resourceRefId: tenants}
      - {label: Price list, labelKey: app.showback.admin.tab.prices, resourceRefId: prices}
      - {label: Meter catalog, labelKey: app.showback.admin.tab.meters, resourceRefId: meters}
      - {label: Charges, labelKey: app.showback.common.charges, resourceRefId: charges}
      - {label: Utilization, labelKey: app.showback.common.utilization, resourceRefId: utilization}
      - {label: By tag, labelKey: app.showback.admin.tab.tags, resourceRefId: tags}
  resourcesRefs:
    items:
      - {id: tenants, apiVersion: widgets.templates.krateo.io/v1beta1, resource: flexes, verb: GET, name: sba-tab-tenants, namespace: {{ $ns }}}
      - {id: prices, apiVersion: widgets.templates.krateo.io/v1beta1, resource: flexes, verb: GET, name: sba-tab-prices, namespace: {{ $ns }}}
      - {id: meters, apiVersion: widgets.templates.krateo.io/v1beta1, resource: flexes, verb: GET, name: sba-tab-meters, namespace: {{ $ns }}}
      - {id: charges, apiVersion: widgets.templates.krateo.io/v1beta1, resource: flexes, verb: GET, name: sba-tab-charges, namespace: {{ $ns }}}
      - {id: utilization, apiVersion: widgets.templates.krateo.io/v1beta1, resource: flexes, verb: GET, name: sba-tab-utilization, namespace: {{ $ns }}}
      - {id: tags, apiVersion: widgets.templates.krateo.io/v1beta1, resource: flexes, verb: GET, name: sba-tab-tags, namespace: {{ $ns }}}
{{- range $t := list (dict "n" "tenants" "w" "tables" "r" "sba-tenants") (dict "n" "prices" "w" "tables" "r" "sba-prices") (dict "n" "meters" "w" "tables" "r" "sba-meters") }}
---
apiVersion: widgets.templates.krateo.io/v1beta1
kind: Flex
metadata:
  name: sba-tab-{{ $t.n }}
  namespace: {{ $ns }}
spec:
  keyExtras: {{ $ke }}
  apiRef:
    name: showback-composition-platform
    namespace: {{ $ns }}
  widgetData:
    allowedResources: [tables, alerts]
    vertical: true
    gap: middle
    items: []
  widgetDataTemplate:
    # the table is replaced by the notice when ITS read failed: a table that was not read must not say "no rows"
    - forPath: items
      expression: '${ [ { resourceRefId: (if (.failed.{{ $t.n }} // false) then "errors" else "table" end) } ] }'
  resourcesRefs:
    items:
      - {id: table, apiVersion: widgets.templates.krateo.io/v1beta1, resource: tables, verb: GET, name: {{ $t.r }}, namespace: {{ $ns }}}
      - {id: errors, apiVersion: widgets.templates.krateo.io/v1beta1, resource: alerts, verb: GET, name: sba-error-notice, namespace: {{ $ns }}}
{{- end }}
---
apiVersion: widgets.templates.krateo.io/v1beta1
kind: Flex
metadata:
  name: sba-tab-charges
  namespace: {{ $ns }}
spec:
  keyExtras: {{ $ke }}
  apiRef:
    name: showback-composition-platform
    namespace: {{ $ns }}
  widgetData:
    allowedResources: [tables, paragraphs, forms, alerts]
    vertical: true
    gap: middle
    items: []
  widgetDataTemplate:
    # failed read of the charges or of the tenant list: the notice instead of the table and the form (a form with no tenants to pick is no form)
    - forPath: items
      expression: '${ if (.failed.charges // false) then [ { resourceRefId: "errors" } ] else [ { resourceRefId: "table" }, { resourceRefId: "heading" }, { resourceRefId: "form" } ] end }'
  resourcesRefs:
    items:
      - {id: table, apiVersion: widgets.templates.krateo.io/v1beta1, resource: tables, verb: GET, name: sba-charges, namespace: {{ $ns }}}
      - {id: heading, apiVersion: widgets.templates.krateo.io/v1beta1, resource: paragraphs, verb: GET, name: sba-heading-add-charge, namespace: {{ $ns }}}
      - {id: form, apiVersion: widgets.templates.krateo.io/v1beta1, resource: forms, verb: GET, name: sba-add-charge, namespace: {{ $ns }}}
      - {id: errors, apiVersion: widgets.templates.krateo.io/v1beta1, resource: alerts, verb: GET, name: sba-error-notice, namespace: {{ $ns }}}
---
apiVersion: widgets.templates.krateo.io/v1beta1
kind: Flex
metadata:
  name: sba-tab-tags
  namespace: {{ $ns }}
spec:
  keyExtras: {{ $keT }}
  apiRef:
    name: showback-tags-platform
    namespace: {{ $ns }}
  widgetData:
    allowedResources: [selects, tables, paragraphs, alerts]
    vertical: true
    gap: middle
    items: []
  widgetDataTemplate:
    # a failed read: the notice instead of the table (which would say "no rows" for data that was not read); no key picked: only the picker and a hint
    - forPath: items
      expression: '${ [ { resourceRefId: "pick" } ] + (if ((.errors // []) | length) > 0 then [ { resourceRefId: "errors" } ] elif (.tag // "") == "" then [ { resourceRefId: "hint" } ] else [ { resourceRefId: "table" } ] end) }'
  resourcesRefs:
    items:
      - {id: pick, apiVersion: widgets.templates.krateo.io/v1beta1, resource: selects, verb: GET, name: sba-tag, namespace: {{ $ns }}}
      - {id: hint, apiVersion: widgets.templates.krateo.io/v1beta1, resource: paragraphs, verb: GET, name: sba-heading-tags, namespace: {{ $ns }}}
      - {id: table, apiVersion: widgets.templates.krateo.io/v1beta1, resource: tables, verb: GET, name: sba-tags, namespace: {{ $ns }}}
      - {id: errors, apiVersion: widgets.templates.krateo.io/v1beta1, resource: alerts, verb: GET, name: sba-error-notice, namespace: {{ $ns }}}
---
apiVersion: widgets.templates.krateo.io/v1beta1
kind: Select
metadata:
  name: sba-tag
  namespace: {{ $ns }}
spec:
  keyExtras: {{ $keT }}
  apiRef:
    name: showback-tags-platform
    namespace: {{ $ns }}
  widgetData:
    name: tag
    prefix: Tag
    prefixKey: app.showback.admin.tags.key
    placeholder: Pick a tag key
    placeholderKey: app.showback.admin.tags.pick
    queryParam: tag
    allowClear: true
    size: middle
    options: []
  widgetDataTemplate:
    - forPath: options
      expression: '${ [ (.keys // [])[] | { label: ., value: . } ] }'
  resourcesRefs:
    items: []
---
apiVersion: widgets.templates.krateo.io/v1beta1
kind: Paragraph
metadata:
  name: sba-heading-tags
  namespace: {{ $ns }}
spec:
  keyExtras: {{ $keT }}
  widgetData:
    text: Pick a tag key to see what each of its values costs this month. The row "No tag" is what no value of that key explains.
    textKey: app.showback.admin.tags.hint
    level: 5
  resourcesRefs:
    items: []
---
apiVersion: widgets.templates.krateo.io/v1beta1
kind: Table
metadata:
  name: sba-tags
  namespace: {{ $ns }}
spec:
  keyExtras: {{ $keT }}
  apiRef:
    name: showback-tags-platform
    namespace: {{ $ns }}
  widgetData:
    allowedResources: []
    size: middle
    pagination:
      defaultPageSize: 10
      hideOnSinglePage: true
    columns:
      - valueKey: value
        title: Value
        titleKey: app.showback.admin.tags.value
      - valueKey: cost
        title: Cost (USD)
        titleKey: app.showback.common.cost
      - valueKey: share
        title: Share (%)
        titleKey: app.showback.admin.tags.share
    dataSource: []
  widgetDataTemplate:
    - forPath: dataSource
      expression: >-
        ${ {{ $defs }} [ (.rows // [])[] | [
             cell("value"; (if .untagged then "No tag" else .value end)),
             dec("cost"; .cost),
             dec("share"; .share)
           ] ] }
  resourcesRefs:
    items: []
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
    textKey: app.showback.admin.heading.add-charge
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
        titleKey: app.showback.common.tenant
      - valueKey: cost
        title: Month total (USD)
        titleKey: app.showback.admin.tenants.col.cost
      - valueKey: ai
        title: AI credit used (USD)
        titleKey: app.showback.admin.tenants.col.ai
      - valueKey: data
        title: Data
        titleKey: app.showback.admin.tenants.col.data
      - valueKey: unattributed
        title: Unattributed (last day)
        titleKey: app.showback.admin.tenants.col.unattributed
    dataSource: []
  widgetDataTemplate:
    - forPath: dataSource
      expression: >-
        ${ {{ $defs }} [ (.tenants // [])[] | [
             cell("tenant"; .tenant),
             { valueKey: "cost", kind: "jsonSchemaType", type: "decimal", decimalValue: (.cost | fix2) },
             { valueKey: "ai", kind: "jsonSchemaType", type: "decimal", decimalValue: (.aiUsed | fix2) },
             { valueKey: "data", kind: "tag", stringValue: (if .status == "fresh" then "Fresh" elif .status == "stale" then "Stale: " + (if .class == "" then "silent" else .class end) + " (" + (.staleFeeds | join(", ")) + ")" else "Not reported" end),
               stringValueKey: (if .status == "fresh" then "app.showback.admin.tenants.fresh" elif .status == "stale" then (if .class == "" then "app.showback.admin.tenants.stale-silent" else "app.showback.admin.tenants.stale" end) else "app.showback.admin.tenants.not-reported" end),
               stringValueParams: { class: .class, feeds: (.staleFeeds | join(", ")) }, color: (if .status == "fresh" then "success" elif .status == "stale" then "warning" else "gray" end) },
             (if .unattributed > 0 then { valueKey: "unattributed", kind: "tag", stringValue: ((.unattributed | tostring) + (if .unattributed == 1 then " line" else " lines" end)), stringValueKey: (if .unattributed == 1 then "app.showback.admin.tenants.line-one" else "app.showback.admin.tenants.line-other" end), stringValueParams: { count: .unattributed }, color: "warning" } else { valueKey: "unattributed", kind: "tag", stringValue: "None", stringValueKey: "app.showback.admin.tenants.none", color: "success" } end)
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
        titleKey: app.showback.admin.tab.prices
      - valueKey: currency
        title: Currency
        titleKey: app.showback.common.currency
      - valueKey: validFrom
        title: Valid from
        titleKey: app.showback.admin.prices.col.valid-from
      - valueKey: rows
        title: Prices
        titleKey: app.showback.admin.prices.col.rows
      - valueKey: loaded
        title: Loaded
        titleKey: app.showback.admin.prices.loaded
    dataSource: []
  widgetDataTemplate:
    - forPath: dataSource
      expression: >-
        ${ {{ $defs }} [ (.pricelists // [])[] | [
             cell("name"; .name),
             cell("currency"; .currency),
             cell("validFrom"; (.validFrom[0:10])),
             cell("rows"; .rows),
             { valueKey: "loaded", kind: "tag", stringValue: (if .loaded then "Loaded" else "Not loaded" end), stringValueKey: (if .loaded then "app.showback.admin.prices.loaded" else "app.showback.admin.prices.not-loaded" end), color: (if .loaded then "success" else "warning" end) }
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
        titleKey: app.showback.admin.meters.col.name
      - valueKey: metric
        title: Metric
        titleKey: app.showback.common.metric
      - valueKey: unit
        title: Unit
        titleKey: app.showback.common.unit
      - valueKey: resource
        title: Resource
        titleKey: app.showback.common.resource
      - valueKey: blueprints
        title: Blueprints
        titleKey: app.showback.admin.meters.col.blueprints
      - valueKey: watched
        title: Children watched
        titleKey: app.showback.admin.meters.col.watched
      - valueKey: observed
        title: Objects observed
        titleKey: app.showback.admin.meters.col.observed
      - valueKey: ready
        title: Ready
        titleKey: app.showback.common.ready
    dataSource: []
  widgetDataTemplate:
    - forPath: dataSource
      expression: >-
        ${ {{ $defs }} [ (.meters // [])[] | [
             cell("name"; .name),
             cell("metric"; .metric),
             cell("unit"; .unit),
             cell("resource"; .resource),
             (if .blueprints == "" then cell("blueprints"; "any") + { stringValueKey: "app.showback.admin.meters.any" } else cell("blueprints"; .blueprints) end),
             cell("watched"; .watched),
             cell("observed"; .observed),
             { valueKey: "ready", kind: "tag", stringValue: (if .ready == "True" then "Ready" elif .ready == "False" then "Not ready" else "Unknown" end), stringValueKey: (if .ready == "True" then "app.showback.common.ready" elif .ready == "False" then "app.showback.admin.meters.not-ready" else "app.showback.admin.meters.unknown" end), color: (if .ready == "True" then "success" elif .ready == "False" then "error" else "gray" end) }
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
        titleKey: app.showback.admin.charges.col.tenant
      - valueKey: composition
        title: Composition
        titleKey: app.showback.common.composition
      - valueKey: description
        title: Description
        titleKey: app.showback.common.description
      - valueKey: type
        title: Type
        titleKey: app.showback.common.type
      - valueKey: amount
        title: Amount
        titleKey: app.showback.admin.charges.col.amount
      - valueKey: validFrom
        title: From
        titleKey: app.showback.admin.charges.col.from
      - valueKey: validTo
        title: To
        titleKey: app.showback.admin.charges.col.to
      - valueKey: createdBy
        title: Created by
        titleKey: app.showback.admin.charges.col.created-by
      - valueKey: billedThrough
        title: Billed through
        titleKey: app.showback.admin.charges.col.billed-through
    dataSource: []
  widgetDataTemplate:
    - forPath: dataSource
      expression: >-
        ${ {{ $defs }} [ (.charges // [])[] | [
             cell("tenant"; .namespace),
             (if .composition == "" then cell("composition"; "whole tenant") + { stringValueKey: "app.showback.admin.charges.whole-tenant" } else cell("composition"; .composition) end),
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
  apiRef:
    name: showback-utilization-platform
    namespace: {{ $ns }}
  widgetData:
    allowedResources: [flexes, tables, paragraphs, alerts]
    vertical: true
    gap: middle
    items: []
  widgetDataTemplate:
    # a failed read of the samples: the notice instead of the tables (which would say "no rows" for data that was not read)
    - forPath: items
      expression: '${ [ { resourceRefId: "filters" } ] + (if ((.errors // []) | length) > 0 then [ { resourceRefId: "errors" } ] else [ { resourceRefId: "tenants" }, { resourceRefId: "heading" }, { resourceRefId: "compositions" } ] end) }'
  resourcesRefs:
    items:
      - {id: filters, apiVersion: widgets.templates.krateo.io/v1beta1, resource: flexes, verb: GET, name: sba-util-filters, namespace: {{ $ns }}}
      - {id: tenants, apiVersion: widgets.templates.krateo.io/v1beta1, resource: tables, verb: GET, name: sba-util-tenants, namespace: {{ $ns }}}
      - {id: heading, apiVersion: widgets.templates.krateo.io/v1beta1, resource: paragraphs, verb: GET, name: sba-heading-util-compositions, namespace: {{ $ns }}}
      - {id: compositions, apiVersion: widgets.templates.krateo.io/v1beta1, resource: tables, verb: GET, name: sba-util-compositions, namespace: {{ $ns }}}
      - {id: errors, apiVersion: widgets.templates.krateo.io/v1beta1, resource: alerts, verb: GET, name: sba-error-notice, namespace: {{ $ns }}}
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
    prefixKey: app.showback.admin.range.prefix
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
    # no placeholder: the frontend's own words, in the person's language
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
    prefixKey: app.showback.filter.tenant
    placeholder: All tenants
    placeholderKey: app.showback.usage.all-tenants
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
    textKey: app.showback.admin.heading.util-compositions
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
        titleKey: app.showback.common.tenant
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
             cell("tenant"; .tenant),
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
             cell("composition"; .composition),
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
          title: Tenant
          titleKey: app.showback.common.tenant
          description: Tenant namespace
          descriptionKey: app.showback.admin.form.help.tenant
          enum: []
        composition:
          type: string
          title: Composition
          titleKey: app.showback.common.composition
          description: Composition name in the tenant's cluster (empty charges the whole tenant)
          descriptionKey: app.showback.admin.form.help.composition
        description:
          type: string
          title: Description
          titleKey: app.showback.common.description
          description: What the charge is for
          descriptionKey: app.showback.admin.form.help.description
        type:
          type: string
          title: Type
          titleKey: app.showback.common.type
          description: Recurring is an amount per month, prorated by the hour; OneOff is billed once on the From date
          descriptionKey: app.showback.admin.form.help.type
          enum: [Recurring, OneOff]
          default: OneOff
        amount:
          type: string
          title: Amount
          titleKey: app.showback.admin.charges.col.amount
          description: Amount, a decimal number (for example 12.50)
          descriptionKey: app.showback.admin.form.help.amount
        currency:
          type: string
          title: Currency
          titleKey: app.showback.common.currency
          default: USD
        validFrom:
          type: string
          title: From
          titleKey: app.showback.admin.charges.col.from
          description: From, a date (YYYY-MM-DD). For a one-off charge, the charge date
          descriptionKey: app.showback.admin.form.help.valid-from
        validTo:
          type: string
          title: To
          titleKey: app.showback.admin.charges.col.to
          description: To, a date (YYYY-MM-DD), optional
          descriptionKey: app.showback.admin.form.help.valid-to
        reason:
          type: string
          title: Reason
          titleKey: app.showback.admin.form.label.reason
          description: Why the charge is made
          descriptionKey: app.showback.admin.form.help.reason
    optionLabels:
      - name: type
        options:
          - {value: Recurring, label: Recurring, labelKey: app.showback.admin.form.type.recurring}
          - {value: OneOff, label: OneOff, labelKey: app.showback.admin.form.type.one-off}
    submitActionId: create-charge
    actions:
      rest:
        - id: create-charge
          resourceRefId: charge-to-post
          type: rest
          successMessage: '${ "Charge " + .response.metadata.name + " created in " + .response.metadata.namespace }'
          successMessageKey: app.showback.admin.form.created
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
