{{/*
The composition-level pages: what the tenant RESTActions read, in ONE place, so the generating policy (which writes them) and the guard
policy (which only admits exactly these) can never differ. Every path is a jq template snowplow evaluates at /call, with the literal
__TENANT__ where the tenant goes. The tenant comes first and only once; every request extra is @uri-encoded or matched against a
fixed pattern, so none can add a tenant parameter. No single quote and no backslash may appear (the guard carries them as CEL strings).
*/}}

{{/* The month of the page (a malformed or missing one is this month) as $m, and its first and next first day as $r. */}}
{{- define "showback.costs.monthPrelude" -}}
def nxt($m): ($m[0:4] | tonumber) as $y | ($m[5:7] | tonumber) as $n | (if $n == 12 then [$y + 1, 1] else [$y, $n + 1] end) | (.[0] | tostring) + "-" + (if .[1] < 10 then "0" else "" end) + (.[1] | tostring) + "-01"; ((.month // "") | tostring | if test("^[0-9]{4}-(0[1-9]|1[0-2])$") then . else (now | strftime("%Y-%m")) end) as $m | [($m + "-01"), nxt($m)] as $r |
{{- end }}

{{/*
The window of the utilization reads. `from` and `to` (the RangePicker of the page writes them, RFC 3339) are passed to the API unchanged but
@uri-encoded, so a value can never add a parameter (a tenant least of all); the API validates them and the page shows its error. When either
is set they win over `range` (the API ignores a range next to both). Otherwise the range is one of the four presets, anything else (or none) is
a day: the Select of the page writes `range`. $rg is the preset, $win the query fragment of the window.
*/}}
{{- define "showback.costs.rangePrelude" -}}
((.range // "") | tostring | if test("^(1h|1d|7d|30d)$") then . else "1d" end) as $rg | ((.from // "") | tostring) as $wf | ((.to // "") | tostring) as $wt | (if $wf != "" or $wt != "" then "from=" + ($wf | @uri) + "&to=" + ($wt | @uri) else "range=" + $rg end) as $win |
{{- end }}

{{/* Call: include "showback.costs.path" "rows|byComposition|compositions|feeds|credit|items|resources|utilization|utilizationByComposition" */}}
{{- define "showback.costs.path" -}}
{{- if eq . "rows" -}}
${ {{ include "showback.costs.monthPrelude" . | replace "\n" " " }} "/v1/showback?tenant=__TENANT__&granularity=monthly&from=" + $r[0] + "&to=" + $r[1] }
{{- else if eq . "byComposition" -}}
${ {{ include "showback.costs.monthPrelude" . | replace "\n" " " }} "/v1/showback?tenant=__TENANT__&granularity=monthly&from=" + $r[0] + "&to=" + $r[1] + "&tagKey=composition_id" }
{{- else if eq . "compositions" -}}
/v1/resources?tenant=__TENANT__&type=composition
{{- else if eq . "feeds" -}}
/v1/feeds?tenant=__TENANT__
{{- else if eq . "credit" -}}
/v1/credit?tenant=__TENANT__
{{- else if eq . "budgets" -}}
/v1/budgets?tenant=__TENANT__
{{- else if eq . "items" -}}
${ {{ include "showback.costs.monthPrelude" . | replace "\n" " " }} "/v1/composition-items?tenant=__TENANT__&composition_id=" + ((.composition // "") | tostring | @uri) + "&from=" + $r[0] + "&to=" + $r[1] }
{{- else if eq . "resources" -}}
${ "/v1/resources?tenant=__TENANT__&composition_id=" + ((.composition // "") | tostring | @uri) }
{{- else if eq . "utilization" -}}
${ {{ include "showback.costs.rangePrelude" . | replace "\n" " " }} "/v1/utilization?tenant=__TENANT__&series=false&" + $win }
{{- else if eq . "utilizationByComposition" -}}
${ {{ include "showback.costs.rangePrelude" . | replace "\n" " " }} "/v1/utilization?tenant=__TENANT__&by=composition&" + $win }
{{- else -}}
{{- fail (printf "showback.costs.path: unknown path %q" .) -}}
{{- end -}}
{{- end }}

{{/* A CEL list literal of the paths of one RESTAction (costs | composition), with the tenant spliced in: the guard's allow-list. */}}
{{- define "showback.costs.pathsCEL" -}}
{{- $names := list -}}
{{- if eq . "costs" }}{{ $names = list "rows" "byComposition" "compositions" "feeds" "credit" }}
{{- else if eq . "composition" }}{{ $names = list "items" "resources" "compositions" }}
{{- else if eq . "utilization" }}{{ $names = list "utilization" "utilizationByComposition" "compositions" }}
{{- else if eq . "budgets" }}{{ $names = list "budgets" }}
{{- else }}{{ fail (printf "showback.costs.pathsCEL: unknown set %q" .) }}{{ end -}}
[{{ range $i, $n := $names }}{{ if $i }}, {{ end }}'{{ include "showback.costs.path" $n }}'{{ end }}].map(p, p.replace('__TENANT__', variables.tenant))
{{- end }}

{{/* The portal.composition gate: what the pages read must exist. */}}
{{- define "showback.costs.gate" -}}
{{- if not .Values.portal.enabled -}}
{{- fail "portal.composition.enabled needs portal.enabled" -}}
{{- end -}}
{{- if not .Values.tenantView.enabled -}}
{{- fail "portal.composition.enabled needs tenantView.enabled: the pages read showback through the showback endpoint Secret and the guard policy" -}}
{{- end -}}
{{- if not .Values.compositionShowback.enabled -}}
{{- fail "portal.composition.enabled needs compositionShowback.enabled: the admin page lists the MeterDefinition, PriceList and Charge resources, and the tenant page reads the composition ledger" -}}
{{- end -}}
{{- end }}

{{/* True ("true") when the composition pages are on. */}}
{{- define "showback.costs.on" -}}
{{- if .Values.portal.composition.enabled -}}true{{- end -}}
{{- end }}
