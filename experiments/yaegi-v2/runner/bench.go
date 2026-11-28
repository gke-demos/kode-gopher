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

package runner

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"time"

	"github.com/traefik/yaegi/v2/shims"
	"github.com/traefik/yaegi/v2/vm"
)

const warmBaseImportPath = "github.com/gke-demos/kode-gopher/experiments/yaegi-v2/warmbase"

// BenchOptions configures the Plugin.LoadCached warm-session benchmark.
type BenchOptions struct {
	ModuleDir        string
	AOT              bool
	AllowStaleAOT    bool
	StaleAOTFallback bool
	Modes            map[string]vm.Mode
	Turns            int
}

// BenchReport holds cold base load timings and per-turn LoadCached timings.
type BenchReport struct {
	Version   AOTVersionReport `json:"version"`
	Mode      string           `json:"mode"`
	BasePkg   string           `json:"base_pkg"`
	Cold      PhaseTimings     `json:"cold"`
	BaseNotes []string         `json:"base_notes,omitempty"`
	Turns     []TurnResult     `json:"turns"`
	Summary   TurnSummary      `json:"summary"`
}

// PhaseTimings breaks down a single vm.Load or Plugin.LoadCached + call cycle.
type PhaseTimings struct {
	LoadMS  float64 `json:"load_ms"`
	BuildMS float64 `json:"build_ms"`
	CheckMS float64 `json:"check_ms"`
	InitMS  float64 `json:"init_ms"`
	CallMS  float64 `json:"call_ms"`
	TotalMS float64 `json:"total_ms"`
}

// TurnResult records one warm LoadCached turn.
type TurnResult struct {
	Turn    int          `json:"turn"`
	Name    string       `json:"name"`
	Timings PhaseTimings `json:"timings"`
	Output  string       `json:"output"`
	Notes   []string     `json:"notes,omitempty"`
}

// TurnSummary aggregates warm turn latencies.
type TurnSummary struct {
	Count    int     `json:"count"`
	MinMS    float64 `json:"min_ms"`
	MedianMS float64 `json:"median_ms"`
	MeanMS   float64 `json:"mean_ms"`
	MaxMS    float64 `json:"max_ms"`
}

type benchTurnSpec struct {
	name string
	src  string
}

var benchTurns = []benchTurnSpec{
	{
		name: "containerpb_protojson",
		src: `package turn

import (
	"fmt"

	"cloud.google.com/go/container/apiv1/containerpb"
	"google.golang.org/protobuf/encoding/protojson"
)

func Run() (string, error) {
	c := &containerpb.Cluster{
		Name:     "prod-us-central1",
		Location: "us-central1",
		Status:   containerpb.Cluster_RUNNING,
		NodePools: []*containerpb.NodePool{
			{Name: "default-pool", InitialNodeCount: 3},
		},
	}
	b, err := protojson.Marshal(c)
	if err != nil {
		return "", err
	}
	var round containerpb.Cluster
	if err := protojson.Unmarshal(b, &round); err != nil {
		return "", err
	}
	return fmt.Sprintf("%s:%s:%d", round.Name, round.Status.String(), len(round.NodePools)), nil
}
`,
	},
	{
		name: "k8s_corev1_json",
		src: `package turn

import (
	"encoding/json"
	"fmt"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func Run() (string, error) {
	pod := corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "api-0", Namespace: "prod"},
		Spec: corev1.PodSpec{
			Containers: []corev1.Container{{Name: "server", Image: "gcr.io/demo/api:v1"}},
		},
		Status: corev1.PodStatus{Phase: corev1.PodRunning},
	}
	b, err := json.Marshal(pod)
	if err != nil {
		return "", err
	}
	var out corev1.Pod
	if err := json.Unmarshal(b, &out); err != nil {
		return "", err
	}
	return fmt.Sprintf("%s/%s:%s", out.Namespace, out.Name, out.Status.Phase), nil
}
`,
	},
	{
		name: "gkeutil_scrub_drain",
		src: `package turn

import (
	"fmt"

	"github.com/gke-demos/kode-gopher/sdk/gkeutil"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func Run() (string, error) {
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "worker-1", Namespace: "default"},
		Spec: corev1.PodSpec{
			Containers: []corev1.Container{{
				Name: "app",
				Env: []corev1.EnvVar{{Name: "API_TOKEN", Value: "super-secret"}},
			}},
		},
	}
	scrubbed := gkeutil.ScrubPod(pod)
	clusters := gkeutil.ClusterLogs([]string{
		"2026-11-28T10:00:01Z pod worker-1 failed with code 503",
		"2026-11-28T10:00:02Z pod worker-2 failed with code 503",
	}, 5)
	return fmt.Sprintf("env=%s clusters=%d", scrubbed.Spec.Containers[0].Env[0].Value, len(clusters)), nil
}
`,
	},
	{
		name: "clientgo_httptest",
		src: `package turn

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
)

func Run() (string, error) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(corev1.PodList{
			TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "PodList"},
			Items: []corev1.Pod{
				{ObjectMeta: metav1.ObjectMeta{Name: "web-0", Namespace: "default"}},
			},
		})
	}))
	defer srv.Close()

	cs, err := kubernetes.NewForConfig(&rest.Config{Host: srv.URL})
	if err != nil {
		return "", err
	}
	list, err := cs.CoreV1().Pods("default").List(context.Background(), metav1.ListOptions{})
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("pods=%d first=%s", len(list.Items), list.Items[0].Name), nil
}
`,
	},
}

