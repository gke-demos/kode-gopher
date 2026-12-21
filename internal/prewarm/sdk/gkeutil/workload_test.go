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
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	autoscalingv2 "k8s.io/api/autoscaling/v2"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	discoveryv1 "k8s.io/api/discovery/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"
)

var wlT0 = time.Date(2026, 12, 20, 14, 0, 0, 0, time.UTC)

func at(min int) metav1.Time { return metav1.NewTime(wlT0.Add(time.Duration(min) * time.Minute)) }

func ptr[T any](v T) *T { return &v }

func rl(kv ...string) corev1.ResourceList {
	out := corev1.ResourceList{}
	for i := 0; i+1 < len(kv); i += 2 {
		out[corev1.ResourceName(kv[i])] = resource.MustParse(kv[i+1])
	}
	return out
}

func podTemplate(app string, ct corev1.Container) corev1.PodTemplateSpec {
	return corev1.PodTemplateSpec{
		ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{"app": app}},
		Spec:       corev1.PodSpec{Containers: []corev1.Container{ct}},
	}
}

func deployment(name string, replicas int32, rev string, tmpl corev1.PodTemplateSpec) *appsv1.Deployment {
	return &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "ns", UID: types.UID("uid-" + name),
			CreationTimestamp: at(0), Annotations: map[string]string{revisionAnnotation: rev}},
		Spec: appsv1.DeploymentSpec{
			Replicas: ptr(replicas), Selector: &metav1.LabelSelector{MatchLabels: tmpl.Labels}, Template: tmpl,
		},
	}
}

func replicaSet(d *appsv1.Deployment, hash string, rev int, created metav1.Time, cause string, tmpl corev1.PodTemplateSpec) *appsv1.ReplicaSet {
	t := *tmpl.DeepCopy()
	t.Labels = map[string]string{"app": tmpl.Labels["app"], "pod-template-hash": hash}
	ann := map[string]string{revisionAnnotation: fmt.Sprint(rev)}
	if cause != "" {
		ann[changeCauseAnnotation] = cause
	}
	return &appsv1.ReplicaSet{
		ObjectMeta: metav1.ObjectMeta{Name: d.Name + "-" + hash, Namespace: "ns", UID: types.UID("uid-rs-" + hash),
			CreationTimestamp: created, Labels: t.Labels, Annotations: ann,
			OwnerReferences: []metav1.OwnerReference{{Kind: "Deployment", Name: d.Name, UID: d.UID, Controller: ptr(true)}}},
		Spec: appsv1.ReplicaSetSpec{Replicas: ptr(int32(1)), Template: t},
	}
}

func podOf(rs *appsv1.ReplicaSet, suffix string, started metav1.Time, ct corev1.Container) *corev1.Pod {
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: rs.Name + "-" + suffix, Namespace: "ns", Labels: rs.Spec.Template.Labels,
			CreationTimestamp: started,
			OwnerReferences:   []metav1.OwnerReference{{Kind: "ReplicaSet", Name: rs.Name, UID: rs.UID, Controller: ptr(true)}}},
		Spec: corev1.PodSpec{Containers: []corev1.Container{ct}, NodeName: "node-1"},
		Status: corev1.PodStatus{Phase: corev1.PodRunning, StartTime: &started,
			ContainerStatuses: []corev1.ContainerStatus{{Name: ct.Name, Ready: true,
				State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{StartedAt: started}}}}},
	}
}

func event(kind, name, reason, msg string, count int32, first, last metav1.Time) *corev1.Event {
	return &corev1.Event{
		ObjectMeta:     metav1.ObjectMeta{Name: fmt.Sprintf("%s.%s.%d.%x", name, reason, last.Unix(), sha256.Sum256([]byte(msg))), Namespace: "ns"},
		InvolvedObject: corev1.ObjectReference{Kind: kind, Name: name, Namespace: "ns"},
		Reason:         reason, Message: msg, Type: corev1.EventTypeNormal, Count: count,
		FirstTimestamp: first, LastTimestamp: last,
	}
}

func managed(manager string, op metav1.ManagedFieldsOperationType, sub string, when metav1.Time, fields string) metav1.ManagedFieldsEntry {
	return metav1.ManagedFieldsEntry{Manager: manager, Operation: op, Subresource: sub, Time: &when,
		FieldsType: "FieldsV1", FieldsV1: metav1.NewFieldsV1(fields)}
}

func bundleJSON(t *testing.T, b *WorkloadBundle) string {
	t.Helper()
	raw, err := json.Marshal(b)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	return string(raw)
}

func hasLine(lines []string, subs ...string) bool {
	for _, l := range lines {
		ok := true
		for _, s := range subs {
			ok = ok && strings.Contains(l, s)
		}
		if ok {
			return true
		}
	}
	return false
}

func noLogs() WorkloadOption { return WithLogs(0, 0) }

// The cpu-default shape: a LimitRange added to the namespace gives pods
// created after it a CPU limit their template never declared.
func TestWorkloadLimitRangeDefaultLimit(t *testing.T) {
	ct := corev1.Container{Name: "api", Image: "pricing:4.6.1",
		Resources: corev1.ResourceRequirements{Requests: rl("cpu", "20m", "memory", "48Mi")}}
	tmpl := podTemplate("pricing-api", ct)
	d := deployment("pricing-api", 2, "2", tmpl)
	old := ct
	old.Image = "pricing:4.6.0"
	rs1 := replicaSet(d, "aaa", 1, at(0), "4.6.0", podTemplate("pricing-api", old))
	rs2 := replicaSet(d, "bbb", 2, at(5), "4.6.1: structured JSON logs", tmpl)
	admitted := ct
	admitted.Resources = corev1.ResourceRequirements{Requests: rl("cpu", "20m", "memory", "48Mi"), Limits: rl("cpu", "100m", "memory", "256Mi")}
	p1 := podOf(rs2, "x1", at(5), admitted)
	p1.Annotations = map[string]string{limitRangerAnnotation: "LimitRanger plugin set: cpu, memory limit for container api"}
	p2 := podOf(rs2, "x2", at(6), admitted)
	lr := &corev1.LimitRange{
		ObjectMeta: metav1.ObjectMeta{Name: "container-defaults", Namespace: "ns", CreationTimestamp: at(2)},
		Spec: corev1.LimitRangeSpec{Limits: []corev1.LimitRangeItem{{Type: corev1.LimitTypeContainer,
			Default: rl("cpu", "100m", "memory", "256Mi"), DefaultRequest: rl("cpu", "50m", "memory", "64Mi")}}},
	}
	cs := fake.NewClientset(d, rs1, rs2, p1, p2, lr)

	b, err := Workload(context.Background(), cs, "ns", "deployment", "pricing-api", noLogs())
	if err != nil {
		t.Fatal(err)
	}
	if len(b.Resources) != 1 {
		t.Fatalf("effective resources: %+v", b.Resources)
	}
	e := b.Resources[0]
	if got := e.Limits["cpu"]; got.Value != "100m" || got.Source != "limitrange:container-defaults" {
		t.Errorf("effective cpu limit = %+v, want 100m from limitrange:container-defaults", got)
	}
	if got := e.Requests["cpu"]; got.Value != "20m" || got.Source != "declared" {
		t.Errorf("effective cpu request = %+v, want declared 20m (a declared request beats the default)", got)
	}
	if len(b.Pods) != 2 || !hasLine(b.Pods[0].Containers[0].InjectedResources, "limits.cpu=100m") ||
		!hasLine(b.Pods[0].Containers[0].InjectedResources, "set by LimitRanger") {
		t.Errorf("pod injected resources: %+v", b.Pods)
	}
	if !hasLine(b.Observations, "2 of 2 pods", "limits.cpu=100m", "LimitRange container-defaults (created 2026-12-20T14:02:00Z)",
		`the first revision created after it is 2 (created 2026-12-20T14:05:00Z, change-cause "4.6.1: structured JSON logs")`) {
		t.Errorf("observations miss the injected limit: %q", b.Observations)
	}
	if len(b.Revisions) != 2 || !b.Revisions[1].Current || b.Revisions[1].ChangeCause != "4.6.1: structured JSON logs" {
		t.Fatalf("revisions: %+v", b.Revisions)
	}
	if want := []string{"containers[api].image: pricing:4.6.0 -> pricing:4.6.1"}; strings.Join(b.Revisions[1].Changes, "|") != want[0] {
		t.Errorf("revision 2 changes = %q, want %q", b.Revisions[1].Changes, want)
	}
}

func TestEffectiveResourcesPrecedence(t *testing.T) {
	lrA := corev1.LimitRange{ObjectMeta: metav1.ObjectMeta{Name: "a"}, Spec: corev1.LimitRangeSpec{Limits: []corev1.LimitRangeItem{
		{Type: corev1.LimitTypePod, Max: rl("cpu", "4")},
		{Type: corev1.LimitTypeContainer, Default: rl("cpu", "300m")},
	}}}
	lrB := corev1.LimitRange{ObjectMeta: metav1.ObjectMeta{Name: "b"}, Spec: corev1.LimitRangeSpec{Limits: []corev1.LimitRangeItem{
		{Type: corev1.LimitTypeContainer, Default: rl("cpu", "1", "memory", "1Gi"), Max: rl("ephemeral-storage", "2Gi")},
	}}}
	tmpl := corev1.PodTemplateSpec{Spec: corev1.PodSpec{
		InitContainers: []corev1.Container{{Name: "init"}},
		Containers: []corev1.Container{{Name: "app", Resources: corev1.ResourceRequirements{
			Limits: rl("memory", "512Mi")}}},
	}}
	got := effectiveResources(&tmpl, []corev1.LimitRange{lrA, lrB})
	if len(got) != 2 || !got[0].Init || got[0].Container != "init" {
		t.Fatalf("containers: %+v", got)
	}
	init, app := got[0], got[1]
	if v := init.Limits["cpu"]; v.Value != "300m" || v.Source != "limitrange:a" {
		t.Errorf("init cpu limit %+v: the first LimitRange (by name) to default a resource wins", v)
	}
	if v := init.Requests["cpu"]; v.Value != "300m" || v.Source != "limitrange:a" {
		t.Errorf("init cpu request %+v: a missing default request takes the default limit", v)
	}
	if v := init.Limits["ephemeral-storage"]; v.Value != "2Gi" || v.Source != "limitrange:b" {
		t.Errorf("init ephemeral-storage limit %+v: a missing default limit takes max", v)
	}
	if v := app.Limits["memory"]; v.Value != "512Mi" || v.Source != "declared" {
		t.Errorf("app memory limit %+v", v)
	}
	if v := app.Requests["memory"]; v.Value != "512Mi" || v.Source != "request defaults to the limit" {
		t.Errorf("app memory request %+v: a declared limit beats a LimitRange default request", v)
	}
	if _, ok := lrA.Spec.Limits[0].Max["cpu"]; !ok || len(init.Limits) != 3 {
		t.Errorf("a Pod-type max must not become a container default: %+v", init.Limits)
	}
}

