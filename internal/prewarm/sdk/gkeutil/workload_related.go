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
	"sort"
	"strconv"
	"strings"
	"time"

	batchv1 "k8s.io/api/batch/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// RelatedCronJob is a CronJob tied to the workload: its name is a field
// manager that writes the workload (the CronJob may sit in another
// namespace, as a GitOps sync job does), or a pod of one of its Jobs is
// named in the workload's logs or events (same namespace). Link says
// which. Writers are the CronJob's own managedFields writers of its
// spec (who changed the schedule, and when), Template the image,
// command, args and env of its Jobs' pods, and Jobs its newest Jobs.
type RelatedCronJob struct {
	Namespace    string            `json:"namespace"`
	Name         string            `json:"name"`
	Link         string            `json:"link"`
	Schedule     string            `json:"schedule"`
	Suspend      bool              `json:"suspend,omitempty"`
	Created      string            `json:"created,omitempty"`
	LastSchedule string            `json:"last_schedule,omitempty"`
	Writers      []FieldWriter     `json:"writers,omitempty"`
	Template     map[string]string `json:"template,omitempty"`
	Jobs         []JobRun          `json:"recent_jobs,omitempty"`
	uid          string
	rank         int
}

// JobRun is one Job of a related CronJob.
type JobRun struct {
	Name      string `json:"name"`
	Started   string `json:"started,omitempty"`
	Completed string `json:"completed,omitempty"`
	Status    string `json:"status"`
}

const (
	maxRelated         = 3
	maxRelatedJobs     = 6
	maxRelatedTemplate = 20
	maxJobList         = 1000
)

// readRelated finds the CronJobs tied to the workload: in its namespace
// by field manager or by a Job pod named in its logs or events, then in
// any namespace by field manager.
func (c *collector) readRelated() {
	cjs, err := c.cs.BatchV1().CronJobs(c.ns).List(c.ctx, metav1.ListOptions{})
	if err != nil {
		c.readFailed("CronJobs", err)
		return
	}
	var linked []RelatedCronJob
	tokens := c.jobTokens()
	for i := range cjs.Items {
		if link, rank := c.cronJobLink(&cjs.Items[i], tokens); link != "" {
			r := summarizeCronJob(&cjs.Items[i], link)
			r.rank = rank
			linked = append(linked, r)
		}
	}
	linked = append(linked, c.remoteManagerCronJobs(linked)...)
	if len(linked) == 0 {
		return
	}
	// Strongest link first (field manager, then logs, then events).
	sort.SliceStable(linked, func(i, j int) bool {
		if linked[i].rank != linked[j].rank {
			return linked[i].rank < linked[j].rank
		}
		return linked[i].Namespace+"/"+linked[i].Name < linked[j].Namespace+"/"+linked[j].Name
	})
	if len(linked) > maxRelated {
		c.note("related CronJobs: kept %d of %d", maxRelated, len(linked))
		linked = linked[:maxRelated]
	}
	c.readRelatedJobs(linked)
	c.b.Related = linked
}

// managerLink is the link text for a CronJob whose name is a field
// manager of the workload, or "".
func (c *collector) managerLink(name string) string {
	for _, w := range c.b.Writers {
		if !w.HPA && w.Manager == name && !genericManager(name) {
			return fmt.Sprintf("field manager %q writes this %s (%s)", name, c.obj.kind, strings.Join(w.Fields, ", "))
		}
	}
	return ""
}

// genericManagers are field manager names of tools, not of anything
// a CronJob would be named after; they are never matched to CronJobs.
var genericManagers = []string{"kubectl", "helm", "kube-", "argocd", "kustomize-controller", "helm-controller",
	"manager", "flux", "go-http-client", "before-first-apply", "terraform", "pulumi", "kubelet", "keda-operator"}

func genericManager(m string) bool {
	m = strings.ToLower(m)
	for _, g := range genericManagers {
		if strings.HasPrefix(m, g) {
			return true
		}
	}
	return false
}