// RunLoadCachedBench loads warmbase once via vm.Load, then executes opts.Turns
// distinct SDK turns via Plugin.LoadCached reusing cached go/types and SSA.
func RunLoadCachedBench(opts BenchOptions) (*BenchReport, error) {
	if opts.ModuleDir == "" {
		return nil, errors.New("bench: ModuleDir is required")
	}
	if opts.Turns <= 0 {
		opts.Turns = len(benchTurns)
	}

	modeName := "vm"
	if opts.AOT {
		modeName = "aot"
	}

	vmOpts := vm.Options{
		Dir:              opts.ModuleDir,
		GoList:           true,
		Unrestricted:     true,
		RealProcess:      true,
		AOT:              opts.AOT,
		AllowStaleAOT:    opts.AllowStaleAOT,
		StaleAOTFallback: opts.StaleAOTFallback,
		Modes:            opts.Modes,
		Shims:            shims.All(),
	}

	tCold := time.Now()
	var (
		base *vm.Plugin
		err  error
	)
	withIsolatedServeMux(func() {
		base, err = vm.Load(vmOpts, warmBaseImportPath)
	})
	if err != nil {
		return nil, fmt.Errorf("bench: cold vm.Load(%s): %w", warmBaseImportPath, err)
	}
	defer base.Close()

	tReady := time.Now()
	readyRes, err := base.Call(context.Background(), "Ready")
	if err != nil {
		return nil, fmt.Errorf("bench: call warmbase.Ready: %w", err)
	}
	callReady := time.Since(tReady)
	if len(readyRes) != 1 {
		return nil, fmt.Errorf("bench: warmbase.Ready returned %d values", len(readyRes))
	}

	coldTotal := time.Since(tCold)
	rep := &BenchReport{
		Version:   InspectAOTVersion(),
		Mode:      modeName,
		BasePkg:   warmBaseImportPath,
		BaseNotes: append([]string(nil), base.Notes...),
		Cold: PhaseTimings{
			LoadMS:  durationMS(base.LoadTime),
			BuildMS: durationMS(base.BuildTime),
			CheckMS: durationMS(base.CheckTime),
			InitMS:  durationMS(base.InitTime),
			CallMS:  durationMS(callReady),
			TotalMS: durationMS(coldTotal),
		},
		Turns: make([]TurnResult, 0, opts.Turns),
	}

	tmpRoot, err := os.MkdirTemp("", "kg-yaegi2-bench-*")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(tmpRoot)

	cachedOpts := vm.Options{
		Unrestricted:     true,
		RealProcess:      true,
		AOT:              opts.AOT,
		AllowStaleAOT:    opts.AllowStaleAOT,
		StaleAOTFallback: opts.StaleAOTFallback,
		Modes:            opts.Modes,
		Shims:            shims.All(),
	}

	totals := make([]float64, 0, opts.Turns)
	for i := range opts.Turns {
		spec := benchTurns[i%len(benchTurns)]
		turnDir := filepath.Join(tmpRoot, fmt.Sprintf("turn_%02d_%s", i+1, spec.name))
		if err := os.MkdirAll(turnDir, 0o755); err != nil {
			return nil, err
		}
		if err := os.WriteFile(filepath.Join(turnDir, "turn.go"), []byte(spec.src), 0o644); err != nil {
			return nil, err
		}

		tr, err := runSingleCachedTurn(base, turnDir, cachedOpts, i+1, spec.name)
		if err != nil {
			return nil, err
		}
		rep.Turns = append(rep.Turns, tr)
		totals = append(totals, tr.Timings.TotalMS)
	}

	rep.Summary = summarizeTurns(totals)
	return rep, nil
}

