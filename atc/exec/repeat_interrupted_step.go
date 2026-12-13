package exec

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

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
	return repeatInterruptedRuns(ctx, step.kind,
		func() repeatAnnouncer { return step.delegateFactory.BuildStepDelegate(state) },
		func(ctx context.Context) (bool, error) { return step.Step.Run(ctx, state) },
	)
}

// repeatAnnouncer is where a step that lost its pod says so: the step's log
// (BuildStepDelegate).
type repeatAnnouncer interface {
	PreparingRepeat(logger lager.Logger, interruption runtime.Interruption, repeat, budget int)
	RepeatingInterrupted(logger lager.Logger, repeat, budget int)
}

// repeatInterruptedRuns calls run, and calls it again each time it ends with
// an interruption, up to InterruptionRepeats times. The announcer is told of
// each loss as a repeat is asked for, and of each repeat once the runtime has
// set it up (runtime.RepeatStarted): a repeat is counted then, and not when
// it is asked for. One the runtime refuses, or that ends before it reaches
// the runtime, is neither announced as running nor counted. It is the whole
// of RepeatInterruptedStep, and what a check step uses around its own command
// (CheckStep.run).
//
// The count starts at the run the runtime says was lost
// (runtime.LostRunRepeat), which after a web restart is not 0.
//
// The repeat a run is given (runtime.RepeatFrom) is this step's own. One that
// ctx already carries belongs to a step this one runs inside, and is dropped:
// a task's repeat is not its image check's. Each repeat has an ID of its own,
// by which the runtime knows what that run made.
func repeatInterruptedRuns(
	ctx context.Context,
	kind string,
	announcer func() repeatAnnouncer,
	run func(context.Context) (bool, error),
) (ok bool, err error) {
	// unsettled is the error of each interrupted run that nothing here has
	// shown dead. The runtime shows an earlier run dead when it sets a
	// repeat up, but this step cannot see that it did: a repeat can end, or
	// succeed, without reaching the runtime -- a config file that cannot be
	// read, a get answered from a cache, a step it runs inside itself.
	var unsettled []error
	// Whatever way the step ends -- an ordinary error, a failure, success --
	// every run it lost is asked about, and one left possibly alive is the
	// build's to know (LostRuns), so that nothing reruns the build beside
	// it. A run the runtime disposed of in setting a repeat up is not asked
	// about again (runtime.LostRunsDisposal).
	defer func() {
		noteUnsettledLostRuns(ctx, unsettled, err)
		err = noteLostRun(ctx, err)
	}()
	// A step that lost a run of its own is counted once, by how it ended.
	// spent is whether it ended with its repeats spent.
	var interrupted, spent bool
	defer func() {
		if interrupted {
			metric.StepInterruptionOutcome(interruptionOutcome(ctx, spent, err))
		}
	}()
	ctx = runtime.WithoutRepeat(ctx)
	if interruptionRepeatsOff(ctx) {
		return run(ctx)
	}
	logger := lagerctx.FromContext(ctx)

	// lost is the node of each interrupted run, "" where it was never learned.
	var lost []string
	var last runtime.InterruptionError
	// lastErr is the error last came in, which knows how to show the run it
	// took dead (runtime.ConfirmLostRunDead).
	var lastErr error
	// besideLost is cause, the reason a repeat ended before it ran, once the
	// run before it is known dead. The runtime shows that when it sets the
	// repeat up; a repeat that ended earlier -- on a config file or an image
	// lost with the node -- never got there, and its build would be rerun
	// beside a pod nobody asked about.
	besideLost := func(cause error) error {
		// A cause that already says the run may be alive has asked, and
		// waited its time.
		if lastErr == nil || errors.Is(cause, runtime.ErrEarlierRunMayBeAlive) {
			return cause
		}
		if alive := runtime.ConfirmLostRunDead(ctx, lastErr); alive != nil {
			return fmt.Errorf("%w; %w", cause, alive)
		}
		if len(unsettled) > 0 {
			unsettled = unsettled[:len(unsettled)-1]
		}
		return cause
	}
	for repeat := 0; ; repeat++ {
		runCtx := ctx
		// started is whether the runtime set this repeat up. Until it does
		// the step has only asked: the log says no more than that a repeat
		// is being prepared, and no repeat is counted.
		var started atomic.Bool
		if repeat > 0 {
			runCtx = runtime.WithRepeat(ctx, runtime.Repeat{Number: repeat, ID: newRepeatID(), LostNodes: knownNodes(lost)})
			number, reason := repeat, string(last.InterruptionReason())
			runCtx = runtime.WithRepeatStarted(runCtx, func() {
				if started.Swap(true) {
					return
				}
				metric.StepInterruptionRepeated(reason, kind)
				announcer().RepeatingInterrupted(logger, number, InterruptionRepeats)
			})
		}
		// A repeat that reached the runtime had every earlier run disposed
		// of there. None of them is asked about again: the repeat's pod now
		// stands under the step's name.
		runCtx, disposal := runtime.WithLostRunsDisposal(runCtx)
		ok, err := run(runCtx)
		if disposal.Disposed() {
			unsettled, lastErr = nil, nil
		}
		if err == nil {
			return ok, nil
		}
		if countInterruptedRun(err) {
			interrupted = true
		}
		// An abort or a timeout that came with the loss is reported as
		// itself, and nothing is run for a build that is going away.
		if ctx.Err() != nil {
			// The run before this one was lost too, and a repeat cancelled
			// on its way to the runtime -- fetching its config, its image --
			// never had that run shown dead. Its error says nothing of an
			// interruption, so the earlier one is what is marked.
			if _, lostNow := runtime.InterruptionOf(err); !lostNow && lastErr != nil {
				return ok, lostRunNotAskedAbout(lastErr)
			}
			return ok, lostRunNotAskedAbout(err)
		}
		if isStepTimeout(err) {
			// It ends as a timeout and waits on no pod: a run lost as the
			// timeout expired was not shown dead.
			noteLostRunNotShownDead(ctx, err)
			return ok, err
		}
		// A step this one ran inside itself already spent its repeats.
		var ended *InterruptedStepError
		if errors.As(err, &ended) {
			if checked := besideLost(err); checked != err {
				return ok, &InterruptedStepError{interruption: last, outcome: "the step was not run again", cause: checked}
			}
			return ok, err
		}
		if repeat > 0 && errors.Is(err, runtime.ErrInputLost) {
			// Once the log says the step is running again, what could not
			// run is that repeat.
			subject := "the step could not be run again"
			if started.Load() {
				subject = "the repeat could not run"
			}
			return ok, &InterruptedStepError{
				interruption: last,
				outcome:      subject + " because an input it reads was lost with " + nodeList(lost[len(lost)-1:]),
				cause:        besideLost(err),
			}
		}
		if repeat > 0 && errors.Is(err, runtime.ErrNeverRepeated) {
			return ok, &InterruptedStepError{interruption: last, outcome: "the step is not run again", cause: besideLost(err)}
		}
		// The repeat was not started: the earlier run could not be shown to
		// be dead, or no node can take the repeat. The cause says which.
		if repeat > 0 && errors.Is(err, runtime.ErrRepeatNotStarted) {
			outcome := "the step was not run again"
			if started.Load() {
				// The log already says the step is running again. Its pod
				// was made and never ran: no node took it.
				outcome = "the repeat was set up and did not run"
			}
			return ok, &InterruptedStepError{interruption: last, outcome: outcome, cause: besideLost(err)}
		}
		var interruption runtime.InterruptionError
		if !errors.As(err, &interruption) {
			return ok, err
		}
		last = interruption
		lastErr = err
		lost = append(lost, interruption.Interruption().Node)
		// The count is held here, in memory. A web that restarted starts at
		// 0 again, and the runtime says which run the lost one was, from the
		// Job or pod that run left (runtime.LostRunRepeat): the step counts
		// on from it, so a restart gives no new budget while that Job or pod
		// is there to read.
		if spent := runtime.LostRunRepeat(err); spent > repeat {
			repeat = spent
		}
		if repeat >= InterruptionRepeats {
			// The step says what this run of it saw. Every loss counted here
			// is one it saw when it ran the step each time itself; when the
			// count came from a pod (a web before this one made the earlier
			// runs), it says that, and claims no run it did not see.
			outcome := fmt.Sprintf("the step was run %d times and lost its pod each time (%s); it is not run again",
				repeat+1, nodeList(lost))
			if len(lost) <= repeat {
				seen := "once"
				if len(lost) > 1 {
					seen = fmt.Sprintf("%d times", len(lost))
				}
				outcome = fmt.Sprintf("the pod lost was that of the step's repeat %d of %d, counted on from the repeat the pod of an earlier run carries; "+
					"this web saw the step's pod lost %s (%s); it is not run again",
					repeat, InterruptionRepeats, seen, nodeList(lost))
			}
			spent = true
			// No repeat follows to show this last run dead.
			alive := runtime.ConfirmLostRunDead(ctx, err)
			if alive != nil {
				unsettled = append(unsettled, err)
			}
			return ok, &InterruptedStepError{
				interruption: last,
				outcome:      outcome,
				cause:        alive,
			}
		}
		unsettled = append(unsettled, err)

		logger.Info("repeating-interrupted-step", lager.Data{
			"kind": kind, "repeat": repeat + 1, "interruption": interruption.Interruption(),
		})
		announcer().PreparingRepeat(logger, interruption.Interruption(), repeat+1, InterruptionRepeats)
	}
}

