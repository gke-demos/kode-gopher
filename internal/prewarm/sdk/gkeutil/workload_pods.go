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
	"fmt"
	"regexp"
	"slices"
	"sort"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	discoveryv1 "k8s.io/api/discovery/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
)

const (
	// maxEventMessage caps one event message.
	maxEventMessage = 240
	// maxEventList caps the namespace events read.
	maxEventList = 5000
	// maxServices and maxPorts cap the Services listed.
	maxServices = 10
	maxPorts    = 8
)

func (c *collector) readPods() {
	if c.noSel {
		return
	}
	list, err := c.cs.CoreV1().Pods(c.ns).List(c.ctx, metav1.ListOptions{LabelSelector: c.sel.String()})
	if err != nil {
		c.readFailed("pods", err)
		return
	}
	for i := range list.Items {
		if c.ownsPod(&list.Items[i]) {
			c.pods = append(c.pods, list.Items[i])
		}
	}
	keep := c.pods
	if len(keep) > c.opts.maxPods && c.opts.maxPods >= 0 {
		keep = pickPods(keep, c.opts.maxPods)
		c.note("pods: listed %d of %d (abnormal first, then newest); WithMaxPods raises the cap", len(keep), len(c.pods))
	}
	sort.SliceStable(keep, func(i, j int) bool {
		return keep[i].CreationTimestamp.Before(&keep[j].CreationTimestamp)
	})
	for i := range keep {
		c.b.Pods = append(c.b.Pods, c.podState(&keep[i]))
	}
}

// ownsPod says whether p belongs to the workload, when ownership can be
// told: a Deployment's pods are owned by one of its ReplicaSets, other
// workloads own their pods directly. Without revisions, the selector
// decides.
func (c *collector) ownsPod(p *corev1.Pod) bool {
	if c.obj.kind != "Deployment" {
		return ownedBy(p.OwnerReferences, c.obj.kind, c.obj.meta.Name, c.obj.meta.UID)
	}
	if len(c.revisions) == 0 {
		return true
	}
	for i := range c.revisions {
		if ownedBy(p.OwnerReferences, "ReplicaSet", c.revisions[i].name, c.revisions[i].uid) {
			return true
		}
	}
	return false
}

// pickPods keeps n pods: abnormal ones first, then the newest.
func pickPods(pods []corev1.Pod, n int) []corev1.Pod {
	cp := append([]corev1.Pod(nil), pods...)
	abn := func(p *corev1.Pod) bool { _, a := summarizePod(p); return a }
	sort.SliceStable(cp, func(i, j int) bool {
		ai, aj := abn(&cp[i]), abn(&cp[j])
		if ai != aj {
			return ai
		}
		return cp[j].CreationTimestamp.Before(&cp[i].CreationTimestamp)
	})
	return cp[:n]
}

func (c *collector) podState(p *corev1.Pod) PodState {
	sum, _ := summarizePod(p)
	tmpl, rev := c.templateFor(p)
	st := PodState{
		Name: p.Name, Phase: sum.Phase, Ready: sum.Ready, Node: sum.Node, Created: ts(p.CreationTimestamp),
		Revision: rev, Restarts: sum.Restarts, Reason: sum.Reason, Message: sum.Message,
		Deleting: p.DeletionTimestamp != nil,
	}
	if p.Status.StartTime != nil {
		st.Started = ts(*p.Status.StartTime)
	}
	statuses := map[string]corev1.ContainerStatus{}
	for _, s := range append(append([]corev1.ContainerStatus{}, p.Status.InitContainerStatuses...), p.Status.ContainerStatuses...) {
		statuses[s.Name] = s
	}
	tmplCt := map[string]*corev1.Container{}
	for i := range tmpl.Spec.InitContainers {
		tmplCt[tmpl.Spec.InitContainers[i].Name] = &tmpl.Spec.InitContainers[i]
	}
	for i := range tmpl.Spec.Containers {
		tmplCt[tmpl.Spec.Containers[i].Name] = &tmpl.Spec.Containers[i]
	}
	for i := range p.Spec.InitContainers {
		st.Containers = append(st.Containers, containerState(&p.Spec.InitContainers[i], true, statuses, tmplCt))
	}
	for i := range p.Spec.Containers {
		st.Containers = append(st.Containers, containerState(&p.Spec.Containers[i], false, statuses, tmplCt))
	}
	if a := p.Annotations[limitRangerAnnotation]; a != "" {
		st.Containers = annotateInjected(st.Containers, a)
	}
	return st
}

