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
	"sort"
	"strconv"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
)

const (
	// logHeadBytes is how much of a container's log (from its start)
	// is read for its first lines.
	logHeadBytes = 2048
	// logHeadLines and logTemplates bound each container's log entry.
	logHeadLines = 3
	logTemplates = 3
	// logContainers is how many containers per pod get logs.
	logContainers = 2
	// maxLogLine caps a log line or template.
	maxLogLine = 200
	// maxDivergent caps the "only some pods log this" observations.
	maxDivergent = 4
	// levelWarn is drain.go's level for WARN lines.
	levelWarn = 2
)

// readLogs fetches the first and recent log lines of the pods' main
// containers, and clusters the logged lines across pods to find
// patterns that only some pods show. Recent lines count for that only
// inside the window every logged pod's tail covers, so a young pod's
// startup lines aren't compared with lines older pods have rotated out.
func (c *collector) readLogs() {
	if !c.opts.logsEnabled || len(c.b.Pods) == 0 {
		return
	}
	byName := map[string]*corev1.Pod{}
	for i := range c.pods {
		byName[c.pods[i].Name] = &c.pods[i]
	}
	var got []podLogLines
	failed := 0
	for _, i := range c.logOrder() {
		if len(got) >= c.opts.logPods {
			break
		}
		ps := &c.b.Pods[i]
		p := byName[ps.Name]
		if p == nil {
			continue
		}
		lines, f := c.podLogs(ps, p)
		failed += f
		if len(lines.recent)+len(lines.first) > 0 {
			got = append(got, lines)
		}
	}
	if failed > 0 {
		c.note("logs: %d container log reads failed or were empty", failed)
	}
	if len(got) < len(c.b.Pods) {
		c.note("logs: read for %d of %d listed pods; WithLogs changes how many", len(got), len(c.b.Pods))
	}
	if len(got) >= 3 {
		c.b.Observations = append(c.b.Observations, divergentLogs(sharedDrain(got), len(got))...)
	}
}

// podLogLines is one pod's logged lines, for the cross-pod comparison.
type podLogLines struct {
	pod    string
	first  []string
	recent []stampedLine
}

type stampedLine struct {
	at   time.Time
	text string
}

// sharedDrain clusters every pod's first lines, and its recent lines
// inside the common window, with the pod as source.
func sharedDrain(pods []podLogLines) *Drainer {
	var window time.Time
	for _, p := range pods {
		var earliest time.Time
		for _, l := range p.recent {
			if !l.at.IsZero() && (earliest.IsZero() || l.at.Before(earliest)) {
				earliest = l.at
			}
		}
		if earliest.After(window) {
			window = earliest
		}
	}
	d := NewDrainer()
	for _, p := range pods {
		for _, l := range p.first {
			d.Add(p.pod, time.Time{}, l)
		}
		for _, l := range p.recent {
			if l.at.IsZero() || !l.at.Before(window) {
				d.Add(p.pod, l.at, l.text)
			}
		}
	}
	return d
}

// logOrder is the order pods get their logs read in: abnormal pods
// first, then newest first.
func (c *collector) logOrder() []int {
	idx := make([]int, len(c.b.Pods))
	for i := range idx {
		idx[i] = len(c.b.Pods) - 1 - i
	}
	sort.SliceStable(idx, func(a, b int) bool {
		pa, pb := &c.b.Pods[idx[a]], &c.b.Pods[idx[b]]
		return podAbnormal(pa) && !podAbnormal(pb)
	})
	return idx
}

func podAbnormal(p *PodState) bool {
	return p.Reason != "" || p.Restarts > 0 || p.Phase != string(corev1.PodRunning) || !readyAll(p.Ready)
}

func readyAll(ready string) bool {
	a, b, ok := strings.Cut(ready, "/")
	return ok && a == b
}

// logContainersOf is the containers whose logs are read: failing init
// containers first, then the app containers, at most logContainers.
func logContainersOf(p *corev1.Pod) []string {
	var out []string
	for _, st := range p.Status.InitContainerStatuses {
		failing := st.RestartCount > 0 ||
			st.State.Waiting != nil && st.State.Waiting.Reason != "PodInitializing" ||
			st.State.Terminated != nil && st.State.Terminated.ExitCode != 0
		if failing {
			out = append(out, st.Name)
		}
	}
	for _, ct := range p.Spec.Containers {
		out = append(out, ct.Name)
	}
	if len(out) > logContainers {
		out = out[:logContainers]
	}
	return out
}