// The export-two shape: a worker scaled from 4 to 1 by hand, with no
// rollout and no autoscaler; the scale-down is only in events and
// managedFields.
func TestWorkloadManualScaleDown(t *testing.T) {
	ct := corev1.Container{Name: "worker", Image: "export-worker:2.0"}
	tmpl := podTemplate("export-worker", ct)
	d := deployment("export-worker", 1, "1", tmpl)
	d.ManagedFields = []metav1.ManagedFieldsEntry{
		// The scale took spec.replicas from the apply's entry.
		managed("kubectl", metav1.ManagedFieldsOperationApply, "", at(0), `{"f:spec":{"f:selector":{},"f:template":{}}}`),
		// Scale-subresource entries carry no time (seen on kind 1.3x).
		{Manager: "kubectl", Operation: metav1.ManagedFieldsOperationUpdate, Subresource: "scale",
			FieldsType: "FieldsV1", FieldsV1: metav1.NewFieldsV1(`{"f:spec":{"f:replicas":{}}}`)},
		managed("kube-controller-manager", metav1.ManagedFieldsOperationUpdate, "status", at(9), `{"f:status":{"f:replicas":{}}}`),
	}
	rs := replicaSet(d, "w1", 1, at(0), "", tmpl)
	pod := podOf(rs, "p1", at(0), ct)
	evs := []runtime.Object{
		event("Deployment", "export-worker", "ScalingReplicaSet", "Scaled up replica set export-worker-w1 from 0 to 4", 1, at(0), at(0)),
		event("Deployment", "export-worker", "ScalingReplicaSet", "Scaled down replica set export-worker-w1 from 4 to 1", 1, at(9), at(9)),
		event("Pod", "export-worker-w1-g0ne5", "Killing", "Stopping container worker", 1, at(9), at(9)),
		event("Pod", "other-app-123", "Killing", "Stopping container x", 1, at(9), at(9)),
	}
	cs := fake.NewClientset(append(evs, d, rs, pod)...)

	b, err := Workload(context.Background(), cs, "ns", "Deployment", "export-worker", noLogs())
	if err != nil {
		t.Fatal(err)
	}
	if !hasLine(b.Observations, "scaled down from 4 to 1", "spec.replicas is owned by kubectl (Update via scale)") || hasLine(b.Observations, "kubectl (Apply), kubectl") {
		t.Errorf("observations miss the scale-down and its writer: %q", b.Observations)
	}
	if hasLine(b.Observations, "HorizontalPodAutoscaler") {
		t.Errorf("no HPA targets this Deployment: %q", b.Observations)
	}
	if len(b.Writers) != 2 || b.Writers[1].Subresource != "scale" || b.Writers[1].Fields[0] != "spec.replicas" {
		t.Errorf("writers (newest first, untimed last, status-only entries left out): %+v", b.Writers)
	}
	j := bundleJSON(t, b)
	if !strings.Contains(j, "export-worker-w1-g0ne5") {
		t.Error("events of deleted pods of the workload's ReplicaSets are missing")
	}
	if strings.Contains(j, "other-app-123") {
		t.Error("events of another workload's pods leaked in")
	}
}

// The replica-fight shape: an HPA keeps the Deployment at 6 while a
// gitops job applies replicas: 2; the scale-downs to 2 are not the
// autoscaler's, and the writer is in managedFields.
func TestWorkloadForeignWriterFightsHPA(t *testing.T) {
	// After the autoscaler scales back it owns spec.replicas again, so
	// the sync job's entry no longer lists the field; its time still
	// names it. Before that, both own it.
	t.Run("autoscaler took the field back", func(t *testing.T) {
		b := foreignWriterBundle(t, `{"f:spec":{"f:selector":{},"f:template":{}}}`)
		if hasLine(b.Observations, "also owns spec.replicas") {
			t.Errorf("manifest-sync doesn't own spec.replicas now: %q", b.Observations)
		}
	})
	t.Run("both own it", func(t *testing.T) {
		b := foreignWriterBundle(t, `{"f:spec":{"f:replicas":{},"f:template":{}}}`)
		if !hasLine(b.Observations, "manifest-sync (Apply) also owns spec.replicas") {
			t.Errorf("observations miss the second replicas owner: %q", b.Observations)
		}
		if hasLine(b.Observations, "kube-controller-manager (Update via scale) also owns") {
			t.Errorf("the autoscaler's own write is not a foreign writer: %q", b.Observations)
		}
	})
}

func foreignWriterBundle(t *testing.T, syncFields string) *WorkloadBundle {
	t.Helper()
	ct := corev1.Container{Name: "gw", Image: "chat-gateway:1.32.0"}
	tmpl := podTemplate("chat-gateway", ct)
	d := deployment("chat-gateway", 6, "2", tmpl)
	d.ManagedFields = []metav1.ManagedFieldsEntry{
		managed("kube-controller-manager", metav1.ManagedFieldsOperationUpdate, "scale", at(21), `{"f:spec":{"f:replicas":{}}}`),
		managed("manifest-sync", metav1.ManagedFieldsOperationApply, "", at(20), syncFields),
	}
	rs := replicaSet(d, "g2", 2, at(5), "", tmpl)
	hpa := &autoscalingv2.HorizontalPodAutoscaler{
		ObjectMeta: metav1.ObjectMeta{Name: "chat-gateway", Namespace: "ns"},
		Spec: autoscalingv2.HorizontalPodAutoscalerSpec{
			ScaleTargetRef: autoscalingv2.CrossVersionObjectReference{Kind: "Deployment", Name: "chat-gateway", APIVersion: "apps/v1"},
			MinReplicas:    ptr(int32(2)), MaxReplicas: 6,
			Metrics: []autoscalingv2.MetricSpec{{Type: autoscalingv2.ResourceMetricSourceType, Resource: &autoscalingv2.ResourceMetricSource{
				Name: corev1.ResourceCPU, Target: autoscalingv2.MetricTarget{Type: autoscalingv2.UtilizationMetricType, AverageUtilization: ptr(int32(50))}}}},
		},
		Status: autoscalingv2.HorizontalPodAutoscalerStatus{CurrentReplicas: 6, DesiredReplicas: 6,
			CurrentMetrics: []autoscalingv2.MetricStatus{{Type: autoscalingv2.ResourceMetricSourceType, Resource: &autoscalingv2.ResourceMetricStatus{
				Name: corev1.ResourceCPU, Current: autoscalingv2.MetricValueStatus{AverageUtilization: ptr(int32(120))}}}}},
	}
	cs := fake.NewClientset(d, rs, hpa,
		event("Deployment", "chat-gateway", "ScalingReplicaSet", "Scaled down replica set chat-gateway-g2 from 6 to 2", 3, at(12), at(20)),
		event("Deployment", "chat-gateway", "ScalingReplicaSet", "Scaled up replica set chat-gateway-g2 from 2 to 4", 3, at(13), at(21)),
		event("Deployment", "chat-gateway", "ScalingReplicaSet", "Scaled up replica set chat-gateway-g2 from 1 to 2", 1, at(5), at(5)),
		event("Deployment", "chat-gateway", "ScalingReplicaSet", "Scaled down replica set chat-gateway-g1 from 2 to 1", 1, at(5), at(5)),
		event("HorizontalPodAutoscaler", "chat-gateway", "SuccessfulRescale", "New size: 4; reason: cpu resource utilization (percentage of request) above target", 3, at(13), at(21)),
		event("HorizontalPodAutoscaler", "chat-gateway", "SuccessfulRescale", "New size: 6; reason: cpu resource utilization (percentage of request) above target", 4, at(6), at(22)),
	)

	b, err := Workload(context.Background(), cs, "ns", "deploy", "chat-gateway", noLogs())
	if err != nil {
		t.Fatal(err)
	}
	if b.HPA == nil || b.HPA.MinReplicas != 2 || b.HPA.MaxReplicas != 6 || b.HPA.Targets[0] != "cpu utilization 50%" || b.HPA.CurrentMetrics[0] != "cpu 120%" {
		t.Fatalf("hpa: %+v", b.HPA)
	}
	if !hasLine(b.Observations, "scaled down from 6 to 2", "never announced size 2", "managedFields: manifest-sync (Apply) wrote this Deployment at that time") {
		t.Errorf("observations miss the foreign scale-down: %q", b.Observations)
	}
	if !hasLine(b.Observations, "scaled up from 2 to 4", "never announced size 2, so something else had set spec.replicas to 2") {
		t.Errorf("the autoscaler regrowing from a size it never chose is evidence too: %q", b.Observations)
	}
	if hasLine(b.Observations, "scaled up from 1 to 2", "never announced") {
		t.Errorf("a rollout step (another ReplicaSet scaling at the same time) is not a resize: %q", b.Observations)
	}
	if !b.Writers[0].HPA || b.Writers[1].HPA {
		t.Errorf("writers HPA flags: %+v", b.Writers)
	}
	return b
}

