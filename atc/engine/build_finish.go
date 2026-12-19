package engine

import (
	"context"
	"errors"
	"fmt"
	"time"

	"code.cloudfoundry.org/lager/v3"
	"github.com/concourse/concourse/atc"
	"github.com/concourse/concourse/atc/db"
	"github.com/concourse/concourse/atc/event"
	"github.com/concourse/concourse/atc/exec"
	"github.com/concourse/concourse/atc/metric"
)

// finish records the build's terminal status and, for errors, surfaces the
// reason in the build output. fromRunningStep is true when err was returned by
// a running step on the done path: on job builds that error already flowed
// through the step's LogError wrapper (emitted at the leaf origin), so
// re-emitting here would render a duplicate. Check builds are not
// LogError-wrapped, and pre-step / drain / panic errors never reach a wrapper,
// so those still emit here (review finding, 2026-07-12).
func (b *engineBuild) finish(logger lager.Logger, err error, succeeded bool, fromRunningStep bool) {
	// What a child run the build's steps asked to stop says of itself is
	// heard before anything else is decided.
	notSeen, heard := b.hearStoppedChildRuns(logger)
	if !heard {
		logger.Info("released-while-waiting-for-stopped-child-runs")
		return
	}
	b.stoppedChildNotSeen = notSeen

	if errors.Is(err, context.Canceled) {
		// An aborted build's pods are being taken down and are not asked
		// about: an aborted build makes its Run one that is not admitted
		// again. What its steps said is kept all the same.
		if !b.keepStepsWord(logger, false) {
			return
		}
		b.saveStatus(logger, atc.StatusAborted)
		logger.Info("aborted")

	} else if err != nil {
		// Surface the error in the build output. Without this, an errored
		// build (a check build especially) shows no reason in the UI — the
		// message would otherwise only exist in the web process log.
		//
		// An error whose typed cause is the loss of the step's pod with its
		// node (runtime.InterruptionError) says so in the interruption's own
		// words, and the event records what was lost.
		message := err.Error()
		var lost *event.Interruption
		if interruption, said, ok := exec.InterruptionMessage(err); ok {
			message = said
			lost = interruptionEvent(interruption)
		}
		if !fromRunningStep || b.build.Name() == db.CheckBuildName {
			b.saveErrorEvent(logger, message, lost)
		}

		// A build that nothing but an interruption ended is finished as
		// one: the build records it and, where it is a job's build that is
		// due one, its rerun is created with the status (ADR-0016). A build
		// that also errored for another reason is errored like any other.
		//
		// A step whose lost run could not be shown dead was not run again
		// beside it; the build is told so, and is not rerun beside it either.
		// The error says so, and so does the build's own record: a `try`, an
		// attempt gone past or a cancelled sibling can keep the word out of
		// the error.
		//
		// That word does not depend on what ended the build. A build that
		// errored for a reason of its own beside such a run is errored like
		// any other, and its row keeps the word (keepStepsWord) for whatever
		// would run something in its Run's place.
		mayBeAlive := exec.InterruptedRunMayBeAlive(err) || b.lostRuns.MayBeAlive() || b.lostRunNoted.Load()
		var ended *db.InterruptedBuild
		if interruption, only := exec.EndedByInterruption(err); only {
			ended = &db.InterruptedBuild{
				Interruption: atc.BuildInterruption{
					Reason:         string(interruption.Reason),
					Pod:            interruption.Pod,
					Node:           interruption.Node,
					CommandStarted: interruption.CommandStarted,
				},
				CommandMayBeAlive: mayBeAlive,
			}
		}
		if !b.keepStepsWord(logger, mayBeAlive) {
			return
		}

		// The build's pods are asked about as it is finished, once it is
		// known to end (finishOverRunOutput, askPodsAsBuildEnds).
		b.endedOnLostExecutions = exec.EndedOnLostExecutions(err)
		b.endedOverRecordedOutcome = exec.EndedOverRecordedOutcome(err)
		switch status, finished := b.saveStatusEndedBy(logger, atc.StatusErrored, ended, true); {
		case !finished:
		case status == atc.StatusAborted:
			// Aborted while it was asked about its pods, or while its
			// finish was held: an abort wins over an interruption.
			logger.Info("aborted")
		default:
			logger.Info("errored", lager.Data{"error": err.Error()})
		}

	} else {
		// A build that succeeded, or failed, past a step that left a lost
		// run that may be alive -- under a `try`, an attempt gone past, a
		// hook -- keeps that word: another job of its Run may end
		// interrupted, and the Run is not admitted again beside it.
		if !b.keepStepsWord(logger, false) {
			return
		}
		status := atc.StatusFailed
		if succeeded {
			status = atc.StatusSucceeded
		}
		// One aborted while it was asked about its pods is finished
		// aborted: its user ended it.
		if status, finished := b.saveStatusEndedBy(logger, status, nil, true); finished {
			logger.Info(string(status))
		}
	}
}