// podLogs adds the logs of a pod's containers to ps and returns its
// lines for the cross-pod comparison, and how many reads failed.
func (c *collector) podLogs(ps *PodState, p *corev1.Pod) (podLogLines, int) {
	out := podLogLines{pod: p.Name}
	failed := 0
	for _, ct := range logContainersOf(p) {
		head, errH := c.fetchLog(p.Name, &corev1.PodLogOptions{Container: ct, LimitBytes: ptr64(logHeadBytes)})
		tail, errT := c.fetchLog(p.Name, &corev1.PodLogOptions{Container: ct, TailLines: ptr64(c.opts.logTail), Timestamps: true})
		if errH != nil && errT != nil || head == "" && tail == "" {
			failed++
			continue
		}
		// Mask whole texts first: a PEM block spans lines.
		head, tail = maskInlineSecrets(head), maskInlineSecrets(tail)
		c.logTexts = append(c.logTexts, head, tail)
		pl := PodLogs{Container: ct}
		local := NewDrainer()
		for _, raw := range strings.Split(tail, "\n") {
			at, line := splitStamp(raw)
			local.Add("", time.Time{}, line)
			out.recent = append(out.recent, stampedLine{at, line})
		}
		pl.First = firstLines(head, logHeadLines)
		out.first = append(out.first, pl.First...)
		for _, cl := range local.Clusters(logTemplates) {
			cl.Template = truncateUTF8(cl.Template, maxLogLine)
			if !strings.Contains(cl.Template, drainWildcard) {
				cl.Sample = ""
			}
			pl.Recent = append(pl.Recent, cl)
		}
		ps.Logs = append(ps.Logs, pl)
	}
	return out, failed
}

// splitStamp splits the RFC 3339 timestamp the kubelet prefixes to each
// line when asked (Timestamps: true) from the line.
func splitStamp(raw string) (time.Time, string) {
	stamp, rest, ok := strings.Cut(raw, " ")
	if !ok {
		return time.Time{}, raw
	}
	at, err := time.Parse(time.RFC3339Nano, stamp)
	if err != nil {
		return time.Time{}, raw
	}
	return at, rest
}

func ptr64(v int64) *int64 { return &v }

func (c *collector) fetchLog(pod string, o *corev1.PodLogOptions) (string, error) {
	if c.opts.fetchLog != nil {
		return c.opts.fetchLog(c.ctx, c.ns, pod, o)
	}
	raw, err := c.cs.CoreV1().Pods(c.ns).GetLogs(pod, o).DoRaw(c.ctx)
	if err != nil {
		return "", err
	}
	return string(raw), nil
}

func firstLines(s string, n int) []string {
	var out []string
	for _, line := range strings.Split(s, "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		out = append(out, truncateUTF8(maskInlineSecrets(line), maxLogLine))
		if len(out) == n {
			break
		}
	}
	return out
}

// divergentLogs reports log patterns seen in only a minority of the
// logged pods: the evidence that pods of one workload behave
// differently. Patterns seen once at info level or below are left out.
func divergentLogs(d *Drainer, logged int) []string {
	type div struct {
		c    *drainCluster
		pods []string
	}
	var divs []div
	for _, cl := range d.all {
		n := len(cl.sources)
		if n == 0 || 2*n >= logged {
			continue
		}
		if cl.count < 3 && cl.level < levelWarn {
			continue
		}
		var pods []string
		for p := range cl.sources {
			pods = append(pods, p)
		}
		sort.Strings(pods)
		divs = append(divs, div{cl, pods})
	}
	sort.SliceStable(divs, func(i, j int) bool {
		if divs[i].c.count != divs[j].c.count {
			return divs[i].c.count > divs[j].c.count
		}
		return divs[i].c.level > divs[j].c.level
	})
	var out []string
	for i, dv := range divs {
		if i == maxDivergent {
			out = append(out, fmt.Sprintf("... %d more log patterns seen in only some pods", len(divs)-i))
			break
		}
		out = append(out, fmt.Sprintf("log pattern seen in only %d of %d logged pods (%s), %d lines: %s",
			len(dv.pods), logged, strings.Join(dv.pods, ", "), dv.c.count, truncateUTF8(dv.c.sample, maxLogLine)))
	}
	return out
}

