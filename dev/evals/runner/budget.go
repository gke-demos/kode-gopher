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
	"sync"
)

// Budget caps a whole eval's spend. A run starts only once its worst
// case (its own cap plus the judge's reserve) fits beside what is
// already spent and what in-flight runs have reserved, so the total
// stays under the limit as long as each run stays under its cap. A run
// that doesn't fit only because of in-flight reservations waits for
// them to settle; one that couldn't fit even with nothing in flight is
// refused. Claude Code checks --max-budget-usd between turns, so one run
// can overshoot its cap by a turn; the README says so.
type Budget struct {
	mu       sync.Mutex
	limit    float64
	spent    float64
	reserved float64
	inflight int           // outstanding reservations
	changed  chan struct{} // closed and replaced on every Settle
}

// NewBudget returns a budget of limit dollars; 0 means unlimited.
func NewBudget(limit float64) *Budget {
	return &Budget{limit: limit, changed: make(chan struct{})}
}

// Reserve claims amount for a run about to start, waiting while
// in-flight reservations are what keeps it from fitting. It returns
// false when the run can never fit, or when ctx ends first.
func (b *Budget) Reserve(ctx context.Context, amount float64) bool {
	for {
		b.mu.Lock()
		if b.limit <= 0 || b.spent+b.reserved+amount <= b.limit {
			b.reserved += amount
			b.inflight++
			b.mu.Unlock()
			return true
		}
		// With nothing in flight there is nothing to wait for.
		if b.inflight == 0 || b.spent+amount > b.limit {
			b.mu.Unlock()
			return false
		}
		wait := b.changed
		b.mu.Unlock()
		select {
		case <-wait:
		case <-ctx.Done():
			return false
		}
	}
}

// Settle releases a reservation and records what the run really cost.
func (b *Budget) Settle(reserved, actual float64) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.reserved -= reserved
	b.inflight--
	// Float subtraction can leave residue (e.g. 5.6e-17) that would
	// otherwise block a run that fits, with nothing left to settle.
	if b.inflight <= 0 || b.reserved < 0 {
		b.inflight, b.reserved = max(b.inflight, 0), max(b.reserved, 0)
		if b.inflight == 0 {
			b.reserved = 0
		}
	}
	b.spent += actual
	close(b.changed)
	b.changed = make(chan struct{})
}

// Spent is the recorded spend so far.
func (b *Budget) Spent() float64 {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.spent
}
