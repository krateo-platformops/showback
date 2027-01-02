{{/*
Expand the name of the chart.
*/}}
{{- define "showback.name" -}}
{{- default .Chart.Name .Values.nameOverride | trunc 63 | trimSuffix "-" }}
{{- end }}

{{/*
Create a default fully qualified app name (63 char limit).
*/}}
{{- define "showback.fullname" -}}
{{- if .Values.fullnameOverride }}
{{- .Values.fullnameOverride | trunc 63 | trimSuffix "-" }}
{{- else }}
{{- $name := default .Chart.Name .Values.nameOverride }}
{{- if contains $name .Release.Name }}
{{- .Release.Name | trunc 63 | trimSuffix "-" }}
{{- else }}
{{- printf "%s-%s" .Release.Name $name | trunc 63 | trimSuffix "-" }}
{{- end }}
{{- end }}
{{- end }}

{{/*
Chart label value.
*/}}
{{- define "showback.chart" -}}
{{- printf "%s-%s" .Chart.Name .Chart.Version | replace "+" "_" | trunc 63 | trimSuffix "-" }}
{{- end }}

{{/*
Common labels.
*/}}
{{- define "showback.labels" -}}
helm.sh/chart: {{ include "showback.chart" . }}
{{ include "showback.selectorLabels" . }}
{{- if .Chart.AppVersion }}
app.kubernetes.io/version: {{ .Chart.AppVersion | quote }}
{{- end }}
app.kubernetes.io/managed-by: {{ .Release.Service }}
{{- end }}

{{/*
Selector labels.
*/}}
{{- define "showback.selectorLabels" -}}
app.kubernetes.io/name: {{ include "showback.name" . }}
app.kubernetes.io/instance: {{ .Release.Name }}
{{- end }}

{{/*
ServiceAccount name.
*/}}
{{- define "showback.serviceAccountName" -}}
{{- if .Values.serviceAccount.create }}
{{- default (include "showback.fullname" .) .Values.serviceAccount.name }}
{{- else }}
{{- default "default" .Values.serviceAccount.name }}
{{- end }}
{{- end }}

{{/*
Name of the Secret holding the ClickHouse password ("" if none configured).
*/}}
{{- define "showback.clickhouseSecretName" -}}
{{- if .Values.clickhouse.existingSecret }}
{{- .Values.clickhouse.existingSecret }}
{{- else if .Values.clickhouse.password }}
{{- printf "%s-clickhouse" (include "showback.fullname" .) }}
{{- end }}
{{- end }}

{{/*
Fail unless Kyverno's policy API is served (tenantView). Never skips silently.
*/}}
{{- define "showback.kyvernoGate" -}}
{{- if not (and (.Capabilities.APIVersions.Has "policies.kyverno.io/v1/GeneratingPolicy") (.Capabilities.APIVersions.Has "policies.kyverno.io/v1/ValidatingPolicy")) -}}
{{- fail "tenantView.enabled needs Kyverno serving policies.kyverno.io/v1 (GeneratingPolicy and ValidatingPolicy): install Kyverno first, or with helm template pass --api-versions policies.kyverno.io/v1/GeneratingPolicy --api-versions policies.kyverno.io/v1/ValidatingPolicy" -}}
{{- end -}}
{{- end }}

{{/*
The `template` of a GeneratingPolicy generate entry (interpolate: cel) for the objects of ONE tenant namespace.
Call: include "showback.generateTemplate" $docs, where $docs is the list of decoded objects rendered with the placeholders
__NS__ (the namespace) and __USER__ (the tenant user).

Why not json.unmarshal of the page as a CEL string: Kyverno charges every CEL evaluation of a background request to ONE budget
(3,000,000 units for the whole UpdateRequest, up to 100 namespaces), and parsing a 20 KB JSON string plus a string replace over
it costs ~277,000 units: the eleventh namespace of the request is refused ("cel: per-request cost budget exceeded") and nothing
is generated or put back for it. The template is parsed once, when the policy is compiled; per namespace Kyverno copies the static
tree and evaluates only the placeholders (`((object.metadata.name))`, `((variables.tenant))`), a few units each.
A placeholder is a value, never spliced text: a namespace or user cannot add a field. Literal `((` in the page (a jq expression) is
escaped as `\((`, the template's own escape, before the placeholders are put in. Needs Kyverno 1.19.0 or later (policies.kyverno.io/v1
`generate[].template`).
*/}}
{{- define "showback.generateTemplate" -}}
{{- $j := toJson . -}}
{{- $j = replace "((" `\\((` $j -}}
{{- $j = replace "__NS__" "((object.metadata.name))" $j -}}
{{- $j = replace "__USER__" "((variables.tenant))" $j -}}
{{- $out := list -}}
{{- range $d := fromJsonArray $j }}{{ $out = append $out (toYaml $d) }}{{ end -}}
{{- join "\n---\n" $out -}}
{{- end }}