// observe adds the cross-section observations: resources pods got
// that their template doesn't declare, replica-count writers, and pods
// that started apart from the rest.
func (c *collector) observe(hpaName string) {
	var obs []string
	obs = append(obs, c.injectedObservations()...)
	obs = append(obs, c.scaleObservations(hpaName)...)
	obs = append(obs, c.relatedObservations()...)
	if s := c.startSkew(); s != "" {
		obs = append(obs, s)
	}
	c.b.Observations = append(obs, c.b.Observations...)
}

// injectedObservations groups the resources pods carry beyond their
// template, per container, with the LimitRanges that could have set
// them and when those were created.
func (c *collector) injectedObservations() []string {
	type group struct {
		pods     []string
		resource string
	}
	groups := map[string]*group{}
	var keys []string
	for _, p := range c.b.Pods {
		for _, ct := range p.Containers {
			var res []string
			for _, r := range ct.InjectedResources {
				if !strings.HasPrefix(r, "set by ") {
					res = append(res, r)
				}
			}
			if len(res) == 0 {
				continue
			}
			k := ct.Name + "\x00" + strings.Join(res, ", ")
			g := groups[k]
			if g == nil {
				g = &group{resource: strings.Join(res, ", ")}
				groups[k] = g
				keys = append(keys, k)
			}
			g.pods = append(g.pods, p.Name)
		}
	}
	var out []string
	for _, k := range keys {
		g := groups[k]
		ctName, _, _ := strings.Cut(k, "\x00")
		s := fmt.Sprintf("%d of %d pods run container %s with %s, which its pod template does not declare (set at admission)",
			len(g.pods), len(c.b.Pods), ctName, g.resource)
		if lr := c.limitRangeOrigins(); lr != "" {
			s += "; " + lr
		}
		out = append(out, s)
	}
	return out
}

func (c *collector) limitRangeOrigins() string {
	var parts []string
	for _, lr := range c.b.LimitRanges {
		if len(lr.Default) == 0 && len(lr.DefaultRequest) == 0 {
			continue
		}
		s := fmt.Sprintf("LimitRange %s (created %s) defaults limits %s requests %s",
			lr.Name, lr.Created, mapString(lr.Default), mapString(lr.DefaultRequest))
		if r := c.firstRevisionAfter(lr.Created); r != nil {
			s += fmt.Sprintf("; the first revision created after it is %d (created %s", r.Revision, r.Created)
			if r.ChangeCause != "" {
				s += ", change-cause " + strconv.Quote(r.ChangeCause)
			}
			s += ")"
		}
		parts = append(parts, s)
	}
	return strings.Join(parts, "; ")
}

// firstRevisionAfter is the oldest listed revision created after t
// (RFC 3339), if any.
func (c *collector) firstRevisionAfter(t string) *WorkloadRevision {
	if t == "" {
		return nil
	}
	for i := range c.b.Revisions {
		if c.b.Revisions[i].Created > t {
			return &c.b.Revisions[i]
		}
	}
	return nil
}

func mapString(m map[string]string) string {
	if len(m) == 0 {
		return "-"
	}
	var parts []string
	for k, v := range m {
		parts = append(parts, k+"="+v)
	}
	sort.Strings(parts)
	return strings.Join(parts, ",")
}

// startSkew reports a pod that started well after the others of its
// revision, which often means it started in different conditions.
func (c *collector) startSkew() string {
	if len(c.b.Pods) < 3 {
		return ""
	}
	byRev := map[string][]PodState{}
	for _, p := range c.b.Pods {
		byRev[p.Revision] = append(byRev[p.Revision], p)
	}
	for rev, pods := range byRev {
		if len(pods) < 3 {
			continue
		}
		sort.SliceStable(pods, func(i, j int) bool { return pods[i].Started < pods[j].Started })
		last, prev := pods[len(pods)-1], pods[len(pods)-2]
		lt, err1 := time.Parse(time.RFC3339, last.Started)
		pt, err2 := time.Parse(time.RFC3339, prev.Started)
		if err1 != nil || err2 != nil || lt.Sub(pt) < time.Minute {
			continue
		}
		return fmt.Sprintf("pod %s started at %s, %s after the other %d pods of revision %s (latest %s)",
			last.Name, last.Started, lt.Sub(pt).Round(time.Second), len(pods)-1, revLabel(rev), prev.Started)
	}
	return ""
}

