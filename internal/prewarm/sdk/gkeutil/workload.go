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
	"fmt"
	"strings"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes"
)

// WorkloadBundle is the evidence for one Deployment, StatefulSet or
// DaemonSet in a single JSON-friendly, size-bounded, secret-safe value:
// the spec as written, the resources its containers really get, the
// revision history with what changed, who writes spec.replicas and the
// template, the autoscaler, the pods (with a few log lines each), the
// events, the Services in front of it, and the CronJobs tied to it (one
// whose name writes the workload, or whose Job pods its logs or events
// name). Observations lists facts
// worth checking first (a limit nobody declared, a scale-down the
// autoscaler didn't make, a log pattern only some pods show); they are
// evidence, not conclusions. Notes lists reads that failed (forbidden,
// for example) and anything left out to stay within the size bound.
type WorkloadBundle struct {
	Kind         string               `json:"kind"`
	Namespace    string               `json:"namespace"`
	Name         string               `json:"name"`
	CollectedAt  string               `json:"collected_at"`
	Created      string               `json:"created,omitempty"`
	Generation   int64                `json:"generation"`
	Annotations  map[string]string    `json:"annotations,omitempty"`
	Spec         WorkloadSpec         `json:"spec"`
	Status       WorkloadStatus       `json:"status"`
	Resources    []EffectiveResources `json:"effective_resources,omitempty"`
	LimitRanges  []LimitRangeSummary  `json:"limit_ranges,omitempty"`
	Revisions    []WorkloadRevision   `json:"revisions,omitempty"`
	Writers      []FieldWriter        `json:"writers,omitempty"`
	HPA          *HPASummary          `json:"hpa,omitempty"`
	Pods         []PodState           `json:"pods,omitempty"`
	Events       []EventSummary       `json:"events,omitempty"`
	Services     []ServiceSummary     `json:"services,omitempty"`
	Related      []RelatedCronJob     `json:"related_cronjobs,omitempty"`
	Observations []string             `json:"observations,omitempty"`
	Notes        []string             `json:"notes,omitempty"`
}

// WorkloadSpec is the workload's spec. Template is the pod template
// flattened to "path": "value" pairs (containers[app].image,
// containers[app].env.LOG_LEVEL, containers[app].resources.limits.cpu,
// ...), so no field is hidden; env literals that look like credentials
// and long command or args strings are replaced (see Redacted).
type WorkloadSpec struct {
	Replicas        *int32            `json:"replicas,omitempty"`
	Strategy        string            `json:"strategy,omitempty"`
	Selector        string            `json:"selector"`
	MinReadySeconds int32             `json:"min_ready_seconds,omitempty"`
	Paused          bool              `json:"paused,omitempty"`
	Template        map[string]string `json:"template"`
}

// WorkloadStatus is the controller's view of the workload.
type WorkloadStatus struct {
	Replicas           int32    `json:"replicas"`
	Ready              int32    `json:"ready"`
	Updated            int32    `json:"updated"`
	Available          int32    `json:"available"`
	ObservedGeneration int64    `json:"observed_generation"`
	CurrentRevision    string   `json:"current_revision,omitempty"`
	UpdateRevision     string   `json:"update_revision,omitempty"`
	Conditions         []string `json:"conditions,omitempty"`
}

// EffectiveResources is what a container created from the current
// template gets: each value is the one declared in the template, or the
// default a namespace LimitRange injects at admission, and Source says
// which ("declared", "limitrange:<name>", or "request defaults to the
// limit"). Pods already running keep what they were admitted with; see
// PodContainerState.
type EffectiveResources struct {
	Container string                   `json:"container"`
	Init      bool                     `json:"init,omitempty"`
	Requests  map[string]ResourceValue `json:"requests,omitempty"`
	Limits    map[string]ResourceValue `json:"limits,omitempty"`
}

// ResourceValue is one request or limit and where it comes from.
type ResourceValue struct {
	Value  string `json:"value"`
	Source string `json:"source"`
}

