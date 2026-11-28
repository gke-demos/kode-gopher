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

// Command kg-yaegi2 runs Go snippets, differential tests, Plugin.LoadCached
// warm-session benchmarks, and vm.RegisterNativePackage probes on yaegi/v2.
package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/gke-demos/kode-gopher/experiments/yaegi-v2/runner"
	"github.com/traefik/yaegi/v2/vm"
)

func main() {
	if len(os.Args) < 2 {
		usage()
		os.Exit(2)
	}
	switch os.Args[1] {
	case "run":
		os.Exit(cmdRun(os.Args[2:]))
	case "diff":
		os.Exit(cmdDiff(os.Args[2:]))
	case "bench":
		os.Exit(cmdBench(os.Args[2:]))
	case "native-probe":
		os.Exit(cmdNativeProbe(os.Args[2:]))
	case "version":
		os.Exit(cmdVersion(os.Args[2:]))
	case "-h", "-help", "--help", "help":
		usage()
		os.Exit(0)
	default:
		fmt.Fprintf(os.Stderr, "kg-yaegi2: unknown subcommand %q\n", os.Args[1])
		usage()
		os.Exit(2)
	}
}

func usage() {
	fmt.Fprintln(os.Stderr, `usage: kg-yaegi2 <subcommand> [flags]

subcommands:
  run          run a Go main file or package in yaegi/v2 (vm or -aot mode)
  diff         differentially test snippet dirs against compiled go build
  bench        benchmark Plugin.LoadCached warm turns over curated SDK packages
  native-probe probe vm.RegisterNativePackage on curated SDK packages
  version      report host Go version vs yaegi/v2 AOT Go patch versions`)
}

func cmdRun(args []string) int {
	fs := flag.NewFlagSet("run", flag.ExitOnError)
	aot := fs.Bool("aot", false, "run stdlib packages in AOT mode")
	allowStale := fs.Bool("allow-stale-aot", true, "allow AOT stdlib copies from an older Go patch release")
	staleFallback := fs.Bool("stale-aot-fallback", false, "fall back to default vm mode if AOT copies cannot run")
	dir := fs.String("dir", "", "directory for go/packages module resolution")
	modes := fs.String("mode", "", "per import path mode: path=native|aot|interp,...")
	budget := fs.Int64("budget", 0, "max calls+back-jumps (0: unlimited)")
	stats := fs.Bool("stats", false, "print load/run timings and AOT version info to stderr")
	asJSON := fs.Bool("json", false, "emit machine-readable JSON stats to stderr")
	_ = fs.Parse(args)

	if fs.NArg() < 1 {
		fmt.Fprintln(os.Stderr, "usage: kg-yaegi2 run [flags] <file.go|dir|pkg> [args...]")
		return 2
	}

	var parsedModes map[string]vm.Mode
	if *modes != "" {
		var err error
		parsedModes, err = vm.ParseModes(*modes)
		if err != nil {
			fmt.Fprintln(os.Stderr, "kg-yaegi2:", err)
			return 2
		}
	}

	target := fs.Arg(0)
	os.Args = fs.Args()
	flag.CommandLine = flag.NewFlagSet(os.Args[0], flag.ExitOnError)

	emit := func(res runner.OneShotResult) {
		if *asJSON {
			_ = json.NewEncoder(os.Stderr).Encode(res)
			return
		}
		if *stats {
			fmt.Fprintf(os.Stderr, "mode=%s host=%s aot=%v drift=%v load_ms=%.2f run_ms=%.2f total_ms=%.2f exit=%d\n",
				res.Mode, res.Version.HostGoVersion, res.Version.AOTGoVersions, res.Version.PatchDrift,
				res.LoadMS, res.RunMS, res.TotalMS, res.ExitCode)
		}
	}

	res := runner.RunOneShot(runner.OneShotOptions{
		Target:           target,
		Dir:              *dir,
		AOT:              *aot,
		AllowStaleAOT:    *allowStale,
		StaleAOTFallback: *staleFallback,
		Modes:            parsedModes,
		Budget:           *budget,
		Stderr:           os.Stderr,
		BeforeExit: func(_ int, r runner.OneShotResult) {
			emit(r)
		},
	})
	emit(res)
	return res.ExitCode
}