// remoteManagerCronJobs looks in other namespaces for CronJobs named
// after a field manager of the workload that no local CronJob matched,
// one name-selected list per manager. Any failure is left silent: it is
// a guess at a link, not a read the bundle needs.
func (c *collector) remoteManagerCronJobs(have []RelatedCronJob) []RelatedCronJob {
	seen := map[string]bool{}
	for _, r := range have {
		seen[r.Name] = true
	}
	var out []RelatedCronJob
	for _, w := range c.b.Writers {
		if w.HPA || seen[w.Manager] || genericManager(w.Manager) {
			continue
		}
		seen[w.Manager] = true
		list, err := c.cs.BatchV1().CronJobs(metav1.NamespaceAll).List(c.ctx,
			metav1.ListOptions{FieldSelector: "metadata.name=" + w.Manager})
		if err != nil {
			continue
		}
		for i := range list.Items {
			cj := &list.Items[i]
			if cj.Namespace != c.ns && cj.Name == w.Manager {
				out = append(out, summarizeCronJob(cj, c.managerLink(cj.Name)))
			}
		}
	}
	return out
}

// reJobPod matches a CronJob's Job or Job pod name as a whole token:
// <cronjob>-<scheduled time in Unix minutes>[-<5 chars>]. The left
// boundary keeps "db-backup-29963400" from naming CronJob "backup".
var reJobPod = regexp.MustCompile(`(?:^|[^a-z0-9.-])([a-z0-9](?:[-a-z0-9.]*?[a-z0-9])?)-(\d{8})(?:-[a-z0-9]{5})?(?:$|[^a-z0-9-])`)

// jobTokens maps each CronJob name the workload's logs and events
// mention a Job (pod) of to one such token and its scheduled minute.
type jobToken struct {
	token, where string
	minute       int64
}

func (c *collector) jobTokens() map[string]jobToken {
	out := map[string]jobToken{}
	scan := func(text, where string) {
		for _, m := range reJobPod.FindAllStringSubmatch(text, -1) {
			if _, ok := out[m[1]]; ok {
				continue
			}
			min, _ := strconv.ParseInt(m[2], 10, 64)
			tok := strings.Trim(m[0], " \t\r\n()[]{}<>\"'`,;:=/")
			out[m[1]] = jobToken{token: tok, where: where, minute: min}
		}
	}
	for _, t := range c.logTexts {
		scan(t, "logs")
	}
	for _, e := range c.allEvents {
		scan(e.Message, "events")
	}
	return out
}

// cronJobLink says how a CronJob in the workload's namespace is tied to
// it, or "". A Job token counts only when its scheduled minute is not
// before the CronJob was created (a date stamp such as backup-20261220
// reads as a minute in 2008).
func (c *collector) cronJobLink(cj *batchv1.CronJob, tokens map[string]jobToken) (string, int) {
	if l := c.managerLink(cj.Name); l != "" {
		return l, 0
	}
	tk, ok := tokens[cj.Name]
	if !ok || tk.minute < cj.CreationTimestamp.Unix()/60-1 {
		return "", 0
	}
	if tk.where == "logs" {
		return fmt.Sprintf("this %s's pods log %s", c.obj.kind, tk.token), 1
	}
	return fmt.Sprintf("an event of this %s names %s", c.obj.kind, tk.token), 2
}

func summarizeCronJob(cj *batchv1.CronJob, link string) RelatedCronJob {
	r := RelatedCronJob{
		Namespace: cj.Namespace, Name: cj.Name, Link: link, Schedule: cj.Spec.Schedule,
		Created: ts(cj.CreationTimestamp), Writers: fieldWriters(cj.ManagedFields), uid: string(cj.UID),
	}
	if cj.Spec.Suspend != nil {
		r.Suspend = *cj.Spec.Suspend
	}
	if t := cj.Status.LastScheduleTime; t != nil {
		r.LastSchedule = ts(*t)
	}
	r.Template = jobTemplateEssentials(flattenTemplate(&cj.Spec.JobTemplate.Spec.Template).display())
	return r
}

// jobTemplateEssentials keeps what a Job's pods run: image, command
// and args always, and up to maxRelatedTemplate env entries (all
// already masked by flattenTemplate).
func jobTemplateEssentials(full map[string]string) map[string]string {
	out := map[string]string{}
	var env []string
	for k, v := range full {
		switch {
		case strings.HasSuffix(k, ".image") || strings.HasSuffix(k, ".command") || strings.HasSuffix(k, ".args"):
			out[k] = v
		case strings.Contains(k, ".env."):
			env = append(env, k)
		}
	}
	sort.Strings(env)
	if len(env) > maxRelatedTemplate {
		env = env[:maxRelatedTemplate]
	}
	for _, k := range env {
		out[k] = full[k]
	}
	return out
}