// The stuck-fallback shape: five identical pods, one started later and
// logging something the others don't.
func TestWorkloadDivergentPodLogs(t *testing.T) {
	ct := corev1.Container{Name: "api", Image: "offers-api:2.4.0"}
	tmpl := podTemplate("offers-api", ct)
	d := deployment("offers-api", 5, "1", tmpl)
	rs := replicaSet(d, "o1", 1, at(0), "", tmpl)
	objs := []runtime.Object{d, rs}
	for i := 0; i < 4; i++ {
		objs = append(objs, podOf(rs, fmt.Sprintf("ok%d", i), at(i/2), ct))
	}
	objs = append(objs, podOf(rs, "late", at(10), ct))
	cs := fake.NewClientset(objs...)
	logs := func(_ context.Context, ns, pod string, o *corev1.PodLogOptions) (string, error) {
		if o.LimitBytes != nil {
			if strings.HasSuffix(pod, "late") {
				return "INFO offers-api 2.4.0 starting\nWARN could not load segment definitions: Connection refused\nWARN starting in fallback mode: serving default offers\n", nil
			}
			return "INFO offers-api 2.4.0 starting\nINFO loaded 214 segment definitions\n", nil
		}
		var b strings.Builder
		for i := 0; i < 20; i++ {
			if strings.HasSuffix(pod, "late") {
				fmt.Fprintf(&b, "INFO GET /v1/offers user=u%d 200 offers=6 source=default\n", 1000+i)
			} else {
				fmt.Fprintf(&b, "INFO GET /v1/offers user=u%d 200 offers=6 source=personalized segments=s%d\n", 1000+i, i)
			}
		}
		return b.String(), nil
	}

	b, err := Workload(context.Background(), cs, "ns", "Deployment", "offers-api", func(o *workloadOptions) { o.fetchLog = logs })
	if err != nil {
		t.Fatal(err)
	}
	late := "offers-api-o1-late"
	if !hasLine(b.Observations, "seen in only 1 of 5 logged pods ("+late+")", "starting in fallback mode") {
		t.Errorf("observations miss the fallback pod's startup line: %q", b.Observations)
	}
	if !hasLine(b.Observations, "seen in only 1 of 5 logged pods ("+late+")", "source=default") {
		t.Errorf("observations miss the fallback pod's request lines: %q", b.Observations)
	}
	if hasLine(b.Observations, "source=personalized") {
		t.Errorf("a pattern most pods share is not divergent: %q", b.Observations)
	}
	if !hasLine(b.Observations, "pod "+late+" started at 2026-12-20T14:10:00Z") {
		t.Errorf("observations miss the late start: %q", b.Observations)
	}
	var lp *PodState
	for i := range b.Pods {
		if b.Pods[i].Name == late {
			lp = &b.Pods[i]
		}
	}
	if lp == nil || len(lp.Logs) != 1 || len(lp.Logs[0].First) != 3 || len(lp.Logs[0].Recent) == 0 {
		t.Fatalf("late pod logs: %+v", lp)
	}
}

func TestWorkloadForbiddenReadsBecomeNotes(t *testing.T) {
	ct := corev1.Container{Name: "app", Image: "app:1"}
	tmpl := podTemplate("app", ct)
	d := deployment("app", 1, "1", tmpl)
	rs := replicaSet(d, "r1", 1, at(0), "", tmpl)
	cs := fake.NewClientset(d, rs, podOf(rs, "p", at(0), ct))
	for _, res := range []string{"limitranges", "events", "horizontalpodautoscalers", "services", "replicasets", "cronjobs"} {
		res := res
		cs.PrependReactor("list", res, func(k8stesting.Action) (bool, runtime.Object, error) {
			return true, nil, apierrors.NewForbidden(schema.GroupResource{Resource: res}, "", fmt.Errorf("no list"))
		})
	}
	logErr := func(context.Context, string, string, *corev1.PodLogOptions) (string, error) {
		return "", apierrors.NewForbidden(schema.GroupResource{Resource: "pods/log"}, "p", fmt.Errorf("no logs"))
	}
	b, err := Workload(context.Background(), cs, "ns", "Deployment", "app", func(o *workloadOptions) { o.fetchLog = logErr })
	if err != nil {
		t.Fatalf("a forbidden secondary read must not fail the call: %v", err)
	}
	for _, want := range []string{"LimitRanges", "events", "HorizontalPodAutoscalers", "Services", "ReplicaSets", "CronJobs", "container log reads failed"} {
		if !hasLine(b.Notes, want) {
			t.Errorf("notes miss %q: %q", want, b.Notes)
		}
	}
	if len(b.Pods) != 1 {
		t.Errorf("pods should still be listed (by selector) without ReplicaSets: %+v", b.Pods)
	}

	cs2 := fake.NewClientset()
	cs2.PrependReactor("get", "deployments", func(k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, apierrors.NewForbidden(schema.GroupResource{Resource: "deployments"}, "app", fmt.Errorf("no get"))
	})
	if _, err := Workload(context.Background(), cs2, "ns", "Deployment", "app"); err == nil || !apierrors.IsForbidden(err) {
		t.Errorf("reading the workload itself: err = %v, want a wrapped Forbidden", err)
	}
	if _, err := Workload(context.Background(), cs2, "ns", "CronJob", "app"); err == nil || !strings.Contains(err.Error(), "want Deployment") {
		t.Errorf("unsupported kind: err = %v", err)
	}
}

func TestWorkloadIsSecretSafe(t *testing.T) {
	ct := corev1.Container{Name: "app", Image: "app:1",
		Command: []string{"server", "--db-password=hunter2-pw", "--api-key", "AKIAXXXXSECRET1"},
		Env: []corev1.EnvVar{
			{Name: "DB_PASSWORD", Value: "hunter2-pw"},
			{Name: "STRIPE_KEY", Value: "sk_live_abcdef123456"},
			{Name: "UPSTREAM", Value: "https://user:s3cr3tpw@api.example.com/v1?access_token=tok-777"},
			{Name: "OPAQUE", Value: "Zm9vYmFyYmF6cXV4MTIzNDU2Nzg5MA"},
			{Name: "MIXED", Value: "aB3$kLm9#pQr2&xYz"},
			{Name: "MAX_OBJECT_MB", Value: "25"},
			{Name: "REF", ValueFrom: &corev1.EnvVarSource{SecretKeyRef: &corev1.SecretKeySelector{
				LocalObjectReference: corev1.LocalObjectReference{Name: "db"}, Key: "password"}}},
		},
		LivenessProbe: &corev1.Probe{ProbeHandler: corev1.ProbeHandler{HTTPGet: &corev1.HTTPGetAction{
			Path: "/healthz", Port: intstr.FromInt32(8080), HTTPHeaders: []corev1.HTTPHeader{{Name: "Authorization", Value: "Bearer hdr-secret-9"}}}}},
	}
	tmpl := podTemplate("app", ct)
	tmpl.Annotations = map[string]string{"vault.example/token": "s.vaulttoken42",
		"kubectl.kubernetes.io/last-applied-configuration": `{"env":"hunter2-pw"}`}
	d := deployment("app", 1, "2", tmpl)
	d.Annotations[changeCauseAnnotation] = "kubectl set env --password=cause-secret-5"
	old := *tmpl.DeepCopy()
	old.Spec.Containers[0].Env[0].Value = "old-hunter1-pw"
	rs1 := replicaSet(d, "r1", 1, at(0), "", old)
	rs2 := replicaSet(d, "r2", 2, at(1), "", tmpl)
	pod := podOf(rs2, "p", at(1), ct)
	pod.Status.ContainerStatuses[0].LastTerminationState.Terminated = &corev1.ContainerStateTerminated{
		Reason: "Error", ExitCode: 1, Message: "connect postgres://admin:termpw-3@db:5432 failed"}
	cs := fake.NewClientset(d, rs1, rs2, pod,
		event("Pod", pod.Name, "Failed", "exec --token=evt-secret-8 failed", 1, at(1), at(1)))
	logs := func(context.Context, string, string, *corev1.PodLogOptions) (string, error) {
		return "INFO connecting with --password=log-secret-6\n-----BEGIN RSA PRIVATE KEY-----\nMIIabc\n-----END RSA PRIVATE KEY-----\n", nil
	}
	b, err := Workload(context.Background(), cs, "ns", "Deployment", "app", func(o *workloadOptions) { o.fetchLog = logs })
	if err != nil {
		t.Fatal(err)
	}
	j := bundleJSON(t, b)
	for _, secret := range []string{"hunter2-pw", "hunter1-pw", "sk_live", "s3cr3tpw", "tok-777", "Zm9vYmFy", "aB3$kLm9",
		"AKIAXXXXSECRET1", "hdr-secret-9", "s.vaulttoken42", "cause-secret-5", "termpw-3", "evt-secret-8", "log-secret-6", "MIIabc"} {
		if strings.Contains(j, secret) {
			t.Errorf("bundle leaks %q", secret)
		}
	}
	for _, want := range []string{
		`"containers[app].env.MAX_OBJECT_MB":"25"`,
		`"containers[app].env.REF":"secret:db/password"`,
		`api.example.com/v1`,
	} {
		if !strings.Contains(j, want) {
			t.Errorf("bundle lacks %s", want)
		}
	}
	if strings.Contains(j, `\u0000`) {
		t.Error("the redacted-value hash marker reached the output")
	}
	if !hasLine(b.Revisions[1].Changes, "containers[app].env.DB_PASSWORD: [REDACTED] -> [REDACTED]") {
		t.Errorf("a changed credential env var should show as changed (values redacted): %q", b.Revisions[1].Changes)
	}
}

