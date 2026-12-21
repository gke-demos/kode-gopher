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

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
)

const (
	// maxRevisions is how many of the newest revisions the bundle keeps.
	maxRevisions = 10
	// maxChanges caps the template changes listed for one revision.
	maxChanges = 25
)

// ownedBy says whether refs name the workload as controller: by UID
// when both sides have one, else by kind and name.
func ownedBy(refs []metav1.OwnerReference, kind, name string, uid types.UID) bool {
	for _, r := range refs {
		if r.Controller != nil && !*r.Controller {
			continue
		}
		if uid != "" && r.UID != "" {
			if r.UID == uid {
				return true
			}
			continue
		}
		if r.Kind == kind && r.Name == name {
			return true
		}
	}
	return false
}

func (c *collector) readRevisions() {
	if c.noSel {
		return
	}
	var err error
	if c.obj.kind == "Deployment" {
		err = c.readReplicaSets()
	} else {
		err = c.readControllerRevisions()
	}
	if err != nil {
		return
	}
	sort.SliceStable(c.revisions, func(i, j int) bool { return c.revisions[i].revision < c.revisions[j].revision })
	c.b.Revisions = buildRevisions(c.revisions, c.currentRevisionName())
	if n := len(c.b.Revisions); n > maxRevisions {
		c.note("revisions: kept the newest %d of %d", maxRevisions, n)
		c.b.Revisions = c.b.Revisions[n-maxRevisions:]
	}
}

func (c *collector) readReplicaSets() error {
	list, err := c.cs.AppsV1().ReplicaSets(c.ns).List(c.ctx, metav1.ListOptions{LabelSelector: c.sel.String()})
	if err != nil {
		c.readFailed("ReplicaSets", err)
		return err
	}
	for i := range list.Items {
		rs := &list.Items[i]
		if !ownedBy(rs.OwnerReferences, c.obj.kind, c.obj.meta.Name, c.obj.meta.UID) {
			continue
		}
		rev, _ := strconv.ParseInt(rs.Annotations[revisionAnnotation], 10, 64)
		var want int32
		if rs.Spec.Replicas != nil {
			want = *rs.Spec.Replicas
		}
		c.revisions = append(c.revisions, revisionSource{
			name: rs.Name, uid: rs.UID, hash: rs.Labels["pod-template-hash"], revision: rev,
			created: rs.CreationTimestamp, cause: rs.Annotations[changeCauseAnnotation],
			replicas: fmt.Sprintf("%d desired, %d ready", want, rs.Status.ReadyReplicas),
			template: rs.Spec.Template,
		})
	}
	return nil
}

// controllerRevisionData is the patch a StatefulSet or DaemonSet stores
// in a ControllerRevision: the whole pod template under spec.template.
type controllerRevisionData struct {
	Spec struct {
		Template corev1.PodTemplateSpec `json:"template"`
	} `json:"spec"`
}

func (c *collector) readControllerRevisions() error {
	list, err := c.cs.AppsV1().ControllerRevisions(c.ns).List(c.ctx, metav1.ListOptions{LabelSelector: c.sel.String()})
	if err != nil {
		c.readFailed("ControllerRevisions", err)
		return err
	}
	for i := range list.Items {
		cr := &list.Items[i]
		if !ownedBy(cr.OwnerReferences, c.obj.kind, c.obj.meta.Name, c.obj.meta.UID) {
			continue
		}
		tmpl, err := revisionTemplate(cr)
		if err != nil {
			c.note("ControllerRevision %s: undecodable template: %v", cr.Name, err)
		}
		c.revisions = append(c.revisions, revisionSource{
			name: cr.Name, uid: cr.UID, hash: cr.Labels["controller-revision-hash"], revision: cr.Revision,
			created: cr.CreationTimestamp, cause: cr.Annotations[changeCauseAnnotation], template: tmpl,
		})
	}
	return nil
}

func revisionTemplate(cr *appsv1.ControllerRevision) (corev1.PodTemplateSpec, error) {
	raw := cr.Data.Raw
	if len(raw) == 0 && cr.Data.Object != nil {
		b, err := json.Marshal(cr.Data.Object)
		if err != nil {
			return corev1.PodTemplateSpec{}, err
		}
		raw = b
	}
	var d controllerRevisionData
	if len(raw) == 0 {
		return d.Spec.Template, nil
	}
	err := json.Unmarshal(raw, &d)
	return d.Spec.Template, err
}

// currentRevisionName is the revision the workload's pods should run.
func (c *collector) currentRevisionName() string {
	switch c.obj.kind {
	case "Deployment":
		want := c.obj.meta.Annotations[revisionAnnotation]
		for _, r := range c.revisions {
			if strconv.FormatInt(r.revision, 10) == want {
				return r.name
			}
		}
	case "StatefulSet":
		return c.obj.status.UpdateRevision
	}
	if n := len(c.revisions); n > 0 {
		return c.revisions[n-1].name
	}
	return ""
}

// buildRevisions renders sorted revision sources, each diffed against
// the one before it.
func buildRevisions(srcs []revisionSource, current string) []WorkloadRevision {
	out := make([]WorkloadRevision, 0, len(srcs))
	var prev flatTemplate
	var prevHash string
	for i := range srcs {
		s := &srcs[i]
		flat := flattenTemplate(&s.template)
		hash := templateHash(&s.template)
		r := WorkloadRevision{
			Revision: s.revision, Name: s.name, Created: ts(s.created),
			ChangeCause: truncateUTF8(literalValue("change-cause", s.cause), maxValueBytes),
			Current:     s.name == current, Replicas: s.replicas,
		}
		for _, ct := range s.template.Spec.Containers {
			r.Images = append(r.Images, ct.Image)
		}
		if prev != nil {
			r.Changes = diffTemplates(prev, flat)
			switch {
			case len(r.Changes) > 0:
			case hash != prevHash:
				r.Changes = []string{"(the pod template changed in a field not listed here; compare the two revisions' templates)"}
			default:
				r.Changes = []string{"(no pod template change)"}
			}
			if len(r.Changes) > maxChanges {
				extra := len(r.Changes) - maxChanges
				r.Changes = append(r.Changes[:maxChanges], fmt.Sprintf("... %d more", extra))
			}
		}
		prev, prevHash = flat, hash
		out = append(out, r)
	}
	return out
}

// templateFor is the pod template of the revision a pod belongs to
// (by pod-template-hash or controller-revision-hash), else the
// workload's current template.
func (c *collector) templateFor(p *corev1.Pod) (*corev1.PodTemplateSpec, string) {
	hash := p.Labels["pod-template-hash"]
	if hash == "" {
		hash = p.Labels["controller-revision-hash"]
	}
	for i := range c.revisions {
		r := &c.revisions[i]
		if hash != "" && (r.hash == hash || r.name == hash) {
			return &r.template, strconv.FormatInt(r.revision, 10)
		}
		for _, ref := range p.OwnerReferences {
			if r.uid != "" && ref.UID == r.uid {
				return &r.template, strconv.FormatInt(r.revision, 10)
			}
		}
	}
	return &c.obj.template, ""
}