// lostExecutionsAbortInterval is how often a build that is asking whether its
// executions are lost looks for an abort.
var lostExecutionsAbortInterval = 2 * time.Second

// runOutputPendingInterval is how long a Run build's finish waits before
// asking again whether its captures have settled.
var runOutputPendingInterval = 2 * time.Second

func (b *engineBuild) saveStatus(logger lager.Logger, status atc.BuildStatus) {
	b.saveStatusEndedBy(logger, status, nil, false)
}

// errLeftStarted says the build was not finished and is left started for
// whoever runs it next: its row could not be told of a lost run, or the web
// let it go while it was asked about its pods.
var errLeftStarted = errors.New("the build is left started")

// saveStatusEndedBy finishes the build with status; ended is the
// interruption that alone ended it, nil when something else did. With
// askPods, the build is asked about the pods of its earlier runs once it is
// known to end (askPodsAsBuildEnds). It returns the status the build was to
// finished with, which is aborted for one aborted on the way, and whether it
// was finished.
func (b *engineBuild) saveStatusEndedBy(logger lager.Logger, status atc.BuildStatus, ended *db.InterruptedBuild, askPods bool) (atc.BuildStatus, bool) {
	status, err := b.finishOverRunOutput(logger, status, ended, askPods)
	if errors.Is(err, errLeftStarted) {
		logger.Info("left-started")
		return status, false
	}
	if err != nil {
		logger.Error("failed-to-finish-build", err)
		return status, false
	}

	b.reportLatestCompleted(logger, status)
	return status, true
}

func (b *engineBuild) reportLatestCompleted(logger lager.Logger, status atc.BuildStatus) {
	if b.build.JobID() == 0 {
		return
	}

	job, found, err := b.build.Job()
	if err != nil {
		logger.Error("failed-to-get-job", err)
		return
	}
	if !found {
		logger.Info("build-job-not-found")
		return
	}

	id, err := job.LatestCompletedBuildId()
	if err != nil {
		logger.Error("failed-to-get-latest-completed-build-id", err)
		return
	}
	if b.build.ID() >= id {
		metric.LatestCompletedBuildStatus(job.TeamName(), job.PipelineName(), job.Name(), status.String())
	}
}

