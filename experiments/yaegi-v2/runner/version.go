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

// Package runner wraps github.com/traefik/yaegi/v2 for one-shot execution,
// differential testing against compiled Go, warm-session Plugin.LoadCached
// benchmarking, and native package registration probing.
package runner

import (
	"runtime"
	"slices"

	_ "github.com/traefik/yaegi/v2/aot/all"     // register AOT stdlib copies
	_ "github.com/traefik/yaegi/v2/natsyms/all" // register upstream native tables
	_ "github.com/traefik/yaegi/v2/stdsyms/sideeffect"
	"github.com/traefik/yaegi/v2/vm"
)

// AOTVersionReport describes the host Go toolchain versus the Go version(s)
// that yaegi/v2's embedded AOT stdlib copies were generated against.
type AOTVersionReport struct {
	HostGoVersion      string   `json:"host_go_version"`
	AOTGoVersions      []string `json:"aot_go_versions"`
	PatchDrift         bool     `json:"patch_drift"`
	StrictCheckOK      bool     `json:"strict_check_ok"`
	StrictCheckError   string   `json:"strict_check_error,omitempty"`
	AllowStaleCheckOK  bool     `json:"allow_stale_check_ok"`
	AllowStaleCheckErr string   `json:"allow_stale_check_error,omitempty"`
}

// InspectAOTVersion inspects the running Go version against registered yaegi/v2
// AOT stdlib copies.
func InspectAOTVersion() AOTVersionReport {
	host := runtime.Version()
	aotVersions := vm.AOTGoVersions()
	strictErr := vm.CheckAOT(false)
	staleErr := vm.CheckAOT(true)

	rep := AOTVersionReport{
		HostGoVersion:     host,
		AOTGoVersions:     aotVersions,
		PatchDrift:        len(aotVersions) > 0 && !slices.Contains(aotVersions, host),
		StrictCheckOK:     strictErr == nil,
		AllowStaleCheckOK: staleErr == nil,
	}
	if strictErr != nil {
		rep.StrictCheckError = strictErr.Error()
	}
	if staleErr != nil {
		rep.AllowStaleCheckErr = staleErr.Error()
	}
	return rep
}