func TestSecretShaped(t *testing.T) {
	for v, want := range map[string]bool{
		"json": false, "800": false, "4.6.1": false, "http-svc.ns.svc.cluster.local:8080": false,
		"ghp_AbCdEf0123456789XyZ": true, "a3f9c2e1d4b5a6f7e8d9c0b1a2f3e4d5": true,
		"eyJhbGciOiJIUzI1NiJ9.eyJzdWIiOiIxIn0.sig": true, "some words with spaces in them 123": false,
	} {
		if got := secretShaped(v); got != want {
			t.Errorf("secretShaped(%q) = %v, want %v", v, got, want)
		}
	}
}

func TestWorkloadRevisionDiff(t *testing.T) {
	base := corev1.Container{Name: "gw", Image: "blob-gateway:4.0.2",
		Env:     []corev1.EnvVar{{Name: "LOG_LEVEL", Value: "info"}},
		Command: []string{"python", "-c", strings.Repeat("x", 500)}}
	v2 := *base.DeepCopy()
	v2.Image = "blob-gateway:4.1.0"
	v2.Env = append(v2.Env, corev1.EnvVar{Name: "MAX_OBJECT_MB", Value: "25"})
	v2.Command[2] = strings.Repeat("y", 500)
	v2.Resources.Limits = rl("cpu", "1")
	v3 := *v2.DeepCopy()
	v3.Env = v3.Env[1:]
	srcs := []revisionSource{
		{name: "gw-1", revision: 1, template: podTemplate("gw", base)},
		{name: "gw-2", revision: 2, template: podTemplate("gw", v2)},
		{name: "gw-3", revision: 3, template: podTemplate("gw", v3)},
		{name: "gw-4", revision: 4, template: podTemplate("gw", v3)},
	}
	revs := buildRevisions(srcs, "gw-4")
	if revs[0].Changes != nil {
		t.Errorf("the oldest revision has nothing to diff against: %q", revs[0].Changes)
	}
	got := revs[1].Changes
	want := []string{
		"+containers[gw].env.MAX_OBJECT_MB=25",
		"+containers[gw].resources.limits.cpu=1",
	}
	if len(got) != 4 || got[0] != want[0] || got[1] != want[1] ||
		!strings.HasPrefix(got[2], "containers[gw].command: python -c <500 bytes sha256:") ||
		got[3] != "containers[gw].image: blob-gateway:4.0.2 -> blob-gateway:4.1.0" {
		t.Errorf("revision 2 changes = %q", got)
	}
	if strings.Join(revs[2].Changes, "|") != "-containers[gw].env.LOG_LEVEL" {
		t.Errorf("revision 3 changes = %q", revs[2].Changes)
	}
	if strings.Join(revs[3].Changes, "|") != "(no pod template change)" || !revs[3].Current {
		t.Errorf("revision 4 = %+v", revs[3])
	}
}

func TestWorkloadStatefulSetHistoryAndServices(t *testing.T) {
	tmplFor := func(img string) corev1.PodTemplateSpec {
		return podTemplate("db", corev1.Container{Name: "db", Image: img})
	}
	sts := &appsv1.StatefulSet{
		ObjectMeta: metav1.ObjectMeta{Name: "db", Namespace: "ns", UID: "uid-sts"},
		Spec: appsv1.StatefulSetSpec{Replicas: ptr(int32(2)), Selector: &metav1.LabelSelector{MatchLabels: map[string]string{"app": "db"}},
			Template: tmplFor("db:2")},
		Status: appsv1.StatefulSetStatus{UpdateRevision: "db-222", CurrentRevision: "db-111"},
	}
	cr := func(name string, rev int64, img string) *appsv1.ControllerRevision {
		raw, _ := json.Marshal(map[string]any{"spec": map[string]any{"template": map[string]any{
			"$patch": "replace", "metadata": map[string]any{"labels": map[string]string{"app": "db"}},
			"spec": map[string]any{"containers": []map[string]any{{"name": "db", "image": img}}}}}})
		return &appsv1.ControllerRevision{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "ns", Labels: map[string]string{"app": "db", "controller-revision-hash": name},
				OwnerReferences: []metav1.OwnerReference{{Kind: "StatefulSet", Name: "db", UID: "uid-sts", Controller: ptr(true)}}},
			Revision: rev, Data: runtime.RawExtension{Raw: raw},
		}
	}
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "db-0", Namespace: "ns",
		Labels:          map[string]string{"app": "db", "controller-revision-hash": "db-111"},
		OwnerReferences: []metav1.OwnerReference{{Kind: "StatefulSet", Name: "db", UID: "uid-sts", Controller: ptr(true)}}},
		Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "db", Image: "db:1"}}}}
	svc := &corev1.Service{ObjectMeta: metav1.ObjectMeta{Name: "db", Namespace: "ns"},
		Spec: corev1.ServiceSpec{Selector: map[string]string{"app": "db"}, Ports: []corev1.ServicePort{{Name: "sql", Port: 5432, TargetPort: intstr.FromString("sql")}}}}
	other := &corev1.Service{ObjectMeta: metav1.ObjectMeta{Name: "web", Namespace: "ns"},
		Spec: corev1.ServiceSpec{Selector: map[string]string{"app": "web"}}}
	slice := &discoveryv1.EndpointSlice{ObjectMeta: metav1.ObjectMeta{Name: "db-abc", Namespace: "ns",
		Labels: map[string]string{discoveryv1.LabelServiceName: "db"}},
		Endpoints: []discoveryv1.Endpoint{{Conditions: discoveryv1.EndpointConditions{Ready: ptr(true)}},
			{Conditions: discoveryv1.EndpointConditions{Ready: ptr(false)}}, {}}}
	cs := fake.NewClientset(sts, cr("db-111", 1, "db:1"), cr("db-222", 2, "db:2"), pod, svc, other, slice)

	b, err := Workload(context.Background(), cs, "ns", "sts", "db", noLogs())
	if err != nil {
		t.Fatal(err)
	}
	if len(b.Revisions) != 2 || !b.Revisions[1].Current ||
		strings.Join(b.Revisions[1].Changes, "|") != "containers[db].image: db:1 -> db:2" {
		t.Errorf("revisions: %+v", b.Revisions)
	}
	if len(b.Pods) != 1 || b.Pods[0].Revision != "1" {
		t.Errorf("pod revision from controller-revision-hash: %+v", b.Pods)
	}
	if len(b.Services) != 1 || b.Services[0].Name != "db" || b.Services[0].Ready != 2 || b.Services[0].NotReady != 1 {
		t.Errorf("services (nil ready counts as ready): %+v", b.Services)
	}
}

func TestWorkloadSizeBound(t *testing.T) {
	ct := corev1.Container{Name: "app", Image: "app:1"}
	tmpl := podTemplate("app", ct)
	d := deployment("app", 60, "1", tmpl)
	rs := replicaSet(d, "r1", 1, at(0), "", tmpl)
	objs := []runtime.Object{d, rs}
	for i := 0; i < 60; i++ {
		p := podOf(rs, fmt.Sprintf("p%02d", i), at(i), ct)
		objs = append(objs, p, event("Pod", p.Name, "BackOff", strings.Repeat("Back-off restarting failed container ", 6)+fmt.Sprint(i), 5, at(i), at(i)))
	}
	cs := fake.NewClientset(objs...)
	logs := func(_ context.Context, _, pod string, _ *corev1.PodLogOptions) (string, error) {
		var b strings.Builder
		for i := 0; i < 50; i++ {
			fmt.Fprintf(&b, "ERROR %s request %d failed: %s\n", pod, i, strings.Repeat("z", 150))
		}
		return b.String(), nil
	}
	const limit = 16 << 10
	b, err := Workload(context.Background(), cs, "ns", "Deployment", "app", WithMaxBytes(limit), WithMaxPods(40),
		func(o *workloadOptions) { o.fetchLog = logs })
	if err != nil {
		t.Fatal(err)
	}
	if n := len(bundleJSON(t, b)); n > limit {
		t.Errorf("bundle is %d bytes, over the %d bound", n, limit)
	}
	if !hasLine(b.Notes, "pods: listed 40 of 60") || !hasLine(b.Notes, "events: kept 40 of 60") || !hasLine(b.Notes, "size: dropped") {
		t.Errorf("notes don't say what was cut: %q", b.Notes)
	}
}

