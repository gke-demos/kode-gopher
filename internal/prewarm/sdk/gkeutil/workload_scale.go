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
	"encoding/json"
	"fmt"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	autoscalingv2 "k8s.io/api/autoscaling/v2"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// hpaManagers are the field managers an autoscaler writes spec.replicas
// as, always through the scale subresource: kube-controller-manager
// upstream, vpa-recommender on GKE.
// keda-operator scales a ScaledObject's target to and from zero.
var hpaManagers = []string{"kube-controller-manager", "vpa-recommender", "horizontal-pod-autoscaler", "keda-operator"}

var (
	// "Scaled down replica set web-6d5f8c from 6 to 2" (1.26+) or
	// "Scaled down replica set web-6d5f8c to 2".
	reScaledRS = regexp.MustCompile(`Scaled (up|down) replica set (\S+) (?:from (\d+) )?to (\d+)`)
	// "New size: 6; reason: cpu resource utilization ..."
	reNewSize = regexp.MustCompile(`New size: (\d+)`)
)

// writerSlack is how far a managedFields time may sit from a scale
// event and still be taken as its writer.
const writerSlack = 30 * time.Second

func isHPAWrite(e metav1.ManagedFieldsEntry) bool {
	return e.Subresource == "scale" && slices.Contains(hpaManagers, e.Manager)
}

// fieldWriters lists the managedFields entries that own part of the
// spec, newest first.
func fieldWriters(entries []metav1.ManagedFieldsEntry) []FieldWriter {
	var out []FieldWriter
	for _, e := range entries {
		fields := specFields(e)
		if len(fields) == 0 {
			continue
		}
		w := FieldWriter{Manager: e.Manager, Operation: string(e.Operation), Subresource: e.Subresource,
			Fields: fields, HPA: isHPAWrite(e)}
		if e.Time != nil {
			w.Time = ts(*e.Time)
		}
		out = append(out, w)
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].Time > out[j].Time })
	if len(out) > maxWriters {
		out = out[:maxWriters]
	}
	return out
}

// maxWriters caps the managedFields writers listed, newest first.
const maxWriters = 12

// specFields names the top-level spec fields a managedFields entry
// owns: spec.replicas, spec.template, spec.strategy, ...
func specFields(e metav1.ManagedFieldsEntry) []string {
	if e.FieldsV1 == nil {
		return nil
	}
	raw := e.FieldsV1.GetRawBytes()
	if len(raw) == 0 {
		return nil
	}
	var m map[string]json.RawMessage
	if err := json.Unmarshal(raw, &m); err != nil {
		return nil
	}
	var spec map[string]json.RawMessage
	if err := json.Unmarshal(m["f:spec"], &spec); err != nil {
		return nil
	}
	var out []string
	for k := range spec {
		if name, ok := strings.CutPrefix(k, "f:"); ok {
			out = append(out, "spec."+name)
		}
	}
	sort.Strings(out)
	return out
}

func ownsReplicas(w FieldWriter) bool { return slices.Contains(w.Fields, "spec.replicas") }

func (c *collector) readHPA() string {
	if c.obj.kind == "DaemonSet" {
		return ""
	}
	list, err := c.cs.AutoscalingV2().HorizontalPodAutoscalers(c.ns).List(c.ctx, metav1.ListOptions{})
	if err != nil {
		c.readFailed("HorizontalPodAutoscalers", err)
		return ""
	}
	var names []string
	for i := range list.Items {
		h := &list.Items[i]
		if h.Spec.ScaleTargetRef.Kind == c.obj.kind && h.Spec.ScaleTargetRef.Name == c.obj.meta.Name {
			if c.b.HPA == nil {
				c.b.HPA = summarizeHPA(h)
			}
			names = append(names, h.Name)
		}
	}
	if len(names) > 1 {
		c.b.Observations = append(c.b.Observations, fmt.Sprintf("%d HorizontalPodAutoscalers target this %s (%s); they fight over spec.replicas; only %s is shown",
			len(names), c.obj.kind, strings.Join(names, ", "), names[0]))
	}
	if len(names) == 0 {
		return ""
	}
	return names[0]
}

