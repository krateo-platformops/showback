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
The window of the utilization reads. The Select of the page writes `range` (1h, 1d, 7d, 30d, or custom: "Own dates"); the RangePicker, which names no
query parameter of its own, writes `range=custom` and `from` and `to` as whole seconds since 1970. Only when `range` is custom are `from` and `to` used: they
become the RFC 3339 times the API expects (a value of up to ten digits is converted; anything else is passed on as it is, and the API refuses it, so
the page shows its error) and are @uri-encoded, so a value can never add a parameter (a tenant least of all). One of the two alone, or a `to` before the
`from`, is the API's refusal. custom with neither is the last day. Otherwise the range is one of the four presets, anything else (or none) is a day, and
`from` and `to` are ignored. $rg is the preset (or custom), $win the query fragment of the window.
*/}}
{{- define "showback.costs.rangePrelude" -}}
((.range // "") | tostring | if test("^(1h|1d|7d|30d|custom)$") then . else "1d" end) as $rg | ((.from // "") | tostring | if test("^[0-9]{1,10}$") then (tonumber | todate) else . end) as $wf | ((.to // "") | tostring | if test("^[0-9]{1,10}$") then (tonumber | todate) else . end) as $wt | (if $rg == "custom" and ($wf != "" or $wt != "") then "from=" + ($wf | @uri) + "&to=" + ($wt | @uri) elif $rg == "custom" then "range=1d" else "range=" + $rg end) as $win |
{{- end }}

{{/*
The tags the page selected, as $tk (the keys to group by) and $tf (the key:value pairs to keep): the two Selects each write one comma-joined
parameter. More than maxTags of either is $bad: none is sent and the page says so. Only what can be a tag key is taken as one: the API reads the
words "*" and "untagged" as something else, and their rows would not add up to the total. A tag value is free text: it is only ever sent @uri-encoded.
*/}}
{{- define "showback.costs.tenantTagPrelude" -}}
{{ include "showback.costs.splitDef" . }} def tagkey: . != "" and . != "untagged" and length <= 63 and (test("[^A-Za-z0-9._/-]") | not); def tagpair: split(":") | length > 1 and (.[0] | tagkey) and (.[1:] | join(":")) != ""; ((.tagKey // "") | splitl | map(select(tagkey)) | unique) as $tk0 | ((.tag // "") | splitl | map(select(tagpair)) | unique) as $tf0 | ((($tk0 | length) > {{ include "showback.costs.maxTags" . }}) or (($tf0 | length) > {{ include "showback.costs.maxTags" . }})) as $bad | (if $bad then [] else $tk0 end) as $tk | (if $bad then [] else $tf0 end) as $tf |
{{- end }}

{{/*
The query parameters of $tk and $tf, one term each. Written out and not joined in a loop: snowplow takes only the text written in a path (also in the
branch of an if) as part of the address, and escapes anything computed, such as a join, as ONE value. A joined "&tagKey=team" would end up inside the
value of the parameter before it.
*/}}
{{- define "showback.costs.tagQuery" -}}
{{- range $p := list (list "tagKey" "$tk") (list "tag" "$tf") }}{{ range $i := until (include "showback.costs.maxTags" $ | int) }}{{ if or $i (eq (index $p 0) "tag") }} + {{ end }}(if ({{ index $p 1 }} | length) > {{ $i }} then "&{{ index $p 0 }}=" + ({{ index $p 1 }}[{{ $i }}] | @uri) else "" end){{ end }}{{ end -}}
{{- end }}

{{/* Call: include "showback.costs.path" "rows|byComposition|compositions|feeds|credit|coverage|tags|byTag|items|resources|utilization|utilizationByComposition" */}}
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
{{- else if eq . "coverage" -}}
${ {{ include "showback.costs.monthPrelude" . | replace "\n" " " }} "/v1/coverage?tenant=__TENANT__&from=" + $r[0] + "T00:00:00Z&to=" + $r[1] + "T00:00:00Z" }
{{- else if eq . "tags" -}}
${ {{ include "showback.costs.monthPrelude" . | replace "\n" " " }} "/v1/tags?tenant=__TENANT__&from=" + $r[0] + "&to=" + $r[1] }
{{- else if eq . "byTag" -}}
${ {{ include "showback.costs.tenantTagPrelude" . | replace "\n" " " }} {{ include "showback.costs.monthPrelude" . | replace "\n" " " }} "/v1/showback?tenant=__TENANT__&granularity=monthly&from=" + $r[0] + "&to=" + $r[1] + {{ include "showback.costs.tagQuery" . }} }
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
{{- if eq . "costs" }}{{ $names = list "rows" "byComposition" "compositions" "feeds" "credit" "coverage" "tags" "byTag" }}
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
