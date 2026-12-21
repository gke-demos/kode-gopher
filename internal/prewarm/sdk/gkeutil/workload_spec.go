/*
Copyright 2026 Google LLC

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package gkeutil

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/url"
	"regexp"
	"sort"
	"strings"
	"time"
	"unicode"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
)

const (
	revisionAnnotation    = "deployment.kubernetes.io/revision"
	changeCauseAnnotation = "kubernetes.io/change-cause"
	limitRangerAnnotation = "kubernetes.io/limit-ranger"

	// maxValueBytes caps one template value or annotation as shown.
	// Diffs compare full values, so a change past the cut still shows.
	maxValueBytes = 160
	// maxArgBytes is the longest command or args string shown verbatim;
	// longer ones (inline scripts) show as their size and hash.
	maxArgBytes = 120
	// maxEnv caps the env vars listed per container.
	maxEnv = 60
	// maxTemplateEntries caps the flattened template as shown.
	maxTemplateEntries = 250
	// maxAnnotations caps the annotations shown per object.
	maxAnnotations = 30
)

func ts(t metav1.Time) string {
	if t.IsZero() {
		return ""
	}
	return t.UTC().Format(time.RFC3339)
}

func intOrStr(v *intstr.IntOrString) string {
	if v == nil {
		return "default"
	}
	return v.String()
}

func condString(typ, status, reason, msg string, at metav1.Time) string {
	s := typ + "=" + status
	if reason != "" {
		s += " " + reason
	}
	if msg != "" {
		s += ": " + truncateUTF8(maskInlineSecrets(msg), 200)
	}
	if !at.IsZero() {
		s += " (" + ts(at) + ")"
	}
	return s
}

func hashOf(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:8])
}

// compactAnnotations drops last-applied snapshots, masks values the way
// env literals are masked, caps each value and the count.
func compactAnnotations(in map[string]string) map[string]string {
	ann := stripAppliedAnnotations(in)
	if len(ann) == 0 {
		return nil
	}
	keys := make([]string, 0, len(ann))
	for k := range ann {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	out := make(map[string]string, min(len(keys), maxAnnotations+1))
	for i, k := range keys {
		if i == maxAnnotations {
			out["..."] = fmt.Sprintf("+%d more annotations", len(keys)-i)
			break
		}
		v := Redacted
		if !isValueCredentialKey("annotations", k) {
			v = literalValue(k, in[k])
		}
		out[k] = truncateUTF8(v, maxValueBytes)
	}
	return out
}

// flatValue is one flattened template entry: what is shown, and a hash
// of the full unmasked value that only diffs compare.
type flatValue struct {
	show, sum string
}

// flatTemplate is a pod template as "path" -> value, the form both
// WorkloadSpec.Template and revision diffs use.
type flatTemplate map[string]flatValue

func (f flatTemplate) put(k, show, raw string) {
	if show == "" && raw == "" {
		return
	}
	f[k] = flatValue{show: show, sum: hashOf(raw)}
}

func (f flatTemplate) str(k, v string) { f.put(k, v, v) }

func (f flatTemplate) json(k string, v any) {
	raw, err := json.Marshal(v)
	if err != nil || string(raw) == "null" || string(raw) == "{}" {
		return
	}
	f.str(k, string(raw))
}

// display is the template as returned: values cut to maxValueBytes,
// at most maxTemplateEntries entries.
func (f flatTemplate) display() map[string]string {
	keys := make([]string, 0, len(f))
	for k := range f {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	out := make(map[string]string, min(len(keys), maxTemplateEntries+1))
	for i, k := range keys {
		if i == maxTemplateEntries {
			out["..."] = fmt.Sprintf("+%d more entries", len(keys)-i)
			break
		}
		out[k] = truncateUTF8(f[k].show, maxValueBytes)
	}
	return out
}

func flattenTemplate(t *corev1.PodTemplateSpec) flatTemplate {
	f := flatTemplate{}
	for k, v := range t.Labels {
		if k != "pod-template-hash" && k != "controller-revision-hash" {
			f.str("labels."+k, v)
		}
	}
	for k, v := range stripAppliedAnnotations(t.Annotations) {
		show := Redacted
		if !isValueCredentialKey("annotations", k) {
			show = literalValue(k, v)
		}
		f.put("annotations."+k, show, v)
	}
	flattenPodSpec(f, &t.Spec)
	for i := range t.Spec.InitContainers {
		flattenContainer(f, "initContainers["+t.Spec.InitContainers[i].Name+"]", &t.Spec.InitContainers[i])
	}
	for i := range t.Spec.Containers {
		flattenContainer(f, "containers["+t.Spec.Containers[i].Name+"]", &t.Spec.Containers[i])
	}
	return f
}

func flattenPodSpec(f flatTemplate, s *corev1.PodSpec) {
	f.str("serviceAccountName", s.ServiceAccountName)
	f.str("priorityClassName", s.PriorityClassName)
	f.str("runtimeClassName", ptrStr(s.RuntimeClassName))
	f.str("schedulerName", s.SchedulerName)
	f.str("dnsPolicy", string(s.DNSPolicy))
	f.str("restartPolicy", string(s.RestartPolicy))
	if s.TerminationGracePeriodSeconds != nil {
		f.str("terminationGracePeriodSeconds", fmt.Sprint(*s.TerminationGracePeriodSeconds))
	}
	if s.HostNetwork {
		f.str("hostNetwork", "true")
	}
	if s.HostPID {
		f.str("hostPID", "true")
	}
	for k, v := range s.NodeSelector {
		f.str("nodeSelector."+k, v)
	}
	f.json("tolerations", s.Tolerations)
	f.json("affinity", s.Affinity)
	f.json("topologySpreadConstraints", s.TopologySpreadConstraints)
	f.json("securityContext", s.SecurityContext)
	f.json("dnsConfig", s.DNSConfig)
	f.json("hostAliases", s.HostAliases)
	if r := s.Resources; r != nil {
		flattenResources(f, "resources", *r)
	}
	for _, v := range s.Volumes {
		f.json("volumes."+v.Name, v.VolumeSource)
	}
}

func ptrStr(p *string) string {
	if p == nil {
		return ""
	}
	return *p
}

func flattenContainer(f flatTemplate, p string, c *corev1.Container) {
	f.str(p+".image", c.Image)
	f.str(p+".imagePullPolicy", string(c.ImagePullPolicy))
	f.put(p+".command", argsSummary(c.Command), strings.Join(c.Command, "\x00"))
	f.put(p+".args", argsSummary(c.Args), strings.Join(c.Args, "\x00"))
	f.str(p+".workingDir", c.WorkingDir)
	if c.RestartPolicy != nil {
		f.str(p+".restartPolicy", string(*c.RestartPolicy))
	}
	var ports []string
	for _, pt := range c.Ports {
		ports = append(ports, fmt.Sprintf("%s:%d/%s", pt.Name, pt.ContainerPort, pt.Protocol))
	}
	f.str(p+".ports", strings.Join(ports, ","))
	for i, e := range c.Env {
		if i == maxEnv {
			var rest []string
			for _, r := range c.Env[i:] {
				rest = append(rest, r.Name+"="+r.Value)
			}
			f.put(p+".env", fmt.Sprintf("+%d more env vars", len(c.Env)-i), strings.Join(rest, "\x00"))
			break
		}
		raw := e.Value
		if e.ValueFrom != nil {
			raw = envValue(e)
		}
		f.put(p+".env."+e.Name, envValue(e), raw)
	}
	for i, ef := range c.EnvFrom {
		f.str(fmt.Sprintf("%s.envFrom[%d]", p, i), envFromSource(ef))
	}
	flattenResources(f, p+".resources", c.Resources)
	f.str(p+".livenessProbe", probeSummary(c.LivenessProbe))
	f.str(p+".readinessProbe", probeSummary(c.ReadinessProbe))
	f.str(p+".startupProbe", probeSummary(c.StartupProbe))
	if lc := c.Lifecycle; lc != nil {
		f.str(p+".lifecycle.postStart", handlerSummary(lc.PostStart))
		f.str(p+".lifecycle.preStop", handlerSummary(lc.PreStop))
	}
	for _, vm := range c.VolumeMounts {
		v := vm.MountPath
		if vm.SubPath != "" {
			v += " subPath=" + vm.SubPath
		}
		if vm.ReadOnly {
			v += " ro"
		}
		f.str(p+".volumeMounts."+vm.Name, v)
	}
	f.json(p+".securityContext", c.SecurityContext)
}

func flattenResources(f flatTemplate, p string, r corev1.ResourceRequirements) {
	for k, q := range r.Requests {
		f.str(p+".requests."+string(k), q.String())
	}
	for k, q := range r.Limits {
		f.str(p+".limits."+string(k), q.String())
	}
}

var reMySQLClient = regexp.MustCompile(`(?i)mysql`)

// argsSummary shows a command or args list with credentials masked
// (flags, key=value pairs, secret-shaped tokens, mysql's -p) and long
// strings (inline scripts) replaced by their size and hash.
func argsSummary(args []string) string {
	if len(args) == 0 {
		return ""
	}
	cp := append([]string(nil), args...)
	if reMySQLClient.MatchString(strings.Join(cp, " ")) {
		for i := 0; i < len(cp); i++ {
			switch {
			case cp[i] == "-p" && i+1 < len(cp):
				cp[i+1] = Redacted
				i++
			case strings.HasPrefix(cp[i], "-p") && len(cp[i]) > 2:
				cp[i] = "-p" + Redacted
			}
		}
	}
	scrubArgStrings(cp)
	for i, a := range cp {
		if len(a) > maxArgBytes {
			cp[i] = fmt.Sprintf("<%d bytes sha256:%s>", len(a), hashOf(a)[:8])
			continue
		}
		cp[i] = maskTokens(a)
	}
	return strings.Join(cp, " ")
}

func envFromSource(ef corev1.EnvFromSource) string {
	switch {
	case ef.ConfigMapRef != nil:
		return ef.Prefix + "configmap:" + ef.ConfigMapRef.Name
	case ef.SecretRef != nil:
		return ef.Prefix + "secret:" + ef.SecretRef.Name
	}
	return "?"
}

// envValue is how an env var shows: references by source, literals
// masked by literalValue.
func envValue(e corev1.EnvVar) string {
	if vf := e.ValueFrom; vf != nil {
		switch {
		case vf.SecretKeyRef != nil:
			return "secret:" + vf.SecretKeyRef.Name + "/" + vf.SecretKeyRef.Key
		case vf.ConfigMapKeyRef != nil:
			return "configmap:" + vf.ConfigMapKeyRef.Name + "/" + vf.ConfigMapKeyRef.Key
		case vf.FieldRef != nil:
			return "field:" + vf.FieldRef.FieldPath
		case vf.ResourceFieldRef != nil:
			return "resource:" + vf.ResourceFieldRef.Resource
		}
		return "valueFrom"
	}
	if e.Value == "" {
		return `""`
	}
	return literalValue(e.Name, e.Value)
}

// credentialNameParts are name fragments whose values are redacted
// outright, a wider net than isValueCredentialKey.
var credentialNameParts = []string{
	"pass", "pwd", "secret", "token", "key", "credential", "cred", "auth",
	"cert", "private", "signature", "salt", "cookie", "session", "dsn", "bearer",
}

// credentialNameTokens are whole name segments (split on _ - . /) that
// mark a credential where a substring match would be too broad.
var credentialNameTokens = map[string]bool{"pw": true, "pin": true, "otp": true, "jwt": true, "sig": true, "hmac": true}

func credentialName(name string) bool {
	ln := strings.ToLower(name)
	for _, part := range credentialNameParts {
		if strings.Contains(ln, part) {
			return true
		}
	}
	for _, tok := range strings.FieldsFunc(ln, func(r rune) bool { return strings.ContainsRune("_-./", r) }) {
		if credentialNameTokens[tok] {
			return true
		}
	}
	return false
}

// literalValue shows a literal named name: redacted when the name looks
// like a credential, else with credentials inside it masked (URL
// userinfo, query and secret-shaped path segments, key=value pairs,
// Bearer tokens, DSN passwords, secret-shaped tokens).
func literalValue(name, val string) string {
	if credentialName(name) || strings.Contains(val, "-----BEGIN") {
		return Redacted
	}
	if !strings.ContainsAny(val, " \t\n") {
		if u, err := url.Parse(val); err == nil && u.Scheme != "" && u.Host != "" {
			return urlValue(u)
		}
	}
	return maskTokens(maskInlineSecrets(val))
}

var reToken = regexp.MustCompile(`[^\s"',;()\[\]{}]+`)

// maskTokens replaces each secret-shaped token of s.
func maskTokens(s string) string {
	return reToken.ReplaceAllStringFunc(s, func(tok string) string {
		if k, v, ok := strings.Cut(tok, "="); ok && secretShaped(v) {
			return k + "=" + Redacted
		}
		if secretShaped(tok) {
			return Redacted
		}
		return tok
	})
}

// urlValue keeps a URL's scheme, host and path, and redacts userinfo,
// the query and secret-shaped path segments.
func urlValue(u *url.URL) string {
	cp := *u
	if cp.User != nil {
		cp.User = url.User(Redacted)
	}
	if cp.RawQuery != "" {
		cp.RawQuery = Redacted
	}
	cp.Fragment = ""
	segs := strings.Split(cp.Path, "/")
	for i, s := range segs {
		if secretShaped(s) {
			segs[i] = Redacted
		}
	}
	cp.Path, cp.RawPath = strings.Join(segs, "/"), ""
	return cp.String()
}

// secretShaped says whether a token looks like a generated credential:
// a long unbroken token with three character classes, or a long
// base64/hex run with both letters and digits.
func secretShaped(v string) bool {
	if len(v) < 16 || strings.ContainsAny(v, " \t") || v == Redacted {
		return false
	}
	var lower, upper, digit, other bool
	b64 := true
	for _, r := range v {
		switch {
		case unicode.IsLower(r):
			lower = true
		case unicode.IsUpper(r):
			upper = true
		case unicode.IsDigit(r):
			digit = true
		default:
			if !strings.ContainsRune("._-:/,=@", r) {
				other = true
			}
			if !strings.ContainsRune("+/=_-", r) {
				b64 = false
			}
		}
	}
	classes := 0
	for _, c := range []bool{lower, upper, digit, other} {
		if c {
			classes++
		}
	}
	if classes >= 3 {
		return true
	}
	return b64 && digit && (lower || upper) && len(v) >= 24
}

// pathValue masks a probe or hook path's query.
func pathValue(p string) string {
	if before, _, ok := strings.Cut(p, "?"); ok {
		return before + "?" + Redacted
	}
	return p
}

func handlerSummary(h *corev1.LifecycleHandler) string {
	if h == nil {
		return ""
	}
	switch {
	case h.HTTPGet != nil:
		return fmt.Sprintf("httpGet %s:%s%s", h.HTTPGet.Scheme, h.HTTPGet.Port.String(), pathValue(h.HTTPGet.Path))
	case h.TCPSocket != nil:
		return "tcp " + h.TCPSocket.Port.String()
	case h.Exec != nil:
		return "exec " + argsSummary(h.Exec.Command)
	case h.Sleep != nil:
		return fmt.Sprintf("sleep %ds", h.Sleep.Seconds)
	}
	return "?"
}

func probeSummary(p *corev1.Probe) string {
	if p == nil {
		return ""
	}
	var h string
	switch {
	case p.HTTPGet != nil:
		h = fmt.Sprintf("httpGet %s:%s%s", p.HTTPGet.Scheme, p.HTTPGet.Port.String(), pathValue(p.HTTPGet.Path))
	case p.TCPSocket != nil:
		h = "tcp " + p.TCPSocket.Port.String()
	case p.GRPC != nil:
		h = fmt.Sprintf("grpc %d", p.GRPC.Port)
	case p.Exec != nil:
		h = "exec " + argsSummary(p.Exec.Command)
	}
	return fmt.Sprintf("%s delay=%ds period=%ds timeout=%ds failure=%d success=%d",
		h, p.InitialDelaySeconds, p.PeriodSeconds, p.TimeoutSeconds, p.FailureThreshold, p.SuccessThreshold)
}

// templateHash fingerprints a whole pod template (hash labels left
// out), so a change in a field the flattening doesn't list is still
// reported.
func templateHash(t *corev1.PodTemplateSpec) string {
	cp := t.DeepCopy()
	delete(cp.Labels, "pod-template-hash")
	delete(cp.Labels, "controller-revision-hash")
	raw, err := json.Marshal(cp)
	if err != nil {
		return ""
	}
	return hashOf(string(raw))
}

// diffTemplates lists what changed from prev to next: "+path=value",
// "-path", "path: old -> new". Full values are compared; the shown
// values are cut to maxValueBytes.
func diffTemplates(prev, next flatTemplate) []string {
	show := func(v flatValue) string { return truncateUTF8(v.show, maxValueBytes) }
	var out []string
	for k, nv := range next {
		pv, ok := prev[k]
		switch {
		case !ok:
			out = append(out, "+"+k+"="+show(nv))
		case pv.sum != nv.sum:
			out = append(out, k+": "+show(pv)+" -> "+show(nv))
		}
	}
	for k := range prev {
		if _, ok := next[k]; !ok {
			out = append(out, "-"+k)
		}
	}
	sort.Strings(out)
	return out
}