func summarizeHPA(h *autoscalingv2.HorizontalPodAutoscaler) *HPASummary {
	s := &HPASummary{Name: h.Name, MaxReplicas: h.Spec.MaxReplicas,
		Current: h.Status.CurrentReplicas, Desired: h.Status.DesiredReplicas}
	if h.Spec.MinReplicas != nil {
		s.MinReplicas = *h.Spec.MinReplicas
	} else {
		s.MinReplicas = 1
	}
	if h.Status.LastScaleTime != nil {
		s.LastScaleTime = ts(*h.Status.LastScaleTime)
	}
	for _, m := range h.Spec.Metrics {
		s.Targets = append(s.Targets, metricSpecString(m))
	}
	for _, m := range h.Status.CurrentMetrics {
		s.CurrentMetrics = append(s.CurrentMetrics, metricStatusString(m))
	}
	for _, c := range h.Status.Conditions {
		s.Conditions = append(s.Conditions, condString(string(c.Type), string(c.Status), c.Reason, c.Message, c.LastTransitionTime))
	}
	return s
}

func targetString(t autoscalingv2.MetricTarget) string {
	switch {
	case t.AverageUtilization != nil:
		return fmt.Sprintf("utilization %d%%", *t.AverageUtilization)
	case t.AverageValue != nil:
		return "averageValue " + t.AverageValue.String()
	case t.Value != nil:
		return "value " + t.Value.String()
	}
	return string(t.Type)
}

func metricSpecString(m autoscalingv2.MetricSpec) string {
	switch {
	case m.Resource != nil:
		return string(m.Resource.Name) + " " + targetString(m.Resource.Target)
	case m.ContainerResource != nil:
		return fmt.Sprintf("%s (container %s) %s", m.ContainerResource.Name, m.ContainerResource.Container, targetString(m.ContainerResource.Target))
	case m.Pods != nil:
		return "pods " + m.Pods.Metric.Name + " " + targetString(m.Pods.Target)
	case m.Object != nil:
		return "object " + m.Object.DescribedObject.Kind + "/" + m.Object.DescribedObject.Name + " " + m.Object.Metric.Name + " " + targetString(m.Object.Target)
	case m.External != nil:
		return "external " + m.External.Metric.Name + " " + targetString(m.External.Target)
	}
	return string(m.Type)
}

func valueString(v autoscalingv2.MetricValueStatus) string {
	var parts []string
	if v.AverageUtilization != nil {
		parts = append(parts, fmt.Sprintf("%d%%", *v.AverageUtilization))
	}
	if v.AverageValue != nil {
		parts = append(parts, "avg "+v.AverageValue.String())
	}
	if v.Value != nil {
		parts = append(parts, v.Value.String())
	}
	return strings.Join(parts, " ")
}

func metricStatusString(m autoscalingv2.MetricStatus) string {
	switch {
	case m.Resource != nil:
		return string(m.Resource.Name) + " " + valueString(m.Resource.Current)
	case m.ContainerResource != nil:
		return string(m.ContainerResource.Name) + " " + valueString(m.ContainerResource.Current)
	case m.Pods != nil:
		return m.Pods.Metric.Name + " " + valueString(m.Pods.Current)
	case m.Object != nil:
		return m.Object.Metric.Name + " " + valueString(m.Object.Current)
	case m.External != nil:
		return m.External.Metric.Name + " " + valueString(m.External.Current)
	}
	return string(m.Type)
}

// scaleEvent is one "Scaled up/down replica set" event on the workload.
type scaleEvent struct {
	rs        string
	down      bool
	from, to  int
	count     int32
	first, at time.Time
	// combined is a "combined from similar events" event: its sizes
	// are the latest folded event's, its count all of theirs.
	combined bool
}