{{/*
The access label of a tenant namespace. In a namespace that carries identity.krateo.io/access with the exact value "none" the Roles of
its user have no rules and no RoleBinding (showback.accessList); any other value, or no label, leaves access as it is.
*/}}
{{- define "showback.accessLabel" -}}identity.krateo.io/access{{- end }}

{{/*
Splits the objects of a tenant page (decoded, with the placeholders __NS__ and __USER__) into the Role and RoleBinding that give the
tenant's user access, and the rest (the widgets and RESTActions). Returns JSON: {"rest": [...], "access": [...]}.
Call: include "showback.partitionAccess" $docs | fromJson
*/}}
{{- define "showback.partitionAccess" -}}
{{- $rest := list -}}
{{- $access := list -}}
{{- range $d := . -}}
{{- if has $d.kind (list "Role" "RoleBinding") }}{{ $access = append $access $d }}{{ else }}{{ $rest = append $rest $d }}{{ end -}}
{{- end -}}
{{- dict "rest" $rest "access" $access | toJson -}}
{{- end }}

{{/*
A decoded value as a CEL literal, every value wrapped in dyn() so that maps and lists of mixed types type-check. The placeholder
strings __NS__ and __USER__ become the namespace's name and variables.tenant: values, never spliced text.
*/}}
{{- define "showback.celValue" -}}
{{- if kindIs "map" . -}}
{{- $p := list -}}
{{- range $k, $v := . }}{{ $p = append $p (printf "%s: %s" ($k | toJson) (include "showback.celValue" $v)) }}{{ end -}}
dyn({ {{- join ", " $p -}} })
{{- else if kindIs "slice" . -}}
{{- $p := list -}}
{{- range $v := . }}{{ $p = append $p (include "showback.celValue" $v) }}{{ end -}}
dyn([ {{- join ", " $p -}} ])
{{- else if kindIs "string" . -}}
{{- if eq . "__NS__" -}}dyn(string(object.metadata.name))
{{- else if eq . "__USER__" -}}dyn(variables.tenant)
{{- else if or (contains "__NS__" .) (contains "__USER__" .) -}}{{ fail (printf "a placeholder inside the text %q: only a whole value may be a placeholder" .) }}
{{- else -}}dyn({{ toJson . }})
{{- end -}}
{{- else -}}dyn({{ toJson . }})
{{- end -}}
{{- end }}

{{/*
The Role and RoleBinding of a tenant's user (decoded, with the placeholders) as a CEL list, for every policy that gives a tenant access. Four cases:
  a tenant's namespace               both
  a tenant's, access is "none"       the same Role WITHOUT RULES, no RoleBinding (variables.blocked)
  no tenant's, our Role is there     that Role without rules (variables.leftover)
  no tenant's, no such Role          nothing
The Role is emptied, never left out of the list: what is in the list is written at each change of the namespace, at each of Kyverno's passes and when its
controller starts, so the access ends whatever else is there. The RoleBinding is left out, because Kyverno puts back what is in the list: whoever ends a
person's access deletes every binding that names them and must find none afterwards. Every policy that makes a Role for a tenant takes its variables
(showback.accessVariables) and its list from here.
Call: include "showback.accessList" $docs
*/}}
{{- define "showback.accessList" -}}
{{- $items := list -}}
{{- $roles := list -}}
{{- range $d := . -}}
{{- if eq $d.kind "Role" -}}
{{- $p := list -}}
{{- range $k, $v := $d }}{{ $p = append $p (printf "%s: %s%s" ($k | toJson) (eq $k "rules" | ternary "variables.blocked ? dyn([]) : " "") (include "showback.celValue" $v)) }}{{ end -}}
{{- $roles = append $roles (printf "dyn({%s})" (join ", " $p)) -}}
{{- $items = append $items (last $roles) -}}
{{- else -}}
{{- $items = append $items (include "showback.celValue" $d) -}}
{{- end -}}
{{- end -}}
variables.isTenant ? (variables.blocked ? [{{ first $roles }}] : [{{ join ", " $items }}]) : (variables.leftover ? [{{ first $roles }}] : [])
{{- end }}

