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

// Package scenario loads eval scenarios: a task prompt, how to put a
// cluster (or project) into the state the prompt asks about, and the
// truth an answer is graded against.
//
// A scenario is a directory holding scenario.yaml plus whatever files
// it names (manifests, setup/verify/revert scripts). Prompt, truth and
// fact patterns are Go text/templates over the run's variables: the
// built-ins (namespace, project, and for the gke set cluster and
// location) and any KEY=VALUE lines the setup script writes to
// $KODE_EVAL_VARS.
package scenario

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
	"text/template"
	"time"

	"k8s.io/apimachinery/pkg/util/yaml"
)

// FileName is the scenario definition inside a scenario directory.
const FileName = "scenario.yaml"

// Sets a scenario can belong to. A set decides the system prompt and
// what the runner needs: k8s and hard run against the eval's kind
// cluster, gcp against a live Google Cloud project, gke against a
// dedicated GKE cluster that programs reach from outside, through the GKE
// API (gcp and gke are opt-in, never in CI). hard holds multi-namespace
// incidents whose cause a snapshot of the symptom's spec and status
// doesn't show (timing, logs, interactions); its facts need the LLM judge.
const (
	SetK8s  = "k8s"
	SetHard = "hard"
	SetGCP  = "gcp"
	SetGKE  = "gke"
)

// GKENamespacePrefix starts every gke scenario's namespace. The runner
// deletes and recreates a scenario's namespace in the target cluster, so
// on a real cluster it must be one only the eval uses.
const GKENamespacePrefix = "kev-gke-"

// ForwardsADC reports whether a set's runs get the operator's Google
// credentials: the sets that read a live project.
func ForwardsADC(set string) bool { return set == SetGCP || set == SetGKE }

// Scenario is one eval task.
type Scenario struct {
	ID    string   `json:"id"`
	Set   string   `json:"set"`
	Title string   `json:"title"`
	Tags  []string `json:"tags,omitempty"`
	// Namespace, for k8s scenarios: created before setup, deleted on
	// revert. Each scenario has its own, so a leftover never leaks into
	// another scenario's answer.
	Namespace string `json:"namespace,omitempty"`
	// System replaces the set's default system prompt when set.
	System string `json:"system,omitempty"`
	Prompt string `json:"prompt"`
	Setup  Setup  `json:"setup"`
	Truth  Truth  `json:"truth"`
	// Source credits where a ported scenario came from.
	Source string `json:"source,omitempty"`

	// Dir is the scenario's directory; Setup paths are relative to it.
	Dir string `json:"-"`
}

// Setup puts the target into the state the prompt asks about, and
// takes it out again.
type Setup struct {
	// Apply: manifests applied into Namespace, in order.
	Apply []string `json:"apply,omitempty"`
	// Script runs after Apply. It may append KEY=VALUE lines to the
	// file named by $KODE_EVAL_VARS; they become template variables.
	Script string `json:"script,omitempty"`
	// Verify is polled until it exits 0 or VerifyTimeout passes: the
	// fault must be visible before any agent starts.
	Verify        string   `json:"verify,omitempty"`
	VerifyTimeout Duration `json:"verify_timeout,omitempty"`
	// Revert runs before the namespace is deleted, for anything outside
	// it (node taints, labels).
	Revert string `json:"revert,omitempty"`
}

// Truth is the answer key.
type Truth struct {
	Summary string   `json:"summary"`
	Objects []string `json:"objects,omitempty"`
	Facts   []Fact   `json:"facts"`
	Wrong   []Wrong  `json:"wrong,omitempty"`
}

// Fact is a claim a good answer makes. Critical facts decide pass/fail.
// Match, when set, makes the fact deterministically checkable: every
// pattern must match the final answer (case-insensitive). Facts without
// Match are graded by the LLM judge only.
type Fact struct {
	ID       string   `json:"id"`
	Text     string   `json:"text"`
	Critical bool     `json:"critical,omitempty"`
	Match    []string `json:"match,omitempty"`
}

// Wrong is a conclusion a good answer does not assert. Judge only: a
// pattern can't tell asserting a cause from ruling it out.
type Wrong struct {
	ID   string `json:"id"`
	Text string `json:"text"`
}

// Duration is a time.Duration written as a Go duration string ("3m").
type Duration time.Duration

// UnmarshalJSON parses a duration string.
func (d *Duration) UnmarshalJSON(b []byte) error {
	var s string
	if err := json.Unmarshal(b, &s); err != nil {
		return fmt.Errorf("duration: want a string like \"90s\": %w", err)
	}
	v, err := time.ParseDuration(s)
	if err != nil {
		return err
	}
	*d = Duration(v)
	return nil
}