// LimitRangeSummary is one LimitRange in the workload's namespace, with
// its Container-type defaults and bounds; other limit types are listed
// compactly in Other.
type LimitRangeSummary struct {
	Name           string            `json:"name"`
	Created        string            `json:"created,omitempty"`
	Default        map[string]string `json:"default,omitempty"`
	DefaultRequest map[string]string `json:"default_request,omitempty"`
	Max            map[string]string `json:"max,omitempty"`
	Min            map[string]string `json:"min,omitempty"`
	Other          []string          `json:"other,omitempty"`
}

// WorkloadRevision is one entry of the rollout history (a ReplicaSet for
// a Deployment, a ControllerRevision otherwise), oldest first. Changes
// lists what its pod template changed against the previous revision, as
// flattened template paths.
type WorkloadRevision struct {
	Revision    int64    `json:"revision"`
	Name        string   `json:"name"`
	Created     string   `json:"created,omitempty"`
	ChangeCause string   `json:"change_cause,omitempty"`
	Current     bool     `json:"current,omitempty"`
	Replicas    string   `json:"replicas,omitempty"`
	Images      []string `json:"images,omitempty"`
	Changes     []string `json:"changes,omitempty"`
}

// FieldWriter is one managedFields entry of the workload: a field
// manager, how it last wrote, when, and which parts of the spec it owns.
// HPA marks an autoscaler's write through the scale subresource.
type FieldWriter struct {
	Manager     string   `json:"manager"`
	Operation   string   `json:"operation"`
	Subresource string   `json:"subresource,omitempty"`
	Time        string   `json:"time,omitempty"`
	Fields      []string `json:"fields,omitempty"`
	HPA         bool     `json:"hpa,omitempty"`
}

// HPASummary is the HorizontalPodAutoscaler targeting the workload.
type HPASummary struct {
	Name           string   `json:"name"`
	MinReplicas    int32    `json:"min_replicas"`
	MaxReplicas    int32    `json:"max_replicas"`
	Current        int32    `json:"current_replicas"`
	Desired        int32    `json:"desired_replicas"`
	Targets        []string `json:"targets,omitempty"`
	CurrentMetrics []string `json:"current_metrics,omitempty"`
	Conditions     []string `json:"conditions,omitempty"`
	LastScaleTime  string   `json:"last_scale_time,omitempty"`
}

// PodState is one of the workload's pods.
type PodState struct {
	Name       string              `json:"name"`
	Phase      string              `json:"phase"`
	Ready      string              `json:"ready"`
	Node       string              `json:"node,omitempty"`
	Created    string              `json:"created,omitempty"`
	Started    string              `json:"started,omitempty"`
	Revision   string              `json:"revision,omitempty"`
	Restarts   int32               `json:"restarts"`
	Reason     string              `json:"reason,omitempty"`
	Message    string              `json:"message,omitempty"`
	Deleting   bool                `json:"deleting,omitempty"`
	Containers []PodContainerState `json:"containers,omitempty"`
	Logs       []PodLogs           `json:"logs,omitempty"`
}

// PodContainerState is one container of a pod: its state, its last
// termination, the resources it was admitted with, and which of those
// its template does not declare (InjectedResources, with the pod's
// kubernetes.io/limit-ranger annotation when it has one).
type PodContainerState struct {
	Name              string            `json:"name"`
	Init              bool              `json:"init,omitempty"`
	State             string            `json:"state"`
	Ready             bool              `json:"ready"`
	Restarts          int32             `json:"restarts"`
	LastTermination   string            `json:"last_termination,omitempty"`
	Requests          map[string]string `json:"requests,omitempty"`
	Limits            map[string]string `json:"limits,omitempty"`
	InjectedResources []string          `json:"injected_resources,omitempty"`
}

// PodLogs is a container's first log lines (since it started) and its
// recent lines clustered into counted templates.
type PodLogs struct {
	Container string       `json:"container"`
	First     []string     `json:"first,omitempty"`
	Recent    []LogCluster `json:"recent,omitempty"`
}