func containerState(ct *corev1.Container, init bool, statuses map[string]corev1.ContainerStatus, tmpl map[string]*corev1.Container) PodContainerState {
	cs := statuses[ct.Name]
	state, msg := describeContainerState(cs)
	if msg != "" {
		state += ": " + truncateUTF8(maskInlineSecrets(msg), 200)
	}
	out := PodContainerState{Name: ct.Name, Init: init, State: state, Ready: cs.Ready, Restarts: cs.RestartCount,
		Requests: quantities(ct.Resources.Requests), Limits: quantities(ct.Resources.Limits)}
	if t := cs.LastTerminationState.Terminated; t != nil {
		out.LastTermination = fmt.Sprintf("%s exit=%d finished=%s", t.Reason, t.ExitCode, ts(t.FinishedAt))
	}
	if tc := tmpl[ct.Name]; tc != nil {
		out.InjectedResources = injectedResources(ct, tc)
	}
	return out
}

// annotateInjected adds the pod's kubernetes.io/limit-ranger
// annotation to the containers it names.
func annotateInjected(cts []PodContainerState, ann string) []PodContainerState {
	for i := range cts {
		named := regexp.MustCompile(`container ` + regexp.QuoteMeta(cts[i].Name) + `(;|$)`)
		if len(cts[i].InjectedResources) > 0 && named.MatchString(ann) {
			cts[i].InjectedResources = append(cts[i].InjectedResources, "set by LimitRanger: "+truncateUTF8(ann, 200))
		}
	}
	return cts
}

// ownPodName says whether a pod name, possibly of a pod already gone,
// is one the workload's controller generates: <replicaset>-<5 chars>
// for a Deployment, <name>-<ordinal> for a StatefulSet, <name>-<5
// chars> for a DaemonSet. A prefix alone would also match workloads
// named <name>-something.
func (c *collector) ownPodName(pod string) bool {
	suffixOf := func(prefix string) (string, bool) {
		return strings.CutPrefix(pod, prefix+"-")
	}
	switch c.obj.kind {
	case "Deployment":
		for _, r := range c.revisions {
			if sfx, ok := suffixOf(r.name); ok && reGenSuffix.MatchString(sfx) {
				return true
			}
		}
	case "StatefulSet":
		sfx, ok := suffixOf(c.obj.meta.Name)
		return ok && reOrdinal.MatchString(sfx)
	case "DaemonSet":
		sfx, ok := suffixOf(c.obj.meta.Name)
		return ok && reGenSuffix.MatchString(sfx)
	}
	return false
}

var (
	reGenSuffix = regexp.MustCompile(`^[a-z0-9]{5}$`)
	reOrdinal   = regexp.MustCompile(`^[0-9]+$`)
)

// eventTime is when an event last happened, whichever field the
// reporter filled.
func eventTime(e *corev1.Event) time.Time {
	switch {
	case !e.LastTimestamp.IsZero():
		return e.LastTimestamp.Time
	case !e.EventTime.IsZero():
		if e.Series != nil && !e.Series.LastObservedTime.IsZero() {
			return e.Series.LastObservedTime.Time
		}
		return e.EventTime.Time
	case !e.FirstTimestamp.IsZero():
		return e.FirstTimestamp.Time
	}
	return e.CreationTimestamp.Time
}

func eventFirst(e *corev1.Event) time.Time {
	switch {
	case !e.FirstTimestamp.IsZero():
		return e.FirstTimestamp.Time
	case !e.EventTime.IsZero():
		return e.EventTime.Time
	}
	return eventTime(e)
}

func eventCount(e *corev1.Event) int32 {
	switch {
	case e.Series != nil && e.Series.Count > 0:
		return e.Series.Count
	case e.Count > 0:
		return e.Count
	}
	return 1
}

// relevantEvent says whether an event is about the workload, one of its
// revisions, one of its pods (including deleted ones, by name prefix),
// or its HPA.
func (c *collector) relevantEvent(io corev1.ObjectReference, hpaName string) bool {
	name := c.obj.meta.Name
	switch io.Kind {
	case c.obj.kind:
		return io.Name == name
	case "HorizontalPodAutoscaler":
		return hpaName != "" && io.Name == hpaName
	case "ReplicaSet", "ControllerRevision":
		for _, r := range c.revisions {
			if r.name == io.Name {
				return true
			}
		}
	case "Pod":
		if c.ownPodName(io.Name) {
			return true
		}
		for i := range c.pods {
			if c.pods[i].Name == io.Name {
				return true
			}
		}
	}
	return false
}