func revLabel(rev string) string {
	if rev == "" {
		return "(unknown)"
	}
	return rev
}

// bound trims the bundle to opts.maxBytes of JSON, cheapest evidence
// first: healthy pods' logs, then the other logs, routine and then old
// events, healthy pods not named in an observation, revisions' change
// lists, and finally whole sections, noting each cut.
func (c *collector) bound() {
	c.b.Observations = capList(c.b.Observations, maxObservations, "observations")
	if c.opts.maxBytes <= 0 || c.size() <= c.opts.maxBytes {
		c.b.Notes = capList(c.b.Notes, maxNotes, "notes")
		return
	}
	for _, healthyOnly := range []bool{true, false} {
		for i := range c.b.Pods {
			p := &c.b.Pods[i]
			if p.Logs != nil && (!healthyOnly || !podAbnormal(p)) && c.over() {
				p.Logs = nil
				c.noteOnce("size: dropped some pods' logs to stay under %d bytes", c.opts.maxBytes)
			}
		}
	}
	for n := len(c.b.Events) * 3 / 4; c.over() && len(c.b.Events) > 0; n = len(c.b.Events) * 3 / 4 {
		c.b.Events = capEvents(c.b.Events, n)
		c.noteOnce("size: dropped events (routine pod events first, then the oldest) to stay under %d bytes", c.opts.maxBytes)
	}
	c.trimPods()
	for i := range c.b.Revisions {
		if c.over() && len(c.b.Revisions[i].Changes) > 0 && !c.b.Revisions[i].Current {
			c.b.Revisions[i].Changes = []string{"(dropped for size)"}
			c.noteOnce("size: dropped older revisions' change lists to stay under %d bytes", c.opts.maxBytes)
		}
	}
	for _, cut := range []struct {
		what string
		drop func()
	}{
		{"related CronJobs' templates and Jobs", func() {
			for i := range c.b.Related {
				c.b.Related[i].Template, c.b.Related[i].Jobs = nil, nil
			}
		}},
		{"pods", func() { c.b.Pods = nil }},
		{"revisions", func() { c.b.Revisions = nil }},
		{"the pod template", func() { c.b.Spec.Template = map[string]string{"...": "dropped for size"} }},
		{"annotations", func() { c.b.Annotations = nil }},
	} {
		if c.over() {
			cut.drop()
			c.noteOnce("size: dropped %s to stay under %d bytes", cut.what, c.opts.maxBytes)
		}
	}
	c.b.Notes = capList(c.b.Notes, maxNotes, "notes")
}

const (
	maxObservations = 15
	maxNotes        = 15
)

func capList(l []string, n int, what string) []string {
	if len(l) <= n {
		return l
	}
	return append(l[:n-1], fmt.Sprintf("... %d more %s", len(l)-n+1, what))
}

func (c *collector) over() bool { return c.size() > c.opts.maxBytes }

// trimPods drops healthy pods no observation names, oldest first, then
// any pod but the last, while the bundle is over its bound.
func (c *collector) trimPods() {
	named := func(p *PodState) bool {
		for _, o := range c.b.Observations {
			if strings.Contains(o, p.Name) {
				return true
			}
		}
		return false
	}
	for _, keepImportant := range []bool{true, false} {
		for i := 0; i < len(c.b.Pods) && len(c.b.Pods) > 1 && c.over(); {
			p := &c.b.Pods[i]
			if keepImportant && (podAbnormal(p) || named(p)) {
				i++
				continue
			}
			c.b.Pods = append(c.b.Pods[:i], c.b.Pods[i+1:]...)
			c.noteOnce("size: dropped pods (healthy ones first) to stay under %d bytes", c.opts.maxBytes)
		}
	}
}

func (c *collector) noteOnce(format string, args ...any) {
	n := fmt.Sprintf(format, args...)
	for _, have := range c.b.Notes {
		if have == n {
			return
		}
	}
	c.b.Notes = append(c.b.Notes, n)
}

func (c *collector) size() int {
	raw, err := json.Marshal(c.b)
	if err != nil {
		return 0
	}
	return len(raw)
}
