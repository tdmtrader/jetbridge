package engine

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync/atomic"
	"time"

	"code.cloudfoundry.org/lager/v3"
	"code.cloudfoundry.org/lager/v3/lagerctx"
	"github.com/concourse/concourse/atc"
	"github.com/concourse/concourse/atc/db"
	"github.com/concourse/concourse/atc/exec"
	"github.com/concourse/concourse/atc/runs"
)

// earlierPods asks the runtime whether a pod of the build is not known dead
// (exec.EarlierPods), and names one that is not.
//
// Every step pod carries its build's id, so the build's pods are asked about
// whatever the plan did this time: a step the plan did not reach has a pod
// all the same. Under plans, the pods asked about are those of the containers
// made for those plans and for the plans made under them -- a step's image
// fetch, the steps an across makes -- which carry the plan's id before a
// "/". A container's plan is read from its row, by the handle its pod
// carries. A pod whose handle has no row is asked about under any plans: its
// row was read before it was written and is read again, or it is of nothing
// the build knows, and nothing is run beside it.
//
// A pod of a step whose exact execution is closed with an outcome, a stop or
// as never started is not asked about: its command is known to have ended,
// whatever the pod says. On the exec step runtime the pause pod of a Run's
// task that a web recovered after a restart has no exit recorded on it and
// outlives its command, and would otherwise read as running it. A closure as
// lost says nothing of the command, and its pod is asked about.
func (b *engineBuild) earlierPods(ctx context.Context, under []atc.PlanID) (string, error) {
	if b.stepPods == nil {
		return "", fmt.Errorf("the web has no runtime to ask about the build's pods: %w", exec.ErrNoRuntimeToAsk)
	}
	var (
		plans  map[string]atc.PlanID
		closed map[atc.PlanID]bool
	)
	return b.stepPods.NotKnownDead(ctx, b.build.ID(), func(handle string) (bool, error) {
		plan, known := plans[handle]
		if !known {
			read, err := b.build.StepContainerPlans()
			if err != nil {
				return false, fmt.Errorf("reading the plans of the build's containers: %w", err)
			}
			plans = read
			plan, known = plans[handle]
		}
		if known {
			if closed == nil {
				read, err := b.build.EndedRunExecutionPlans()
				if err != nil {
					return false, fmt.Errorf("reading the closures of the build's executions: %w", err)
				}
				closed = read
				if closed == nil {
					closed = map[atc.PlanID]bool{}
				}
			}
			if closed[plan] {
				return false, nil
			}
		}
		if under == nil || !known {
			return true, nil
		}
		for _, id := range under {
			if plan == id || strings.HasPrefix(string(plan), string(id)+"/") {
				return true, nil
			}
		}
		return false, nil
	})
}

// podsAsked is how a question about the build's pods ended.
type podsAsked int

const (
	// podsAnswered: the runtime answered.
	podsAnswered podsAsked = iota
	// podsUnanswered: the question could not be put, or failed.
	podsUnanswered
	// podsAskReleased: the web let the build go while it asked.
	podsAskReleased
	// podsAskAborted: the build was aborted while it asked.
	podsAskAborted
)

// askEarlierPods asks, as the build ends, whether a pod of an earlier run of
// it is not known dead, and names one that is not. Nothing is asked of a
// build nothing ran before.
//
// The runtime waits up to two minutes for a pod that is ending. A web that
// is draining does not wait, and neither does a build that is aborted: the
// build's own abort listener ended with its plan, so the flag is read here
// while the runtime waits. Either ends the question unanswered, and says
// which; err is why a question that was put got no answer.
func (b *engineBuild) askEarlierPods(logger lager.Logger) (found string, asked podsAsked, err error) {
	ctx, cancel := context.WithCancel(lagerctx.NewContext(context.Background(), logger))
	defer cancel()
	var released, aborted atomic.Bool
	watching := make(chan struct{})
	go func() {
		defer close(watching)
		abort := time.NewTicker(lostExecutionsAbortInterval)
		defer abort.Stop()
		for {
			select {
			case <-b.release:
				released.Store(true)
				cancel()
				return
			case <-ctx.Done():
				return
			case <-abort.C:
				if b.abortRequested(logger) {
					aborted.Store(true)
					cancel()
					return
				}
			}
		}
	}()

	found, err = b.lostRuns.AskEarlierPods(ctx, nil)
	cancel()
	<-watching
	switch {
	case err == nil:
		return found, podsAnswered, nil
	case released.Load():
		return "", podsAskReleased, err
	case aborted.Load():
		return "", podsAskAborted, err
	default:
		return "", podsUnanswered, err
	}
}