// EventSummary is one event (deduplicated by object, reason and message)
// on the workload, its ReplicaSets or revisions, its pods, or its HPA.
type EventSummary struct {
	Object  string `json:"object"`
	Type    string `json:"type"`
	Reason  string `json:"reason"`
	Message string `json:"message"`
	Count   int32  `json:"count"`
	First   string `json:"first,omitempty"`
	Last    string `json:"last,omitempty"`
}

// ServiceSummary is a Service whose selector matches the workload's pod
// template, with its EndpointSlice endpoint counts.
type ServiceSummary struct {
	Name     string   `json:"name"`
	Type     string   `json:"type,omitempty"`
	Ports    []string `json:"ports,omitempty"`
	Ready    int      `json:"ready_endpoints"`
	NotReady int      `json:"not_ready_endpoints"`
}

// WorkloadOption tunes Workload.
type WorkloadOption func(*workloadOptions)

type workloadOptions struct {
	maxPods     int
	logPods     int
	logTail     int64
	maxEvents   int
	maxBytes    int
	logsEnabled bool
	now         func() time.Time
	// fetchLog replaces the pods/log read in tests: client-go's fake
	// clientset answers every log read with the same text.
	fetchLog func(ctx context.Context, ns, pod string, o *corev1.PodLogOptions) (string, error)
}

func defaultWorkloadOptions() workloadOptions {
	return workloadOptions{
		maxPods:     20,
		logPods:     8,
		logTail:     200,
		maxEvents:   40,
		maxBytes:    48 << 10,
		logsEnabled: true,
		now:         time.Now,
	}
}

// WithMaxPods caps the pods listed (default 20).
func WithMaxPods(n int) WorkloadOption { return func(o *workloadOptions) { o.maxPods = n } }

// WithMaxEvents caps the events kept, newest first (default 40).
func WithMaxEvents(n int) WorkloadOption { return func(o *workloadOptions) { o.maxEvents = n } }

// WithLogs sets how many pods get log lines (default 8) and how many
// recent lines per container are clustered (default 200); pods <= 0
// turns logs off.
func WithLogs(pods int, tailLines int64) WorkloadOption {
	return func(o *workloadOptions) {
		o.logPods, o.logTail, o.logsEnabled = pods, tailLines, pods > 0 && tailLines > 0
	}
}

// WithMaxBytes bounds the bundle's JSON size (default 48 KiB). Over the
// bound, Workload drops logs, then events, then pods, and says so in
// Notes.
func WithMaxBytes(n int) WorkloadOption { return func(o *workloadOptions) { o.maxBytes = n } }

// workloadObject is the part of a Deployment, StatefulSet or DaemonSet
// the bundle reads, so the rest of the code is kind-agnostic.
type workloadObject struct {
	kind     string
	meta     metav1.ObjectMeta
	selector *metav1.LabelSelector
	template corev1.PodTemplateSpec
	spec     WorkloadSpec
	status   WorkloadStatus
}

// Workload collects the evidence bundle for one workload. kind is
// Deployment, StatefulSet or DaemonSet (case-insensitive; deploy, sts
// and ds work too). Only reading the workload itself can fail the call;
// every other read that fails (forbidden, for example) becomes a note in
// the bundle. It needs get on the workload and list on its pods,
// ReplicaSets or ControllerRevisions, LimitRanges, HPAs, events,
// Services and EndpointSlices, plus pods/log; it never reads Secrets.
func Workload(ctx context.Context, cs kubernetes.Interface, namespace, kind, name string, opts ...WorkloadOption) (*WorkloadBundle, error) {
	o := defaultWorkloadOptions()
	for _, opt := range opts {
		opt(&o)
	}
	obj, err := getWorkload(ctx, cs, namespace, kind, name)
	if err != nil {
		return nil, err
	}
	c := &collector{ctx: ctx, cs: cs, ns: namespace, obj: obj, opts: o}
	return c.collect(), nil
}

