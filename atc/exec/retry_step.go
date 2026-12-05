package exec

import (
	"context"

	"code.cloudfoundry.org/lager/v3"
	"code.cloudfoundry.org/lager/v3/lagerctx"
	"github.com/concourse/concourse/atc"
)

// RetryStep is a step that will run the steps in order until one of them
// succeeds.
type RetryStep struct {
	Attempts    []Step
	LastAttempt Step

	// plans is, for each attempt, the plans its steps are of.
	plans [][]atc.PlanID
}

// RetryUnder is Retry, told the plans each attempt's steps are of: what the
// pods of one attempt are told from the rest of the build's by.
func RetryUnder(plans [][]atc.PlanID, attempts ...Step) Step {
	return &RetryStep{Attempts: attempts, plans: plans}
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

	counts := countsOfAttempts(ctx)

	for i, attempt := range step.Attempts {
		step.LastAttempt = attempt

		// The Runs a waited run_pipeline step admits in place of interrupted
		// ones are counted across the attempts, for each such step of the
		// attempt on its own.
		attemptCtx, lostRuns := lostRunsOfAttempt(withChildReadmissions(ctx, counts, step.plans, i))
		attemptOk, attemptErr = attempt.Run(attemptCtx, state)
		if ctx.Err() != nil {
			return false, ctx.Err()
		}

		// An attempt that ended beside a lost run that may still be running
		// its command is the last: the next attempt would run the command
		// beside it.
		// The attempt's error says so, or its record does: a step past its
		// timeout ends with no error at all.
		//
		// So does a run of the build before this one, on the build's row:
		// what this run of the plan keeps in memory began with this web, and
		// the row does not say which step left the run.
		if InterruptedRunMayBeAlive(attemptErr) || lostRuns.MayBeAlive() || lostRuns.saidBeforeThisRun() {
			break
		}

		if (attemptErr == nil && attemptOk) || i == len(step.Attempts)-1 {
			break
		}

		// The next attempt has containers of its own. In a build that was
		// run before, a step of the attempt that just ended may have a pod
		// that this run of the attempt never came to: the attempt was
		// replayed and ended before it reached the step. The attempt's pods
		// are asked about, and nothing is run beside one that is not known
		// dead.
		var plans []atc.PlanID
		if i < len(step.plans) {
			plans = step.plans[i]
		}
		why, alive := lostRuns.EarlierPodMayBeAliveBeforeAttempt(ctx, plans)
		if ctx.Err() != nil {
			return false, ctx.Err()
		}
		if alive {
			lagerctx.FromContext(ctx).Info("no-further-attempt-beside-an-earlier-pod", lager.Data{"attempt": i + 1, "reason": why})
			break
		}
	}

	return attemptOk, attemptErr
}
