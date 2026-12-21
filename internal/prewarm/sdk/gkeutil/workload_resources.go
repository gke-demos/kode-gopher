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
	"sort"
	"strings"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func (c *collector) readLimitRanges() {
	list, err := c.cs.CoreV1().LimitRanges(c.ns).List(c.ctx, metav1.ListOptions{})
	if err != nil {
		c.readFailed("LimitRanges", err)
		return
	}
	c.limits = list.Items
	sort.Slice(c.limits, func(i, j int) bool { return c.limits[i].Name < c.limits[j].Name })
	for i := range c.limits {
		c.b.LimitRanges = append(c.b.LimitRanges, summarizeLimitRange(&c.limits[i]))
	}
}

func summarizeLimitRange(lr *corev1.LimitRange) LimitRangeSummary {
	s := LimitRangeSummary{Name: lr.Name, Created: ts(lr.CreationTimestamp)}
	for _, item := range lr.Spec.Limits {
		if item.Type != corev1.LimitTypeContainer {
			s.Other = append(s.Other, fmt.Sprintf("%s max=%s min=%s", item.Type, resList(item.Max), resList(item.Min)))
			continue
		}
		s.Max = mergeStrMap(s.Max, quantities(item.Max))
		s.Min = mergeStrMap(s.Min, quantities(item.Min))
	}
	def, defReq := limitRangeDefaults(lr)
	s.Default, s.DefaultRequest = quantities(def), quantities(defReq)
	return s
}

// limitRangeDefaults merges a LimitRange's Container items the way the
// LimitRanger admission plugin does: each item's defaults are written
// over the previous item's, so for a resource set by several items the
// last one wins.
func limitRangeDefaults(lr *corev1.LimitRange) (corev1.ResourceList, corev1.ResourceList) {
	def, req := corev1.ResourceList{}, corev1.ResourceList{}
	for _, item := range lr.Spec.Limits {
		if item.Type != corev1.LimitTypeContainer {
			continue
		}
		d, r := containerDefaults(item)
		for k, v := range d {
			def[k] = v
		}
		for k, v := range r {
			req[k] = v
		}
	}
	return def, req
}

// containerDefaults is a Container limit item's default limits and
// requests after the API server's LimitRange defaulting: a missing
// default limit takes max, a missing default request takes the default
// limit, then min. The server stores the defaulted values, so this only
// matters for objects that never went through it.
func containerDefaults(item corev1.LimitRangeItem) (corev1.ResourceList, corev1.ResourceList) {
	def := corev1.ResourceList{}
	for k, v := range item.Default {
		def[k] = v
	}
	for k, v := range item.Max {
		if _, ok := def[k]; !ok {
			def[k] = v
		}
	}
	req := corev1.ResourceList{}
	for k, v := range item.DefaultRequest {
		req[k] = v
	}
	for _, src := range []corev1.ResourceList{def, item.Min} {
		for k, v := range src {
			if _, ok := req[k]; !ok {
				req[k] = v
			}
		}
	}
	return def, req
}

func quantities(rl corev1.ResourceList) map[string]string {
	if len(rl) == 0 {
		return nil
	}
	m := make(map[string]string, len(rl))
	for k, v := range rl {
		m[string(k)] = v.String()
	}
	return m
}

func mergeStrMap(dst, src map[string]string) map[string]string {
	if len(src) == 0 {
		return dst
	}
	if dst == nil {
		dst = map[string]string{}
	}
	for k, v := range src {
		if _, ok := dst[k]; !ok {
			dst[k] = v
		}
	}
	return dst
}

func resList(rl corev1.ResourceList) string {
	if len(rl) == 0 {
		return "-"
	}
	var parts []string
	for k, v := range rl {
		parts = append(parts, string(k)+"="+v.String())
	}
	sort.Strings(parts)
	return strings.Join(parts, ",")
}

// effectiveResources is what each container of t gets at admission,
// following the LimitRanger admission plugin: for every Container limit
// item, in turn, a resource the container doesn't set takes the item's
// default (limits) or default request (requests); a resource set by an
// earlier LimitRange is kept. Init containers (sidecars included) get
// the same defaults. Pod-level resources (spec.resources) are shown in
// the template but not folded in here. Before admission the API server already
// defaulted a missing request to the container's declared limit. The
// plugin's order over several LimitRanges is unspecified; this uses
// name order, and a pod's own spec is the authority (PodState).
func effectiveResources(t *corev1.PodTemplateSpec, limits []corev1.LimitRange) []EffectiveResources {
	var out []EffectiveResources
	for i := range t.Spec.InitContainers {
		out = append(out, containerEffective(&t.Spec.InitContainers[i], true, limits))
	}
	for i := range t.Spec.Containers {
		out = append(out, containerEffective(&t.Spec.Containers[i], false, limits))
	}
	return out
}

func containerEffective(ct *corev1.Container, init bool, limits []corev1.LimitRange) EffectiveResources {
	e := EffectiveResources{Container: ct.Name, Init: init,
		Requests: map[string]ResourceValue{}, Limits: map[string]ResourceValue{}}
	for k, v := range ct.Resources.Limits {
		e.Limits[string(k)] = ResourceValue{Value: v.String(), Source: "declared"}
	}
	for k, v := range ct.Resources.Requests {
		e.Requests[string(k)] = ResourceValue{Value: v.String(), Source: "declared"}
	}
	for k, v := range ct.Resources.Limits {
		if _, ok := e.Requests[string(k)]; !ok {
			e.Requests[string(k)] = ResourceValue{Value: v.String(), Source: "request defaults to the limit"}
		}
	}
	for i := range limits {
		src := "limitrange:" + limits[i].Name
		def, defReq := limitRangeDefaults(&limits[i])
		fillDefaults(e.Limits, def, src)
		fillDefaults(e.Requests, defReq, src)
	}
	if len(e.Requests) == 0 {
		e.Requests = nil
	}
	if len(e.Limits) == 0 {
		e.Limits = nil
	}
	return e
}

func fillDefaults(dst map[string]ResourceValue, defaults corev1.ResourceList, src string) {
	for k, v := range defaults {
		if _, ok := dst[string(k)]; !ok {
			dst[string(k)] = ResourceValue{Value: v.String(), Source: src}
		}
	}
}

// injectedResources lists the requests and limits a pod's container
// carries that its template doesn't declare ("limits.cpu=100m"). Those
// were set at admission, by a LimitRange or another mutating webhook.
func injectedResources(pod, tmpl *corev1.Container) []string {
	var out []string
	for k, v := range pod.Resources.Limits {
		if _, ok := tmpl.Resources.Limits[k]; !ok {
			out = append(out, "limits."+string(k)+"="+v.String())
		}
	}
	for k, v := range pod.Resources.Requests {
		_, declared := tmpl.Resources.Requests[k]
		_, fromLimit := tmpl.Resources.Limits[k]
		if !declared && !fromLimit {
			out = append(out, "requests."+string(k)+"="+v.String())
		}
	}
	sort.Strings(out)
	return out
}