// finishOverRunOutput finishes the build, holding it while the captures of a
// Run build settle. Left to the build tracker, a pending finish would run the
// plan again, and a producer whose capture is already publishing cannot be
// admitted twice: the build would error over an output it published. The wait
// ends when the finish lands; when the build is aborted, whose build closure
// settles the rest; or when the web drains, leaving the build to the next web.
//
// An execution with no closure is different: nothing closes it while the
// build waits, only a step that reattaches to it. So that finish leaves the
// build to the tracker, which runs the plan again.
//
// It returns the status the build finished with.
//
// ended is the interruption that alone ended the build, nil when something
// else did. The build is finished by it only while its status is still
// errored: one aborted while it waited is finished aborted.
func (b *engineBuild) finishOverRunOutput(logger lager.Logger, status atc.BuildStatus, ended *db.InterruptedBuild, askPods bool) (atc.BuildStatus, error) {
	askedLost := false
	if ended != nil && status == atc.StatusErrored && b.endedOverRecordedOutcome {
		// The interruption is that of a step run again over an execution
		// whose outcome is recorded: the step lost its node, not its
		// command. The build is finished by it only when an execution of the
		// build is lost.
		askedLost = true
		var finish bool
		ended, finish = b.interruptionOverRecordedOutcome(logger, ended)
		// The asking can hold the finish for minutes, and an abort wins.
		if b.abortRequested(logger) {
			status = atc.StatusAborted
		} else if !finish {
			return status, errLeftStarted
		}
	}
	for {
		// The build's pods are asked about once, and only when the build is
		// known to end: not while an exact execution of it has no closure.
		// Such a build may be left open and end later as any other, and the
		// open execution's own pod, which may well be running, is the
		// closer's question (closeLostExecutions), which settles it in the
		// closure. Asked here it would be named, and the word would stay.
		if askPods && status != atc.StatusAborted {
			open, err := b.build.HasOpenRunExecution()
			if err != nil {
				return status, fmt.Errorf("reading whether an execution of the build is open: %w", err)
			}
			if !open {
				askPods = false
				finish, aborted := b.askPodsAsBuildEnds(logger, ended)
				if !finish {
					return status, errLeftStarted
				}
				if aborted {
					status = atc.StatusAborted
				}
			}
		}

		err := b.finishBuild(logger, status, ended)
		if errors.Is(err, atc.ErrRunOutputLost) {
			b.buildStepErrored(logger, err.Error())
			status = atc.StatusErrored
			continue
		}
		if !errors.Is(err, atc.ErrRunOutputPending) || status == atc.StatusAborted {
			return status, err
		}
		if errors.Is(err, atc.ErrRunExecutionOpen) {
			// The executions the build ended over are asked about once. Those
			// that are lost are closed as lost, and a build that nothing
			// else ended is then finished by that interruption.
			//
			// They are asked about whatever the plan ended as. A plan ends
			// succeeded or failed over an open execution when a `try` or a
			// `timeout` took its step's error, or when a fail-fast sibling
			// of a failed step was cancelled before it reattached; run
			// again, it ends the same way, and nothing else would ever close
			// the execution. Closing it does not change what the plan ended
			// as: only an errored build that nothing else ended is finished
			// by an interruption (closeLostExecutions), and the build is
			// finished with the status it has.
			if !askedLost && b.lostExecutions != nil {
				askedLost = true
				lost, closed, _ := b.closeLostExecutions(logger, ended)
				// The asking can hold the finish for minutes. A build aborted
				// meanwhile is finished aborted, whatever was closed: its
				// user ended it, and neither it nor its Run is run again.
				if b.abortRequested(logger) {
					status = atc.StatusAborted
					continue
				}
				if closed {
					ended = lost
					continue
				}
			}
			logger.Info("run-execution-open", lager.Data{"status": status})
			return status, err
		}

		logger.Info("waiting-for-run-output", lager.Data{"status": status})
		select {
		case <-b.release:
			return status, err
		case <-time.After(runOutputPendingInterval):
		}

		if b.abortRequested(logger) {
			status = atc.StatusAborted
		}
	}
}