{{/*
What the policies that give a tenant access know of the namespace. `object` is the namespace as it was when the change was made; these read it as it is
when the objects are written (`now`), so the order in which changes are worked off doesn't matter. A namespace that is gone, is being deleted or was made
again under the same name is no tenant's, and nothing is written there. These policies look at every namespace, with no selector and no condition on
labels: one that has lost its label is looked at too, so that its Role is emptied. `leftover` is the Role of this very policy for this
very namespace (Kyverno's own labels say so); a Role of somebody else with the same name is not touched. Needs `get` on namespaces and on roles for
Kyverno's background controller (kyverno-rbac.yaml, charges-kyverno-rbac.yaml).
Call: include "showback.accessVariables" (dict "policy" $name "docs" $docs)
*/}}
{{- define "showback.accessVariables" -}}
{{- $roles := list -}}
{{- range $d := .docs }}{{ if eq $d.kind "Role" }}{{ $roles = append $roles $d.metadata.name }}{{ end }}{{ end -}}
{{- if ne (len $roles) 1 }}{{ fail (printf "%s: a policy that gives access makes exactly one Role, not %d" .policy (len $roles)) }}{{ end -}}
- name: now
  expression: 'dyn(resource.Get("v1", "namespaces", "", object.metadata.name))'
- name: stands
  expression: >-
    variables.now != null && !has(variables.now.metadata.deletionTimestamp)
    && string(variables.now.metadata.uid) == string(object.metadata.uid)
- name: isTenant
  expression: >-
    variables.stands
    && variables.now.metadata.?labels[?"krateo.io/tenant"].orValue("") == "true"
    && variables.now.metadata.?labels[?"krateo.io/tenant-user"].orValue("") != ""
- name: tenant
  expression: 'variables.isTenant ? string(variables.now.metadata.labels["krateo.io/tenant-user"]) : ""'
- name: blocked
  expression: '!variables.isTenant || variables.now.metadata.?labels[?"{{ include "showback.accessLabel" . }}"].orValue("") == "none"'
- name: role
  expression: 'dyn(resource.Get("rbac.authorization.k8s.io/v1", "roles", object.metadata.name, {{ first $roles | toJson }}))'
- name: leftover
  expression: >-
    variables.stands && !variables.isTenant && variables.role != null
    && variables.role.metadata.?labels[?"app.kubernetes.io/managed-by"].orValue("") == "kyverno"
    && variables.role.metadata.?labels[?"generate.kyverno.io/policy-name"].orValue("") == {{ .policy | toJson }}
    && variables.role.metadata.?labels[?"generate.kyverno.io/trigger-uid"].orValue("") == string(object.metadata.uid)
{{- end }}

{{/*
In-cluster URL of the showback Service.
*/}}
{{- define "showback.url" -}}
{{- printf "http://%s.%s.svc:%v" (include "showback.fullname" .) .Release.Namespace .Values.service.port -}}
{{- end }}

{{/*
Loader names.
*/}}
{{- define "showback.loaderName" -}}
{{- printf "%s-pricelist-loader" (include "showback.fullname" .) | trunc 63 | trimSuffix "-" -}}
{{- end }}
{{- define "showback.loaderUser" -}}
{{- printf "system:serviceaccount:%s:%s" .Release.Namespace (include "showback.loaderName" .) -}}
{{- end }}

{{/*
AUTH_WRITERS as JSON: auth.writers, plus the price-list loader (admin, no sources) when it is enabled
and not already listed. With the loader off this is exactly auth.writers.
*/}}
{{- define "showback.writers" -}}
{{- $w := .Values.auth.writers | default list -}}
{{- if .Values.priceList.load.enabled -}}
{{- $u := include "showback.loaderUser" . -}}
{{- $found := false -}}
{{- range $w }}{{ if eq .user $u }}{{ $found = true }}{{ end }}{{ end -}}
{{- if not $found -}}
{{- $w = append $w (dict "user" $u "sources" (list) "admin" true) -}}
{{- end -}}
{{- end -}}
{{- $w | toJson -}}
{{- end }}