type eventAgg struct {
	sum         EventSummary
	kind        string
	objects     []string
	first, last time.Time
}

var (
	reIPv4 = regexp.MustCompile(`\b\d{1,3}(?:\.\d{1,3}){3}\b`)
	// combinedPrefix is what client-go's event aggregator puts before
	// the latest message when it folds similar events into one.
	combinedPrefix = "(combined from similar events): "
)

// eventGroupMessage is an event's message with what differs between
// the workload's pods (pod names, pod IPs) replaced, so one line per
// reason covers every pod: "Started container app" x6, not six lines.
// A combined event keeps its prefix: its count covers every event folded
// into it, not repeats of the one message it shows, so it must not be
// merged with that message's own event.
func (c *collector) eventGroupMessage(e *corev1.Event) string {
	msg := strings.TrimSpace(e.Message)
	if e.InvolvedObject.Kind == "Pod" {
		msg = strings.ReplaceAll(msg, e.InvolvedObject.Name, "<pod>")
		msg = reIPv4.ReplaceAllString(msg, "<ip>")
	}
	if e.InvolvedObject.Kind == "ReplicaSet" || e.InvolvedObject.Kind == c.obj.kind {
		if i := strings.Index(msg, "pod: "); i >= 0 {
			msg = msg[:i] + "pod: <pod>"
		}
	}
	return truncateUTF8(maskInlineSecrets(msg), maxEventMessage)
}

func (c *collector) readEvents(hpaName string) {
	list, err := c.cs.CoreV1().Events(c.ns).List(c.ctx, metav1.ListOptions{Limit: maxEventList})
	if err != nil {
		c.readFailed("events", err)
		return
	}
	if list.Continue != "" {
		c.note("events: read the first %d of the namespace's events only", maxEventList)
	}
	byKey := map[string]*eventAgg{}
	for i := range list.Items {
		e := &list.Items[i]
		if !c.relevantEvent(e.InvolvedObject, hpaName) {
			continue
		}
		io := e.InvolvedObject
		c.markCombined(e)
		group := io.Kind + "/" + io.Name
		if io.Kind == "Pod" {
			group = "Pod"
		}
		msg := c.eventGroupMessage(e)
		key := group + "\x00" + e.Type + "\x00" + e.Reason + "\x00" + msg
		a := byKey[key]
		if a == nil {
			a = &eventAgg{sum: EventSummary{Type: e.Type, Reason: e.Reason, Message: msg}, kind: io.Kind}
			byKey[key] = a
		}
		if !slices.Contains(a.objects, io.Name) {
			a.objects = append(a.objects, io.Name)
		}
		a.first = minTime(a.first, eventFirst(e))
		a.last = maxTime(a.last, eventTime(e))
		a.sum.Count += eventCount(e)
	}
	aggs := make([]*eventAgg, 0, len(byKey))
	for _, a := range byKey {
		a.sum.First, a.sum.Last = rfc(a.first), rfc(a.last)
		a.sum.Object = objectLabel(a.kind, a.objects)
		aggs = append(aggs, a)
	}
	sort.Slice(aggs, func(i, j int) bool {
		if !aggs[i].last.Equal(aggs[j].last) {
			return aggs[i].last.Before(aggs[j].last)
		}
		return aggs[i].sum.Message < aggs[j].sum.Message
	})
	for _, a := range aggs {
		c.allEvents = append(c.allEvents, a.sum)
	}
	c.b.Events = capEvents(c.allEvents, c.opts.maxEvents)
	if n, kept := len(c.allEvents), len(c.b.Events); kept < n {
		c.note("events: kept %d of %d (routine pod events dropped first, then the oldest)", kept, n)
	}
}

