package exec

import (
	"context"
)

// RetryStep is a step that will run the steps in order until one of them
// succeeds.
type RetryStep struct {
	Attempts    []Step
	LastAttempt Step
}

func Retry(attempts ...Step) Step {
	return &RetryStep{
		Attempts: attempts,
	}
}

// Run iterates through each step, stopping once a step succeeds. If all steps
// fail, the RetryStep will fail.
func (step *RetryStep) Run(ctx context.Context, state RunState) (bool, error) {
	var attemptOk bool
	var attemptErr error

	for _, attempt := range step.Attempts {
		step.LastAttempt = attempt

		attemptCtx, lostRuns := lostRunsOfAttempt(ctx)
		attemptOk, attemptErr = attempt.Run(attemptCtx, state)
		if ctx.Err() != nil {
			return false, ctx.Err()
		}

		// An attempt that ended beside a lost run that may still be running
		// its command is the last: the next attempt would run the command
		// beside it.
		// The attempt's error says so, or its record does: a step past its
		// timeout ends with no error at all.
		if InterruptedRunMayBeAlive(attemptErr) || lostRuns.MayBeAlive() {
			break
		}
		// So is an attempt one of whose steps ended before the pod a web
		// before this one made for it was looked for: the next attempt has a
		// container of its own, and would run the command beside that pod.
		if lostRuns.EarlierRunNotAsked() {
			break
		}

		if attemptErr != nil {
			continue
		}

		if attemptOk {
			break
		}
	}

	return attemptOk, attemptErr
}
