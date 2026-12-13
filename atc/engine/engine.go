package engine

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"code.cloudfoundry.org/lager/v3"
	"code.cloudfoundry.org/lager/v3/lagerctx"
	"github.com/concourse/concourse/atc"
	"github.com/concourse/concourse/atc/builds"
	"github.com/concourse/concourse/atc/creds"
	"github.com/concourse/concourse/atc/db"
	"github.com/concourse/concourse/atc/event"
	"github.com/concourse/concourse/atc/exec"
	"github.com/concourse/concourse/atc/metric"
	"github.com/concourse/concourse/atc/runs"
	"github.com/concourse/concourse/atc/util"
	"github.com/concourse/concourse/tracing"
)

// StepPods is what the engine asks of the runtime's pods before something is
// run beside what an earlier run of a build left: the name of a step pod, or
// of something that may still make one, that carries the build's id, is not
// known dead (ADR-0015) and that asked says is one to ask about, by the
// handle of the container it was made for. "" is none. An error is no
// answer, and nothing is run on one.
type StepPods interface {
	NotKnownDead(ctx context.Context, buildID int, asked func(handle string) (bool, error)) (string, error)
}

func NewEngine(
	stepperFactory StepperFactory,
	secrets creds.Secrets,
	varSourcePool creds.VarSourcePool,
	stepPods StepPods,
) Engine {
	return Engine{
		stepperFactory: stepperFactory,
		stepPods:       stepPods,
		release:        make(chan bool),
		trackedStates:  new(sync.Map),
		waitGroup:      new(sync.WaitGroup),

		globalSecrets: secrets,
		varSourcePool: varSourcePool,
	}
}

type Engine struct {
	stepperFactory StepperFactory
	stepPods       StepPods
	release        chan bool
	trackedStates  *sync.Map
	waitGroup      *sync.WaitGroup

	globalSecrets creds.Secrets
	varSourcePool creds.VarSourcePool

	lostExecutions LostExecutionCloser
	childRuns      exec.BuildChildRuns
}

// LostExecutionCloser decides whether the exact executions a Run build ended
// over with no closure are lost, and closes those that are (ADR-0017).
type LostExecutionCloser interface {
	CloseLost(ctx context.Context, buildID int) (db.ClosedLostRunExecutions, error)
}

// WithLostExecutions is the engine with closer asked when a Run build cannot
// finish over an execution with no closure. Without one such a build is left
// to the tracker, as before.
func (engine Engine) WithLostExecutions(closer LostExecutionCloser) Engine {
	engine.lostExecutions = closer
	return engine
}

// WithChildRuns is the engine with children read, as a build finishes, for
// the port's record of the child runs the build's run_pipeline steps
// admitted (ADR-0017). Without one a build knows only of the children its
// steps left with it in this run of its plan.
func (engine Engine) WithChildRuns(children exec.BuildChildRuns) Engine {
	engine.childRuns = children
	return engine
}

func (engine Engine) Drain(ctx context.Context) {
	logger := lagerctx.FromContext(ctx)

	logger.Info("start")
	defer logger.Info("done")

	close(engine.release)

	logger.Info("waiting")

	engine.waitGroup.Wait()
}

func (engine Engine) NewBuild(build db.Build) builds.Runnable {
	runnable := NewBuild(
		build,
		engine.stepperFactory,
		engine.globalSecrets,
		engine.varSourcePool,
		engine.release,
		engine.trackedStates,
		engine.waitGroup,
		engine.stepPods,
	)
	if b, ok := runnable.(*engineBuild); ok {
		b.lostExecutions = engine.lostExecutions
		b.childRuns = engine.childRuns
	}
	return runnable
}

func NewBuild(
	build db.Build,
	builder StepperFactory,
	globalSecrets creds.Secrets,
	varSourcePool creds.VarSourcePool,
	release chan bool,
	trackedStates *sync.Map,
	waitGroup *sync.WaitGroup,
	stepPods StepPods,
) builds.Runnable {
	return &engineBuild{
		build:    build,
		builder:  builder,
		stepPods: stepPods,

		globalSecrets: globalSecrets,
		varSourcePool: varSourcePool,

		release:       release,
		trackedStates: trackedStates,
		waitGroup:     waitGroup,
	}
}