func getWorkload(ctx context.Context, cs kubernetes.Interface, ns, kind, name string) (*workloadObject, error) {
	switch strings.ToLower(kind) {
	case "deployment", "deployments", "deploy":
		d, err := cs.AppsV1().Deployments(ns).Get(ctx, name, metav1.GetOptions{})
		if err != nil {
			return nil, fmt.Errorf("reading Deployment %s/%s: %w", ns, name, err)
		}
		return fromDeployment(d), nil
	case "statefulset", "statefulsets", "sts":
		s, err := cs.AppsV1().StatefulSets(ns).Get(ctx, name, metav1.GetOptions{})
		if err != nil {
			return nil, fmt.Errorf("reading StatefulSet %s/%s: %w", ns, name, err)
		}
		return fromStatefulSet(s), nil
	case "daemonset", "daemonsets", "ds":
		d, err := cs.AppsV1().DaemonSets(ns).Get(ctx, name, metav1.GetOptions{})
		if err != nil {
			return nil, fmt.Errorf("reading DaemonSet %s/%s: %w", ns, name, err)
		}
		return fromDaemonSet(d), nil
	default:
		return nil, fmt.Errorf("gkeutil.Workload: kind %q: want Deployment, StatefulSet or DaemonSet", kind)
	}
}

func fromDeployment(d *appsv1.Deployment) *workloadObject {
	st := d.Spec.Strategy
	strategy := string(st.Type)
	if ru := st.RollingUpdate; ru != nil {
		strategy += fmt.Sprintf(" maxSurge=%s maxUnavailable=%s", intOrStr(ru.MaxSurge), intOrStr(ru.MaxUnavailable))
	}
	return &workloadObject{
		kind: "Deployment", meta: d.ObjectMeta, selector: d.Spec.Selector, template: d.Spec.Template,
		spec: WorkloadSpec{
			Replicas: d.Spec.Replicas, Strategy: strategy, MinReadySeconds: d.Spec.MinReadySeconds, Paused: d.Spec.Paused,
		},
		status: WorkloadStatus{
			Replicas: d.Status.Replicas, Ready: d.Status.ReadyReplicas, Updated: d.Status.UpdatedReplicas,
			Available: d.Status.AvailableReplicas, ObservedGeneration: d.Status.ObservedGeneration,
			CurrentRevision: d.Annotations[revisionAnnotation],
			Conditions:      deploymentConditions(d.Status.Conditions),
		},
	}
}

func fromStatefulSet(s *appsv1.StatefulSet) *workloadObject {
	strategy := string(s.Spec.UpdateStrategy.Type)
	if ru := s.Spec.UpdateStrategy.RollingUpdate; ru != nil && ru.Partition != nil {
		strategy += fmt.Sprintf(" partition=%d", *ru.Partition)
	}
	strategy += " podManagement=" + string(s.Spec.PodManagementPolicy)
	var conds []string
	for _, c := range s.Status.Conditions {
		conds = append(conds, condString(string(c.Type), string(c.Status), c.Reason, c.Message, c.LastTransitionTime))
	}
	return &workloadObject{
		kind: "StatefulSet", meta: s.ObjectMeta, selector: s.Spec.Selector, template: s.Spec.Template,
		spec: WorkloadSpec{Replicas: s.Spec.Replicas, Strategy: strategy, MinReadySeconds: s.Spec.MinReadySeconds},
		status: WorkloadStatus{
			Replicas: s.Status.Replicas, Ready: s.Status.ReadyReplicas, Updated: s.Status.UpdatedReplicas,
			Available: s.Status.AvailableReplicas, ObservedGeneration: s.Status.ObservedGeneration,
			CurrentRevision: s.Status.CurrentRevision, UpdateRevision: s.Status.UpdateRevision, Conditions: conds,
		},
	}
}