// readRelatedJobs fills each linked CronJob's newest Jobs, reading each
// namespace's Jobs once.
func (c *collector) readRelatedJobs(linked []RelatedCronJob) {
	byNS := map[string][]batchv1.Job{}
	for i := range linked {
		ns := linked[i].Namespace
		jobs, ok := byNS[ns]
		if !ok {
			list, err := c.cs.BatchV1().Jobs(ns).List(c.ctx, metav1.ListOptions{Limit: maxJobList})
			if err != nil {
				c.readFailed("Jobs in "+ns, err)
			} else {
				jobs = list.Items
			}
			byNS[ns] = jobs
		}
		var js []batchv1.Job
		for _, j := range jobs {
			for _, o := range j.OwnerReferences {
				if o.Kind == "CronJob" && string(o.UID) == linked[i].uid {
					js = append(js, j)
				}
			}
		}
		sort.Slice(js, func(a, b int) bool { return js[a].CreationTimestamp.After(js[b].CreationTimestamp.Time) })
		if len(js) > maxRelatedJobs {
			js = js[:maxRelatedJobs]
		}
		for k := range js {
			linked[i].Jobs = append(linked[i].Jobs, jobRun(&js[k]))
		}
	}
}

func jobRun(j *batchv1.Job) JobRun {
	r := JobRun{Name: j.Name, Status: "running"}
	if j.Status.StartTime != nil {
		r.Started = ts(*j.Status.StartTime)
	}
	if j.Status.CompletionTime != nil {
		r.Completed = ts(*j.Status.CompletionTime)
	}
	for _, cond := range j.Status.Conditions {
		if cond.Status != "True" {
			continue
		}
		switch cond.Type {
		case batchv1.JobComplete:
			r.Status = "complete"
		case batchv1.JobFailed:
			r.Status = "failed"
		case batchv1.JobSuspended:
			r.Status = "suspended"
		}
	}
	return r
}

// relatedObservations names each linked CronJob, its schedule, the
// newest writer of its spec other than its creator, and when its
// newest Jobs started, so their timing can be set against the
// workload's.
func (c *collector) relatedObservations() []string {
	var out []string
	for _, r := range c.b.Related {
		name := r.Name
		if r.Namespace != c.ns {
			name = r.Namespace + "/" + r.Name
		}
		s := fmt.Sprintf("CronJob %s (schedule %q", name, r.Schedule)
		if r.Suspend {
			s += ", suspended"
		}
		s += ") is tied to this " + c.obj.kind + ": " + r.Link
		s += scheduleChange(r)
		var starts []string
		for _, j := range r.Jobs {
			if j.Started != "" {
				starts = append(starts, j.Started)
			}
		}
		if len(starts) > 0 {
			s += "; its newest Jobs started at " + strings.Join(starts, ", ")
		}
		out = append(out, s)
	}
	return out
}

// scheduleChange says whether the CronJob's schedule changed after it
// was created, and who changed it.
func scheduleChange(r RelatedCronJob) string {
	w := scheduleWriter(r.Writers)
	if w == nil {
		return ""
	}
	wt, err1 := time.Parse(time.RFC3339, w.Time)
	ct, err2 := time.Parse(time.RFC3339, r.Created)
	if err1 == nil && err2 == nil && wt.Sub(ct) < time.Minute {
		return fmt.Sprintf("; its schedule is unchanged since it was created at %s", r.Created)
	}
	// A managedFields time is the entry's last write of anything it
	// owns, so it dates the schedule only when that is all it owns.
	if len(w.Fields) == 1 {
		return fmt.Sprintf("; its spec.schedule was changed by %s at %s (the CronJob was created at %s)", writerLabel(*w), w.Time, r.Created)
	}
	return fmt.Sprintf("; %s, which owns spec.schedule among other fields, last wrote it at %s (the CronJob was created at %s)", writerLabel(*w), w.Time, r.Created)
}

// scheduleWriter is the writer that owns spec.schedule, when it has a
// time (Update and Apply entries carry one).
func scheduleWriter(ws []FieldWriter) *FieldWriter {
	for i := range ws {
		for _, f := range ws[i].Fields {
			if f == "spec.schedule" && ws[i].Time != "" {
				return &ws[i]
			}
		}
	}
	return nil
}