{{/*
Pod template of the price-list loader. Called with a dict: root (the chart context) and cm (the
ConfigMap name). The inline list's hash and the revision are annotations, so they change the Job name.
*/}}
{{- define "showback.loaderPod" -}}
{{- $r := .root -}}
{{- $l := $r.Values.priceList.load -}}
metadata:
  labels:
    app.kubernetes.io/name: showback-pricelist-loader
  annotations:
    showback.krateo.io/pricelist-sha256: {{ $l.inline | toJson | sha256sum | quote }}
    showback.krateo.io/revision: {{ $l.revision | quote }}
spec:
  restartPolicy: Never
  serviceAccountName: {{ include "showback.loaderName" $r }}
  automountServiceAccountToken: false
  {{- with $r.Values.imagePullSecrets }}
  imagePullSecrets:
    {{- toYaml . | nindent 4 }}
  {{- end }}
  securityContext:
    runAsNonRoot: true
    runAsUser: 100
    seccompProfile:
      type: RuntimeDefault
  containers:
    - name: load
      image: {{ $l.image | quote }}
      command: [sh, -ec]
      args:
        - >-
          curl -sS --fail-with-body --retry 30 --retry-all-errors --retry-delay 5
          -X POST -H 'Content-Type: application/json'
          -H "Authorization: Bearer $(cat /var/run/secrets/showback/token)"
          --data-binary @/pricelist/pricelist.json "$SHOWBACK_URL/v1/pricelists"
      env:
        - name: SHOWBACK_URL
          value: {{ include "showback.url" $r | quote }}
      volumeMounts:
        - name: pricelist
          mountPath: /pricelist
          readOnly: true
        - name: showback-token
          mountPath: /var/run/secrets/showback
          readOnly: true
      securityContext:
        allowPrivilegeEscalation: false
        readOnlyRootFilesystem: true
        capabilities:
          drop: [ALL]
      resources:
        requests: {cpu: 10m, memory: 16Mi}
        limits: {cpu: 100m, memory: 64Mi}
  volumes:
    - name: pricelist
      configMap:
        name: {{ .cm }}
    # The Job's own projected token (audience = auth.audience): automountServiceAccountToken stays off.
    - name: showback-token
      projected:
        sources:
          - serviceAccountToken:
              audience: {{ $r.Values.auth.audience | quote }}
              expirationSeconds: 3600
              path: token
{{- end }}

{{/*
The portal page set needs the showback namespace and endpoint Secret that tenantView renders, and the
guard policy that fences them. Fail rather than render widgets over a RESTAction that cannot resolve.
*/}}
{{- define "showback.portal.gate" -}}
{{- if not .Values.tenantView.enabled -}}
{{- fail "portal.enabled needs tenantView.enabled: the page reads showback through the showback endpoint Secret and the guard policy that tenantView renders" -}}
{{- end -}}
{{- range .Values.portal.admin.groups -}}
{{- if or (hasPrefix "system:" .) (contains "*" .) -}}
{{- fail (printf "portal.admin.groups: %q is refused (system:* groups and * are never granted the page)" .) -}}
{{- end -}}
{{- end -}}
{{- end }}

