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

package analyze

import (
	"sort"
	"strings"
)

// span is where a window occurs: program, function, statements [lo,hi).
type span struct{ prog, fn, lo, hi int }

type windowAgg struct {
	key     string
	size    int
	runs    map[string]bool
	spans   []span
	example string
}

// windows finds runs of consecutive top-level statements that recur,
// canonicalized (local names renamed, literals blanked), in at least
// MinRuns runs. Overlapping candidates are resolved greedily: the
// highest-scoring window (statements × runs) wins, and a candidate whose
// occurrences mostly overlap already-chosen windows is dropped, so one
// block isn't reported again as its sub-blocks or as itself plus a
// neighbouring statement. A variant written elsewhere (other error
// wrapping, say) doesn't overlap and is kept.
func windows(progs []program, opts Options) []Repeat {
	by := map[string]*windowAgg{}
	for pi, p := range progs {
		for fi, fb := range p.f.funcs {
			n := len(fb.stmts)
			for size := opts.MinWindow; size <= opts.MaxWindow && size <= n; size++ {
				for lo := 0; lo+size <= n; lo++ {
					addWindow(by, p.run, fb.stmts[lo:lo+size], span{pi, fi, lo, lo + size})
				}
			}
		}
	}
	var cands []*windowAgg
	for _, w := range by {
		if len(w.runs) >= opts.MinRuns {
			cands = append(cands, w)
		}
	}
	sort.Slice(cands, func(i, j int) bool {
		si, sj := cands[i].size*len(cands[i].runs), cands[j].size*len(cands[j].runs)
		if si != sj {
			return si > sj
		}
		return cands[i].key < cands[j].key
	})
	covered := map[[2]int][]span{} // (prog, fn) -> chosen spans
	var out []Repeat
	for _, w := range cands {
		if len(out) >= opts.Top {
			break
		}
		inside := 0
		for _, s := range w.spans {
			if overlaps(covered[[2]int{s.prog, s.fn}], s) {
				inside++
			}
		}
		if inside*5 >= len(w.spans)*4 { // 80% overlap what's reported
			continue
		}
		for _, s := range w.spans {
			k := [2]int{s.prog, s.fn}
			covered[k] = append(covered[k], s)
		}
		out = append(out, Repeat{Statements: w.size, Runs: len(w.runs), Programs: programsIn(w.spans), Example: w.example})
	}
	return out
}

func addWindow(by map[string]*windowAgg, run string, stmts []stmt, sp span) {
	toks := make([][]string, len(stmts))
	for i, s := range stmts {
		toks[i] = s.toks
	}
	key := canon(toks)
	w := by[key]
	if w == nil {
		srcs := make([]string, len(stmts))
		for i, s := range stmts {
			srcs[i] = s.src
		}
		w = &windowAgg{key: key, size: len(stmts), runs: map[string]bool{}, example: strings.Join(srcs, "\n")}
		by[key] = w
	}
	w.runs[run] = true
	w.spans = append(w.spans, sp)
}

func overlaps(chosen []span, s span) bool {
	for _, c := range chosen {
		if c.lo < s.hi && s.lo < c.hi {
			return true
		}
	}
	return false
}

func programsIn(spans []span) int {
	seen := map[int]bool{}
	for _, s := range spans {
		seen[s.prog] = true
	}
	return len(seen)
}

// helpers finds function declarations other than run and main whose
// canonical bodies recur in at least MinRuns runs. helperNames counts
// names alone, which catches the same helper written differently.
func helpers(progs []program, opts Options) []Repeat {
	type agg struct {
		names    map[string]bool
		runs     map[string]bool
		programs map[int]bool
		size     int
		example  string
	}
	by := map[string]*agg{}
	for pi, p := range progs {
		for _, fb := range p.f.funcs {
			if fb.name == "run" || fb.name == "main" {
				continue
			}
			a := by[fb.canon]
			if a == nil {
				a = &agg{names: map[string]bool{}, runs: map[string]bool{}, programs: map[int]bool{}, size: len(fb.stmts), example: fb.src}
				by[fb.canon] = a
			}
			a.names[fb.name] = true
			a.runs[p.run] = true
			a.programs[pi] = true
		}
	}
	var out []Repeat
	for _, a := range by {
		if len(a.runs) < opts.MinRuns {
			continue
		}
		names := make([]string, 0, len(a.names))
		for n := range a.names {
			names = append(names, n)
		}
		sort.Strings(names)
		out = append(out, Repeat{Name: strings.Join(names, ", "), Statements: a.size, Runs: len(a.runs), Programs: len(a.programs), Example: a.example})
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Runs != out[j].Runs {
			return out[i].Runs > out[j].Runs
		}
		if out[i].Name != out[j].Name {
			return out[i].Name < out[j].Name
		}
		if out[i].Statements != out[j].Statements {
			return out[i].Statements > out[j].Statements
		}
		return out[i].Example < out[j].Example
	})
	return head(out, opts.Top)
}

func helperNames(progs []program, top int) []Count {
	sets := make([]set, 0, len(progs))
	for _, p := range progs {
		var names []string
		for _, fb := range p.f.funcs {
			if fb.name != "run" && fb.name != "main" {
				names = append(names, fb.name)
			}
		}
		sets = append(sets, set{run: p.run, keys: names})
	}
	return topCounts(sets, top, nil)
}
