package engine

import (
	"time"

	"github.com/concourse/concourse/atc/builds"
	"github.com/concourse/concourse/atc/exec"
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

// SetEarlierPodsAsk overrides how long a build that ends for a reason of its
// own keeps asking about its pods when the question fails, and how often,
// and returns a func that restores them.
func SetEarlierPodsAsk(retry, bound time.Duration) func() {
	previousRetry, previousBound := earlierPodsAskRetry, earlierPodsAskFor
	earlierPodsAskRetry, earlierPodsAskFor = retry, bound
	return func() { earlierPodsAskRetry, earlierPodsAskFor = previousRetry, previousBound }
}

// SetStoppedChildWait overrides how long a build waits, before it finishes,
// for the child runs its steps asked to stop, and how often it looks, and
// returns a func that restores them.
func SetStoppedChildWait(poll, bound time.Duration) func() {
	previousPoll, previousBound := stoppedChildPoll, stoppedChildWait
	stoppedChildPoll, stoppedChildWait = poll, bound
	return func() { stoppedChildPoll, stoppedChildWait = previousPoll, previousBound }
}

// SetLostRunNoteRetry overrides how often a failed write of a build's lost
// run word is made again, and returns a func that restores it.
func SetLostRunNoteRetry(d time.Duration) func() {
	previous := lostRunNoteRetry
	lostRunNoteRetry = d
	return func() { lostRunNoteRetry = previous }
}

// SetChildRuns gives a build made by NewBuild what an Engine gives its
// builds to read their recorded child runs through (Engine.WithChildRuns).
func SetChildRuns(build builds.Runnable, children exec.BuildChildRuns) {
	build.(*engineBuild).childRuns = children
}