// countInterruptedRun counts err, the error a run of a step ended with, when
// it is an interruption that took that run, and reports whether it is one.
// The error of a step that an interruption already ended
// (InterruptedStepError) is that of a step this one ran inside itself, which
// counted its own lost runs.
func countInterruptedRun(err error) bool {
	var ended *InterruptedStepError
	var interruption runtime.InterruptionError
	if err == nil || errors.As(err, &ended) || !errors.As(err, &interruption) {
		return false
	}
	lost := interruption.Interruption()
	metric.StepInterrupted(string(lost.Reason), lost.CommandStarted)
	return true
}

// interruptionOutcome is how a step that lost a run of its own ended with
// err, as it is counted (metric.StepInterruptionOutcome): by a repeat that
// ran to its end, or by what stopped the step being run again.
func interruptionOutcome(ctx context.Context, spent bool, err error) string {
	switch {
	case err == nil:
		return metric.StepInterruptionRecovered
	case errors.Is(ctx.Err(), context.DeadlineExceeded), isStepTimeout(err):
		return metric.StepInterruptionTimedOut
	case ctx.Err() != nil:
		return metric.StepInterruptionCancelled
	case spent:
		return metric.StepInterruptionBudgetSpent
	case errors.Is(err, runtime.ErrNeverRepeated):
		return metric.StepInterruptionNeverRepeated
	case errors.Is(err, runtime.ErrInputLost):
		return metric.StepInterruptionInputLost
	case errors.Is(err, runtime.ErrNoNodeForRepeat):
		return metric.StepInterruptionNoNode
	case errors.Is(err, runtime.ErrEarlierRunMayBeAlive):
		return metric.StepInterruptionEarlierRunMayBeAlive
	case errors.Is(err, runtime.ErrRepeatNotStarted):
		return metric.StepInterruptionNotStarted
	}
	return metric.StepInterruptionErrored
}

