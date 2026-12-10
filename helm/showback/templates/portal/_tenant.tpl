{{/*
The objects of the tenant variant of the page for ONE tenant namespace: the widgets, and the namespaced Role and RoleBinding that
let that namespace's tenant user read them (the widgets by name and the one RESTAction; never a ClusterRole). Rendered by the
static path (page-tenant.yaml, per listed namespace) and by the GeneratingPolicy (tenant-page-generating-policy.yaml, with
placeholders), so the two cannot drift.
Call: include "showback.portal.tenantObjects" (dict "ns" <namespace> "user" <user> "root" $)
*/}}
{{- define "showback.portal.tenantObjects" -}}
{{- $ns := .ns -}}
{{ include "showback.portal.set" (dict "ns" $ns "mode" "tenant" "root" .root) }}
---
apiVersion: rbac.authorization.k8s.io/v1
kind: Role
metadata:
  name: showback-page-reader
  namespace: {{ .ns }}
  labels:
    {{- include "showback.labels" .root | nindent 4 }}
rules:
  - apiGroups: ["widgets.templates.krateo.io"]
    resources: ["flexes"]
    verbs: ["list"]
  - apiGroups: ["widgets.templates.krateo.io"]
    resources: ["flexes"]
    resourceNames: ["page-showback", "showback-filters"]
    verbs: ["get"]
  - apiGroups: ["widgets.templates.krateo.io"]
    resources: ["pageheaders"]
    resourceNames: ["showback-header"]
    verbs: ["get"]
  - apiGroups: ["widgets.templates.krateo.io"]
    resources: ["selects"]
    resourceNames: ["showback-month"]
    verbs: ["get"]
  - apiGroups: ["widgets.templates.krateo.io"]
    resources: ["paragraphs"]
    resourceNames: ["showback-heading-month", "showback-heading-chart", "showback-heading-usage"]
    verbs: ["get"]
  - apiGroups: ["widgets.templates.krateo.io"]
    resources: ["rows"]
    resourceNames: ["showback-tiles"]
    verbs: ["get"]
  - apiGroups: ["widgets.templates.krateo.io"]
    resources: ["cards"]
    resourceNames: ["showback-card-ai-cost", "showback-card-not-billed"]
    verbs: ["get"]
  - apiGroups: ["widgets.templates.krateo.io"]
    resources: ["statistics"]
    resourceNames: ["showback-ai-cost", "showback-not-billed"]
    verbs: ["get"]
  - apiGroups: ["widgets.templates.krateo.io"]
    resources: ["barcharts"]
    resourceNames: ["showback-cost-chart"]
    verbs: ["get"]
  - apiGroups: ["widgets.templates.krateo.io"]
    resources: ["tables"]
    resourceNames: ["showback-usage"]
    verbs: ["get"]
  - apiGroups: ["widgets.templates.krateo.io"]
    resources: ["results"]
    resourceNames: ["showback-empty"]
    verbs: ["get"]
  - apiGroups: ["templates.krateo.io"]
    resources: ["restactions"]
    resourceNames: ["showback-tenant"]
    verbs: ["get"]
---
apiVersion: rbac.authorization.k8s.io/v1
kind: RoleBinding
metadata:
  name: showback-page-reader
  namespace: {{ .ns }}
  labels:
    {{- include "showback.labels" .root | nindent 4 }}
roleRef:
  apiGroup: rbac.authorization.k8s.io
  kind: Role
  name: showback-page-reader
subjects:
  - apiGroup: rbac.authorization.k8s.io
    kind: User
    name: {{ .user | quote }}
{{- end }}
