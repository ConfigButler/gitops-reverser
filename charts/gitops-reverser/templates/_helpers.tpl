{{/*
Expand the name of the chart.
*/}}
{{- define "gitops-reverser.name" -}}
{{- default .Chart.Name .Values.nameOverride | trunc 63 | trimSuffix "-" }}
{{- end }}

{{/*
Create a default fully qualified app name.
We truncate at 63 chars because some Kubernetes name fields are limited to this (by the DNS naming spec).
If release name contains chart name it will be used as a full name.
*/}}
{{- define "gitops-reverser.fullname" -}}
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
Create chart name and version as used by the chart label.
*/}}
{{- define "gitops-reverser.chart" -}}
{{- printf "%s-%s" .Chart.Name .Chart.Version | replace "+" "_" | trunc 63 | trimSuffix "-" }}
{{- end }}

{{/*
Common labels
*/}}
{{- define "gitops-reverser.labels" -}}
{{- if eq .Values.labels.managedBy "Helm" }}
helm.sh/chart: {{ include "gitops-reverser.chart" . }}
{{- end }}
{{ include "gitops-reverser.selectorLabels" . }}
{{- if .Chart.AppVersion }}
app.kubernetes.io/version: {{ .Chart.AppVersion | quote }}
{{- end }}
app.kubernetes.io/managed-by: {{ .Values.labels.managedBy | quote }}
{{- end }}

{{/*
Selector labels
*/}}
{{- define "gitops-reverser.selectorLabels" -}}
app.kubernetes.io/name: {{ include "gitops-reverser.name" . }}
app.kubernetes.io/instance: {{ .Release.Name }}
{{- end }}

{{/*
Create the name of the service account to use
*/}}
{{- define "gitops-reverser.serviceAccountName" -}}
{{- if .Values.serviceAccount.create }}
{{- default (include "gitops-reverser.fullname" .) .Values.serviceAccount.name }}
{{- else if .Values.serviceAccount.name }}
{{- .Values.serviceAccount.name }}
{{- else }}
{{- fail "serviceAccount.name must be set when serviceAccount.create=false" }}
{{- end }}
{{- end }}

{{/*
Create the name of the audit service.
*/}}
{{- define "gitops-reverser.auditServiceName" -}}
{{- printf "%s-audit" (include "gitops-reverser.fullname" .) | trunc 63 | trimSuffix "-" }}
{{- end }}

{{/*
Default Secret name for the audit root CA.
*/}}
{{- define "gitops-reverser.auditRootCASecretName" -}}
{{- .Values.servers.audit.tls.rootCA.secretNameOverride | default (printf "%s-audit-root-ca" (include "gitops-reverser.fullname" .)) -}}
{{- end }}

{{/*
Default Secret name for the audit server certificate.
*/}}
{{- define "gitops-reverser.auditServerSecretName" -}}
{{- .Values.servers.audit.tls.secretNameOverride | default (printf "%s-audit-server-cert" (include "gitops-reverser.fullname" .)) -}}
{{- end }}

{{/*
Default Secret name for the kube-apiserver audit client certificate.
*/}}
{{- define "gitops-reverser.auditClientSecretName" -}}
{{- .Values.servers.audit.tls.client.secretNameOverride | default (printf "%s-audit-client-cert" (include "gitops-reverser.fullname" .)) -}}
{{- end }}


{{/*
Name of the push receiver Service.
*/}}
{{- define "gitops-reverser.receiverServiceName" -}}
{{- printf "%s-receiver" (include "gitops-reverser.fullname" .) | trunc 63 | trimSuffix "-" }}
{{- end }}

{{/*
The --in-cluster-kube-providers value: the KubeProvider the chart renders, when it uses the
operator's own identity, and every entry of controllerManager.inClusterKubeProviders. Empty when
neither lists one.
*/}}
{{- define "gitops-reverser.inClusterKubeProviders" -}}
{{- $entries := list -}}
{{- if and .Values.kubeProvider.create (not .Values.kubeProvider.secretRef.name) -}}
{{- $entries = append $entries (printf "%s/%s" .Release.Namespace .Values.kubeProvider.name) -}}
{{- end -}}
{{- range .Values.controllerManager.inClusterKubeProviders -}}
{{- $entries = append $entries . -}}
{{- end -}}
{{- join "," (uniq $entries) -}}
{{- end }}

{{/*
The audit route of the KubeProvider the chart renders: <release namespace>.<name>, its default.
*/}}
{{- define "gitops-reverser.kubeProviderAuditRoute" -}}
{{- printf "%s.%s" .Release.Namespace .Values.kubeProvider.name -}}
{{- end }}

{{/*
"true" when cert-manager mints the audit ingress certificates: attribution is on, with audit TLS.
*/}}
{{- define "gitops-reverser.auditCertificates" -}}
{{- if and .Values.attribution.enabled .Values.certManager.enabled .Values.servers.audit.tls.certManager .Values.servers.audit.tls.enabled -}}
true
{{- end -}}
{{- end }}

{{/*
"true" when cert-manager mints folder-apply's serving certificate.
*/}}
{{- define "gitops-reverser.folderApplyCertificate" -}}
{{- if and .Values.folderApply.enabled .Values.folderApply.tls.enabled .Values.certManager.enabled -}}
true
{{- end -}}
{{- end }}

{{/*
folder-apply's name: its Deployment, ServiceAccount and Service. The name before the suffix is cut, never
the suffix: without it, they would be rendered over the operator's own. 50 leaves room for
"-folder-apply" in the 63 characters a Service name may have.
*/}}
{{- define "gitops-reverser.folderApplyName" -}}
{{- printf "%s-folder-apply" (include "gitops-reverser.fullname" . | trunc 50 | trimSuffix "-") }}
{{- end }}

{{/*
Where GitOps Reverser reaches folder-apply: its Service. The only place it sends its folder-apply token.
*/}}
{{- define "gitops-reverser.folderApplyURL" -}}
{{- printf "%s://%s.%s.svc:%d" (ternary "https" "http" .Values.folderApply.tls.enabled) (include "gitops-reverser.folderApplyName" .) .Release.Namespace (int .Values.folderApply.port) }}
{{- end }}

{{/*
folder-apply's pod labels: its own, so no selector of the operator's matches its pods. The name is cut
as folderApplyName's is, since a label value is 63 characters too.
*/}}
{{- define "gitops-reverser.folderApplySelectorLabels" -}}
app.kubernetes.io/name: {{ include "gitops-reverser.name" . | trunc 50 | trimSuffix "-" }}-folder-apply
app.kubernetes.io/instance: {{ .Release.Name }}
app.kubernetes.io/component: folder-apply
{{- end }}

{{/*
"true" when cert-manager mints the metrics serving certificate.
*/}}
{{- define "gitops-reverser.metricsCertificate" -}}
{{- if and .Values.certManager.enabled .Values.servers.metrics.tls.enabled .Values.servers.metrics.tls.certManager -}}
true
{{- end -}}
{{- end }}