func TestWorkloadEventGroupingAndCap(t *testing.T) {
	ct := corev1.Container{Name: "app", Image: "app:1"}
	tmpl := podTemplate("app", ct)
	d := deployment("app", 3, "1", tmpl)
	rs := replicaSet(d, "r1", 1, at(0), "", tmpl)
	objs := []runtime.Object{d, rs}
	for i := 0; i < 3; i++ {
		p := podOf(rs, fmt.Sprintf("p%d", i), at(i), ct)
		ip := fmt.Sprintf("10.0.0.%d", i+1)
		objs = append(objs, p,
			event("Pod", p.Name, "Started", "Started container app", 1, at(10+i), at(10+i)),
			event("Pod", p.Name, "Scheduled", "Successfully assigned ns/"+p.Name+" to node-1", 1, at(10+i), at(10+i)),
			event("ReplicaSet", rs.Name, "SuccessfulCreate", "Created pod: "+p.Name, 1, at(10+i), at(10+i)))
		w := event("Pod", p.Name, "Unhealthy", "Readiness probe failed: Get \"http://"+ip+":8080/healthz\": connection refused", 2, at(10+i), at(10+i))
		w.Type = corev1.EventTypeWarning
		objs = append(objs, w)
	}
	objs = append(objs, event("Deployment", "app", "ScalingReplicaSet", "Scaled up replica set app-r1 from 0 to 3", 1, at(1), at(1)))
	cs := fake.NewClientset(objs...)

	b, err := Workload(context.Background(), cs, "ns", "Deployment", "app", noLogs())
	if err != nil {
		t.Fatal(err)
	}
	byReason := map[string]EventSummary{}
	for _, e := range b.Events {
		byReason[e.Reason] = e
	}
	if e := byReason["Started"]; len(b.Events) != 5 || e.Count != 3 || !strings.HasPrefix(e.Object, "Pod x3 (app-r1-p0, app-r1-p1, app-r1-p2") ||
		e.First != "2026-12-20T14:10:00Z" || e.Last != "2026-12-20T14:12:00Z" {
		t.Errorf("pod events should fold into one line per reason: %+v", b.Events)
	}
	if e := byReason["Unhealthy"]; e.Count != 6 || !strings.Contains(e.Message, "http://<ip>:8080") {
		t.Errorf("pod IPs should not split groups: %+v", e)
	}
	if e := byReason["SuccessfulCreate"]; e.Count != 3 || e.Message != "Created pod: <pod>" {
		t.Errorf("ReplicaSet create events should fold: %+v", e)
	}

	b, err = Workload(context.Background(), cs, "ns", "Deployment", "app", noLogs(), WithMaxEvents(2))
	if err != nil {
		t.Fatal(err)
	}
	if len(b.Events) != 2 || b.Events[0].Reason != "ScalingReplicaSet" || b.Events[1].Reason != "Unhealthy" {
		t.Errorf("the cap drops routine pod events first: %+v", b.Events)
	}
}

// Review round 1, finding 1 and 2: leak paths in the template,
// annotations, change-cause and logs.
func TestWorkloadIsSecretSafeReviewCases(t *testing.T) {
	ct := corev1.Container{Name: "app", Image: "app:1",
		Command: []string{"sh", "-c", "exec app --db-password pw-shell-1"},
		Args:    []string{"mysql", "-u", "root", "-p", "pw-mysql-2", "-ppw-mysql-3"},
		Env: []corev1.EnvVar{
			{Name: "SLACK_WEBHOOK", Value: "https://hooks.slack.com/services/T000/B000/XyZ123abcDEF456ghiJKL789"},
			{Name: "ADMIN_PW", Value: "pw-admin-4"},
			{Name: "DATABASE_URL", Value: "root:pw-dsn-5@tcp(mysql)/app"},
			{Name: "HDR", Value: "Bearer pw-bearer-6"},
			{Name: "IMAGE", Value: "registry.example/app:v1@sha256:abc"},
		},
		ReadinessProbe: &corev1.Probe{ProbeHandler: corev1.ProbeHandler{HTTPGet: &corev1.HTTPGetAction{
			Path: "/healthz?key=pw-probe-7", Port: intstr.FromInt32(8080)}}},
	}
	tmpl := podTemplate("app", ct)
	tmpl.Annotations = map[string]string{"example.com/auth": "pw-ann-8", "example.com/cfg": `{"apiKey":"pw-ann-9"}`}
	d := deployment("app", 1, "1", tmpl)
	d.Annotations[changeCauseAnnotation] = "kubectl set env deployment/app DB_PASSWORD=pw-cause-10"
	rs := replicaSet(d, "r1", 1, at(0), "kubectl set env deployment/app DB_PASSWORD=pw-cause-10", tmpl)
	cs := fake.NewClientset(d, rs, podOf(rs, "abcde", at(0), ct))
	logs := func(_ context.Context, _, _ string, o *corev1.PodLogOptions) (string, error) {
		if o.LimitBytes != nil {
			return "INFO start password=pw-log-11\n-----BEGIN PRIVATE KEY-----\nMIIheadcut12\n", nil
		}
		return "MIItailcut13\n-----END PRIVATE KEY-----\nINFO Authorization: Bearer pw-log-14\n{\"token\":\"pw-log-15\"}\n", nil
	}
	b, err := Workload(context.Background(), cs, "ns", "Deployment", "app", func(o *workloadOptions) { o.fetchLog = logs })
	if err != nil {
		t.Fatal(err)
	}
	j := bundleJSON(t, b)
	for i := 1; i <= 15; i++ {
		for _, pre := range []string{"pw-shell-", "pw-mysql-", "pw-admin-", "pw-dsn-", "pw-bearer-", "pw-probe-", "pw-ann-", "pw-cause-", "pw-log-"} {
			if strings.Contains(j, fmt.Sprintf("%s%d", pre, i)) {
				t.Errorf("bundle leaks %s%d", pre, i)
			}
		}
	}
	for _, secret := range []string{"XyZ123abcDEF456ghiJKL789", "MIIheadcut12", "MIItailcut13"} {
		if strings.Contains(j, secret) {
			t.Errorf("bundle leaks %s", secret)
		}
	}
	for _, want := range []string{"hooks.slack.com/services/T000/B000/", "@tcp(mysql)/app", "app:v1@sha256:abc", "/healthz?"} {
		if !strings.Contains(j, want) {
			t.Errorf("masking went too far: bundle lacks %q", want)
		}
	}
}

// Review round 1, finding 3: the size bound holds even when the
// template alone is large.
func TestWorkloadSizeBoundHugeTemplate(t *testing.T) {
	ct := corev1.Container{Name: "app", Image: "app:1"}
	for i := 0; i < 600; i++ {
		ct.Env = append(ct.Env, corev1.EnvVar{Name: fmt.Sprintf("SETTING_%03d", i), Value: strings.Repeat("v", 90)})
	}
	tmpl := podTemplate("app", ct)
	ann := map[string]string{}
	for i := 0; i < 100; i++ {
		ann[fmt.Sprintf("example.com/a%03d", i)] = strings.Repeat("a", 150)
	}
	tmpl.Annotations = ann
	d := deployment("app", 1, "1", tmpl)
	d.Annotations = ann
	rs := replicaSet(d, "r1", 1, at(0), "", tmpl)
	cs := fake.NewClientset(d, rs, podOf(rs, "abcde", at(0), ct))
	for _, limit := range []int{48 << 10, 12 << 10} {
		b, err := Workload(context.Background(), cs, "ns", "Deployment", "app", noLogs(), WithMaxBytes(limit))
		if err != nil {
			t.Fatal(err)
		}
		if n := len(bundleJSON(t, b)); n > limit {
			t.Errorf("bundle is %d bytes, over the %d bound; notes %q", n, limit, b.Notes)
		}
	}
}

// Review round 1, finding 4: changes the flattened view abbreviates or
// cuts still show in the diff.
func TestWorkloadRevisionDiffFullFidelity(t *testing.T) {
	zone := func(z string) *corev1.Affinity {
		return &corev1.Affinity{NodeAffinity: &corev1.NodeAffinity{RequiredDuringSchedulingIgnoredDuringExecution: &corev1.NodeSelector{
			NodeSelectorTerms: []corev1.NodeSelectorTerm{{MatchExpressions: []corev1.NodeSelectorRequirement{
				{Key: "topology.kubernetes.io/zone", Operator: corev1.NodeSelectorOpIn, Values: []string{z}}}}}}}}
	}
	var args []string
	for i := 0; i < 12; i++ {
		args = append(args, fmt.Sprintf("--flag-number-%02d=value", i))
	}
	base := podTemplate("gw", corev1.Container{Name: "gw", Image: "gw:1", Args: append(args, "--mode=safe")})
	base.Spec.Affinity = zone("us-central1-a")
	next := *base.DeepCopy()
	next.Spec.Affinity = zone("us-central1-f")
	next.Spec.Containers[0].Args[12] = "--mode=unsafe"
	third := *next.DeepCopy()
	third.Spec.ReadinessGates = []corev1.PodReadinessGate{{ConditionType: "example.com/ready"}}
	revs := buildRevisions([]revisionSource{
		{name: "a", revision: 1, template: base}, {name: "b", revision: 2, template: next}, {name: "c", revision: 3, template: third},
	}, "c")
	if !hasLine(revs[1].Changes, "affinity:") || !hasLine(revs[1].Changes, "containers[gw].args:") {
		t.Errorf("revision 2 changes = %q, want the affinity and the 13th arg", revs[1].Changes)
	}
	if !hasLine(revs[2].Changes, "changed in a field not listed") {
		t.Errorf("revision 3 changes = %q, want the catch-all for unlisted fields", revs[2].Changes)
	}
}

// Review round 1, finding 6: an HPA scaling down mid-rollout scales
// both ReplicaSets; that is not a foreign write.
func TestWorkloadProportionalScaleIsNotForeign(t *testing.T) {
	tmpl := podTemplate("gw", corev1.Container{Name: "gw", Image: "gw:2"})
	d := deployment("gw", 4, "2", tmpl)
	rs1 := replicaSet(d, "g1", 1, at(0), "", tmpl)
	rs2 := replicaSet(d, "g2", 2, at(5), "", tmpl)
	hpa := &autoscalingv2.HorizontalPodAutoscaler{ObjectMeta: metav1.ObjectMeta{Name: "gw", Namespace: "ns"},
		Spec: autoscalingv2.HorizontalPodAutoscalerSpec{MaxReplicas: 6,
			ScaleTargetRef: autoscalingv2.CrossVersionObjectReference{Kind: "Deployment", Name: "gw"}}}
	cs := fake.NewClientset(d, rs1, rs2, hpa,
		event("HorizontalPodAutoscaler", "gw", "SuccessfulRescale", "New size: 4; reason: All metrics below target", 1, at(6), at(6)),
		event("Deployment", "gw", "ScalingReplicaSet", "Scaled down replica set gw-g2 from 3 to 2", 1, at(6), at(6)),
		event("Deployment", "gw", "ScalingReplicaSet", "Scaled down replica set gw-g1 from 3 to 2", 1, at(6), at(6)))
	b, err := Workload(context.Background(), cs, "ns", "Deployment", "gw", noLogs())
	if err != nil {
		t.Fatal(err)
	}
	if hasLine(b.Observations, "never announced") {
		t.Errorf("proportional scaling flagged as foreign: %q", b.Observations)
	}
}

