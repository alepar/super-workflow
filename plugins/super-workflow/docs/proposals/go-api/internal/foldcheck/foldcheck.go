// Package foldcheck switches on, for tests, a check that each run state the
// engine builds by folding only a journal's new records onto a fold made
// before the lock equals the fold of the whole journal.
package foldcheck

import "sync/atomic"

var on atomic.Bool

// Enable turns the check on for the rest of the process.
func Enable() { on.Store(true) }

// On reports whether the check is on.
func On() bool { return on.Load() }

// Pause turns the check off until the returned restore runs, for tests that
// measure production preFold work without the synthetic prefix truncation.
func Pause() (restore func()) {
	prev := on.Swap(false)
	return func() { on.Store(prev) }
}
