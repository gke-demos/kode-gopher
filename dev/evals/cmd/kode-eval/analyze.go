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

package main

import (
	"errors"
	"flag"
	"fmt"
	"os"
	"path/filepath"

	"github.com/gke-demos/kode-gopher/dev/evals/analyze"
	"github.com/gke-demos/kode-gopher/dev/evals/corpus"
)

func cmdAnalyze(args []string) error {
	fs := flag.NewFlagSet("analyze", flag.ContinueOnError)
	format := fs.String("format", "md", "md or json")
	top := fs.Int("top", 15, "rows per ranked table")
	minRuns := fs.Int("min-runs", 0, "runs a repeated block must appear in (default: max(2, 10% of runs))")
	byCorpus := fs.Bool("by-corpus", false, "with several corpora, split the driver and model table by corpus")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() == 0 {
		return errors.New("usage: kode-eval analyze [--format md|json] <corpus dir> [<corpus dir> ...]")
	}
	var runs []corpus.Run
	var calls []corpus.Call
	for i, dir := range fs.Args() {
		r, c, err := readCorpus(dir)
		if err != nil {
			return err
		}
		if fs.NArg() > 1 {
			analyze.Qualify(fmt.Sprintf("%d-%s", i+1, filepath.Base(filepath.Clean(dir))), r, c)
		}
		runs, calls = append(runs, r...), append(calls, c...)
	}
	rep := analyze.Analyze(runs, calls, analyze.Options{Top: *top, MinRuns: *minRuns, ByCorpus: *byCorpus && fs.NArg() > 1})
	switch *format {
	case "json":
		b, err := rep.JSON()
		if err != nil {
			return err
		}
		fmt.Println(string(b))
	case "md":
		fmt.Print(rep.Markdown())
	default:
		return fmt.Errorf("--format %q: want md or json", *format)
	}
	return nil
}

func readCorpus(dir string) ([]corpus.Run, []corpus.Call, error) {
	rf, err := os.Open(filepath.Join(dir, corpus.RunsFile)) // #nosec G304 -- the operator's corpus dir
	if err != nil {
		return nil, nil, err
	}
	defer rf.Close()
	runs, err := corpus.ReadRuns(rf)
	if err != nil {
		return nil, nil, fmt.Errorf("%s: %w", rf.Name(), err)
	}
	cf, err := os.Open(filepath.Join(dir, corpus.CallsFile)) // #nosec G304 -- the operator's corpus dir
	if err != nil {
		return nil, nil, err
	}
	defer cf.Close()
	calls, err := corpus.ReadCalls(cf)
	if err != nil {
		return nil, nil, fmt.Errorf("%s: %w", cf.Name(), err)
	}
	return runs, calls, nil
}