// Review round 1, finding 12: when the recorder combined the HPA's
// events, its announced sizes are incomplete, and the bundle says so.
func TestWorkloadCombinedHPAEventsCaveat(t *testing.T) {
	tmpl := podTemplate("gw", corev1.Container{Name: "gw", Image: "gw:1"})
	d := deployment("gw", 6, "1", tmpl)
	rs := replicaSet(d, "g1", 1, at(0), "", tmpl)
	hpa := &autoscalingv2.HorizontalPodAutoscaler{ObjectMeta: metav1.ObjectMeta{Name: "gw", Namespace: "ns"},
		Spec: autoscalingv2.HorizontalPodAutoscalerSpec{MaxReplicas: 6,
			ScaleTargetRef: autoscalingv2.CrossVersionObjectReference{Kind: "Deployment", Name: "gw"}}}
	cs := fake.NewClientset(d, rs, hpa,
		event("HorizontalPodAutoscaler", "gw", "SuccessfulRescale", combinedPrefix+"New size: 6; reason: cpu above target", 12, at(1), at(9)),
		event("Deployment", "gw", "ScalingReplicaSet", "Scaled down replica set gw-g1 from 6 to 2", 2, at(4), at(8)))
	b, err := Workload(context.Background(), cs, "ns", "Deployment", "gw", noLogs())
	if err != nil {
		t.Fatal(err)
	}
	if !hasLine(b.Observations, "never announced size 2", "announced sizes are incomplete") {
		t.Errorf("observations lack the combined-events caveat: %q", b.Observations)
	}
}

// Review round 1, findings 7, 8, 9 and 10.
func TestWorkloadReviewEdgeCases(t *testing.T) {
	t.Run("StatefulSet pod events match ordinals only", func(t *testing.T) {
		sts := &appsv1.StatefulSet{ObjectMeta: metav1.ObjectMeta{Name: "web", Namespace: "ns", UID: "u"},
			Spec: appsv1.StatefulSetSpec{Selector: &metav1.LabelSelector{MatchLabels: map[string]string{"app": "web"}},
				Template: podTemplate("web", corev1.Container{Name: "web"})}}
		cs := fake.NewClientset(sts,
			event("Pod", "web-0", "Killing", "Stopping container web", 1, at(1), at(1)),
			event("Pod", "web-canary-0", "BackOff", "Back-off restarting", 9, at(1), at(1)))
		b, err := Workload(context.Background(), cs, "ns", "sts", "web", noLogs())
		if err != nil {
			t.Fatal(err)
		}
		j := bundleJSON(t, b)
		if !strings.Contains(j, "Stopping container web") || strings.Contains(j, "web-canary-0") {
			t.Errorf("events: %+v", b.Events)
		}
	})
	t.Run("nil selector reads no pods", func(t *testing.T) {
		d := deployment("app", 1, "1", podTemplate("app", corev1.Container{Name: "app"}))
		d.Spec.Selector = nil
		other := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "unrelated", Namespace: "ns"}}
		cs := fake.NewClientset(d, other)
		b, err := Workload(context.Background(), cs, "ns", "Deployment", "app", noLogs())
		if err != nil {
			t.Fatal(err)
		}
		if len(b.Pods) != 0 || !hasLine(b.Notes, "pods and revisions were not read") {
			t.Errorf("pods %+v notes %q", b.Pods, b.Notes)
		}
	})
	t.Run("the last Container item of one LimitRange wins", func(t *testing.T) {
		lr := corev1.LimitRange{ObjectMeta: metav1.ObjectMeta{Name: "lr"}, Spec: corev1.LimitRangeSpec{Limits: []corev1.LimitRangeItem{
			{Type: corev1.LimitTypeContainer, Default: rl("cpu", "100m")},
			{Type: corev1.LimitTypeContainer, Default: rl("cpu", "900m"), Min: rl("memory", "32Mi")},
		}}}
		tmpl := corev1.PodTemplateSpec{Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "app"}}}}
		e := effectiveResources(&tmpl, []corev1.LimitRange{lr})[0]
		if e.Limits["cpu"].Value != "900m" || e.Requests["memory"].Value != "32Mi" {
			t.Errorf("effective %+v: want cpu limit 900m (last item) and memory request 32Mi (min)", e)
		}
		if s := summarizeLimitRange(&lr); s.Default["cpu"] != "900m" {
			t.Errorf("summary default %+v", s.Default)
		}
	})
	t.Run("LimitRanger annotation names containers exactly", func(t *testing.T) {
		cts := []PodContainerState{{Name: "app", InjectedResources: []string{"limits.cpu=1"}},
			{Name: "app-sidecar", InjectedResources: []string{"limits.cpu=1"}}}
		got := annotateInjected(cts, "LimitRanger plugin set: cpu limit for container app-sidecar")
		if len(got[0].InjectedResources) != 1 || len(got[1].InjectedResources) != 2 {
			t.Errorf("annotations attached to %+v", got)
		}
	})
}

// Review round 1, finding 13: lines older pods have rotated out of
// their tails don't count as divergent; finding 15: a failing init
// container's logs are read.
func TestWorkloadLogWindowAndInitContainers(t *testing.T) {
	ct := corev1.Container{Name: "api", Image: "api:1"}
	tmpl := podTemplate("api", ct)
	tmpl.Spec.InitContainers = []corev1.Container{{Name: "migrate"}}
	d := deployment("api", 3, "1", tmpl)
	rs := replicaSet(d, "a1", 1, at(0), "", tmpl)
	objs := []runtime.Object{d, rs}
	for i, sfx := range []string{"old01", "old02", "young"} {
		p := podOf(rs, sfx, at(i*30), ct)
		p.Spec.InitContainers = tmpl.Spec.InitContainers
		if sfx == "young" {
			p.Status.InitContainerStatuses = []corev1.ContainerStatus{{Name: "migrate", RestartCount: 2,
				State: corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: "CrashLoopBackOff"}}}}
		}
		objs = append(objs, p)
	}
	cs := fake.NewClientset(objs...)
	var initRead bool
	logs := func(_ context.Context, _, pod string, o *corev1.PodLogOptions) (string, error) {
		if o.Container == "migrate" {
			initRead = true
			return "ERROR migration 42 failed: lock timeout\n", nil
		}
		if o.LimitBytes != nil {
			return "INFO api starting\n", nil
		}
		// The busy old pods' tails reach back to minute 61 only; the
		// young pod's reaches back to its own start (minute 60), where
		// it logged a warning every pod logs at start.
		start := wlT0.Add(61 * time.Minute)
		var b strings.Builder
		if strings.HasSuffix(pod, "young") {
			fmt.Fprintf(&b, "%s WARN cache cold, warming\n", wlT0.Add(60*time.Minute).Format(time.RFC3339Nano))
		}
		for i := 0; i < 5; i++ {
			fmt.Fprintf(&b, "%s INFO served request %d\n", start.Add(time.Duration(i)*time.Second).Format(time.RFC3339Nano), i)
		}
		return b.String(), nil
	}
	b, err := Workload(context.Background(), cs, "ns", "Deployment", "api", func(o *workloadOptions) { o.fetchLog = logs })
	if err != nil {
		t.Fatal(err)
	}
	if hasLine(b.Observations, "cache cold") {
		t.Errorf("a line outside the common window was compared: %q", b.Observations)
	}
	if !initRead {
		t.Error("the failing init container's logs were not read")
	}
	for _, p := range b.Pods {
		for _, l := range p.Logs {
			for _, r := range l.Recent {
				if strings.Contains(r.Template, "Z INFO") {
					t.Errorf("kubelet timestamps should be stripped from shown lines: %q", r.Template)
				}
			}
		}
	}
}

func cronJob(name, schedule string, created metav1.Time, ct corev1.Container, mf ...metav1.ManagedFieldsEntry) *batchv1.CronJob {
	return &batchv1.CronJob{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "ns", UID: types.UID("uid-cj-" + name),
			CreationTimestamp: created, ManagedFields: mf},
		Spec: batchv1.CronJobSpec{Schedule: schedule, JobTemplate: batchv1.JobTemplateSpec{Spec: batchv1.JobSpec{
			Template: corev1.PodTemplateSpec{Spec: corev1.PodSpec{Containers: []corev1.Container{ct}}}}}},
	}
}

func jobOf(cj *batchv1.CronJob, minute int, started metav1.Time, done bool) *batchv1.Job {
	j := &batchv1.Job{
		ObjectMeta: metav1.ObjectMeta{Name: fmt.Sprintf("%s-%d", cj.Name, 29963400+minute), Namespace: cj.Namespace,
			CreationTimestamp: started,
			OwnerReferences:   []metav1.OwnerReference{{Kind: "CronJob", Name: cj.Name, UID: cj.UID, Controller: ptr(true)}}},
		Status: batchv1.JobStatus{StartTime: &started},
	}
	if done {
		end := metav1.NewTime(started.Add(55 * time.Second))
		j.Status.CompletionTime = &end
		j.Status.Conditions = []batchv1.JobCondition{{Type: batchv1.JobComplete, Status: corev1.ConditionTrue}}
	}
	return j
}