// MarshalJSON writes the duration string.
func (d Duration) MarshalJSON() ([]byte, error) {
	return json.Marshal(time.Duration(d).String())
}

// CriticalIDs lists the critical facts' ids, in order.
func (s *Scenario) CriticalIDs() []string {
	var out []string
	for _, f := range s.Truth.Facts {
		if f.Critical {
			out = append(out, f.ID)
		}
	}
	return out
}

// Path resolves a Setup path against the scenario directory.
func (s *Scenario) Path(rel string) string {
	if rel == "" {
		return ""
	}
	return filepath.Join(s.Dir, rel)
}

// Load reads one scenario directory.
func Load(dir string) (*Scenario, error) {
	raw, err := os.ReadFile(filepath.Join(dir, FileName)) // #nosec G304 -- the operator's scenario tree
	if err != nil {
		return nil, err
	}
	js, err := yaml.ToJSON(raw)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", dir, err)
	}
	dec := json.NewDecoder(bytes.NewReader(js))
	dec.DisallowUnknownFields()
	var s Scenario
	if err := dec.Decode(&s); err != nil {
		return nil, fmt.Errorf("%s: %w", filepath.Join(dir, FileName), err)
	}
	// Absolute, so script paths never fall back to a PATH lookup.
	if s.Dir, err = filepath.Abs(dir); err != nil {
		return nil, err
	}
	if err := s.Validate(); err != nil {
		return nil, fmt.Errorf("%s: %w", filepath.Join(dir, FileName), err)
	}
	return &s, nil
}

// LoadAll reads every scenario under root, sorted by id. Ids must be
// unique across the tree.
func LoadAll(root string) ([]*Scenario, error) {
	var out []*Scenario
	err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() || d.Name() != FileName {
			return nil
		}
		s, err := Load(filepath.Dir(p))
		if err != nil {
			return err
		}
		out = append(out, s)
		return nil
	})
	if err != nil {
		return nil, err
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	for i := 1; i < len(out); i++ {
		if out[i].ID == out[i-1].ID {
			return nil, fmt.Errorf("scenario id %q defined twice (%s, %s)", out[i].ID, out[i-1].Dir, out[i].Dir)
		}
	}
	return out, nil
}

// Filter keeps the scenarios in set (all sets when empty) whose id is in
// only (all when empty). An id in only that matches nothing is an error,
// so a typo doesn't silently run zero scenarios.
func Filter(all []*Scenario, set string, only []string) ([]*Scenario, error) {
	var out []*Scenario
	seen := map[string]bool{}
	for _, s := range all {
		if set != "" && s.Set != set {
			continue
		}
		if len(only) > 0 && !slices.Contains(only, s.ID) {
			continue
		}
		seen[s.ID] = true
		out = append(out, s)
	}
	for _, id := range only {
		if !seen[id] {
			return nil, fmt.Errorf("no scenario %q in set %q", id, set)
		}
	}
	return out, nil
}

var idRE = regexp.MustCompile(`^[a-z0-9][a-z0-9-]*$`)

// Validate checks a scenario's shape. Templates are parsed (not
// executed) here; Render executes them.
func (s *Scenario) Validate() error {
	var errs []error
	if !idRE.MatchString(s.ID) {
		errs = append(errs, fmt.Errorf("id %q: want lowercase letters, digits and dashes", s.ID))
	}
	if s.Set != SetK8s && s.Set != SetHard && s.Set != SetGCP && s.Set != SetGKE {
		errs = append(errs, fmt.Errorf("set %q: want %q, %q, %q or %q", s.Set, SetK8s, SetHard, SetGCP, SetGKE))
	}
	if strings.TrimSpace(s.Prompt) == "" {
		errs = append(errs, errors.New("prompt is empty"))
	}
	if s.Set == SetGCP && (s.Namespace != "" || len(s.Setup.Apply) > 0) {
		errs = append(errs, errors.New("gcp scenarios take no namespace or manifests"))
	}
	if s.Set == SetGKE && !strings.HasPrefix(s.Namespace, GKENamespacePrefix) {
		errs = append(errs, fmt.Errorf("gke scenarios need a namespace starting %q", GKENamespacePrefix))
	}
	// A script could write outside the scenario's namespace in a real
	// cluster; gke scenarios change only what their manifests create.
	if s.Set == SetGKE && (s.Setup.Script != "" || s.Setup.Revert != "") {
		errs = append(errs, errors.New("gke scenarios take manifests and a verify script only, no setup or revert script"))
	}
	if len(s.Setup.Apply) > 0 && s.Namespace == "" {
		errs = append(errs, errors.New("setup.apply needs a namespace"))
	}
	for _, p := range append(slices.Clone(s.Setup.Apply), s.Setup.Script, s.Setup.Verify, s.Setup.Revert) {
		if p == "" {
			continue
		}
		if !filepath.IsLocal(p) {
			errs = append(errs, fmt.Errorf("setup path %q must stay inside the scenario directory", p))
		} else if _, err := os.Stat(s.Path(p)); err != nil {
			errs = append(errs, fmt.Errorf("setup path %q: %w", p, err))
		}
	}
	errs = append(errs, s.validateTruth()...)
	return errors.Join(errs...)
}