func cmdDiff(args []string) int {
	fs := flag.NewFlagSet("diff", flag.ExitOnError)
	modesStr := fs.String("modes", "vm,aot", "comma-separated modes to test (vm,aot)")
	allowStale := fs.Bool("allow-stale-aot", true, "pass -allow-stale-aot in aot mode")
	workDir := fs.String("dir", "", "module dir for go build and kg-yaegi2 run (default: cwd)")
	runnerBin := fs.String("runner", "", "path to kg-yaegi2 binary (default: current executable)")
	timeout := fs.Duration("timeout", 60*time.Second, "per-snippet timeout")
	asJSON := fs.Bool("json", false, "emit machine-readable JSON report to stdout")
	verbose := fs.Bool("v", false, "include full stdout on mismatch")
	_ = fs.Parse(args)

	if fs.NArg() < 1 {
		fmt.Fprintln(os.Stderr, "usage: kg-yaegi2 diff [flags] <dir> [dir...]")
		return 2
	}

	bin := *runnerBin
	if bin == "" {
		var err error
		bin, err = os.Executable()
		if err != nil {
			fmt.Fprintln(os.Stderr, "kg-yaegi2:", err)
			return 1
		}
	}
	wd := *workDir
	if wd == "" {
		wd, _ = os.Getwd()
	}

	var modes []string
	for _, m := range strings.Split(*modesStr, ",") {
		if m = strings.TrimSpace(m); m != "" {
			modes = append(modes, m)
		}
	}

	rep, err := runner.RunDiffSuite(runner.DiffOptions{
		Dirs:          fs.Args(),
		Modes:         modes,
		RunnerBin:     bin,
		WorkDir:       wd,
		AllowStaleAOT: *allowStale,
		Timeout:       *timeout,
		Verbose:       *verbose,
	})
	if err != nil {
		fmt.Fprintln(os.Stderr, "kg-yaegi2:", err)
		return 1
	}

	if *asJSON {
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		_ = enc.Encode(rep)
	} else {
		printDiffReport(rep, *verbose)
	}

	if rep.FailedCount() > 0 {
		return 1
	}
	return 0
}

func printDiffReport(rep *runner.DiffReport, verbose bool) {
	fmt.Printf("host=%s aot=%v patch_drift=%v\n",
		rep.Version.HostGoVersion, rep.Version.AOTGoVersions, rep.Version.PatchDrift)
	for _, sr := range rep.Snippets {
		if sr.BuildError != "" {
			fmt.Printf("%-38s BUILD_FAIL: %s\n", sr.Name, sr.BuildError)
			continue
		}
		cells := make([]string, 0, len(rep.Modes))
		var details []string
		for _, m := range rep.Modes {
			mr := sr.ModeResults[m]
			cells = append(cells, fmt.Sprintf("%s:%s(%.0fms)", m, mr.Status, mr.ElapsedMS))
			if mr.Status != "ok" {
				details = append(details, fmt.Sprintf("    %s: %s", m, mr.Detail))
				if verbose && mr.Status == "WRONG" {
					details = append(details, "      want:\n"+mr.WantOut, "      got:\n"+mr.GotOut)
				}
			}
		}
		fmt.Printf("%-38s %s\n", sr.Name, strings.Join(cells, "  "))
		for _, d := range details {
			fmt.Println(d)
		}
	}
	fmt.Printf("\n%d snippets (build_failed=%d)\n", rep.TotalSnippets, rep.BuildFailed)
	for _, m := range rep.Modes {
		sum := rep.Summary[m]
		fmt.Printf("  %-6s %d passed, %d failed\n", m, sum.Passed, sum.Failed)
	}
}