// The replica-fight shape after the event recorder starts folding: the
// sync job's scale-downs are inside a combined event whose message is
// the autoscaler's latest regrowth, so no event says "scaled down".
// The autoscaler announcing the same size twice and the current
// ReplicaSet deleting pods still show it, and the sync job's field
// manager name ties it to its CronJob.
func TestWorkloadReplicaFightCombinedEvents(t *testing.T) {
	ct := corev1.Container{Name: "gw", Image: "chat-gateway:1.32.0"}
	tmpl := podTemplate("chat-gateway", ct)
	d := deployment("chat-gateway", 6, "2", tmpl)
	d.ManagedFields = []metav1.ManagedFieldsEntry{
		managed("kube-controller-manager", metav1.ManagedFieldsOperationUpdate, "scale", at(21), `{"f:spec":{"f:replicas":{}}}`),
		managed("manifest-sync", metav1.ManagedFieldsOperationApply, "", at(20), `{"f:spec":{"f:selector":{},"f:template":{}}}`),
		managed("kubectl-patch", metav1.ManagedFieldsOperationUpdate, "", at(4), `{"f:spec":{"f:template":{}}}`),
	}
	old := replicaSet(d, "g1", 1, at(0), "", tmpl)
	rs := replicaSet(d, "g2", 2, at(5), "", tmpl)
	hpa := &autoscalingv2.HorizontalPodAutoscaler{
		ObjectMeta: metav1.ObjectMeta{Name: "chat-gateway", Namespace: "ns"},
		Spec: autoscalingv2.HorizontalPodAutoscalerSpec{
			ScaleTargetRef: autoscalingv2.CrossVersionObjectReference{Kind: "Deployment", Name: "chat-gateway", APIVersion: "apps/v1"},
			MinReplicas:    ptr(int32(2)), MaxReplicas: 6,
		},
	}
	sync := cronJob("manifest-sync", "*/2 * * * *", at(0), corev1.Container{Name: "kubectl", Image: "kubectl:1.31",
		Args: []string{"apply", "--server-side", "--force-conflicts", "--field-manager=manifest-sync", "-f", "/manifests"}})
	sync.Namespace = "platform-gitops"
	other := cronJob("report", "0 * * * *", at(0), corev1.Container{Name: "r", Image: "report:1"})
	other.Namespace = "platform-gitops"
	cs := fake.NewClientset(d, old, rs, hpa, sync, other,
		jobOf(sync, 16, at(16), true), jobOf(sync, 18, at(18), true), jobOf(sync, 20, at(20), false),
		jobOf(other, 0, at(0), true),
		event("Deployment", "chat-gateway", "ScalingReplicaSet", "Scaled up replica set chat-gateway-g2 from 0 to 2", 1, at(5), at(5)),
		event("Deployment", "chat-gateway", "ScalingReplicaSet", "Scaled down replica set chat-gateway-g1 from 6 to 4", 1, at(5), at(5)),
		event("Deployment", "chat-gateway", "ScalingReplicaSet", "Scaled up replica set chat-gateway-g2 from 4 to 6", 1, at(8), at(8)),
		event("Deployment", "chat-gateway", "ScalingReplicaSet", combinedPrefix+"Scaled up replica set chat-gateway-g2 from 4 to 6", 5, at(12), at(21)),
		event("ReplicaSet", "chat-gateway-g2", "SuccessfulDelete", "Deleted pod: chat-gateway-g2-abcde", 4, at(12), at(20)),
		event("HorizontalPodAutoscaler", "chat-gateway", "SuccessfulRescale", "New size: 4; reason: cpu resource utilization (percentage of request) above target", 2, at(6), at(19)),
		event("HorizontalPodAutoscaler", "chat-gateway", "SuccessfulRescale", "New size: 6; reason: cpu resource utilization (percentage of request) above target", 2, at(8), at(21)),
	)
	b, err := Workload(context.Background(), cs, "ns", "Deployment", "chat-gateway", noLogs())
	if err != nil {
		t.Fatal(err)
	}
	var plain, combined int
	for _, e := range b.Events {
		if strings.HasSuffix(e.Message, "chat-gateway-g2 from 4 to 6") {
			if strings.HasPrefix(e.Message, combinedPrefix) {
				combined++
			} else {
				plain++
			}
		}
	}
	if plain != 1 || combined != 1 {
		t.Errorf("a combined event must stay apart from the plain event it shows (plain %d, combined %d): %+v", plain, combined, b.Events)
	}
	if hasLine(b.Observations, "scaled up from 4 to 6 (x6") {
		t.Errorf("the combined event's count is not six regrowths from 4: %q", b.Observations)
	}
	for _, want := range [][]string{
		{"something other than the autoscaler lowers spec.replicas", "announced the same size more than once within an hour (New size: 4 x2, New size: 6 x2) without ever scaling down"},
		{"current ReplicaSet chat-gateway-g2 deleted pods 4 times since it became current"},
		{"5 of this Deployment's ReplicaSet scalings were folded into combined events"},
		{"writers of this Deployment other than the autoscaler, newest first: manifest-sync (Apply) at 2026-12-20T14:20:00Z, kubectl-patch (Update) at 2026-12-20T14:04:00Z"},
		{"CronJob platform-gitops/manifest-sync (schedule \"*/2 * * * *\") is tied to this Deployment", `field manager "manifest-sync" writes this Deployment`, "newest Jobs started at 2026-12-20T14:20:00Z, 2026-12-20T14:18:00Z, 2026-12-20T14:16:00Z"},
	} {
		if !hasLine(b.Observations, want...) {
			t.Errorf("observations miss %q: %q", want, b.Observations)
		}
	}
	if len(b.Related) != 1 || b.Related[0].Name != "manifest-sync" || b.Related[0].Namespace != "platform-gitops" || len(b.Related[0].Jobs) != 3 || b.Related[0].Jobs[0].Status != "running" {
		t.Fatalf("related: %+v", b.Related)
	}
	if !strings.Contains(b.Related[0].Template["containers[kubectl].args"], "--field-manager=manifest-sync") {
		t.Errorf("the related CronJob's template should show what its Jobs run: %v", b.Related[0].Template)
	}

	// An autoscaler that scales down itself explains its own deletes.
	cs2 := fake.NewClientset(d, rs, hpa,
		event("ReplicaSet", "chat-gateway-g2", "SuccessfulDelete", "Deleted pod: chat-gateway-g2-abcde", 2, at(12), at(20)),
		event("HorizontalPodAutoscaler", "chat-gateway", "SuccessfulRescale", "New size: 6; reason: cpu resource utilization (percentage of request) above target", 2, at(8), at(21)),
		event("HorizontalPodAutoscaler", "chat-gateway", "SuccessfulRescale", "New size: 4; reason: All metrics below target", 1, at(9), at(9)),
	)
	b2, err := Workload(context.Background(), cs2, "ns", "Deployment", "chat-gateway", noLogs())
	if err != nil {
		t.Fatal(err)
	}
	if hasLine(b2.Observations, "something other than the autoscaler") {
		t.Errorf("the autoscaler scaled down itself: %q", b2.Observations)
	}
}

// The lock-bursts shape: the store's logs name the pod of a Job whose
// CronJob had its schedule patched; a sibling CronJob and one whose name
// is only a prefix of the logged pod's are not tied to it.
func TestWorkloadRelatedCronJobFromLogs(t *testing.T) {
	ct := corev1.Container{Name: "store", Image: "profile-store:5.2"}
	tmpl := podTemplate("profile-store", ct)
	d := deployment("profile-store", 1, "1", tmpl)
	rs := replicaSet(d, "s1", 1, at(0), "", tmpl)
	compact := cronJob("profile-store-compact", "*/3 * * * *", at(-600),
		corev1.Container{Name: "compact", Image: "store-tools:1", Env: []corev1.EnvVar{{Name: "COMPACT_MODE", Value: "exclusive"}, {Name: "STORE_TOKEN", Value: "hunter2-hunter2-hunter2-XYZ9"}}},
		managed("kubectl-client-side-apply", metav1.ManagedFieldsOperationUpdate, "", at(-600), `{"f:spec":{"f:jobTemplate":{}}}`),
		managed("kubectl-patch", metav1.ManagedFieldsOperationUpdate, "", at(10), `{"f:spec":{"f:schedule":{}}}`),
	)
	backup := cronJob("profile-store-backup", "*/5 * * * *", at(-600), corev1.Container{Name: "b", Image: "store-tools:1"})
	prefix := cronJob("profile-store", "0 0 * * *", at(-600), corev1.Container{Name: "p", Image: "store-tools:1"})
	cs := fake.NewClientset(d, rs, podOf(rs, "p1", at(0), ct), compact, backup, prefix,
		jobOf(compact, 12, at(12), true), jobOf(compact, 15, at(15), true), jobOf(backup, 15, at(15), true))
	logs := func(_ context.Context, _, _ string, o *corev1.PodLogOptions) (string, error) {
		if o.LimitBytes != nil {
			return "INFO profile-store 5.2 ready\n", nil
		}
		return "2026-12-20T14:15:01Z WARN compaction requested by profile-store-compact-29963415-w8m65 (mode=exclusive): entering maintenance mode\n" +
			"2026-12-20T14:15:56Z INFO compaction done, leaving maintenance mode\n", nil
	}
	b, err := Workload(context.Background(), cs, "ns", "Deployment", "profile-store", func(o *workloadOptions) { o.fetchLog = logs })
	if err != nil {
		t.Fatal(err)
	}
	if len(b.Related) != 1 || b.Related[0].Name != "profile-store-compact" {
		t.Fatalf("related: %+v", b.Related)
	}
	r := b.Related[0]
	if r.Template["containers[compact].env.COMPACT_MODE"] != "exclusive" || len(r.Jobs) != 2 {
		t.Errorf("related CronJob: %+v", r)
	}
	if !hasLine(b.Observations, `CronJob profile-store-compact (schedule "*/3 * * * *") is tied to this Deployment: this Deployment's pods log profile-store-compact-29963415-w8m65`,
		"spec.schedule was changed by kubectl-patch (Update) at 2026-12-20T14:10:00Z (the CronJob was created at 2026-12-20T04:00:00Z)",
		"newest Jobs started at 2026-12-20T14:15:00Z, 2026-12-20T14:12:00Z") {
		t.Errorf("observations miss the CronJob: %q", b.Observations)
	}
	backup.ManagedFields = []metav1.ManagedFieldsEntry{managed("kubectl", metav1.ManagedFieldsOperationApply, "", at(-600), `{"f:spec":{"f:schedule":{}}}`)}
	if got := scheduleChange(summarizeCronJob(backup, "x")); !strings.Contains(got, "unchanged since it was created") {
		t.Errorf("a schedule set at creation is not a change: %q", got)
	}
	if strings.Contains(bundleJSON(t, b), "hunter2") {
		t.Errorf("the related CronJob's env leaked a credential")
	}
}