// noteLostRunMayBeAlive writes, on the build's row, that a lost run of the
// build may be alive (db.Build.NoteLostRunMayBeAlive). It reports whether the
// row says so: a build whose row could not be told is not finished, because
// its finish is what lets something be admitted in its Run's place.
//
// A write that fails is made again until it lands or the web lets the build
// go, when it is made one last time: the step that said so may run for hours
// yet, and the build may be finished by something other than this web.
func (b *engineBuild) noteLostRunMayBeAlive(logger lager.Logger) bool {
	if b.lostRunNoted.Load() {
		return true
	}
	if err := b.build.NoteLostRunMayBeAlive(); err != nil {
		logger.Error("failed-to-note-lost-run-may-be-alive", err)
		// The retry takes a place in the engine's wait group, so that a web
		// that drains waits for the last write, made as it lets the build
		// go, before it exits. It may take one only while Run still holds
		// its own: a place added after Run gave its up could be added while
		// the draining web is already waiting on an empty group. Run lets a
		// build go without waiting for its plan, so a step can say the word
		// after that; the write that just failed was then the last, and
		// nothing is started.
		b.trackingMu.Lock()
		if b.tracking && b.lostRunNoteRetried.CompareAndSwap(false, true) {
			b.waitGroup.Add(1)
			go func() {
				defer b.waitGroup.Done()
				b.retryLostRunNote(logger)
			}()
		}
		b.trackingMu.Unlock()
		return false
	}
	b.lostRunNoted.Store(true)
	return true
}

func (b *engineBuild) retryLostRunNote(logger lager.Logger) {
	for !b.lostRunNoted.Load() {
		last := false
		select {
		case <-b.release:
			last = true
		case <-time.After(lostRunNoteRetry):
		}
		if err := b.build.NoteLostRunMayBeAlive(); err == nil {
			b.lostRunNoted.Store(true)
			return
		} else if last {
			logger.Error("lost-run-may-be-alive-not-written-before-release", err)
			return
		}
	}
}

