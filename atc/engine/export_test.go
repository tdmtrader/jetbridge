package engine

import (
	"time"

	"github.com/concourse/concourse/atc/builds"
)

// SetRunOutputPendingInterval shortens the wait between finishes of a Run
// build whose output is still settling, and returns the restore.
func SetRunOutputPendingInterval(d time.Duration) func() {
	previous := runOutputPendingInterval
	runOutputPendingInterval = d
	return func() { runOutputPendingInterval = previous }
}

// PlansUnder is the ids an attempt's pods are told from the rest of the
// build's by.
var PlansUnder = plansUnder

// SetLostExecutions gives a build made by NewBuild the closer an Engine gives
// its builds (Engine.WithLostExecutions).
func SetLostExecutions(build builds.Runnable, closer LostExecutionCloser) {
	build.(*engineBuild).lostExecutions = closer
}

// SetLostExecutionsAbortInterval overrides how often a build that is asking
// about its executions looks for an abort, and returns a func that restores
// it.
func SetLostExecutionsAbortInterval(d time.Duration) func() {
	previous := lostExecutionsAbortInterval
	lostExecutionsAbortInterval = d
	return func() { lostExecutionsAbortInterval = previous }
}