// rolloutNear says whether e, seen once, has another ReplicaSet of the
// workload scaling within writerSlack*2 of it: then e is a rollout
// step, not a resize. A step seen repeatedly is a resize.
func rolloutNear(evs []scaleEvent, e scaleEvent) bool {
	if e.count > 1 {
		return false
	}
	near := func(a, b time.Time) bool {
		d := a.Sub(b)
		return d <= 2*writerSlack && d >= -2*writerSlack
	}
	for _, o := range evs {
		if o.rs == e.rs {
			continue
		}
		if near(o.at, e.at) || near(o.first, e.at) {
			return true
		}
	}
	return false
}

func parseScaleEvents(evs []EventSummary, workloadObj string) []scaleEvent {
	var out []scaleEvent
	for _, e := range evs {
		if e.Object != workloadObj || e.Reason != "ScalingReplicaSet" {
			continue
		}
		m := reScaledRS.FindStringSubmatch(e.Message)
		if m == nil {
			continue
		}
		from, _ := strconv.Atoi(m[3])
		to, _ := strconv.Atoi(m[4])
		at, _ := time.Parse(time.RFC3339, e.Last)
		first, _ := time.Parse(time.RFC3339, e.First)
		if m[3] == "" {
			from = -1
		}
		out = append(out, scaleEvent{rs: m[2], down: m[1] == "down", from: from, to: to, count: e.Count, first: first, at: at,
			combined: strings.HasPrefix(e.Message, combinedPrefix)})
	}
	return out
}

// hpaSizes are the sizes the autoscaler announced ("New size: N").
func hpaSizes(evs []EventSummary, hpaObj string) map[int]bool {
	sizes := map[int]bool{}
	for _, e := range evs {
		if e.Object != hpaObj || e.Reason != "SuccessfulRescale" {
			continue
		}
		if m := reNewSize.FindStringSubmatch(e.Message); m != nil {
			n, _ := strconv.Atoi(m[1])
			sizes[n] = true
		}
	}
	return sizes
}

// writerAt names the managedFields entry (other than an autoscaler's)
// that last wrote the workload's spec within writerSlack of t, if any.
// Its current fields don't matter: an autoscaler that scales back takes
// spec.replicas over, but the other writer's entry keeps its time.
func writerAt(writers []FieldWriter, t time.Time) string {
	best, bestD := "", writerSlack+1
	for _, w := range writers {
		if w.HPA || w.Time == "" {
			continue
		}
		wt, err := time.Parse(time.RFC3339, w.Time)
		if err != nil {
			continue
		}
		d := wt.Sub(t)
		if d < 0 {
			d = -d
		}
		if d <= writerSlack && d < bestD {
			best, bestD = writerLabel(w), d
		}
	}
	return best
}

// replicaOwners lists the writers other than an autoscaler that own
// spec.replicas. Writes through the scale subresource (kubectl scale)
// carry no time in managedFields, so ownership is all there is.
func replicaOwners(writers []FieldWriter) string {
	var out []string
	for _, w := range writers {
		if ownsReplicas(w) && !w.HPA {
			out = append(out, writerLabel(w))
		}
	}
	return strings.Join(out, ", ")
}

func writerLabel(w FieldWriter) string {
	s := w.Manager + " (" + w.Operation
	if w.Subresource != "" {
		s += " via " + w.Subresource
	}
	return s + ")"
}