func runSingleCachedTurn(base *vm.Plugin, turnDir string, opts vm.Options, turnNum int, name string) (TurnResult, error) {
	// Each LoadCached creates a fresh VM machine that re-runs transitive
	// package init() hooks; isolate DefaultServeMux per turn so packages like
	// golang.org/x/net/trace do not panic on duplicate /debug/requests routes.
	t0 := time.Now()
	var (
		q   *vm.Plugin
		err error
	)
	withIsolatedServeMux(func() {
		q, err = base.LoadCached(turnDir, opts)
	})
	if err != nil {
		return TurnResult{}, fmt.Errorf("bench: turn %d (%s) LoadCached: %w", turnNum, name, err)
	}
	defer q.Close()

	tCall := time.Now()
	out, err := callTurnRun(q)
	callDur := time.Since(tCall)
	if err != nil {
		return TurnResult{}, fmt.Errorf("bench: turn %d (%s) Run: %w", turnNum, name, err)
	}
	total := time.Since(t0)

	return TurnResult{
		Turn:   turnNum,
		Name:   name,
		Output: out,
		Notes:  append([]string(nil), q.Notes...),
		Timings: PhaseTimings{
			LoadMS:  durationMS(q.LoadTime),
			BuildMS: durationMS(q.BuildTime),
			CheckMS: durationMS(q.CheckTime),
			InitMS:  durationMS(q.InitTime),
			CallMS:  durationMS(callDur),
			TotalMS: durationMS(total),
		},
	}, nil
}

func callTurnRun(p *vm.Plugin) (string, error) {
	vals, err := p.Call(context.Background(), "Run")
	if err != nil {
		return "", err
	}
	if len(vals) != 2 {
		return "", fmt.Errorf("Run returned %d values, want (string, error)", len(vals))
	}
	errVal, err := vals[1].Interface()
	if err != nil {
		return "", err
	}
	if errVal != nil {
		if runErr, ok := errVal.(error); ok {
			return "", runErr
		}
		return "", fmt.Errorf("non-error second return: %T", errVal)
	}
	strVal, err := vals[0].Interface()
	if err != nil {
		return "", err
	}
	s, ok := strVal.(string)
	if !ok {
		return "", fmt.Errorf("non-string first return: %T", strVal)
	}
	return s, nil
}

func summarizeTurns(totals []float64) TurnSummary {
	if len(totals) == 0 {
		return TurnSummary{}
	}
	sorted := slices.Clone(totals)
	slices.Sort(sorted)
	var sum float64
	for _, v := range sorted {
		sum += v
	}
	var median float64
	mid := len(sorted) / 2
	if len(sorted)%2 == 1 {
		median = sorted[mid]
	} else {
		median = (sorted[mid-1] + sorted[mid]) / 2
	}
	return TurnSummary{
		Count:    len(sorted),
		MinMS:    sorted[0],
		MedianMS: median,
		MeanMS:   sum / float64(len(sorted)),
		MaxMS:    sorted[len(sorted)-1],
	}
}
