package engine

import (
	"context"
	"errors"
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
