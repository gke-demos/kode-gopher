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
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"sync"
	"time"

	"cloud.google.com/go/container/apiv1/containerpb"
	"github.com/gke-demos/kode-gopher/sdk/gkeutil"
	"github.com/traefik/yaegi/v2/shims"
	"github.com/traefik/yaegi/v2/vm"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

var registerCuratedOnce sync.Once

// RegisterCuratedNativePackages registers representative curated SDK packages
// with vm.RegisterNativePackage so they can be probed with vm.ModeNative.
func RegisterCuratedNativePackages() {
	registerCuratedOnce.Do(func() {
		vm.RegisterNativePackage(&vm.Package{
			Path: "k8s.io/apimachinery/pkg/apis/meta/v1",
			Funcs: map[string]reflect.Value{
				"Now":     reflect.ValueOf(metav1.Now),
				"NewTime": reflect.ValueOf(metav1.NewTime),
			},
			Types: map[string]reflect.Type{
				"ObjectMeta":  reflect.TypeFor[metav1.ObjectMeta](),
				"TypeMeta":    reflect.TypeFor[metav1.TypeMeta](),
				"ListOptions": reflect.TypeFor[metav1.ListOptions](),
				"Time":        reflect.TypeFor[metav1.Time](),
			},
			Vars: map[string]reflect.Value{},
		})

		vm.RegisterNativePackage(&vm.Package{
			Path:  "cloud.google.com/go/container/apiv1/containerpb",
			Funcs: map[string]reflect.Value{},
			Types: map[string]reflect.Type{
				"Cluster":             reflect.TypeFor[containerpb.Cluster](),
				"NodePool":            reflect.TypeFor[containerpb.NodePool](),
				"ListClustersRequest": reflect.TypeFor[containerpb.ListClustersRequest](),
				"Cluster_Status":      reflect.TypeFor[containerpb.Cluster_Status](),
			},
			Vars: map[string]reflect.Value{
				"Cluster_Status_name":  reflect.ValueOf(&containerpb.Cluster_Status_name),
				"Cluster_Status_value": reflect.ValueOf(&containerpb.Cluster_Status_value),
			},
		})

		vm.RegisterNativePackage(&vm.Package{
			Path: "github.com/gke-demos/kode-gopher/sdk/gkeutil",
			Funcs: map[string]reflect.Value{
				"ClusterLogs":           reflect.ValueOf(gkeutil.ClusterLogs),
				"NewDrainer":            reflect.ValueOf(gkeutil.NewDrainer),
				"ScrubPod":              reflect.ValueOf(gkeutil.ScrubPod),
				"ScrubPodList":          reflect.ValueOf(gkeutil.ScrubPodList),
				"ScrubNode":             reflect.ValueOf(gkeutil.ScrubNode),
				"ScrubObject":           reflect.ValueOf(gkeutil.ScrubObject),
				"RESTConfigFromCluster": reflect.ValueOf(gkeutil.RESTConfigFromCluster),
			},
			Types: map[string]reflect.Type{
				"ClusterInfo":     reflect.TypeFor[gkeutil.ClusterInfo](),
				"LogCluster":      reflect.TypeFor[gkeutil.LogCluster](),
				"Drainer":         reflect.TypeFor[gkeutil.Drainer](),
				"PodSummary":      reflect.TypeFor[gkeutil.PodSummary](),
				"ContainerReport": reflect.TypeFor[gkeutil.ContainerReport](),
			},
			Vars: map[string]reflect.Value{},
		})
	})
}

// NativeProbeOptions configures the vm.RegisterNativePackage probe.
type NativeProbeOptions struct {
	ModuleDir        string
	AOT              bool
	AllowStaleAOT    bool
	StaleAOTFallback bool
}

// NativeProbeReport records interpreted vs vm.ModeNative outcomes and timings
// for each probed curated package.
type NativeProbeReport struct {
	Version AOTVersionReport     `json:"version"`
	Mode    string               `json:"mode"`
	Cases   []NativeProbeCaseRes `json:"cases"`
}

