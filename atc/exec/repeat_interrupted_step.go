package exec

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"code.cloudfoundry.org/lager/v3"
	"code.cloudfoundry.org/lager/v3/lagerctx"
	"github.com/concourse/concourse/atc/metric"
	"github.com/concourse/concourse/atc/runtime"
)

// InterruptionRepeats is how many times a step whose pod was lost is run
// again in place: three runs in all.
const InterruptionRepeats = 2

// RepeatInterruptedStep runs a step again, in place, when an interruption
// took its pod: the loss of the pod or of its node, independent of the
// command (runtime.InterruptionError). The build stays started and goes on
// with the result of the run that was not interrupted.
//
// It wraps a task, a get, a put or a check. Those are run again even when
// their command had started: the loss of the pod is the proof the first
// command is dead, and the job is taken to stand a step running twice unless
// it says `repeat_on_node_loss: false` (WithoutInterruptionRepeats). A step
// of a Run's build is never wrapped: its lost exact execution stays
// unresolved (ADR-0015).
//
// Only an interruption is repeated. A failure, any other error, a build that
// is being aborted and a step past its timeout are returned as they are. The
// repeats are a budget of their own: this step sits inside one attempt of
// `attempts:`, so an interrupted run is neither an attempt spent nor a failed
// one, and only its final result reaches the attempt.
type RepeatInterruptedStep struct {
	Step

	kind            string
	delegateFactory BuildStepDelegateFactory
}

// RepeatInterrupted wraps step, of the given kind (task, get, put or check).
func RepeatInterrupted(step Step, kind string, delegateFactory BuildStepDelegateFactory) Step {
	return RepeatInterruptedStep{Step: step, kind: kind, delegateFactory: delegateFactory}
}

func (step RepeatInterruptedStep) Run(ctx context.Context, state RunState) (bool, error) {
	if interruptionRepeatsOff(ctx) {
		return step.Step.Run(ctx, state)
	}
	logger := lagerctx.FromContext(ctx)

	// lost is the node of each interrupted run, "" where it was never learned.
	var lost []string
	var last runtime.InterruptionError
	for repeat := 0; ; repeat++ {
		runCtx := ctx
		if repeat > 0 {
			runCtx = runtime.WithRepeat(ctx, runtime.Repeat{Number: repeat, LostNodes: knownNodes(lost)})
		}
		ok, err := step.Step.Run(runCtx, state)
		if err == nil {
			return ok, nil
		}
		// An abort or a timeout that came with the loss is reported as
		// itself, and nothing is run for a build that is going away.
		if ctx.Err() != nil || isStepTimeout(err) {
			return ok, err
		}
		// A step this one ran inside itself already spent its repeats.
		var ended *InterruptedStepError
		if errors.As(err, &ended) {
			return ok, err
		}
		if repeat > 0 && errors.Is(err, runtime.ErrInputLost) {
			return ok, &InterruptedStepError{
				interruption: last,
				outcome: "the step could not be run again because an input it reads was lost with " +
					nodeList(lost[len(lost)-1:]),
				cause: err,
			}
		}
		if repeat > 0 && errors.Is(err, runtime.ErrNeverRepeated) {
			return ok, &InterruptedStepError{interruption: last, outcome: "the step is not run again", cause: err}
		}
		var interruption runtime.InterruptionError
		if !errors.As(err, &interruption) {
			return ok, err
		}
		last = interruption
		lost = append(lost, interruption.Interruption().Node)
		if repeat == InterruptionRepeats {
			return ok, &InterruptedStepError{
				interruption: last,
				outcome: fmt.Sprintf("the step was run %d times and lost its pod each time (%s); it is not run again",
					len(lost), nodeList(lost)),
			}
		}

		logger.Info("repeating-interrupted-step", lager.Data{
			"kind": step.kind, "repeat": repeat + 1, "interruption": interruption.Interruption(),
		})
		metric.RecordStepInterruptionRepeat(ctx, string(interruption.InterruptionReason()), step.kind)
		step.delegateFactory.BuildStepDelegate(state).RepeatingInterrupted(
			logger, interruption.Interruption(), repeat+1, InterruptionRepeats)
	}
}

// WithoutInterruptionRepeatsStep runs a step so that an interruption ends it:
// neither the step nor any step it runs inside itself (a task fetching its
// image, a get checking its resource type) is run again in place. The
// interruption is returned as it is, the step's typed cause.
type WithoutInterruptionRepeatsStep struct {
	Step
}

// WithoutInterruptionRepeats wraps a step of a job that says
// `repeat_on_node_loss: false`.
func WithoutInterruptionRepeats(step Step) Step {
	return WithoutInterruptionRepeatsStep{Step: step}
}

func (step WithoutInterruptionRepeatsStep) Run(ctx context.Context, state RunState) (bool, error) {
	return step.Step.Run(context.WithValue(ctx, interruptionRepeatsOffKey{}, true), state)
}

type interruptionRepeatsOffKey struct{}

func interruptionRepeatsOff(ctx context.Context) bool {
	off, _ := ctx.Value(interruptionRepeatsOffKey{}).(bool)
	return off
}

// knownNodes is each named node once, in order.
func knownNodes(lost []string) []string {
	var nodes []string
	seen := map[string]bool{}
	for _, node := range lost {
		if node == "" || seen[node] {
			continue
		}
		seen[node] = true
		nodes = append(nodes, node)
	}
	return nodes
}

// nodeList names the node of each run, in order.
func nodeList(lost []string) string {
	names := make([]string, len(lost))
	for i, node := range lost {
		names[i] = node
		if node == "" {
			names[i] = "an unknown node"
		}
	}
	if len(names) == 1 {
		if lost[0] == "" {
			return names[0]
		}
		return "node " + names[0]
	}
	return "nodes " + strings.Join(names, ", ")
}

// InterruptedStepError is the error of a step that an interruption ended and
// that is not run again in place: its repeats are spent, or a repeat could
// not be set up. The interruption is still its typed cause
// (runtime.InterruptionOf), so whatever reruns the build can tell.
type InterruptedStepError struct {
	interruption runtime.InterruptionError
	outcome      string
	cause        error
}

func (e *InterruptedStepError) Error() string {
	message := e.interruption.Interruption().String() + "; " + e.outcome
	if e.cause != nil {
		message += " (" + e.cause.Error() + ")"
	}
	return message
}

func (e *InterruptedStepError) Unwrap() []error {
	if e.cause == nil {
		return []error{e.interruption}
	}
	return []error{e.interruption, e.cause}
}

// InterruptionMessage is the interruption in err's chain and the sentence the
// build shows for it: the interruption's own words, without what the layers
// in between wrapped around it, or the account of a step that was not run
// again.
func InterruptionMessage(err error) (runtime.Interruption, string, bool) {
	var ended *InterruptedStepError
	if errors.As(err, &ended) {
		return ended.interruption.Interruption(), ended.Error(), true
	}
	var interruption runtime.InterruptionError
	if errors.As(err, &interruption) {
		return interruption.Interruption(), interruption.Error(), true
	}
	return runtime.Interruption{}, "", false
}