// hearStoppedChildRuns waits, before the build finishes, for the child runs
// its waited run_pipeline steps asked to stop, and hears what each says of
// itself as it ends: one that says a lost run of it may be alive makes the
// build say so.
//
// Which runs those are is read from two places. The steps of this run of
// the plan leave theirs with the build (exec.LostRuns.StoppedChildRuns).
// That ends with the web, and a plan run again does not always reach the
// step that would leave it again: a step cancelled by a failed sibling
// before it asked the port for anything leaves nothing. So the port's own
// record of the build's calls is read too (childRuns): the last run of each
// call, of which the ones asked to stop count here. A run nobody asked to
// stop is not waited for: a call that does not wait leaves its child
// running by design.
//
// A run that is stopping is not a lost run, and says nothing until it ends.
// So the build waits rather than guesses, for stoppedChildWait in all. A run
// that has not ended by then is left, and notSeen names the first such; a
// record that could not be read for that long is named the same way. A
// build an interruption ends records it and is not rerun automatically
// (db.InterruptedBuild.StoppedChildRun), because the rerun's step is a new
// call that would admit another run beside it. A build that ends any other
// way has no such record, and its row says a run of it may be alive instead
// (finishBuild), which is what its Run reads.
//
// heard is false when the web lets the build go first: the build is left
// started, and the next web reads the port's record again.
//
// Every asking is bounded by the same wait and ends with the release, so an
// observation that does not answer holds neither the build's finish nor a
// web that drains (Engine.Drain waits for the build).
func (b *engineBuild) hearStoppedChildRuns(logger lager.Logger) (notSeen string, heard bool) {
	if b.build.Name() == db.CheckBuildName {
		return "", true
	}
	left := b.lostRuns.StoppedChildRuns()
	if len(left) == 0 && b.childRuns == nil {
		return "", true
	}

	// What is asked is asked of the database, and a request that does not
	// answer is given up when the build has waited as long as it waits, or
	// when the web lets the build go: the wait and the release are looked
	// at only between askings, so neither would end one that blocks.
	deadline := time.Now().Add(stoppedChildWait)
	ctx, cancel := context.WithDeadline(lagerctx.NewContext(context.Background(), logger), deadline)
	defer cancel()
	asked := make(chan struct{})
	defer close(asked)
	go func() {
		select {
		case <-b.release:
			cancel()
		case <-asked:
		}
	}()
	ended := map[int]bool{}
	hear := func(status exec.ChildRunStatus) {
		ended[status.RunID] = true
		if status.Interruption.MayBeAlive() {
			logger.Info("stopped-child-run-says-a-lost-run-may-be-alive", lager.Data{"run": status.RunID})
			b.lostRuns.NoteMayBeAlive()
		}
	}
	for {
		var (
			pending []string
			waiting = map[int]bool{}
		)
		wait := func(runID, number int) {
			if !waiting[runID] {
				waiting[runID] = true
				pending = append(pending, fmt.Sprintf("run #%d, which a step of this build asked to stop, was not seen to end", number))
			}
		}
		for _, child := range left {
			if ended[child.RunID] {
				continue
			}
			status, err := child.Observe(ctx)
			if err == nil && status.Terminal() {
				status.RunID = child.RunID
				hear(status)
				continue
			}
			if err != nil {
				logger.Error("failed-to-observe-stopped-child-run", err, lager.Data{"run": child.RunID})
			}
			wait(child.RunID, child.Number)
		}
		if b.childRuns != nil {
			children, err := b.childRuns.ChildRunsOfBuild(ctx, exec.BuildChildRunsRequest{
				BuildID: b.build.ID(),
				Principal: runs.Principal{Build: &runs.BuildPrincipal{
					TeamName:     b.build.TeamName(),
					PipelineName: b.build.PipelineName(),
					JobName:      b.build.JobName(),
					BuildName:    b.build.Name(),
					BuildID:      b.build.ID(),
				}},
			})
			if err != nil {
				logger.Error("failed-to-read-the-builds-child-runs", err)
				pending = append(pending, "the child runs of this build's steps could not be asked about ("+err.Error()+")")
			}
			for _, child := range children {
				if !child.CancellationRequested || ended[child.RunID] {
					continue
				}
				if child.Terminal() {
					hear(child)
					continue
				}
				wait(child.RunID, child.Number)
			}
		}
		if len(pending) == 0 {
			return "", true
		}
		select {
		case <-b.release:
			// What was pending may be so only because the asking was
			// given up for the release.
			return "", false
		default:
		}
		if time.Now().After(deadline) {
			logger.Info("stopped-child-runs-not-seen-to-end", lager.Data{"first": pending[0], "waited": stoppedChildWait.String()})
			return pending[0], true
		}
		select {
		case <-b.release:
			return "", false
		case <-time.After(stoppedChildPoll):
		}
	}
}

// waitToAskAgain waits earlierPodsAskRetry before the build's pods are asked
// about again. It ends early when the web lets the build go, or when the
// build is aborted, which it looks for as often as the question itself does.
func (b *engineBuild) waitToAskAgain(logger lager.Logger) (released, aborted bool) {
	again := time.NewTimer(earlierPodsAskRetry)
	defer again.Stop()
	abort := time.NewTicker(lostExecutionsAbortInterval)
	defer abort.Stop()
	for {
		select {
		case <-b.release:
			return true, false
		case <-again.C:
			return false, false
		case <-abort.C:
			if b.abortRequested(logger) {
				return false, true
			}
		}
	}
}

// keepStepsWord makes sure, before the build is finished, that its row says
// what its steps said of a lost run of it that may be alive (mayBeAlive, and
// the build's own record). It reports false when the row could not be told:
// the build is not finished, because its finish is what lets something be
// admitted in its Run's place, and is left started for whoever runs it next.
func (b *engineBuild) keepStepsWord(logger lager.Logger, mayBeAlive bool) bool {
	if mayBeAlive || b.lostRuns.MayBeAlive() || b.lostRunNoted.Load() {
		return b.noteLostRunMayBeAlive(logger)
	}
	return true
}

