{*
 Licensed to the Apache Software Foundation (ASF) under one
 or more contributor license agreements.  See the NOTICE file
 distributed with this work for additional information
 regarding copyright ownership.  The ASF licenses this file
 to you under the Apache License, Version 2.0 (the
 "License"); you may not use this file except in compliance
 with the License.  You may obtain a copy of the License at

   http://www.apache.org/licenses/LICENSE-2.0

 Unless required by applicable law or agreed to in writing,
 software distributed under the License is distributed on an
 "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY
 KIND, either express or implied.  See the License for the
 specific language governing permissions and limitations
 under the License.
*}

{{- define "operator.serviceAccountName" -}}
{{- print "doris-operator" }}
{{- end }}

{{- define "operator.container.name" -}}
{{- print "dorisoperator" }}
{{- end }}

{{- define "operator.namespace" -}}
{{ print .Release.Namespace }}
{{- end }}

{{- define "kube-doris.name" -}}
{{- print "doris" }}
{{- end }}

{{/*
doris operator image pull policy. An explicit dorisOperator.image.imagePullPolicy wins. Otherwise a moving tag that
ends with "latest" is pulled on every start, and a release tag or a digest uses the image already on the node.
*/}}
{{- define "operator.image.pullPolicy" -}}
{{- $image := .Values.dorisOperator.image -}}
{{- if $image.imagePullPolicy -}}
{{- $image.imagePullPolicy -}}
{{- else if hasSuffix "latest" (toString $image.tag) -}}
{{- print "Always" -}}
{{- else -}}
{{- print "IfNotPresent" -}}
{{- end -}}
{{- end }}

{{/*
doris operator pod default resource.
*/}}
{{- define "operator.default.resources" }}
    requests:
      cpu: 2
      memory: 4Gi
    limits:
      cpu: 2
      memory: 4Gi
{{- end }}

{{/*
cancle webhook set, webhook is deprecated.
*/}}
{{- define "webhook.enable" -}}
{{- print "false" }}
{{- end }}

{{/*
doris operator service name.
*/}}
{{- define "operator.serviceName" }}
{{- print "doris-operator-service" }}
{{- end }}

{{/* Keep the binding key in sync with resource.ReadManagementCSI. */}}
{{- define "operator.managementMount" -}}
{{- if not (has .kind (list "DorisCluster" "DorisDisaggregatedCluster")) -}}
{{- fail "managementBindings.kind must be DorisCluster or DorisDisaggregatedCluster" -}}
{{- end -}}
{{- if or (gt (len (default "" .namespace)) 63) (not (regexMatch "^[a-z0-9]([-a-z0-9]*[a-z0-9])?$" (default "" .namespace))) -}}
{{- fail "managementBindings.namespace must be a namespace name" -}}
{{- end -}}
{{- range $key := list "name" "authSecretProviderClass" "operatorSecretProviderClass" -}}
{{- $value := default "" (index $ $key) -}}
{{- if or (gt (len $value) 253) (not (regexMatch "^[a-z0-9]([-a-z0-9]*[a-z0-9])?([.][a-z0-9]([-a-z0-9]*[a-z0-9])?)*$" $value)) -}}
{{- fail (printf "managementBindings.%s must be a DNS subdomain" $key) -}}
{{- end -}}
{{- end -}}
{{- printf "/var/run/doris-operator/management/%s/%s/%s/%s" .kind .namespace .name .authSecretProviderClass -}}
{{- end -}}
