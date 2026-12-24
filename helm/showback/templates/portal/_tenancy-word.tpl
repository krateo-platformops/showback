{{/*
  WHAT THE INSTALLATION CALLS ITS CUSTOMERS: "tenant" (the default, as always) or "organization" (a main platform, where each customer has a cluster
  of its own). One chart value, `tenancy.word`, the same name in every chart that draws such a text, so the installer sets it from one place.

  ONLY TEXTS CHANGE. Labels (krateo.io/tenant…), object names, addresses, parameters and catalog KEYS that name the thing stay as they are.
  The word is never put into a sentence by a placeholder, because Italian needs the article and the number with it ("le organizzazioni",
  "un’organizzazione"): every sentence that says "tenant" has a SECOND catalog key, `<key>-organization` (frontend ui/src/i18n, guarded by
  tenancyWord.test.ts), and the chart picks the key AND the English literal beside it, together, here.

    portal.tenancyWord                              "tenant" or "organization"; an unknown word FAILS the render, it never falls back silently
    portal.tenancyKey  (list . "app.x.y.z")         the catalog key for the word: "app.x.y.z" or "app.x.y.z-organization"
    portal.tenancyText (list . "Tenants" "Organizations")   the English literal for the word (the text beside the key; the fallback if the catalog lacks it)

  This file is BYTE-IDENTICAL in every chart that includes it (like _group-name.tpl); scripts/test-tenancy-word.py compares them.
*/}}
{{- define "portal.tenancyWord" -}}
{{- $word := (default dict .Values.tenancy).word | default "tenant" -}}
{{- if not (has $word (list "tenant" "organization")) -}}
{{- fail (printf "tenancy.word must be \"tenant\" or \"organization\", got %q" (toString $word)) -}}
{{- end -}}
{{- $word -}}
{{- end -}}
{{- define "portal.tenancyKey" -}}
{{- $ctx := index . 0 -}}{{- $key := index . 1 -}}
{{- if eq (include "portal.tenancyWord" $ctx) "organization" -}}{{ $key }}-organization{{- else -}}{{ $key }}{{- end -}}
{{- end -}}
{{- define "portal.tenancyText" -}}
{{- $ctx := index . 0 -}}
{{- if eq (include "portal.tenancyWord" $ctx) "organization" -}}{{ index . 2 }}{{- else -}}{{ index . 1 }}{{- end -}}
{{- end -}}
