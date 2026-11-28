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
	"io"
	"net/http"
	"os"
	"sync"
	"time"

	"github.com/traefik/yaegi/v2/shims"
	"github.com/traefik/yaegi/v2/vm"
)

// defaultMuxMu serializes net/http.DefaultServeMux isolation across exported
// runner calls so concurrent callers cannot race on or clobber DefaultServeMux.
var defaultMuxMu sync.Mutex

func withIsolatedServeMux(fn func()) {
	defaultMuxMu.Lock()
	defer defaultMuxMu.Unlock()
	prevMux := http.DefaultServeMux
	http.DefaultServeMux = http.NewServeMux()
	defer func() { http.DefaultServeMux = prevMux }()
	fn()
}

// OneShotOptions configures a single vm.RunMain execution.
type OneShotOptions struct {
	Target           string
	Dir              string
	AOT              bool
	AllowStaleAOT    bool
	StaleAOTFallback bool
	Modes            map[string]vm.Mode
	Budget           int64
	Stderr           io.Writer
	BeforeExit       func(code int, res OneShotResult)
}

// OneShotResult captures timings, AOT version drift metadata, and exit status
// for a single vm.RunMain run.
type OneShotResult struct {
	Target     string           `json:"target"`
	Mode       string           `json:"mode"`
	LoadMS     float64          `json:"load_ms"`
	RunMS      float64          `json:"run_ms"`
	TotalMS    float64          `json:"total_ms"`
	ExitCode   int              `json:"exit_code"`
	Error      string           `json:"error,omitempty"`
	StaleNotes []string         `json:"stale_notes,omitempty"`
	Version    AOTVersionReport `json:"version"`
}

// RunOneShot executes a Go main file or package path in yaegi/v2.
func RunOneShot(opts OneShotOptions) OneShotResult {
	stderr := opts.Stderr
	if stderr == nil {
		stderr = os.Stderr
	}

	modeName := "vm"
	if opts.AOT {
		modeName = "aot"
	}

	res := OneShotResult{
		Target:  opts.Target,
		Mode:    modeName,
		Version: InspectAOTVersion(),
	}

	runOpts := vm.RunOptions{
		Dir:              opts.Dir,
		Budget:           opts.Budget,
		AOT:              opts.AOT,
		AllowStaleAOT:    opts.AllowStaleAOT,
		StaleAOTFallback: opts.StaleAOTFallback,
		Modes:            opts.Modes,
		Shims:            shims.All(),
		OnStaleAOT: func(note string) {
			res.StaleNotes = append(res.StaleNotes, note)
		},
	}

	if opts.BeforeExit != nil {
		runOpts.BeforeExit = func(code int, tm vm.Timings) {
			res.LoadMS = durationMS(tm.Load)
			res.RunMS = durationMS(tm.Run)
			res.TotalMS = durationMS(tm.Load + tm.Run)
			res.ExitCode = code
			opts.BeforeExit(code, res)
		}
	}

	// Isolate net/http.DefaultServeMux before running interpreted init() hooks.
	// When the host binary links google.golang.org/grpc (e.g. via nativeprobe's
	// containerpb import), golang.org/x/net/trace registers /debug/requests on
	// the host mux at startup; an interpreted snippet importing grpc would
	// otherwise panic on duplicate registration.
	var (
		tm  vm.Timings
		err error
	)
	withIsolatedServeMux(func() {
		tm, err = vm.RunMain(runOpts, opts.Target)
	})
	res.LoadMS = durationMS(tm.Load)
	res.RunMS = durationMS(tm.Run)
	res.TotalMS = durationMS(tm.Load + tm.Run)

	var ge *vm.GoexitError
	if errors.As(err, &ge) {
		ge.Wait()
		res.ExitCode = 2
		res.Error = "fatal error: no goroutines (main called runtime.Goexit) - deadlock!"
		fmt.Fprintln(stderr, res.Error)
		return res
	}

	res.ExitCode, res.Error = classifyRunError(err, stderr)
	return res
}

func classifyRunError(err error, stderr io.Writer) (int, string) {
	var (
		le *vm.LoadError
		ce *vm.CompileError
		pe *vm.PanicError
	)
	switch {
	case err == nil:
		return 0, ""
	case errors.As(err, &ce):
		msg := "yaegi: " + ce.Msg
		fmt.Fprintln(stderr, msg)
		return 3, msg
	case errors.As(err, &le):
		fmt.Fprintln(stderr, le.Msg)
		return 4, le.Msg
	case errors.As(err, &pe):
		fmt.Fprintln(stderr, pe.Error())
		if pe.Trace != "" {
			fmt.Fprint(stderr, "\n", pe.Trace)
		}
		return 2, pe.Error()
	default:
		fmt.Fprintln(stderr, err)
		return 2, err.Error()
	}
}

func durationMS(d time.Duration) float64 {
	return float64(d.Microseconds()) / 1000.0
}