// closeLostExecutions asks whether the executions the errored build ended
// over are lost (LostExecutionCloser). closed is true when none is left
// open, and the finish is then tried again. ended is the interruption that
// alone ended the build so far, nil when the plan's error named none; what
// comes back is the interruption the build is finished by: the one it had,
// or, for a build whose plan ended on nothing but unresolved exact outcomes,
// the loss of the first execution closed as lost. A build that errored for a
// reason of its own beside the loss keeps a nil one, and is errored like any
// other.
//
// An execution closed with its pod not shown dead makes the build one whose
// lost run may be alive, which nothing is run beside: not a rerun, and not a
// Run in its Run's place. That holds for a build that errored for a reason
// of its own too: its row is told (noteLostRunMayBeAlive), and it is finished
// errored like any other. closed is false when the row could not be told.
//
// closed is false, with no execution left open, when the executions the
// build ended over all turned out to have an outcome and none is lost: the
// build is not finished, and the tracker runs its plan again.
//
// It can hold the finish for the grace the closer gives a pod that is being
// taken and a ledger that does not answer. A web that drains stops waiting,
// and the next web asks again from the top. An abort stops the wait too: the
// build's own abort listener ended with its plan, so the flag is read here
// while the closer waits.
//
// lost is how many executions of the build are closed as lost, whoever
// closed them.
func (b *engineBuild) closeLostExecutions(logger lager.Logger, ended *db.InterruptedBuild) (_ *db.InterruptedBuild, closed bool, lost int) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() {
		abort := time.NewTicker(lostExecutionsAbortInterval)
		defer abort.Stop()
		for {
			select {
			case <-b.release:
				cancel()
				return
			case <-ctx.Done():
				return
			case <-abort.C:
				if b.abortRequested(logger) {
					cancel()
					return
				}
			}
		}
	}()

	closedExecutions, err := b.lostExecutions.CloseLost(ctx, b.build.ID())
	if err != nil {
		logger.Error("failed-to-close-lost-executions", err)
		return ended, false, 0
	}
	logger.Info("asked-about-open-executions", lager.Data{"lost": len(closedExecutions.Lost), "open": closedExecutions.Open})
	if closedExecutions.Open > 0 {
		return ended, false, len(closedExecutions.Lost)
	}
	if len(closedExecutions.Lost) == 0 {
		// Every execution the build ended over has an outcome, which the web
		// has now retained, and none is lost. The step that ended over it
		// never took that outcome: its error says only that the outcome was
		// unresolved, whatever the command's exit was. Finishing here would
		// end the build errored over a command that may have succeeded -- a
		// land step that pushed the trunk, whose Run would then be admitted
		// again. The build is left started, and the tracker runs the plan
		// again: the step attaches to its closed execution and takes the
		// real outcome.
		return ended, closedExecutions.Retained == 0, 0
	}

	// Whether a lost run of the build may be alive is read from every lost
	// closure the build has, those a web before this one recorded included,
	// and from what the plan's error and the build's own record said.
	mayBeAlive := b.lostRuns.MayBeAlive() || b.lostRunNoted.Load() || (ended != nil && ended.CommandMayBeAlive)
	for _, lost := range closedExecutions.Lost {
		said := "an exact execution of this build was " + lostExecutionSentence(lost)
		b.saveErrorEvent(logger, said, &event.Interruption{
			Reason: lost.Interruption.Reason, Pod: lost.Interruption.Pod, Node: lost.Interruption.Node,
			CommandStarted: lost.Interruption.CommandStarted,
		})
		if !lost.PodKnownDead {
			mayBeAlive = true
		}
	}

	if b.endedOnLostExecutions && ended == nil {
		// Nothing but the loss ended the build, now that its unresolved
		// outcomes are closed as lost.
		ended = &db.InterruptedBuild{Interruption: closedExecutions.Lost[0].Interruption}
	}
	if mayBeAlive {
		// Written on the row for a build an interruption ends too: it may
		// yet be finished some other way, by an abort that lands while its
		// finish is held.
		if ended != nil {
			ended.CommandMayBeAlive = true
		}
		if !b.noteLostRunMayBeAlive(logger) {
			return ended, false, len(closedExecutions.Lost)
		}
	}
	return ended, true, len(closedExecutions.Lost)
}

