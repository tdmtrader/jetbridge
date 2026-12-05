package exec

import (
	"context"
	"time"
)

// TimeoutStep applies a fixed timeout to a step's Run.
type TimeoutStep struct {
	step     Step
	duration string
	timedOut bool
}

// Timeout constructs a TimeoutStep factory.
func Timeout(step Step, duration string) *TimeoutStep {
	return &TimeoutStep{
		step:     step,
		duration: duration,
		timedOut: false,
	}
}

// Run parses the timeout duration and invokes the nested step.
//
// If the nested step takes longer than the duration, it is sent the Interrupt
// signal, and the TimeoutStep returns nil once the nested step exits (ignoring
// the nested step's error).
//
// The result of the nested step's Run is returned.
func (ts *TimeoutStep) Run(ctx context.Context, state RunState) (bool, error) {
	parsedDuration, err := time.ParseDuration(ts.duration)
	if err != nil {
		return false, err
	}

	timeoutCtx, cancel := context.WithTimeout(ctx, parsedDuration)
	defer cancel()

	ok, err := ts.step.Run(timeoutCtx, state)
	// Only this step's own deadline is a timeout; a deadline some budget
	// underneath raised is the nested step's error like any other.
	if err != nil && stepTimedOut(timeoutCtx) {
		// The error is dropped here. A run lost as the timeout expired was
		// not shown dead, and the build is told before the word goes.
		noteLostRunNotShownDead(ctx, err)
		return false, nil
	}

	return ok, err
}