// scaleObservations reports replica-count changes of the current
// ReplicaSet (rollout steps on older ReplicaSets are left out), who
// wrote spec.replicas around them, and, when an HPA targets the
// workload, scale-downs it never announced and other writers of
// spec.replicas.
func (c *collector) scaleObservations(hpaName string) []string {
	if c.obj.kind != "Deployment" {
		return nil
	}
	cur := c.currentRevisionName()
	adopted := c.adoptedAt(cur)
	evs := parseScaleEvents(c.allEvents, "Deployment/"+c.obj.meta.Name)
	announced := map[int]bool{}
	if hpaName != "" {
		announced = hpaSizes(c.allEvents, "HorizontalPodAutoscaler/"+hpaName)
	}
	var out []string
	for _, e := range evs {
		// A ReplicaSet's first scale-up from 0 is its creation.
		if e.combined || e.rs != cur || rolloutNear(evs, e) || !e.down && e.from == 0 || e.at.Before(adopted) {
			continue
		}
		dir := "up"
		if e.down {
			dir = "down"
		}
		s := fmt.Sprintf("current ReplicaSet %s scaled %s", e.rs, dir)
		if e.from >= 0 {
			s += fmt.Sprintf(" from %d", e.from)
		}
		s += fmt.Sprintf(" to %d (x%d, last %s)", e.to, e.count, e.at.UTC().Format(time.RFC3339))
		caveat := ""
		if c.hpaCombined {
			caveat = " (but some of its events were combined by the event recorder, so its announced sizes are incomplete)"
		}
		switch {
		case hpaName == "":
		case e.down && !announced[e.to]:
			s += fmt.Sprintf("; HorizontalPodAutoscaler/%s never announced size %d, so something else set spec.replicas%s", hpaName, e.to, caveat)
		case !e.down && e.from > 0 && !announced[e.from]:
			s += fmt.Sprintf("; HorizontalPodAutoscaler/%s never announced size %d, so something else had set spec.replicas to %d (its scale-down events may be folded away by event aggregation)%s", hpaName, e.from, e.from, caveat)
		}
		if w := writerAt(c.b.Writers, e.at); w != "" {
			s += "; managedFields: " + w + " wrote this Deployment at that time"
		} else if owners := replicaOwners(c.b.Writers); owners != "" {
			s += "; spec.replicas is owned by " + owners
		}
		out = append(out, s)
	}
	if hpaName != "" {
		if f := c.fightObservation(hpaName, cur); f != "" {
			out = append(out, f)
		}
		for _, w := range c.b.Writers {
			// Only a declarative writer re-applies its value; an Update
			// owner (the creator, say) may never write again.
			if ownsReplicas(w) && !w.HPA && w.Operation == string(metav1.ManagedFieldsOperationApply) {
				out = append(out, fmt.Sprintf("HorizontalPodAutoscaler/%s targets this Deployment, but %s also owns spec.replicas (last write %s): its next apply sets the replica count regardless of the autoscaler",
					hpaName, writerLabel(w), w.Time))
			}
		}
	}
	return out
}

// hpaRescales is what the autoscaler's SuccessfulRescale events say:
// the count of each size it announced, and whether it ever scaled down.
type hpaRescales struct {
	sizes map[int]int32
	downs bool
}

// eventTTL is how long the API server keeps an event after its last
// update (kube-apiserver --event-ttl, 1h by default). A repeat counted
// over a longer span may have had a scale-down between that is gone.
const eventTTL = time.Hour

func readRescales(evs []EventSummary, hpaObj string) hpaRescales {
	r := hpaRescales{sizes: map[int]int32{}}
	newest := newestEvent(evs)
	for _, e := range evs {
		if e.Object != hpaObj || e.Reason != "SuccessfulRescale" {
			continue
		}
		// "All metrics below target", or clamping to the maximum.
		if strings.Contains(e.Message, "below target") || strings.Contains(e.Message, "above Spec.MaxReplicas") {
			r.downs = true
		}
		first, err := time.Parse(time.RFC3339, e.First)
		if err != nil || newest.Sub(first) > eventTTL {
			continue
		}
		if m := reNewSize.FindStringSubmatch(e.Message); m != nil && !strings.HasPrefix(e.Message, combinedPrefix) {
			n, _ := strconv.Atoi(m[1])
			r.sizes[n] += e.Count
		}
	}
	return r
}

