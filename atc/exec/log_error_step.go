package exec

import (
	"context"
	"errors"

	"code.cloudfoundry.org/lager/v3"
	"code.cloudfoundry.org/lager/v3/lagerctx"
	"github.com/concourse/concourse/atc/runtime"
)

const AbortedLogMessage = "interrupted"
const TimeoutLogMessage = "timeout exceeded"

type LogErrorStep struct {
	Step

	delegateFactory BuildStepDelegateFactory
}

func LogError(step Step, delegateFactory BuildStepDelegateFactory) Step {
	return LogErrorStep{
		Step: step,

		delegateFactory: delegateFactory,
	}
}

func (step LogErrorStep) Run(ctx context.Context, state RunState) (bool, error) {
	logger := lagerctx.FromContext(ctx)

	runOk, runErr := step.Step.Run(ctx, state)
	if runErr == nil {
		return runOk, nil
	}

	var message string
	// The step's own context decides: a deadline its error carries may be
	// some budget underneath it, which is not the step timing out.
	switch {
	case errors.Is(runErr, context.Canceled) || errors.Is(ctx.Err(), context.Canceled):
		message = AbortedLogMessage
	case isStepTimeout(runErr) || stepTimedOut(ctx):
		message = TimeoutLogMessage
	default:
		message = runErr.Error()
	}

	logger.Info("errored", lager.Data{"error": runErr.Error()})

	delegate := step.delegateFactory.BuildStepDelegate(state)

	// A step whose pod was lost with its node says so in the interruption's
	// own words, without what the layers in between wrapped around it, and
	// its error event records what was lost. An abort or a timeout that came
	// with it is reported as itself, above.
	var interruption runtime.InterruptionError
	if message != AbortedLogMessage && message != TimeoutLogMessage && errors.As(runErr, &interruption) {
		delegate.Interrupted(logger, interruption.Interruption(), interruption.Error())
		return runOk, runErr
	}

	delegate.Errored(logger, message)

	return runOk, runErr
}