{{/*
The jq template snowplow evaluates at /call for the generated RESTAction showback-tenant (a CEL string: the tenant is
spliced in as a literal, from the namespace label). The generating policy and the guard policy BOTH include this, so the two
can never differ. The query is: the tenant first and only once (every extra is @uri-encoded, so none can add a tenant
parameter), then granularity, from, to, blueprint, metric, tagKey, tagValue. `month` (YYYY-MM) is turned into from and
to, with granularity daily unless one is asked for; with no month, no from/to and no granularity the query is this month,
daily. `month=*` (a cleared Select) means no month filter: no from/to, monthly. A malformed month is not used. There must be no single quote in the jq text (the CEL string is single-quoted).
*/}}
{{- define "showback.tenantPath" -}}
'${ def nxt($m): ($m[0:4] | tonumber) as $y | ($m[5:7] | tonumber) as $n | (if $n == 12 then [$y + 1, 1] else [$y, $n + 1] end) | (.[0] | tostring) + "-" + (if .[1] < 10 then "0" else "" end) + (.[1] | tostring) + "-01"; . as $in | (($in.month // "") | tostring | if test("^[0-9]{4}-(0[1-9]|1[0-2])$") then . elif . == "*" then "*" elif (($in.from // "") == "" and ($in.to // "") == "" and ($in.granularity // "") == "") then (now | strftime("%Y-%m")) else "" end) as $m | (if $m == "" then [(.from // ""), (.to // "")] elif $m == "*" then ["", ""] else [($m + "-01"), nxt($m)] end) as $r | (if (.granularity // "") != "" then .granularity elif ($m != "" and $m != "*") then "daily" else "monthly" end) as $g | "/v1/showback?tenant=' + variables.tenant + '" + "&granularity=" + ($g | tostring | @uri) + "&from=" + ($r[0] | tostring | @uri) + "&to=" + ($r[1] | tostring | @uri) + "&blueprint=" + ((.blueprint // "") | tostring | @uri) + "&metric=" + ((.metric // "") | tostring | @uri) + "&tagKey=" + ((.tagKey // "") | tostring | @uri) + "&tagValue=" + ((.tagValue // "") | tostring | @uri) }'
{{- end }}