// fightObservation reports another writer lowering spec.replicas under
// an autoscaler that never scaled down, from evidence the event
// recorder's folding doesn't hide: the autoscaler growing to the same
// size more than once, the current ReplicaSet deleting pods, and the
// workload's scalings being combined. It names the workload's writers
// other than the autoscaler, newest first.
func (c *collector) fightObservation(hpaName, cur string) string {
	hpaObj := "HorizontalPodAutoscaler/" + hpaName
	r := readRescales(c.allEvents, hpaObj)
	// A folded HPA event may hide its own scale-downs; KEDA scales to
	// zero and back by design.
	if r.downs || c.hpaCombined || c.kedaScaled() {
		return ""
	}
	var why []string
	if rep := repeatedSizes(r.sizes); rep != "" {
		why = append(why, fmt.Sprintf("%s announced the same size more than once within an hour (%s) without ever scaling down, so something else lowered the count in between", hpaObj, rep))
	}
	if del, last := c.rsDeletes(cur); del > 0 {
		why = append(why, fmt.Sprintf("the current ReplicaSet %s deleted pods %d times since it became current (last %s), which a rollout doesn't do and %s never announced", cur, del, last, hpaObj))
	}
	if c.scaleCombined > 0 && len(why) > 0 {
		why = append(why, fmt.Sprintf("%d of this %s's ReplicaSet scalings were folded into combined events, so their sizes are not listed", c.scaleCombined, c.obj.kind))
	}
	if len(why) == 0 {
		return ""
	}
	s := "something other than the autoscaler lowers spec.replicas: " + strings.Join(why, "; ")
	if others := otherWriters(c.b.Writers); others != "" {
		s += "; writers of this " + c.obj.kind + " other than the autoscaler, newest first: " + others
	}
	return s
}

// repeatedSizes lists the sizes announced more than once: "New size: 4
// x2, New size: 6 x2".
func repeatedSizes(m map[int]int32) string {
	sizes := make([]int, 0, len(m))
	for n, k := range m {
		if k > 1 {
			sizes = append(sizes, n)
		}
	}
	sort.Ints(sizes)
	out := make([]string, 0, len(sizes))
	for _, n := range sizes {
		out = append(out, fmt.Sprintf("New size: %d x%d", n, m[n]))
	}
	return strings.Join(out, ", ")
}

// rsDeletes sums the current ReplicaSet's SuccessfulDelete events that
// began after it last became current: deletes from before (a rollout
// away from it that was later rolled back) don't count.
func (c *collector) rsDeletes(cur string) (int32, string) {
	var n int32
	last := ""
	if cur == "" {
		return 0, ""
	}
	adopted := c.adoptedAt(cur)
	for _, e := range c.allEvents {
		if first, err := time.Parse(time.RFC3339, e.First); err == nil && first.Before(adopted) {
			continue
		}
		if e.Object == "ReplicaSet/"+cur && e.Reason == "SuccessfulDelete" {
			n += e.Count
			if e.Last > last {
				last = e.Last
			}
		}
	}
	return n, last
}

// otherWriters lists up to three writers that aren't an autoscaler,
// with their last write time when managedFields has one.
func otherWriters(writers []FieldWriter) string {
	var out []string
	for _, w := range writers {
		if w.HPA || len(out) == 3 {
			continue
		}
		s := writerLabel(w)
		if w.Time != "" {
			s += " at " + w.Time
		}
		out = append(out, s)
	}
	return strings.Join(out, ", ")
}

// adoptedAt is when the ReplicaSet last scaled up from 0 (it was
// created, or rolled back to), or the zero time when no event says.
func (c *collector) adoptedAt(rs string) time.Time {
	var t time.Time
	for _, e := range parseScaleEvents(c.allEvents, c.obj.kind+"/"+c.obj.meta.Name) {
		if e.rs == rs && !e.down && e.from == 0 && !e.combined && e.at.After(t) {
			t = e.at
		}
	}
	return t
}

// kedaScaled says whether keda-operator writes the workload's replicas.
func (c *collector) kedaScaled() bool {
	for _, w := range c.b.Writers {
		if w.Manager == "keda-operator" {
			return true
		}
	}
	return false
}

func newestEvent(evs []EventSummary) time.Time {
	var t time.Time
	for _, e := range evs {
		if l, err := time.Parse(time.RFC3339, e.Last); err == nil && l.After(t) {
			t = l
		}
	}
	return t
}