type engineBuild struct {
	build    db.Build
	builder  StepperFactory
	stepPods StepPods

	globalSecrets creds.Secrets
	varSourcePool creds.VarSourcePool

	release       chan bool
	trackedStates *sync.Map
	waitGroup     *sync.WaitGroup

	// state is the build's run state once it has one, whose interpolated
	// credentials the build's own error events are redacted of.
	state exec.RunState
	// lostRuns is what the build's steps said of the runs interruptions took
	// from them, once the build runs.
	lostRuns *exec.LostRuns

	// lostExecutions is asked when the build cannot finish over an execution
	// with no closure; nil leaves such a build to the tracker.
	lostExecutions LostExecutionCloser
	// childRuns reads the port's record of the build's child runs as the
	// build finishes; nil reads none, and the build then knows only of the
	// children its steps left with it in this run of the plan.
	childRuns exec.BuildChildRuns
	// endedOnLostExecutions is true when the plan's error has nothing but
	// interruptions and unresolved exact outcomes as its causes.
	endedOnLostExecutions bool
	// endedOverRecordedOutcome is true when the plan's error has in it a
	// step run again over an exact execution whose outcome was recorded, on
	// a node that can no longer be asked (exec.EndedOverRecordedOutcome).
	endedOverRecordedOutcome bool
	// lostRunNoted is true once the build's row says a lost run of it may
	// be alive (noteLostRunMayBeAlive).
	lostRunNoted atomic.Bool
	// lostRunNoteRetried is true once a failed write of that word is being
	// made again in the background.
	lostRunNoteRetried atomic.Bool
	// tracking is true while Run holds its place in the engine's wait
	// group, under trackingMu: the only time the retry of a failed write
	// may take a place of its own there.
	trackingMu sync.Mutex
	tracking   bool
	// stoppedChildNotSeen names, once the build is finishing, a child run a
	// step of it asked to stop that was not seen to end
	// (hearStoppedChildRuns); empty when there is none.
	stoppedChildNotSeen string
}

func (b *engineBuild) Run(ctx context.Context) {
	b.waitGroup.Add(1)
	defer b.waitGroup.Done()

	b.trackingMu.Lock()
	b.tracking = true
	b.trackingMu.Unlock()
	defer func() {
		b.trackingMu.Lock()
		b.tracking = false
		b.trackingMu.Unlock()
	}()

	logger := lagerctx.FromContext(ctx).WithData(b.build.LagerData())

	lock, acquired, err := b.build.AcquireTrackingLock(logger, time.Minute)
	if err != nil {
		logger.Error("failed-to-get-lock", err)
		return
	}

	if !acquired {
		logger.Debug("build-already-tracked")
		return
	}

	defer lock.Release()

	found, err := b.build.Reload()
	if err != nil {
		logger.Error("failed-to-load-build-from-db", err)
		return
	}

	if !found {
		logger.Info("build-not-found")
		return
	}

	if !b.build.IsRunning() {
		logger.Info("build-already-finished")
		return
	}

	ctx, span := tracing.StartSpanFollowing(ctx, b.build, "build", b.build.TracingAttrs())
	defer span.End()

	// The build's record of lost runs exists before anything can finish the
	// build, the two finishes below that run no step included: a finish
	// hears what the child runs of the build's calls said as they ended
	// (hearStoppedChildRuns), and a record that was not there yet took the
	// word and kept nothing.
	//
	// The build's row is told as soon as a step, or a finish, says the
	// build leaves a lost run that may be alive, not with the build's
	// status: the word is the build's whatever it ends as, and whoever
	// finishes it (ADR-0017). A write that failed is made again until it
	// lands, and as the build ends.
	ctx, b.lostRuns = exec.WithLostRuns(ctx)
	b.lostRuns.OnMayBeAlive(func() { b.noteLostRunMayBeAlive(logger) })

	stepper, err := b.builder.StepperForBuild(b.build)
	if err != nil {
		logger.Error("failed-to-construct-build-stepper", err)

		// Fails the build if BuildStep returned an error because such unrecoverable
		// errors will cause a build to never start to run. finish emits the
		// error event (no step ran, so nothing else will).
		b.finish(logger.Session("finish"), err, false, false)

		return
	}

	defer b.trackFinished(logger)

	logger.Info("running")

	state, err := b.runState(logger, stepper)
	if err != nil {
		logger.Error("failed-to-create-run-state", err)

		// Fails the build if fetching the pipeline variables fails, as these errors
		// are unrecoverable - e.g. if pipeline var_sources is wrong. finish
		// emits the error event (no step ran, so nothing else will).
		b.finish(logger.Session("finish"), err, false, false)

		return
	}
	defer b.clearRunState()
	b.state = state
	// What a run of the build before this one said is the build's too: the
	// engine's own record ends with the web, and a plan that is run again
	// may find nothing of what the run before it could not show dead. A
	// build whose row cannot be read is not run: the tracker comes back to
	// it.
	said, err := b.build.LostRunMayBeAlive()
	if err != nil {
		logger.Error("failed-to-read-lost-run-may-be-alive", err)
		return
	}
	b.lostRunNoted.Store(said)
	if said {
		// The steps are told too: an `attempts:` makes no further attempt in
		// a build that left such a run, and the row does not say which step
		// left it.
		b.lostRuns.SaidBefore()
	}
	// A build that already has a container for a step was run before: by a
	// web before this one, or by this one on an earlier tracking. A step of
	// it may have a pod from then, and the plan, run again from the top,
	// does not reach every step it reached before. So the pods of such a
	// build are asked about before anything is run beside them
	// (exec.LostRuns.EarlierPodMayBeAlive). A read that failed is taken as a
	// build that was run before: the cost is a listing.
	if runBefore, err := b.build.HasStepContainers(); err != nil || runBefore {
		if err != nil {
			logger.Error("failed-to-read-step-containers", err)
		}
		b.lostRuns.BuildWasRunBefore(b.earlierPods)
	}

	abortSignal, unlisten, err := b.build.AbortSignal()
	if err != nil {
		logger.Error("failed-to-listen-for-aborts", err)
		return
	}

	if abortSignal != nil {
		defer unlisten()

		var cancel context.CancelFunc
		ctx, cancel = context.WithCancel(ctx)

		noleak := make(chan bool)
		defer close(noleak)

		// The signal only fires for aborts that arrive after ListenSignal, so
		// read the flag once here: a build aborted while no web was tracking
		// it — across a restart, or before a re-track following a retriable
		// step error — is invisible to the listener and would otherwise run
		// to completion. Read on this goroutine, before the plan starts, so
		// that an already-aborted build never gets as far as creating a pod.
		if b.abortRequested(logger) {
			logger.Info("aborting")
			cancel()
		} else {
			go func() {
				// NotifySignal coalesces: a wake-up says only that something
				// changed, so the flag is re-read on every one of them. A
				// single check would let the first wake-up that is not an
				// abort — a listener reconnect, or a read that failed — cost
				// the build every abort that follows.
				for {
					select {
					case <-noleak:
						return
					case <-abortSignal.C():
						if b.abortRequested(logger) {
							logger.Info("aborting")
							cancel()
							return
						}
					}
				}
			}()
		}
	}

	var succeeded bool
	var runErr error
	// A recovered panic (or any error not raised by a running step) is not
	// surfaced by a step's LogError wrapper, so finish() must emit the error
	// event for it; a normal step error already flowed through LogError and
	// must NOT be re-emitted (see finish()).
	var panicked bool

	done := make(chan struct{})
	go func() {
		defer close(done)
		defer func() {
			err := util.DumpPanic(recover(), "running build plan %d", b.build.ID())
			if err != nil {
				logger.Error("panic-in-engine-build-step-run", err)
				runErr = err
				panicked = true
			}
		}()
		succeeded, runErr = state.Run(lagerctx.NewContext(ctx, tracing.LoggerWithSpan(ctx, logger)), b.build.PrivatePlan())
	}()

	select {
	case <-b.release:
		logger.Info("releasing")

		// In-memory check builds cannot resume across a restart, so finalize
		// them to clear in-flight check tracking. Job builds are left in
		// "started" so the next web's build tracker re-attaches to them.
		if b.build.Name() == db.CheckBuildName {
			b.finish(logger.Session("finish"), errors.New("build released during drain"), false, false)
		}

	case <-done:
		// An in-memory build only generates a real build id once start to run,
		// so let's update logger with the latest lager data. A non-panic runErr
		// on the done path came from a running step (already surfaced by its
		// LogError wrapper on job builds); a panic did not.
		b.finish(logger.Session("finish").WithData(b.build.LagerData()), runErr, succeeded, !panicked)
	}
}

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