// NativeProbeCaseRes compares interpreted vs native mode for one package.
type NativeProbeCaseRes struct {
	Package       string       `json:"package"`
	Interpreted   PhaseTimings `json:"interpreted"`
	InterpretedOK bool         `json:"interpreted_ok"`
	Native        PhaseTimings `json:"native"`
	NativeOK      bool         `json:"native_ok"`
	OutputMatch   bool         `json:"output_match"`
	NativeError   string       `json:"native_error,omitempty"`
	NativeNotes   []string     `json:"native_notes,omitempty"`
	DeltaTotalMS  float64      `json:"delta_total_ms"`
}

type nativeProbeCase struct {
	pkgPath string
	src     string
}

var nativeProbeCases = []nativeProbeCase{
	{
		pkgPath: "k8s.io/apimachinery/pkg/apis/meta/v1",
		src: `package probe

import (
	"fmt"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func Run() (string, error) {
	ts := metav1.NewTime(time.Unix(1700000000, 0).UTC())
	meta := metav1.ObjectMeta{Name: "pod-a", Namespace: "kube-system", CreationTimestamp: ts}
	return fmt.Sprintf("%s/%s@%d", meta.Namespace, meta.Name, meta.CreationTimestamp.Unix()), nil
}
`,
	},
	{
		pkgPath: "cloud.google.com/go/container/apiv1/containerpb",
		src: `package probe

import (
	"fmt"

	"cloud.google.com/go/container/apiv1/containerpb"
)

func Run() (string, error) {
	c := &containerpb.Cluster{
		Name:     "gke-alpha",
		Location: "us-central1",
		Status:   containerpb.Cluster_RUNNING,
		NodePools: []*containerpb.NodePool{
			{Name: "pool-1", InitialNodeCount: 2},
		},
	}
	return fmt.Sprintf("%s:%s:%d", c.Name, c.Status.String(), len(c.NodePools)), nil
}
`,
	},
	{
		pkgPath: "github.com/gke-demos/kode-gopher/sdk/gkeutil",
		src: `package probe

import (
	"fmt"

	"github.com/gke-demos/kode-gopher/sdk/gkeutil"
)

func Run() (string, error) {
	clusters := gkeutil.ClusterLogs([]string{
		"2026-11-28T01:02:03Z node gke-a-1 ready after 12ms",
		"2026-11-28T01:02:04Z node gke-a-2 ready after 19ms",
		"2026-11-28T01:02:05Z pod web-0 CrashLoopBackOff",
	}, 5)
	return fmt.Sprintf("clusters=%d top=%d", len(clusters), clusters[0].Count), nil
}
`,
	},
}

