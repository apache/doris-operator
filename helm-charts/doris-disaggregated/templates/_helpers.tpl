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

{{/*
cluster config
*/}}
{{- define "doris-disaggregated.name" -}}
{{- default .Chart.Name .Values.clusterName | trunc 63 | trimSuffix "-" }}
{{- end }}

{{/*
ms config part
*/}}
{{- define "ms.fdb.namespace" -}}
{{- default .Release.Namespace .Values.msSpec.fdb.namespace -}}
{{- end }}

{{- define "ms.fdb.configmap.name" -}}
{{ .Values.msSpec.fdb.fdbClusterName }}-config
{{- end }}

{{- define "ms.configmap.name" -}}
{{- print "ms-configmap" }}
{{- end }}

{{- define "ms.configmap.mountpath" -}}
{{- print "/etc/doris" -}}
{{- end }}


{{/*
fe config part
*/}}
{{- define "fe.electionnumber" -}}
{{- default 3 .Values.feSpec.electionNumber -}}
{{- end }}

{{- define "fe.configmap.name" -}}
{{- print "fe-configmap" }}
{{- end }}

{{- define "fe.configmap.mountpath" -}}
{{- print "/etc/doris" -}}
{{- end }}


{{/*
be config part
*/}}
{{/* ConfigMap names also serve as volume names (DNS labels of at most 63 characters). */}}
{{- define "be.configmap.name" -}}
be-configmap
{{- if .override -}}
{{- $id := printf "%s/%s" (include "doris-disaggregated.name" .root) .group -}}
-{{ .group | lower | replace "_" "-" | replace "." "-" | trunc 32 }}-{{ $id | sha256sum | trunc 16 }}
{{- end -}}
{{- end -}}

{{/* Render both the mounted file and its rollout digest from the same ordered settings. */}}
{{- define "doris-disaggregated.beConf" -}}
{{- $settings := dict
    "JAVA_OPTS_FOR_JDK_17" "-Xmx1024m -DlogPath=$LOG_DIR/jni.log -Xlog:gc*:$LOG_DIR/be.gc.log.$CUR_DATE:time,uptime:filecount=10,filesize=50M -Djavax.security.auth.useSubjectCredsOnly=false -Dsun.security.krb5.debug=true -Dsun.java.command=DorisBE -XX:-CriticalJNINatives -XX:+IgnoreUnrecognizedVMOptions --add-opens=java.base/java.lang=ALL-UNNAMED --add-opens=java.base/java.lang.invoke=ALL-UNNAMED --add-opens=java.base/java.lang.reflect=ALL-UNNAMED --add-opens=java.base/java.io=ALL-UNNAMED --add-opens=java.base/java.net=ALL-UNNAMED --add-opens=java.base/java.nio=ALL-UNNAMED --add-opens=java.base/java.util=ALL-UNNAMED --add-opens=java.base/java.util.concurrent=ALL-UNNAMED --add-opens=java.base/java.util.concurrent.atomic=ALL-UNNAMED --add-opens=java.base/sun.nio.ch=ALL-UNNAMED --add-opens=java.base/sun.nio.cs=ALL-UNNAMED --add-opens=java.base/sun.security.action=ALL-UNNAMED --add-opens=java.base/sun.util.calendar=ALL-UNNAMED --add-opens=java.security.jgss/sun.security.krb5=ALL-UNNAMED --add-opens=java.management/sun.management=ALL-UNNAMED"
    "file_cache_path" `[{"path":"/opt/apache-doris/be/file_cache","total_size":107374182400,"query_limit":107374182400}]`
    "storage_root_path" "/opt/apache-doris/be/storage" -}}
{{- range $layer := . -}}
  {{- if and (ne $layer nil) (not (kindIs "map" $layer)) -}}
    {{- fail "beConf must be a map of BE settings" -}}
  {{- end -}}
  {{- range $key, $value := $layer -}}
    {{- if not (regexMatch "^[a-zA-Z_][a-zA-Z0-9_]*$" $key) -}}
      {{- fail (printf "invalid beConf key %q" $key) -}}
    {{- end -}}
    {{- if eq $key "deploy_mode" -}}
      {{- fail "beConf.deploy_mode is managed by the BE entrypoint" -}}
    {{- end -}}
    {{- if or (eq $value nil) (kindIs "map" $value) (kindIs "slice" $value) (regexMatch "[\\r\\n]" (toString $value)) -}}
      {{- fail (printf "beConf.%s must be a single-line scalar" $key) -}}
    {{- end -}}
    {{- /* toString formats large integers such as 1073741824 in scientific notation. */ -}}
    {{- if not (kindIs "string" $value) -}}
      {{- $value = mustToJson $value -}}
    {{- end -}}
    {{- $_ := set $settings $key $value -}}
  {{- end -}}
{{- end -}}
# For jdk 17, this JAVA_OPTS will be used as default JVM options
JAVA_OPTS_FOR_JDK_17={{ $settings.JAVA_OPTS_FOR_JDK_17 | quote }}
{{- range $key, $value := omit $settings "JAVA_OPTS_FOR_JDK_17" }}
{{ $key }} = {{ $value }}
{{- end }}
{{- end -}}

{{- define "be.configmap.mountpath" -}}
{{- print "/etc/doris" -}}
{{- end }}

{{/* MS, FE and compute group fields all sit four spaces below the root. */}}
{{- define "doris-disaggregated.podFields" -}}
{{- with .systemInitialization }}
  {{- if hasKey . "resources" }}
    {{- fail "use systemInitialization.requests and systemInitialization.limits directly, without systemInitialization.resources" }}
  {{- end }}
{{- end }}
{{- if ne .enableDefaultAffinity nil }}
  {{- toYaml (dict "enableDefaultAffinity" .enableDefaultAffinity) | nindent 4 }}
{{- end }}
{{- range $key, $value := pick . "systemInitialization" "labels" "nodeSelector" "priorityClassName" "tolerations" "affinity" "initContainers" "extraVolumes" "extraVolumeMounts" }}
  {{- if $value }}
    {{- toYaml (dict $key $value) | nindent 4 }}
  {{- end }}
{{- end }}
{{- with .env }}
    envVars:
      {{- toYaml . | nindent 6 }}
{{- end }}
{{- end }}