func cmdBench(args []string) int {
	fs := flag.NewFlagSet("bench", flag.ExitOnError)
	aot := fs.Bool("aot", true, "run benchmark in AOT mode")
	allowStale := fs.Bool("allow-stale-aot", true, "allow AOT stdlib copies from an older Go patch release")
	staleFallback := fs.Bool("stale-aot-fallback", false, "fall back to default vm mode if AOT copies cannot run")
	dir := fs.String("dir", "", "experiments/yaegi-v2 module dir (default: cwd)")
	turns := fs.Int("turns", 4, "number of warm LoadCached turns to execute")
	stats := fs.Bool("stats", true, "print human-readable summary")
	asJSON := fs.Bool("json", false, "emit machine-readable JSON report to stdout")
	_ = fs.Parse(args)

	modDir := *dir
	if modDir == "" {
		modDir, _ = os.Getwd()
	}
	modDir, _ = filepath.Abs(modDir)

	rep, err := runner.RunLoadCachedBench(runner.BenchOptions{
		ModuleDir:        modDir,
		AOT:              *aot,
		AllowStaleAOT:    *allowStale,
		StaleAOTFallback: *staleFallback,
		Turns:            *turns,
	})
	if err != nil {
		fmt.Fprintln(os.Stderr, "kg-yaegi2:", err)
		return 1
	}

	if *asJSON {
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		_ = enc.Encode(rep)
		return 0
	}
	if *stats {
		fmt.Printf("mode=%s host=%s aot=%v patch_drift=%v\n",
			rep.Mode, rep.Version.HostGoVersion, rep.Version.AOTGoVersions, rep.Version.PatchDrift)
		fmt.Printf("cold base (%s): load=%.1fms build=%.1fms check=%.1fms init=%.1fms total=%.1fms\n",
			rep.BasePkg, rep.Cold.LoadMS, rep.Cold.BuildMS, rep.Cold.CheckMS, rep.Cold.InitMS, rep.Cold.TotalMS)
		for _, t := range rep.Turns {
			fmt.Printf("  turn %d (%-22s): load=%.1fms build=%.1fms check=%.1fms init=%.1fms call=%.1fms total=%.1fms out=%q\n",
				t.Turn, t.Name, t.Timings.LoadMS, t.Timings.BuildMS, t.Timings.CheckMS, t.Timings.InitMS, t.Timings.CallMS, t.Timings.TotalMS, t.Output)
		}
		fmt.Printf("warm summary (%d turns): min=%.1fms median=%.1fms mean=%.1fms max=%.1fms\n",
			rep.Summary.Count, rep.Summary.MinMS, rep.Summary.MedianMS, rep.Summary.MeanMS, rep.Summary.MaxMS)
	}
	return 0
}

func cmdNativeProbe(args []string) int {
	fs := flag.NewFlagSet("native-probe", flag.ExitOnError)
	aot := fs.Bool("aot", true, "run probe in AOT mode")
	allowStale := fs.Bool("allow-stale-aot", true, "allow AOT stdlib copies from an older Go patch release")
	staleFallback := fs.Bool("stale-aot-fallback", false, "fall back to default vm mode if AOT copies cannot run")
	dir := fs.String("dir", "", "experiments/yaegi-v2 module dir (default: cwd)")
	asJSON := fs.Bool("json", false, "emit machine-readable JSON report to stdout")
	_ = fs.Parse(args)

	modDir := *dir
	if modDir == "" {
		modDir, _ = os.Getwd()
	}
	modDir, _ = filepath.Abs(modDir)

	rep, err := runner.RunNativeProbe(runner.NativeProbeOptions{
		ModuleDir:        modDir,
		AOT:              *aot,
		AllowStaleAOT:    *allowStale,
		StaleAOTFallback: *staleFallback,
	})
	if err != nil {
		fmt.Fprintln(os.Stderr, "kg-yaegi2:", err)
		return 1
	}

	if *asJSON {
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		_ = enc.Encode(rep)
		return 0
	}

	fmt.Printf("mode=%s host=%s aot=%v patch_drift=%v\n",
		rep.Mode, rep.Version.HostGoVersion, rep.Version.AOTGoVersions, rep.Version.PatchDrift)
	for _, c := range rep.Cases {
		fmt.Printf("%-46s interp=%.1fms native=%.1fms delta=%+.1fms ok=%v match=%v",
			c.Package, c.Interpreted.TotalMS, c.Native.TotalMS, c.DeltaTotalMS, c.NativeOK, c.OutputMatch)
		if c.NativeError != "" {
			firstLine, _, _ := strings.Cut(c.NativeError, "\n")
			fmt.Printf(" err=%q", firstLine)
		}
		fmt.Println()
		for _, n := range c.NativeNotes {
			if strings.Contains(n, "native") || strings.Contains(n, "AOT") || strings.Contains(n, "fallback") {
				fmt.Printf("    note: %s\n", n)
			}
		}
	}
	return 0
}

func cmdVersion(args []string) int {
	fs := flag.NewFlagSet("version", flag.ExitOnError)
	asJSON := fs.Bool("json", false, "emit JSON")
	_ = fs.Parse(args)

	rep := runner.InspectAOTVersion()
	if *asJSON {
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		_ = enc.Encode(rep)
		return 0
	}
	fmt.Printf("host_go=%s\naot_go=%v\npatch_drift=%v\nstrict_check_ok=%v\nallow_stale_check_ok=%v\n",
		rep.HostGoVersion, rep.AOTGoVersions, rep.PatchDrift, rep.StrictCheckOK, rep.AllowStaleCheckOK)
	if rep.StrictCheckError != "" {
		fmt.Printf("strict_check_error=%s\n", rep.StrictCheckError)
	}
	return 0
}
