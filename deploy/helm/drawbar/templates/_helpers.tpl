{{- define "drawbar.serviceAccountName" -}}
{{- if .Values.serviceAccount.name }}
{{- .Values.serviceAccount.name }}
{{- else }}
{{- printf "%s" (include "drawbar.fullname" .) }}
{{- end }}
{{- end }}

{{- /*
The job pods' ServiceAccount: jobServiceAccount.name, else "<fullname>-job"
when the chart creates it, else empty (the job namespace's default account,
whose imagePullSecrets every job pod would inherit).
*/ -}}
{{- define "drawbar.jobServiceAccountName" -}}
{{- if .Values.jobServiceAccount.name -}}
{{- .Values.jobServiceAccount.name -}}
{{- else if .Values.jobServiceAccount.create -}}
{{- printf "%s-job" (include "drawbar.fullname" .) -}}
{{- end -}}
{{- end -}}

{{- define "drawbar.fullname" -}}
{{- if .Values.fullnameOverride }}
{{- .Values.fullnameOverride | trunc 63 | trimSuffix "-" }}
{{- else }}
{{- printf "%s-%s" .Release.Name "runner" | trunc 63 | trimSuffix "-" }}
{{- end }}
{{- end }}

{{- /*
The controller image, also injected into job pods as the setup-shim image.
repository:tag, or repository:tag@digest when image.digest is set. The tag
defaults to the chart's appVersion, which CI sets to the image built from the
same commit.
*/ -}}
{{- define "drawbar.image" -}}
{{- $tag := .Values.image.tag | default .Chart.AppVersion | toString -}}
{{- if .Values.image.digest -}}
{{- if not (hasPrefix "sha256:" .Values.image.digest) -}}
{{- fail (printf "image.digest %q must start with sha256:" .Values.image.digest) -}}
{{- end -}}
{{- printf "%s:%s@%s" .Values.image.repository $tag .Values.image.digest -}}
{{- else -}}
{{- printf "%s:%s" .Values.image.repository $tag -}}
{{- end -}}
{{- end -}}

{{- define "drawbar.registrationSecretName" -}}
{{- if .Values.server.registrationSecret -}}
{{- .Values.server.registrationSecret -}}
{{- else if .Values.server.registrationToken -}}
{{- printf "%s-registration" (include "drawbar.fullname" .) -}}
{{- end -}}
{{- end -}}

{{- /*
Where the controller writes the key it signs job cache tokens with, and
marks them revoked; mounted read-only into the cache container.
*/ -}}
{{- define "drawbar.cacheAuthDir" -}}
/run/drawbar/cache-auth
{{- end -}}

{{- define "drawbar.cacheClaimName" -}}
{{- .Values.cache.existingClaim | default (printf "%s-cache" (include "drawbar.fullname" .)) -}}
{{- end -}}

{{- define "drawbar.jobNamespace" -}}
{{- if .Values.runner.jobNamespace }}
{{- .Values.runner.jobNamespace }}
{{- else }}
{{- .Release.Namespace }}
{{- end }}
{{- end }}

{{- /*
The namespace for jobs with a moby/buildkit service (#18):
runner.buildkitJobNamespace, else the job namespace.
*/ -}}
{{- define "drawbar.buildkitJobNamespace" -}}
{{- .Values.runner.buildkitJobNamespace | default (include "drawbar.jobNamespace" .) -}}
{{- end -}}

{{- /*
Every namespace job pods run in, as a JSON list: the job namespace, then the
BuildKit one when it differs. Per-namespace objects (the jobs Role, the job
ServiceAccount, quotas, LimitRange, NetworkPolicy) range over it.
*/ -}}
{{- define "drawbar.jobNamespaces" -}}
{{- $ns := list (include "drawbar.jobNamespace" .) -}}
{{- $bk := include "drawbar.buildkitJobNamespace" . -}}
{{- if not (has $bk $ns) }}{{- $ns = append $ns $bk -}}{{- end -}}
{{- range .Values.runner.legacyJobNamespaces -}}
{{- if has . $ns -}}
{{- fail (printf "runner.legacyJobNamespaces: %q is a namespace jobs run in" .) -}}
{{- end -}}
{{- end -}}
{{- toJson $ns -}}
{{- end -}}

{{- /*
Convert runner.shutdownTimeout (Go duration string) to integer seconds and
add a 5-second buffer for the kubelet's SIGKILL after drain completes.
Supports a single-unit suffix: "Ns", "Nm", or "Nh". Mixed forms ("1h30m")
are accepted by the controller's time.ParseDuration but not by this helper —
use seconds (e.g. "5400s" for 1.5h) for compound durations.
*/ -}}
{{- define "drawbar.shutdownGraceSeconds" -}}
{{- $d := .Values.runner.shutdownTimeout | default "60s" | toString -}}
{{- $unit := $d | trimAll "0123456789" -}}
{{- $n := $d | trimSuffix $unit | int -}}
{{- $secs := 0 -}}
{{- if eq $unit "s" }}{{- $secs = $n -}}
{{- else if eq $unit "m" }}{{- $secs = mul $n 60 -}}
{{- else if eq $unit "h" }}{{- $secs = mul $n 3600 -}}
{{- else }}{{- fail (printf "runner.shutdownTimeout %q: unsupported unit %q (use Ns, Nm, or Nh)" $d $unit) -}}
{{- end -}}
{{- add $secs 5 -}}
{{- end -}}

{{- /*
The Secret the controller keeps its runner registration in. The deployment
passes it as --secret-name and the credentials Role grants access to it alone,
so both must come from here.
*/ -}}
{{- define "drawbar.credentialsSecretName" -}}
{{- printf "%s-credentials" (include "drawbar.fullname" .) -}}
{{- end -}}