func (s *Scenario) validateTruth() []error {
	var errs []error
	if strings.TrimSpace(s.Truth.Summary) == "" {
		errs = append(errs, errors.New("truth.summary is empty"))
	}
	if len(s.CriticalIDs()) == 0 {
		errs = append(errs, errors.New("truth needs at least one critical fact"))
	}
	ids := map[string]bool{}
	for _, f := range s.Truth.Facts {
		if f.ID == "" || ids[f.ID] {
			errs = append(errs, fmt.Errorf("fact id %q empty or repeated", f.ID))
		}
		ids[f.ID] = true
		for _, m := range f.Match {
			if _, err := newTemplate(m); err != nil {
				errs = append(errs, fmt.Errorf("fact %s match: %w", f.ID, err))
			}
		}
	}
	for _, w := range s.Truth.Wrong {
		if w.ID == "" || ids[w.ID] {
			errs = append(errs, fmt.Errorf("wrong id %q empty or repeated", w.ID))
		}
		ids[w.ID] = true
	}
	for _, t := range []string{s.Prompt, s.System, s.Truth.Summary} {
		if _, err := newTemplate(t); err != nil {
			errs = append(errs, err)
		}
	}
	return errs
}

func newTemplate(text string) (*template.Template, error) {
	return template.New("").Option("missingkey=error").Funcs(template.FuncMap{
		// re quotes a variable for use inside a match pattern.
		"re": regexp.QuoteMeta,
	}).Parse(text)
}

func render(text string, vars map[string]string) (string, error) {
	t, err := newTemplate(text)
	if err != nil {
		return "", err
	}
	var b strings.Builder
	if err := t.Execute(&b, vars); err != nil {
		return "", err
	}
	return b.String(), nil
}

// Render returns a copy with every template executed over vars, and
// checks that each rendered match pattern compiles.
func (s *Scenario) Render(vars map[string]string) (*Scenario, error) {
	out := *s
	out.Tags = slices.Clone(s.Tags)
	out.Truth.Objects = slices.Clone(s.Truth.Objects)
	out.Truth.Facts = make([]Fact, len(s.Truth.Facts))
	out.Truth.Wrong = make([]Wrong, len(s.Truth.Wrong))
	var err error
	field := func(dst *string, src string) {
		if err == nil {
			*dst, err = render(src, vars)
		}
	}
	field(&out.Prompt, s.Prompt)
	field(&out.System, s.System)
	field(&out.Truth.Summary, s.Truth.Summary)
	for i, f := range s.Truth.Facts {
		nf := Fact{ID: f.ID, Critical: f.Critical, Match: make([]string, len(f.Match))}
		field(&nf.Text, f.Text)
		for j, m := range f.Match {
			field(&nf.Match[j], m)
		}
		out.Truth.Facts[i] = nf
	}
	for i, w := range s.Truth.Wrong {
		nw := Wrong{ID: w.ID}
		field(&nw.Text, w.Text)
		out.Truth.Wrong[i] = nw
	}
	if err != nil {
		return nil, fmt.Errorf("scenario %s: %w", s.ID, err)
	}
	for _, f := range out.Truth.Facts {
		for _, m := range f.Match {
			if _, err := regexp.Compile("(?i)" + m); err != nil {
				return nil, fmt.Errorf("scenario %s fact %s: %w", s.ID, f.ID, err)
			}
		}
	}
	return &out, nil
}

// ParseVars reads KEY=VALUE lines (blank lines and # comments skipped),
// as a setup script writes them to $KODE_EVAL_VARS.
func ParseVars(b []byte) (map[string]string, error) {
	out := map[string]string{}
	for n, line := range strings.Split(string(b), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		k, v, ok := strings.Cut(line, "=")
		k = strings.TrimSpace(k)
		if !ok || !varNameRE.MatchString(k) {
			return nil, fmt.Errorf("vars line %d: want KEY=VALUE, got %q", n+1, line)
		}
		out[k] = strings.TrimSpace(v)
	}
	return out, nil
}

var varNameRE = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)