// newRepeatID is an ID no other run of any step has.
func newRepeatID() string {
	var id [8]byte
	if _, err := rand.Read(id[:]); err != nil {
		return strconv.FormatInt(time.Now().UnixNano(), 36)
	}
	return hex.EncodeToString(id[:])
}

// WithoutInterruptionRepeatsStep runs a step so that an interruption ends it:
// neither the step nor any step it runs inside itself (a task fetching its
// image, a get checking its resource type) is run again in place. The
// interruption is returned as it is, the step's typed cause, once the run it
// took is known dead (lostRunShownDead).
type WithoutInterruptionRepeatsStep struct {
	Step
}

// WithoutInterruptionRepeats wraps a step of a job that says
// `repeat_on_node_loss: false`.
func WithoutInterruptionRepeats(step Step) Step {
	return WithoutInterruptionRepeatsStep{Step: step}
}

func (step WithoutInterruptionRepeatsStep) Run(ctx context.Context, state RunState) (bool, error) {
	ok, err := step.Step.Run(ContextWithoutInterruptionRepeats(ctx), state)
	if countInterruptedRun(err) {
		metric.StepInterruptionOutcome(metric.StepInterruptionRepeatsOff)
	}
	return ok, noteLostRun(ctx, lostRunShownDead(ctx, err))
}

