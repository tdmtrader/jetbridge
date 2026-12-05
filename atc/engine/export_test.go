package engine

import "time"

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