// askPodsAsBuildEnds asks, once the build is known to end, whether a pod of
// an earlier run of it is not known dead: a step the plan did not reach this
// time has the pod a web before made for it. ended is the interruption that
// alone ends the build, nil when something else does.
//
// Two builds are asked. A build an interruption ends is, because the answer
// decides its rerun. A build of a Run is, however it ends, because its Run
// may be admitted again on another job's account. A job's build that ends
// for a reason of its own is not: nothing reads the word of one.
//
// What comes of it is two different facts (ADR-0017):
//
//   - An answer that names a pod is the word that a lost run may be alive.
//     It is written on the build's row at once, and in the interruption's
//     record (EarlierPodMayBeAlive). It holds the Run's gate and pauses a
//     queue, for good.
//   - A question nobody answered is only that (EarlierPodsUnanswered). A
//     job's build is not rerun on it and says nothing more. A Run's build
//     asks again, for earlierPodsAskFor, and is then finished as it would
//     have been, unmarked.
//
// finish is false when the build is not to be finished now: its row could
// not be told, or the web let a Run's build go while it asked. It is left
// started, and asked again by whoever runs it next. A job's build the web
// lets go while it asks is finished unanswered, as it always was. aborted
// is true when the build was aborted while it asked: it is finished aborted.
func (b *engineBuild) askPodsAsBuildEnds(logger lager.Logger, ended *db.InterruptedBuild) (finish bool, aborted bool) {
	ofRun := b.build.OfPipelineRun()
	if ended == nil && !ofRun {
		return true, false
	}
	// The word is already the build's: nothing more is learnt by asking.
	if b.lostRuns.MayBeAlive() || b.lostRunNoted.Load() || (ended != nil && ended.CommandMayBeAlive) {
		return true, false
	}

	deadline := time.Now().Add(earlierPodsAskFor)
	for {
		found, asked, err := b.askEarlierPods(logger)
		switch asked {
		case podsAnswered:
			// The question can take minutes, and its own watch for an abort
			// looks only every so often: an answer that came at once came
			// before it looked. The flag is read again before the build is
			// finished on the answer.
			if found == "" {
				return true, b.abortRequested(logger)
			}
			logger.Info("ended-beside-an-earlier-pod", lager.Data{"pod": found})
			if ended != nil {
				ended.EarlierPodMayBeAlive = found + " of the build is not known to have ended"
			}
			if !b.noteLostRunMayBeAlive(logger) {
				return false, false
			}
			return true, b.abortRequested(logger)
		case podsAskAborted:
			return true, true
		case podsAskReleased:
			if ofRun {
				logger.Info("released-while-asking-about-earlier-pods")
				return false, false
			}
		}

		// A list that fails at once fails before the question's watch has
		// looked for an abort, so the flag is read here, and while the build
		// waits to ask again.
		if b.abortRequested(logger) {
			return true, true
		}
		if !ofRun || asked == podsAskReleased || errors.Is(err, exec.ErrNoRuntimeToAsk) || time.Now().After(deadline) {
			logger.Error("finished-without-an-answer-about-earlier-pods", err)
			if ended != nil {
				ended.EarlierPodsUnanswered = "the build's pods could not be asked about (" + err.Error() + ")"
			}
			return true, false
		}
		if released, aborted := b.waitToAskAgain(logger); released {
			logger.Info("released-while-asking-about-earlier-pods")
			return false, false
		} else if aborted {
			return true, true
		}
	}
}

// earlierPodsAskFor is how long a Run's build keeps asking about its pods as
// it ends when the question gets no answer, and earlierPodsAskRetry how
// often it asks.
var (
	earlierPodsAskFor   = 2 * time.Minute
	earlierPodsAskRetry = 5 * time.Second
)

// stoppedChildWait is how long a build waits, before it finishes, for the
// child runs its steps asked to stop, and stoppedChildPoll how often it
// looks at them.
var (
	stoppedChildWait = 2 * time.Minute
	stoppedChildPoll = time.Second
)

// lostRunNoteRetry is how often a failed write of the build's lost run word
// is made again.
var lostRunNoteRetry = time.Second