// markCombined records whether the event recorder folded the HPA's
// rescales or the workload's ReplicaSet scalings into one event.
func (c *collector) markCombined(e *corev1.Event) {
	if !strings.HasPrefix(strings.TrimSpace(e.Message), combinedPrefix) {
		return
	}
	io := e.InvolvedObject
	switch {
	case io.Kind == "HorizontalPodAutoscaler":
		c.hpaCombined = true
	case io.Kind == c.obj.kind && io.Name == c.obj.meta.Name && e.Reason == "ScalingReplicaSet":
		c.scaleCombined += eventCount(e)
	}
}

// objectLabel names an event group's objects: "Pod/a" for one, "Pod x3
// (a, b, c)" for several, listing at most three.
func objectLabel(kind string, names []string) string {
	sort.Strings(names)
	if len(names) == 1 {
		return kind + "/" + names[0]
	}
	shown := names
	if len(shown) > 3 {
		shown = shown[:3]
	}
	s := fmt.Sprintf("%s x%d (%s", kind, len(names), strings.Join(shown, ", "))
	if len(names) > 3 {
		s += ", ..."
	}
	return s + ")"
}

// routineEvent is a Normal event about a pod's own lifecycle, or a
// ReplicaSet creating or deleting pods: the first thing dropped when
// events must be cut.
func routineEvent(e EventSummary) bool {
	if e.Type != corev1.EventTypeNormal {
		return false
	}
	return strings.HasPrefix(e.Object, "Pod") ||
		strings.HasPrefix(e.Object, "ReplicaSet/") && (e.Reason == "SuccessfulCreate" || e.Reason == "SuccessfulDelete")
}

// capEvents keeps at most n events (all when n < 0), in time order,
// dropping routine pod events before anything else, oldest first.
func capEvents(evs []EventSummary, n int) []EventSummary {
	if n < 0 || len(evs) <= n {
		return evs
	}
	drop := len(evs) - n
	gone := make([]bool, len(evs))
	for pass := 0; pass < 2 && drop > 0; pass++ {
		for i := range evs {
			if drop == 0 {
				break
			}
			if !gone[i] && (pass == 1 || routineEvent(evs[i])) {
				gone[i] = true
				drop--
			}
		}
	}
	out := make([]EventSummary, 0, n)
	for i, e := range evs {
		if !gone[i] {
			out = append(out, e)
		}
	}
	return out
}

func rfc(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	return t.UTC().Format(time.RFC3339)
}

func minTime(a, b time.Time) time.Time {
	if a.IsZero() || (!b.IsZero() && b.Before(a)) {
		return b
	}
	return a
}

func maxTime(a, b time.Time) time.Time {
	if b.After(a) {
		return b
	}
	return a
}

func (c *collector) readServices() {
	list, err := c.cs.CoreV1().Services(c.ns).List(c.ctx, metav1.ListOptions{})
	if err != nil {
		c.readFailed("Services", err)
		return
	}
	podLabels := labels.Set(c.obj.template.Labels)
	for i := range list.Items {
		svc := &list.Items[i]
		if len(svc.Spec.Selector) == 0 || !labels.SelectorFromSet(svc.Spec.Selector).Matches(podLabels) {
			continue
		}
		if len(c.b.Services) == maxServices {
			c.note("services: listed the first %d that select the workload", maxServices)
			break
		}
		s := ServiceSummary{Name: svc.Name, Type: string(svc.Spec.Type)}
		for i, p := range svc.Spec.Ports {
			if i == maxPorts {
				s.Ports = append(s.Ports, fmt.Sprintf("+%d more", len(svc.Spec.Ports)-i))
				break
			}
			s.Ports = append(s.Ports, fmt.Sprintf("%s %d->%s/%s", p.Name, p.Port, p.TargetPort.String(), p.Protocol))
		}
		c.countEndpoints(&s)
		c.b.Services = append(c.b.Services, s)
	}
}

func (c *collector) countEndpoints(s *ServiceSummary) {
	list, err := c.cs.DiscoveryV1().EndpointSlices(c.ns).List(c.ctx, metav1.ListOptions{
		LabelSelector: discoveryv1.LabelServiceName + "=" + s.Name,
	})
	if err != nil {
		c.readFailed("EndpointSlices for Service "+s.Name, err)
		return
	}
	for _, sl := range list.Items {
		for _, ep := range sl.Endpoints {
			// A nil ready condition means unknown, which consumers treat
			// as ready.
			if ep.Conditions.Ready == nil || *ep.Conditions.Ready {
				s.Ready++
			} else {
				s.NotReady++
			}
		}
	}
}
