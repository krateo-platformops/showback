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