// Review round 2: false fights and false ties the first delta made.

func hpaFor(name string) *autoscalingv2.HorizontalPodAutoscaler {
	return &autoscalingv2.HorizontalPodAutoscaler{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "ns"},
		Spec: autoscalingv2.HorizontalPodAutoscalerSpec{
			ScaleTargetRef: autoscalingv2.CrossVersionObjectReference{Kind: "Deployment", Name: name, APIVersion: "apps/v1"},
			MinReplicas:    ptr(int32(2)), MaxReplicas: 6,
		},
	}
}

// R1: rollback to an older ReplicaSet. Its SuccessfulDelete events come
// from the rollout away from it, not from a replica fight.
func TestWorkloadReviewRollbackDeletesAreNotAFight(t *testing.T) {
	ct := corev1.Container{Name: "app", Image: "app:1"}
	tmpl := podTemplate("app", ct)
	d := deployment("app", 4, "3", tmpl)
	g1 := replicaSet(d, "g1", 3, at(0), "", tmpl) // rolled back to: revision bumped to 3
	ct2 := ct
	ct2.Image = "app:2-bad"
	g2 := replicaSet(d, "g2", 2, at(5), "", podTemplate("app", ct2))
	cs := fake.NewClientset(d, g1, g2, hpaFor("app"),
		event("Deployment", "app", "ScalingReplicaSet", "Scaled up replica set app-g2 from 0 to 1", 1, at(5), at(5)),
		event("Deployment", "app", "ScalingReplicaSet", "Scaled down replica set app-g1 from 4 to 0", 1, at(7), at(7)),
		event("ReplicaSet", "app-g1", "SuccessfulDelete", "Deleted pod: app-g1-abcde", 4, at(5), at(7)),
		event("Deployment", "app", "ScalingReplicaSet", "Scaled up replica set app-g1 from 0 to 4", 1, at(10), at(10)),
		event("Deployment", "app", "ScalingReplicaSet", "Scaled down replica set app-g2 from 4 to 0", 1, at(11), at(11)),
	)
	b, err := Workload(context.Background(), cs, "ns", "Deployment", "app", noLogs())
	if err != nil {
		t.Fatal(err)
	}
	if hasLine(b.Observations, "something other than the autoscaler lowers spec.replicas") {
		t.Errorf("rollback misread as a replica fight: %q", b.Observations)
	}
}

// R2: the correlator keeps counting identical messages across hours
// (its LRU has no time expiry) while the HPA's scale-down event expires
// after the 1h event TTL. A count of 2 whose first occurrence is a day
// old is no evidence of a fight in the last hour.
func TestWorkloadReviewRepeatedSizeAcrossEventTTL(t *testing.T) {
	ct := corev1.Container{Name: "app", Image: "app:1"}
	tmpl := podTemplate("app", ct)
	d := deployment("app", 4, "1", tmpl)
	g1 := replicaSet(d, "g1", 1, at(-3000), "", tmpl)
	cs := fake.NewClientset(d, g1, hpaFor("app"),
		event("HorizontalPodAutoscaler", "app", "SuccessfulRescale", "New size: 4; reason: cpu resource utilization (percentage of request) above target", 2, at(-1440), at(10)),
	)
	b, err := Workload(context.Background(), cs, "ns", "Deployment", "app", noLogs())
	if err != nil {
		t.Fatal(err)
	}
	if hasLine(b.Observations, "something other than the autoscaler lowers spec.replicas") {
		t.Errorf("daily scale-up misread as a fight: %q", b.Observations)
	}
}

// R3: HPA scaling down from above maxReplicas says "above
// Spec.MaxReplicas", not "below target".
func TestWorkloadReviewAboveMaxIsAScaleDown(t *testing.T) {
	ct := corev1.Container{Name: "app", Image: "app:1"}
	tmpl := podTemplate("app", ct)
	d := deployment("app", 6, "1", tmpl)
	g1 := replicaSet(d, "g1", 1, at(-3000), "", tmpl)
	cs := fake.NewClientset(d, g1, hpaFor("app"),
		event("HorizontalPodAutoscaler", "app", "SuccessfulRescale", "New size: 6; reason: Current number of replicas above Spec.MaxReplicas", 2, at(1), at(20)),
		event("ReplicaSet", "app-g1", "SuccessfulDelete", "Deleted pod: app-g1-abcde", 8, at(1), at(20)),
	)
	b, err := Workload(context.Background(), cs, "ns", "Deployment", "app", noLogs())
	if err != nil {
		t.Fatal(err)
	}
	if hasLine(b.Observations, "without ever scaling down, so something else lowered") || hasLine(b.Observations, "never announced") {
		t.Errorf("HPA's own clamp-to-max scale-down misreported: %q", b.Observations)
	}
}

// R4: \b matches after '-', so CronJob "backup" is tied by a log line
// naming a pod of CronJob "db-backup".
func TestWorkloadReviewSuffixCronJobNameFalseLink(t *testing.T) {
	ct := corev1.Container{Name: "db", Image: "db:1"}
	tmpl := podTemplate("db", ct)
	d := deployment("db", 1, "1", tmpl)
	rs := replicaSet(d, "s1", 1, at(0), "", tmpl)
	dbBackup := cronJob("db-backup", "0 * * * *", at(-600), corev1.Container{Name: "b", Image: "tools:1"})
	nightly := cronJob("nightly", "0 3 * * *", at(-600), corev1.Container{Name: "n", Image: "tools:1"})
	backup := cronJob("backup", "0 3 * * *", at(-600), corev1.Container{Name: "b", Image: "tools:1"})
	cs := fake.NewClientset(d, rs, podOf(rs, "p1", at(0), ct), dbBackup, backup, nightly)
	logs := func(_ context.Context, _, _ string, o *corev1.PodLogOptions) (string, error) {
		return "2026-12-20T14:00:01Z WARN snapshot lock held by db-backup-29963400-w8m65\n" +
			"2026-12-20T14:00:02Z INFO wrote /backups/nightly-20261220.tar\n", nil
	}
	b, err := Workload(context.Background(), cs, "ns", "Deployment", "db", func(o *workloadOptions) { o.fetchLog = logs })
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range b.Related {
		if r.Name == "backup" || r.Name == "nightly" {
			t.Errorf("CronJob %s tied by another name's token or a date stamp: %+v", r.Name, r.Link)
		}
	}
	if len(b.Related) != 1 || b.Related[0].Name != "db-backup" {
		t.Errorf("CronJob db-backup, whose Job pod the logs name, should be tied: %+v", b.Related)
	}
}

// R5: managedFields time is per manager entry; the owner of
// spec.schedule changing only the image is reported as a schedule change.
func TestWorkloadReviewScheduleChangeIsEntryTime(t *testing.T) {
	cj := cronJob("job", "0 * * * *", at(-600), corev1.Container{Name: "b", Image: "tools:2"},
		managed("helm", metav1.ManagedFieldsOperationUpdate, "", at(10), `{"f:spec":{"f:schedule":{},"f:jobTemplate":{}}}`))
	got := scheduleChange(summarizeCronJob(cj, "x"))
	if strings.Contains(got, "spec.schedule was changed") {
		t.Errorf("an image bump by the schedule's owner is reported as a schedule change: %q", got)
	}
}

// R6: the image is cut from the related template when the job has many env vars.
func TestWorkloadReviewRelatedTemplateDropsImage(t *testing.T) {
	ct := corev1.Container{Name: "j", Image: "tools:9"}
	for i := 0; i < 20; i++ {
		ct.Env = append(ct.Env, corev1.EnvVar{Name: fmt.Sprintf("V%02d", i), Value: "x"})
	}
	cj := cronJob("job", "0 * * * *", at(-600), ct)
	r := summarizeCronJob(cj, "x")
	if r.Template["containers[j].image"] == "" {
		t.Errorf("image dropped from related template: %v", r.Template)
	}
}

// R7: every call lists all CronJobs cluster-wide when the workload has
// any non-HPA writer (its creator always is one).
func TestWorkloadReviewClusterWideListOnEveryCall(t *testing.T) {
	ct := corev1.Container{Name: "app", Image: "app:1"}
	tmpl := podTemplate("app", ct)
	d := deployment("app", 1, "1", tmpl)
	d.ManagedFields = []metav1.ManagedFieldsEntry{
		managed("kubectl-client-side-apply", metav1.ManagedFieldsOperationUpdate, "", at(0), `{"f:spec":{"f:replicas":{},"f:template":{}}}`),
	}
	rs := replicaSet(d, "s1", 1, at(0), "", tmpl)
	cs := fake.NewClientset(d, rs)
	b, err := Workload(context.Background(), cs, "ns", "Deployment", "app", noLogs())
	if err != nil {
		t.Fatal(err)
	}
	n := 0
	for _, a := range cs.Actions() {
		if l, ok := a.(k8stesting.ListAction); ok && a.GetResource().Resource == "cronjobs" && l.GetNamespace() == "" {
			n++
		}
	}
	if n > 0 {
		t.Errorf("cluster-wide CronJob list issued for a plain kubectl-applied Deployment (%d), notes %q", n, b.Notes)
	}
}