// abortRequested reports whether the build has been marked as aborted. It
// reads the flag from the database rather than trusting the in-memory row,
// which is stale from when the build was first loaded, and rather than
// Reload, which would write that row while the goroutine running the plan is
// reading it. A failed read reports "not aborted": the caller is watching a
// signal that will bring it back here.
func (b *engineBuild) abortRequested(logger lager.Logger) bool {
	aborted, err := b.build.IsAbortedInDB()
	if err != nil {
		logger.Error("failed-to-read-aborted-flag", err)
		return false
	}

	return aborted
}

// buildStepErrored saves an error event the build emits itself rather than
// a step's delegate. It redacts with the build's root run state: that holds
// every credential the build's var sources resolved, but not a value tracked
// only in a child scope (a load_var inside an across step), which a step's
// own delegate, holding that scope, redacts instead.
func (b *engineBuild) buildStepErrored(logger lager.Logger, message string) {
	b.saveErrorEvent(logger, message, nil)
}

func (b *engineBuild) saveErrorEvent(logger lager.Logger, message string, interruption *event.Interruption) {
	if b.state != nil && !atc.DisableRedactSecrets {
		message = redactCreds(b.state, message)
	}

	err := b.build.SaveEvent(event.Error{
		Message: message,
		Origin: event.Origin{
			ID: event.OriginID(b.build.PrivatePlan().ID),
		},
		Time:         time.Now().Unix(),
		Interruption: interruption,
	})
	if err != nil {
		logger.Error("failed-to-save-error-event", err)
	}
}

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

func (b *engineBuild) runState(logger lager.Logger, stepper exec.Stepper) (exec.RunState, error) {
	id := b.build.RunStateID()
	existingState, ok := b.trackedStates.Load(id)
	if ok {
		return existingState.(exec.RunState), nil
	}
	credVars, err := b.build.Variables(logger, b.globalSecrets, b.varSourcePool)
	if err != nil {
		return nil, err
	}
	state, _ := b.trackedStates.LoadOrStore(id, exec.NewRunState(stepper, credVars))
	return state.(exec.RunState), nil
}

func (b *engineBuild) clearRunState() {
	b.trackedStates.Delete(b.build.RunStateID())
}