// interruptionOverRecordedOutcome decides whether a Run build whose plan
// ended by an interruption, on a step run again over an exact execution whose
// outcome its Run had recorded (endedOverRecordedOutcome), is finished by
// that interruption. Such a step ends by the loss of its node because the
// plan cannot go on without what it left there; its command was not lost,
// and its outcome stands. So the interruption alone says nothing of the
// build, and the build's executions are asked (closeLostExecutions):
//
//   - one of them is closed as lost, now or by a web before this one: the
//     build did lose a command with a node, and is finished by the
//     interruption;
//   - none is lost and none is open: every command the build started has an
//     outcome. Nothing was interrupted. The build cannot be finished from
//     those outcomes without the node, so it is errored for a reason of its
//     own, which no one admits a Run in the place of;
//   - one is still open, one turned out to have an outcome its step never
//     took, or the web cannot ask: the build is left started, as it is when
//     any other finish meets them.
//
// finish is false when the build is left started.
func (b *engineBuild) interruptionOverRecordedOutcome(logger lager.Logger, ended *db.InterruptedBuild) (_ *db.InterruptedBuild, finish bool) {
	if b.lostExecutions == nil {
		// Nobody to ask: the interruption is not taken on the step's word.
		b.saveErrorEvent(logger, recordedOutcomesSentence, nil)
		return nil, true
	}
	ended, closed, lost := b.closeLostExecutions(logger, ended)
	if !closed {
		return ended, false
	}
	if lost == 0 {
		logger.Info("no-execution-lost-beside-recorded-outcomes")
		b.saveErrorEvent(logger, recordedOutcomesSentence, nil)
		return nil, true
	}
	return ended, true
}

const recordedOutcomesSentence = "every exact execution of this build has a recorded outcome and none is lost, so it is not a build an interruption ended; " +
	"the node its steps ran on can no longer be asked for what they left, and the build cannot be finished from the record alone"

// lostExecutionSentence says, for the build's log, what an execution was
// lost with and what that means for it.
func lostExecutionSentence(lost db.LostRunExecution) string {
	with := "its pod"
	if lost.Interruption.Node != "" {
		with = "node " + lost.Interruption.Node
	}
	said := fmt.Sprintf("lost with %s (%s): %s; it is recorded lost and is never run again", with, lost.Interruption.Reason, lost.Ledger)
	if !lost.PodKnownDead {
		said += ", and because its pod was not shown to have ended nothing is run in its place"
	}
	return said
}

// finishBuild writes the build's terminal status. A build ended by an
// interruption is finished as one: the database records the interruption
// and, in the same transaction, creates the rerun the build is due, so no
// restart falls between the two. The build's log already says which, written
// with the status; here it is logged and counted.
func (b *engineBuild) finishBuild(logger lager.Logger, status atc.BuildStatus, ended *db.InterruptedBuild) error {
	if ended == nil || status != atc.StatusErrored {
		// A build that ends some other way has no record to say that a child
		// run it asked to stop was not seen to end, so its row says the one
		// thing a Run reads of a build whatever it ends as: a Run admitted in
		// its Run's place would make the call again beside that child. A row
		// that could not be told leaves the build started, as for any word.
		if b.stoppedChildNotSeen != "" {
			logger.Info("stopped-child-run-not-seen-to-end", lager.Data{"said": b.stoppedChildNotSeen, "status": status})
			if !b.noteLostRunMayBeAlive(logger) {
				return errLeftStarted
			}
		}
		return b.build.Finish(db.BuildStatus(status))
	}

	// A child run a step asked to stop that was not seen to end keeps the
	// rerun from being made (hearStoppedChildRuns).
	ended.StoppedChildRun = b.stoppedChildNotSeen
	rerun, err := b.build.FinishInterrupted(*ended)
	if err != nil {
		return err
	}

	if rerun.Build != nil {
		logger.Info("rerun-for-interruption", lager.Data{
			"interruption": ended.Interruption, "rerun": rerun.Build.Name(), "rerun_id": rerun.Build.ID(),
		})
		metric.BuildInterruptionRerun(ended.Interruption.Reason)
	} else {
		metric.BuildInterruptionRerunRefused(rerun.Refusal)
		logger.Info("not-rerun-for-interruption", lager.Data{"interruption": ended.Interruption, "reason": rerun.NotRerun})
	}
	return nil
}

func (b *engineBuild) trackFinished(logger lager.Logger) {
	found, err := b.build.Reload()
	if err != nil {
		logger.Error("failed-to-load-build-from-db", err)
		return
	}

	if !found {
		logger.Info("build-removed")
		return
	}

	if !b.build.IsRunning() {
		if b.build.Name() != db.CheckBuildName {
			metric.BuildFinished(b.build)
		}
	}
}