{{/*
The usage of a page row, from the usage, usageUnit and usageState of the API rows it is made of.
  usum:            an array of API rows -> {u, uu, us}: the sum and its unit, or no sum and why (us: ok | unit-not-set | mixed-units |
                   not-available). One row without a figure leaves the page row without: a partial sum would look like the whole.
  uwhy(k; $month): the cell k when there is no sum ($month: the row is a month, not a day);
  uname(k):        the cell k with the unit; a unit with a text key carries it.
  uprice:          an amount per unit, up to six decimals, never rounded to 0.
No single quote may appear (the tenant filters are single-quoted CEL strings).
*/}}
{{- define "showback.usageSum" -}}
def usum: if length == 1 then .[0] | {u: (.usage // 0), uu: (.usageUnit // ""), us: (.usageState // "unit-not-set")} else (map(.usageState // "unit-not-set") | unique) as $s | (map(.usageUnit // "") | unique) as $u | if any($s[]; . == "not-available") then {u: null, uu: "", us: "not-available"} elif any($s[]; . == "unit-not-set") then {u: null, uu: "", us: "unit-not-set"} elif $s == ["ok"] and ($u | length) == 1 then {u: (map(.usage // 0) | add), uu: $u[0], us: "ok"} else {u: null, uu: "", us: "mixed-units"} end end;
{{- end }}
{{- define "showback.usageCells" -}}
def uwhy(k; $month): { valueKey: k, kind: "jsonSchemaType", type: "string", color: "gray" } + (if .us == "not-available" and $month then { stringValue: "not complete for this month", stringValueKey: "app.showback.usage.not-available-month" } elif .us == "not-available" then { stringValue: "not available for this day", stringValueKey: "app.showback.usage.not-available-day" } elif .us == "mixed-units" then { stringValue: "different units", stringValueKey: "app.showback.usage.different-units" } else { stringValue: "unit not set", stringValueKey: "app.showback.usage.unit-not-set" } end);
def uprice: (. * 1000000 | round) as $n | if $n == 0 and . > 0 then "< 0.000001" else ((if $n < 0 then -$n else $n end) as $a | (if $n < 0 then "-" else "" end) + (($a / 1000000 | floor) | tostring) + "." + (($a % 1000000 | tostring) | ("000000" + .)[-6:]) | sub("0+$"; "") | sub("[.]$"; "")) end;
({ "core-hours": "app.showback.usage.unit-core-hours", "GiB-hours": "app.showback.usage.unit-gib-hours", "MiB-hours": "app.showback.usage.unit-mib-hours", "instance-hours": "app.showback.usage.unit-instance-hours", "floating-IP-hours": "app.showback.usage.unit-floating-ip-hours", "composition-hours": "app.showback.usage.unit-composition-hours", "compositions": "app.showback.usage.unit-compositions" }) as $unitKeys | def uname(k): (.uu // "") as $u | $unitKeys[$u] as $key | if $key then { valueKey: k, kind: "jsonSchemaType", type: "string", stringValue: $u, stringValueKey: $key } else { valueKey: k, kind: "jsonSchemaType", type: "string", stringValue: $u } end;
{{- end }}

{{/*
jq definitions shared by the platform RESTAction and the generated tenant one, so both pages shape rows the same way:
  dlabel($m): the chart's day label ("1 Dec"), or "Dec 2026" when the rows are monthly (month=*);
  days:  the daily rows of the month, each with its `day` label, oldest first (the chart);
  agg:   the month's table, one row per month x tenant x blueprint x metric x currency (quantity and cost summed),
         the AI-cost row (_gateway / llm_cost_usd) first. Monthly is a view over daily, so it is summed here.
No single quote may appear (the tenant filter is a single-quoted CEL string).
*/}}
{{- define "showback.shapeDefs" -}}
def mshort: ["Jan","Feb","Mar","Apr","May","Jun","Jul","Aug","Sep","Oct","Nov","Dec"];
def mlab($p): mshort[($p[5:7] | tonumber) - 1];
def dlabel($m; $p): if $m == "*" then mlab($p) + " " + $p[0:4] else (($p[8:10] | tonumber) | tostring) + " " + mlab($p) end;
def r6: ((. * 1000000 | round) / 1000000);
{{ include "showback.usageSum" . }}
def days($m): [ (.showback.items // [])[] | . + { day: dlabel($m; .period) } ] | sort_by(.period);
def agg: [ (.showback.items // [])[] ] | group_by([.period[0:7], .tenant, .blueprint, .metric, .currency]) | map(usum as $us | { period: (.[0].period[0:7] + "-01T00:00:00Z"), org: .[0].org, tenant: .[0].tenant, blueprint: .[0].blueprint, metric: .[0].metric, currency: .[0].currency, quantity: (map(.quantity) | add | r6), cost: (map(.cost) | add | r6), u: (if $us.us == "ok" then ($us.u | r6) else null end), uu: $us.uu, us: $us.us }) | sort_by([ (if (.blueprint == "_gateway" and .metric == "llm_cost_usd") then 0 else 1 end), .tenant, .blueprint, .metric, .period ]);
{{- end }}

{{/*
Fail unless Kyverno serves the policy kinds the Charge policies use. Never skips silently.
*/}}
{{- define "showback.chargesKyvernoGate" -}}
{{- range $k := list "ValidatingPolicy" "MutatingPolicy" "GeneratingPolicy" -}}
{{- if not ($.Capabilities.APIVersions.Has (printf "policies.kyverno.io/v1/%s" $k)) -}}
{{- fail (printf "compositionShowback.charges.policies.enabled needs Kyverno serving policies.kyverno.io/v1 %s: install Kyverno first, or with helm template pass --api-versions policies.kyverno.io/v1/ValidatingPolicy --api-versions policies.kyverno.io/v1/MutatingPolicy --api-versions policies.kyverno.io/v1/GeneratingPolicy" $k) -}}
{{- end -}}
{{- end -}}
{{- end }}

{{/*
The groups that administer Charges, as a CEL list literal: compositionShowback.admin.groups plus system:masters (cluster admins).
*/}}
{{- define "showback.chargeAdminGroups" -}}
{{- $g := concat (.Values.compositionShowback.admin.groups | default list) (list "system:masters") | uniq -}}
{{- toJson $g -}}
{{- end }}

{{/*
The objects of the tenant's read access to its Charges for ONE tenant namespace (placeholders __NS__ and __USER__ in the policy).
Call: include "showback.charges.tenantObjects" (dict "ns" <namespace> "user" <user> "root" $)
*/}}
{{- define "showback.charges.tenantObjects" -}}
apiVersion: rbac.authorization.k8s.io/v1
kind: Role
metadata:
  name: showback-charges-reader
  namespace: {{ .ns }}
  labels:
    {{- include "showback.labels" .root | nindent 4 }}
rules:
  - apiGroups: ["showback.krateo.io"]
    resources: ["charges"]
    verbs: ["get", "list"]
---
apiVersion: rbac.authorization.k8s.io/v1
kind: RoleBinding
metadata:
  name: showback-charges-reader
  namespace: {{ .ns }}
  labels:
    {{- include "showback.labels" .root | nindent 4 }}
roleRef:
  apiGroup: rbac.authorization.k8s.io
  kind: Role
  name: showback-charges-reader
subjects:
  - apiGroup: rbac.authorization.k8s.io
    kind: User
    name: {{ .user | quote }}
{{- end }}