// lostRunShownDead is err, the error of a step that is not run again, once
// the run an interruption took from it is known dead
// (runtime.ConfirmLostRunDead). The interruption is returned as it was. One
// whose run cannot be shown dead is returned as a step that an interruption
// ended beside a run that may still be alive, so that nothing reruns the
// build beside it.
//
// Nothing is asked for a build that is being aborted or a step past its
// timeout: neither is rerun, and neither waits on a pod. A step that an
// interruption already ended (InterruptedStepError) has asked.
func lostRunShownDead(ctx context.Context, err error) error {
	if ctx.Err() != nil {
		return lostRunNotAskedAbout(err)
	}
	if isStepTimeout(err) {
		noteLostRunNotShownDead(ctx, err)
		return err
	}
	if err == nil {
		return err
	}
	var ended *InterruptedStepError
	if errors.As(err, &ended) {
		return err
	}
	var interruption runtime.InterruptionError
	if !errors.As(err, &interruption) {
		return err
	}
	if alive := runtime.ConfirmLostRunDead(ctx, err); alive != nil {
		return &InterruptedStepError{interruption: interruption, outcome: "the step is not run again", cause: alive}
	}
	return err
}

// lostRunNotAskedAbout is err, the error of a step that was cancelled, with
// the run an interruption took from it marked as one that may still be alive.
// A cancelled step waits on no pod, so nothing showed that run dead.
//
// A build that is being aborted is not rerun whatever its error says. But a
// step is also cancelled by a failed sibling of a fail-fast in_parallel, in a
// build that goes on to end by that sibling's interruption and would be
// rerun; the mark is what stops that. It carries no cancellation in its
// chain, so what drops a cancelled step's error keeps it.
func lostRunNotAskedAbout(err error) error {
	var interruption runtime.InterruptionError
	if err == nil || errors.Is(err, runtime.ErrEarlierRunMayBeAlive) || !errors.As(err, &interruption) {
		return err
	}
	return &InterruptedStepError{
		interruption: runtime.NewInterruptionError(interruption.Interruption(), nil),
		outcome:      "the step is not run again",
		cause: fmt.Errorf("%w: the step was cancelled before the run the interruption took was shown dead",
			runtime.ErrEarlierRunMayBeAlive),
	}
}