func fromDaemonSet(d *appsv1.DaemonSet) *workloadObject {
	strategy := string(d.Spec.UpdateStrategy.Type)
	if ru := d.Spec.UpdateStrategy.RollingUpdate; ru != nil {
		strategy += fmt.Sprintf(" maxSurge=%s maxUnavailable=%s", intOrStr(ru.MaxSurge), intOrStr(ru.MaxUnavailable))
	}
	var conds []string
	for _, c := range d.Status.Conditions {
		conds = append(conds, condString(string(c.Type), string(c.Status), c.Reason, c.Message, c.LastTransitionTime))
	}
	desired := d.Status.DesiredNumberScheduled
	return &workloadObject{
		kind: "DaemonSet", meta: d.ObjectMeta, selector: d.Spec.Selector, template: d.Spec.Template,
		spec: WorkloadSpec{Replicas: &desired, Strategy: strategy, MinReadySeconds: d.Spec.MinReadySeconds},
		status: WorkloadStatus{
			Replicas: d.Status.CurrentNumberScheduled, Ready: d.Status.NumberReady, Updated: d.Status.UpdatedNumberScheduled,
			Available: d.Status.NumberAvailable, ObservedGeneration: d.Status.ObservedGeneration, Conditions: conds,
		},
	}
}

func deploymentConditions(cs []appsv1.DeploymentCondition) []string {
	var out []string
	for _, c := range cs {
		out = append(out, condString(string(c.Type), string(c.Status), c.Reason, c.Message, c.LastUpdateTime))
	}
	return out
}

// collector gathers one bundle. Reads that fail add a note and leave
// their section empty.
type collector struct {
	ctx  context.Context
	cs   kubernetes.Interface
	ns   string
	obj  *workloadObject
	opts workloadOptions
	b    *WorkloadBundle
	sel  labels.Selector
	// noSel is set when the selector can't be used: pods and revisions
	// are then not read (an empty selector string lists
	// everything in the namespace).
	noSel bool

	pods      []corev1.Pod
	revisions []revisionSource
	limits    []corev1.LimitRange
	// allEvents is every relevant event group, before capEvents; the
	// observations read these, not the capped list.
	allEvents []EventSummary
	// hpaCombined is set when the event recorder folded some of the
	// HPA's events into one ("combined from similar events"), which
	// hides the sizes those announced.
	hpaCombined bool
	// scaleCombined counts the workload's ReplicaSet scalings the event
	// recorder folded into combined events; their sizes are lost.
	scaleCombined int32
	// logTexts are the masked log texts read, searched for the names of
	// related CronJobs' pods.
	logTexts []string
}

// revisionSource is a ReplicaSet or ControllerRevision, normalized.
type revisionSource struct {
	name     string
	uid      types.UID
	hash     string
	revision int64
	created  metav1.Time
	cause    string
	replicas string
	template corev1.PodTemplateSpec
}

func (c *collector) collect() *WorkloadBundle {
	obj := c.obj
	c.b = &WorkloadBundle{
		Kind: obj.kind, Namespace: c.ns, Name: obj.meta.Name,
		CollectedAt: c.opts.now().UTC().Format(time.RFC3339),
		Created:     ts(obj.meta.CreationTimestamp), Generation: obj.meta.Generation,
		Annotations: compactAnnotations(obj.meta.Annotations),
		Spec:        obj.spec, Status: obj.status,
	}
	c.b.Spec.Selector = metav1.FormatLabelSelector(obj.selector)
	c.b.Spec.Template = flattenTemplate(&obj.template).display()
	sel, err := metav1.LabelSelectorAsSelector(obj.selector)
	if obj.selector == nil || err != nil || sel.Empty() || sel.String() == "" {
		c.note("selector %q is missing or unusable; pods and revisions were not read", c.b.Spec.Selector)
		c.noSel = true
	}
	c.sel = sel

	c.readLimitRanges()
	c.b.Resources = effectiveResources(&obj.template, c.limits)
	c.readRevisions()
	c.readPods()
	c.b.Writers = fieldWriters(obj.meta.ManagedFields)
	hpaName := c.readHPA()
	c.readEvents(hpaName)
	c.readServices()
	c.readLogs()
	c.readRelated()
	c.observe(hpaName)
	c.bound()
	return c.b
}

func (c *collector) note(format string, args ...any) {
	c.b.Notes = append(c.b.Notes, fmt.Sprintf(format, args...))
}

// readFailed records a failed read as a note, naming the resource.
func (c *collector) readFailed(what string, err error) {
	c.note("could not read %s: %s", what, truncateUTF8(maskInlineSecrets(err.Error()), 200))
}