// RunNativeProbe registers curated native symbol tables and compares
// interpreted vs vm.ModeNative execution. Each native case loads a dedicated
// vm.Load base with Modes[pkg]=vm.ModeNative so vm.Load excludes pkg from its
// interpreted set before calling LoadCached (LoadCached inherits its base's
// interpreted package set and does not override it per turn).
func RunNativeProbe(opts NativeProbeOptions) (*NativeProbeReport, error) {
	if opts.ModuleDir == "" {
		return nil, errors.New("native-probe: ModuleDir is required")
	}

	RegisterCuratedNativePackages()

	modeName := "vm"
	if opts.AOT {
		modeName = "aot"
	}

	baseOpts := vm.Options{
		Dir:              opts.ModuleDir,
		GoList:           true,
		Unrestricted:     true,
		RealProcess:      true,
		AOT:              opts.AOT,
		AllowStaleAOT:    opts.AllowStaleAOT,
		StaleAOTFallback: opts.StaleAOTFallback,
		Shims:            shims.All(),
	}

	var (
		interpBase *vm.Plugin
		err        error
	)
	withIsolatedServeMux(func() {
		interpBase, err = vm.Load(baseOpts, warmBaseImportPath)
	})
	if err != nil {
		return nil, fmt.Errorf("native-probe: vm.Load(%s): %w", warmBaseImportPath, err)
	}
	defer interpBase.Close()

	tmpRoot, err := os.MkdirTemp("", "kg-yaegi2-natprobe-*")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(tmpRoot)

	rep := &NativeProbeReport{
		Version: InspectAOTVersion(),
		Mode:    modeName,
		Cases:   make([]NativeProbeCaseRes, 0, len(nativeProbeCases)),
	}

	for i, tc := range nativeProbeCases {
		dir := filepath.Join(tmpRoot, fmt.Sprintf("case_%02d", i+1))
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return nil, err
		}
		if err := os.WriteFile(filepath.Join(dir, "probe.go"), []byte(tc.src), 0o644); err != nil {
			return nil, err
		}

		interpTurnOpts := vm.Options{
			Unrestricted:     true,
			RealProcess:      true,
			AOT:              opts.AOT,
			AllowStaleAOT:    opts.AllowStaleAOT,
			StaleAOTFallback: opts.StaleAOTFallback,
			Shims:            shims.All(),
		}
		interpOut, interpTimings, _, interpErr := runProbeCached(interpBase, dir, interpTurnOpts)

		natBaseOpts := baseOpts
		natBaseOpts.Modes = map[string]vm.Mode{tc.pkgPath: vm.ModeNative}
		natOut, natTimings, natNotes, natErr := runNativeCase(natBaseOpts, interpTurnOpts, tc.pkgPath, dir)

		res := NativeProbeCaseRes{
			Package:       tc.pkgPath,
			Interpreted:   interpTimings,
			InterpretedOK: interpErr == nil,
			Native:        natTimings,
			NativeOK:      natErr == nil,
			OutputMatch:   interpErr == nil && natErr == nil && interpOut == natOut,
			NativeNotes:   natNotes,
			DeltaTotalMS:  natTimings.TotalMS - interpTimings.TotalMS,
		}
		if natErr != nil {
			res.NativeError = natErr.Error()
		}
		rep.Cases = append(rep.Cases, res)
	}

	return rep, nil
}

func runNativeCase(natBaseOpts, turnOpts vm.Options, pkgPath, dir string) (string, PhaseTimings, []string, error) {
	var (
		natBase *vm.Plugin
		err     error
	)
	withIsolatedServeMux(func() {
		natBase, err = vm.Load(natBaseOpts, warmBaseImportPath)
	})
	if err != nil {
		return "", PhaseTimings{}, nil, fmt.Errorf("vm.Load(native %s): %w", pkgPath, err)
	}
	defer natBase.Close()

	natTurnOpts := turnOpts
	natTurnOpts.Modes = map[string]vm.Mode{pkgPath: vm.ModeNative}
	out, timings, turnNotes, runErr := runProbeCached(natBase, dir, natTurnOpts)

	notes := append([]string(nil), natBase.Notes...)
	notes = append(notes, turnNotes...)
	return out, timings, notes, runErr
}

func runProbeCached(base *vm.Plugin, dir string, opts vm.Options) (string, PhaseTimings, []string, error) {
	t0 := time.Now()
	var (
		q   *vm.Plugin
		err error
	)
	withIsolatedServeMux(func() {
		q, err = base.LoadCached(dir, opts)
	})
	if err != nil {
		return "", PhaseTimings{TotalMS: durationMS(time.Since(t0))}, nil, err
	}
	defer q.Close()

	tCall := time.Now()
	out, err := callTurnRun(q)
	callDur := time.Since(tCall)
	timings := PhaseTimings{
		LoadMS:  durationMS(q.LoadTime),
		BuildMS: durationMS(q.BuildTime),
		CheckMS: durationMS(q.CheckTime),
		InitMS:  durationMS(q.InitTime),
		CallMS:  durationMS(callDur),
		TotalMS: durationMS(time.Since(t0)),
	}
	notes := append([]string(nil), q.Notes...)
	return out, timings, notes, err
}