// ContextWithoutInterruptionRepeats is ctx under which no step is run again
// after an interruption.
func ContextWithoutInterruptionRepeats(ctx context.Context) context.Context {
	return context.WithValue(ctx, interruptionRepeatsOffKey{}, true)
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
// that is not run again in place: its repeats are spent, a repeat could not
// be set up, or its lost run could not be shown dead. The interruption is
// still its typed cause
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

// EndedByInterruption reports whether err, the error a build's plan ended
// with, has interruptions as its only causes, and gives the one the build's
// error says (InterruptionMessage).
// That is the build that is rerun for the interruption: nothing else went
// wrong in it that a second run would meet again.
//
// An error with several causes (steps of an in_parallel, a step and its
// ensure or on_error hook) is such an error only when every one of them is
// an interruption. One step lost with its node beside another that errored
// for a reason of its own is not: the rerun would end on that reason, and it
// is what the build's reader has to see. A step that failed is not an error
// and decides nothing here; the rerun finds its failure again and ends
// failed, which is the truer status.
func EndedByInterruption(err error) (runtime.Interruption, bool) {
	if err == nil || !onlyInterruptions(err) {
		return runtime.Interruption{}, false
	}
	interruption, _, ok := InterruptionMessage(err)
	return interruption, ok
}

// onlyInterruptions walks err's tree of causes. A step that an interruption
// ended is a leaf: what it wraps is detail of that interruption.
func onlyInterruptions(err error) bool {
	switch err.(type) {
	case *InterruptedStepError, runtime.InterruptionError:
		return true
	}

	var causes []error
	switch wrapper := err.(type) {
	// multierror.Error unwraps to a chain; its list is what it holds.
	case interface{ WrappedErrors() []error }:
		causes = wrapper.WrappedErrors()
	case interface{ Unwrap() []error }:
		causes = wrapper.Unwrap()
	case interface{ Unwrap() error }:
		if cause := wrapper.Unwrap(); cause != nil {
			causes = []error{cause}
		}
	}
	if len(causes) == 0 {
		return false
	}
	for _, cause := range causes {
		if cause == nil || !onlyInterruptions(cause) {
			return false
		}
	}
	return true
}

// InterruptedRunMayBeAlive reports whether err, the error a build's plan
// ended with, has in it a step whose lost run could not be shown to be dead
// (runtime.ErrEarlierRunMayBeAlive). The step was not run again beside it,
// and the build must not be either.
func InterruptedRunMayBeAlive(err error) bool {
	return errors.Is(err, runtime.ErrEarlierRunMayBeAlive)
}

// EndedOnLostExecutions reports whether err, the error a build's plan ended
// with, has as its only causes interruptions and exact executions whose
// outcome is unresolved (runtime.ErrExactOutcomeUnresolved). That is a build
// whose executions the web asks about when it cannot finish over one with no
// closure: if they are lost, nothing but their loss ended the build, and it
// is finished by that interruption (ADR-0017). A build that also errored for
// a reason of its own is errored like any other, whatever was lost beside it.
func EndedOnLostExecutions(err error) bool {
	return err != nil && onlyLostExecutions(err)
}

// EndedOverRecordedOutcome reports whether err, the error a build's plan
// ended with, has in it a step that was run again over an exact execution
// whose outcome its Run had already recorded, on a node that can no longer
// be asked (runtime.RecordedOutcomeError). Where that outcome was a success
// the step ended by the loss of the node, because what it left there for
// the steps after it is gone; that alone does not make the build one an
// interruption ended, and the engine asks the build's executions before it
// finishes the build by one.
func EndedOverRecordedOutcome(err error) bool {
	_, recorded := runtime.RecordedOutcomeOf(err)
	return recorded
}

func onlyLostExecutions(err error) bool {
	switch err.(type) {
	case *InterruptedStepError, runtime.InterruptionError:
		return true
	}
	if err == runtime.ErrExactOutcomeUnresolved {
		return true
	}
	all := func(causes []error) bool {
		if len(causes) == 0 {
			return false
		}
		for _, cause := range causes {
			if cause == nil || !onlyLostExecutions(cause) {
				return false
			}
		}
		return true
	}
	switch wrapper := err.(type) {
	case interface{ WrappedErrors() []error }:
		return all(wrapper.WrappedErrors())
	case interface{ Unwrap() []error }:
		if all(wrapper.Unwrap()) {
			return true
		}
		// One error built of several %w verbs is one step's error, not a
		// list of steps: an unresolved outcome with its detail beside it.
		return fmt.Sprintf("%T", err) == "*fmt.wrapErrors" && errors.Is(err, runtime.ErrExactOutcomeUnresolved)
	case interface{ Unwrap() error }:
		cause := wrapper.Unwrap()
		return cause != nil && onlyLostExecutions(cause)
	}
	return false
}
