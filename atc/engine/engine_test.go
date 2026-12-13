package engine_test

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"time"

	"code.cloudfoundry.org/clock"
	"code.cloudfoundry.org/lager/v3"
	"code.cloudfoundry.org/lager/v3/lagerctx"
	"code.cloudfoundry.org/lager/v3/lagertest"
	"github.com/concourse/concourse/atc"
	"github.com/concourse/concourse/atc/builds"
	"github.com/concourse/concourse/atc/creds"
	"github.com/concourse/concourse/atc/creds/dummy"
	"github.com/concourse/concourse/atc/db"
	"github.com/concourse/concourse/atc/db/dbtest"
	"github.com/concourse/concourse/atc/db/lock"
	. "github.com/concourse/concourse/atc/engine"
	"github.com/concourse/concourse/atc/event"
	"github.com/concourse/concourse/atc/exec"
	"github.com/concourse/concourse/atc/runtime"
	"github.com/concourse/concourse/vars"
	"github.com/hashicorp/go-multierror"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

// A build whose row is intact cannot fail only the tracking lock acquisition.
type trackingLockErrorBuild struct {
	db.Build

	err error
}

func (b trackingLockErrorBuild) AcquireTrackingLock(lager.Logger, time.Duration) (lock.Lock, bool, error) {
	return nil, false, b.err
}

// Unlistening leaves no trace on the build, so record it around the real
// listener; err injects the listen failure a healthy bus cannot produce.
// The signal itself is handed back to the test so a wake-up that is not an
// abort can be delivered on purpose, and the watcher's reads of the aborted
// flag are counted so the test can tell that such a wake-up has been fully
// processed. Both routes to that flag are counted — reading the row directly
// and reloading the build — so the barrier holds whichever one the watcher
// uses.
// pendingOutputBuild answers its first finishes as a Run build's would while
// its captures settle, then finishes for real.
type pendingOutputBuild struct {
	db.Build

	answers  []error
	onFinish func(n int)

	mu       sync.Mutex
	statuses []db.BuildStatus
}

func (b *pendingOutputBuild) Finish(status db.BuildStatus) error {
	b.mu.Lock()
	b.statuses = append(b.statuses, status)
	n := len(b.statuses)
	var answer error
	if len(b.answers) > 0 {
		answer, b.answers = b.answers[0], b.answers[1:]
	}
	b.mu.Unlock()

	if b.onFinish != nil {
		b.onFinish(n)
	}
	if answer != nil {
		return answer
	}
	return b.Build.Finish(status)
}

func (b *pendingOutputBuild) finishes() []db.BuildStatus {
	b.mu.Lock()
	defer b.mu.Unlock()
	return append([]db.BuildStatus(nil), b.statuses...)
}

// runOwnedBuild is a build that says it is of a pipeline run.
type runOwnedBuild struct{ db.Build }

func (runOwnedBuild) OfPipelineRun() bool { return true }

// endedExecutionsBuild is a build whose exact executions of plans are closed
// with an outcome.
type endedExecutionsBuild struct {
	db.Build
	plans map[atc.PlanID]bool
}

func (b *endedExecutionsBuild) EndedRunExecutionPlans() (map[atc.PlanID]bool, error) {
	return b.plans, nil
}

// openExecutionBuild is a Run's build with an exact execution that has no
// closure until closed is set: it says so, and no finish of it lands.
type openExecutionBuild struct {
	db.Build
	closed atomic.Bool
}

func (b *openExecutionBuild) HasOpenRunExecution() (bool, error) { return !b.closed.Load(), nil }

func (b *openExecutionBuild) Finish(status db.BuildStatus) error {
	if !b.closed.Load() {
		return atc.ErrRunExecutionOpen
	}
	return b.Build.Finish(status)
}

func (b *openExecutionBuild) FinishInterrupted(ended db.InterruptedBuild) (db.InterruptionRerun, error) {
	if !b.closed.Load() {
		return db.InterruptionRerun{}, atc.ErrRunExecutionOpen
	}
	return b.Build.FinishInterrupted(ended)
}

// failingNoteBuild fails every write of the build's lost run word, and
// counts them.
type failingNoteBuild struct {
	db.Build
	writes atomic.Int32
}

func (b *failingNoteBuild) NoteLostRunMayBeAlive() error {
	b.writes.Add(1)
	return errors.New("the database is restarting")
}

// releasedNoteBuild fails every write of the build's lost run word until the
// web has let the build go.
type releasedNoteBuild struct {
	db.Build
	release chan bool
}

func (b *releasedNoteBuild) NoteLostRunMayBeAlive() error {
	select {
	case <-b.release:
		return b.Build.NoteLostRunMayBeAlive()
	default:
		return errors.New("the database is restarting")
	}
}

// pendingInterruptedBuild answers the first finish by an interruption as one
// whose Run output is still settling, having run onFirst.
type pendingInterruptedBuild struct {
	db.Build
	onFirst func()
	asked   atomic.Bool
}

func (b *pendingInterruptedBuild) FinishInterrupted(ended db.InterruptedBuild) (db.InterruptionRerun, error) {
	if b.asked.CompareAndSwap(false, true) {
		b.onFirst()
		return db.InterruptionRerun{}, atc.ErrRunOutputPending
	}
	return b.Build.FinishInterrupted(ended)
}

// flakyNoteBuild fails the first writes of the build's lost run word.
type flakyNoteBuild struct {
	db.Build
	failures atomic.Int32
}

func (b *flakyNoteBuild) NoteLostRunMayBeAlive() error {
	if b.failures.Add(-1) >= 0 {
		return errors.New("the database is restarting")
	}
	return b.Build.NoteLostRunMayBeAlive()
}

// scriptedChildRuns is the port's record of a build's child runs, as the
// engine reads it when the build finishes.
type scriptedChildRuns struct {
	mu       sync.Mutex
	children []exec.ChildRunStatus
	err      error
	asked    []exec.BuildChildRunsRequest
	// during runs with each asking, after it is recorded.
	during func(n int)
}

func (s *scriptedChildRuns) ChildRunsOfBuild(_ context.Context, request exec.BuildChildRunsRequest) ([]exec.ChildRunStatus, error) {
	s.mu.Lock()
	s.asked = append(s.asked, request)
	n := len(s.asked)
	children, err := append([]exec.ChildRunStatus(nil), s.children...), s.err
	s.mu.Unlock()
	if s.during != nil {
		s.during(n)
	}
	return children, err
}

func (s *scriptedChildRuns) set(children ...exec.ChildRunStatus) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.children = children
}

func (s *scriptedChildRuns) requests() []exec.BuildChildRunsRequest {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]exec.BuildChildRunsRequest(nil), s.asked...)
}

// scriptedLostExecutions answers the engine's question about a build's open
// executions with what the spec scripted, and records who asked.
type scriptedLostExecutions struct {
	closed db.ClosedLostRunExecutions
	err    error
	// during runs while the build is being asked about, under the context
	// the asking was given.
	during func(context.Context)

	mu     sync.Mutex
	builds []int
}

func (s *scriptedLostExecutions) CloseLost(ctx context.Context, buildID int) (db.ClosedLostRunExecutions, error) {
	if s.during != nil {
		s.during(ctx)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.builds = append(s.builds, buildID)
	if ctx.Err() != nil {
		return db.ClosedLostRunExecutions{}, ctx.Err()
	}
	return s.closed, s.err
}

func (s *scriptedLostExecutions) asked() []int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]int(nil), s.builds...)
}

type abortListenerRecordingBuild struct {
	db.Build

	err        error
	unlistened bool

	mu        sync.Mutex
	signal    *db.NotifySignal
	flagReads int
}

func (b *abortListenerRecordingBuild) AbortSignal() (*db.NotifySignal, func(), error) {
	if b.err != nil {
		return nil, nil, b.err
	}

	signal, unlisten, err := b.Build.AbortSignal()

	b.mu.Lock()
	b.signal = signal
	b.mu.Unlock()

	return signal, func() {
		b.unlistened = true
		unlisten()
	}, err
}

func (b *abortListenerRecordingBuild) IsAbortedInDB() (bool, error) {
	aborted, err := b.Build.IsAbortedInDB()
	b.countFlagRead()
	return aborted, err
}

func (b *abortListenerRecordingBuild) Reload() (bool, error) {
	found, err := b.Build.Reload()
	b.countFlagRead()
	return found, err
}

func (b *abortListenerRecordingBuild) countFlagRead() {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.flagReads++
}

func (b *abortListenerRecordingBuild) flagReadCount() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.flagReads
}

func (b *abortListenerRecordingBuild) abortSignal() *db.NotifySignal {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.signal
}

// A build whose pipeline resolves cannot fail only the credential lookup.
type variablesErrorBuild struct {
	db.Build

	err error
}

func (b variablesErrorBuild) Variables(lager.Logger, creds.Secrets, creds.VarSourcePool) (vars.Variables, error) {
	return nil, b.err
}

// A stepper factory hands out a closure and keeps no record of having done so,
// so the number of builds it was asked about is only observable from outside.
type countingStepperFactory struct {
	StepperFactory

	stepperCalls int
}

func (factory *countingStepperFactory) StepperForBuild(build db.Build) (exec.Stepper, error) {
	factory.stepperCalls++
	return factory.StepperFactory.StepperForBuild(build)
}

var _ = Describe("Engine", func() {
	var (
		recordedCoreSteps *recordingCoreStepFactory
		stepperFactory    *countingStepperFactory

		globalSecrets creds.Secrets
		varSourcePool creds.VarSourcePool
	)

	BeforeEach(func() {
		recordedCoreSteps = new(recordingCoreStepFactory)
		stepperFactory = &countingStepperFactory{
			StepperFactory: NewStepperFactory(
				recordedCoreSteps,
				"http://example.com",
				newCheckRateLimiter(),
				nil,
				nil,
				nil,
				nil,
				nil,
			),
		}

		globalSecrets = &dummy.Secrets{StaticVariables: vars.StaticVariables{"foo": "bar"}}
		varSourcePool = creds.NewVarSourcePool(
			lagertest.NewTestLogger("var-source-pool"),
			creds.CredentialManagementConfig{},
			time.Minute,
			time.Minute,
			clock.NewClock(),
		)
		DeferCleanup(varSourcePool.Close)
	})

	Describe("NewBuild", func() {
		var (
			build     builds.Runnable
			engine    Engine
			realBuild db.Build
		)

		BeforeEach(func() {
			fixture := useEngineDB()
			_, _, _, realBuild = createEngineJobBuild(
				fixture,
				"some-team",
				atc.PipelineRef{
					Name:         "some-pipeline",
					InstanceVars: atc.InstanceVars{"branch": "master"},
				},
				atc.Config{Jobs: atc.JobConfigs{{Name: "some-job"}}},
				"some-user",
			)
			engine = NewEngine(stepperFactory, globalSecrets, varSourcePool, nil)
		})

		JustBeforeEach(func() {
			build = engine.NewBuild(realBuild)
		})

		It("returns a build", func() {
			Expect(build).NotTo(BeNil())
		})
	})

	Describe("Run", func() {
		var (
			fixture   *engineDBFixture
			resource  db.Resource
			realBuild db.Build
			recorder  *eventRecordingBuild
			dbBuild   db.Build

			plan       atc.Plan
			prepareRow func()

			engineBuild    builds.Runnable
			stepPods       *scriptedStepPods
			release        chan bool
			trackedStates  *sync.Map
			waitGroup      *sync.WaitGroup
			lostExecutions LostExecutionCloser
			childRuns      *scriptedChildRuns

			logger lager.Logger
			ctx    context.Context
		)

		// A released advisory lock can be taken again; a leaked one cannot.
		expectTrackingLockReleased := func() {
			GinkgoHelper()

			acquired, ok, err := fixture.LockFactory.Acquire(
				lagertest.NewTestLogger("build-tracking-lock"),
				lock.NewBuildTrackingLockID(realBuild.ID()),
			)
			Expect(err).NotTo(HaveOccurred())
			Expect(ok).To(BeTrue())
			Expect(acquired.Release()).To(Succeed())
		}

		// The check build the resource itself creates is already started and
		// already named "check", which is what the engine branches on.
		useCheckBuild := func() {
			GinkgoHelper()

			var found bool
			var err error
			realBuild, found, err = resource.CreateBuild(context.Background(), false, plan)
			Expect(err).NotTo(HaveOccurred())
			Expect(found).To(BeTrue())
			Expect(realBuild.Name()).To(Equal(db.CheckBuildName))

			recorder = &eventRecordingBuild{Build: realBuild}
			dbBuild = recorder
			prepareRow = func() {}
		}

		BeforeEach(func() {
			logger = lagertest.NewTestLogger("test")
			ctx = context.Background()

			fixture = useEngineDB()
			var pipeline db.Pipeline
			_, pipeline, _, realBuild = createEngineJobBuild(
				fixture,
				"some-team",
				atc.PipelineRef{Name: "some-pipeline"},
				atc.Config{
					Jobs: atc.JobConfigs{{Name: "some-job"}},
					Resources: atc.ResourceConfigs{{
						Name: "some-resource", Type: dbtest.BaseResourceType,
						Source: atc.Source{"some": "source"},
					}},
				},
				"some-user",
			)

			var found bool
			var err error
			resource, found, err = pipeline.Resource("some-resource")
			Expect(err).NotTo(HaveOccurred())
			Expect(found).To(BeTrue())

			recorder = &eventRecordingBuild{Build: realBuild}
			dbBuild = recorder

			plan = atc.Plan{
				ID: "build-plan",
				LoadVar: &atc.LoadVarPlan{
					Name: "some-var",
					File: "some-file.yml",
				},
			}
			prepareRow = func() {
				started, err := realBuild.Start(plan)
				Expect(err).NotTo(HaveOccurred())
				Expect(started).To(BeTrue())
				Expect(realBuild.Reload()).To(BeTrue())
			}

			release = make(chan bool)
			trackedStates = new(sync.Map)
			waitGroup = new(sync.WaitGroup)
			stepPods = new(scriptedStepPods)
			lostExecutions = nil
			childRuns = nil
		})

		JustBeforeEach(func() {
			prepareRow()

			engineBuild = NewBuild(
				dbBuild,
				stepperFactory,
				globalSecrets,
				varSourcePool,
				release,
				trackedStates,
				waitGroup,
				stepPods,
			)
			if lostExecutions != nil {
				SetLostExecutions(engineBuild, lostExecutions)
			}
			if childRuns != nil {
				SetChildRuns(engineBuild, childRuns)
			}

			engineBuild.Run(lagerctx.NewContext(ctx, logger))
		})

		Context("when acquiring the lock succeeds", func() {
			Context("when the build is running", func() {
				Context("when listening for aborts succeeds", func() {
					var aborts *abortListenerRecordingBuild

					BeforeEach(func() {
						aborts = &abortListenerRecordingBuild{Build: recorder}
						dbBuild = aborts
					})

					Context("when converting the plan to a step succeeds", func() {
						var fakeStep *scriptedStep

						BeforeEach(func() {
							fakeStep = new(scriptedStep)
							recordedCoreSteps.steps = map[string]exec.Step{"load_var": fakeStep}
						})

						It("releases the lock", func() {
							waitGroup.Wait()
							expectTrackingLockReleased()
						})

						It("unlistens the abort signal", func() {
							waitGroup.Wait()
							Expect(aborts.unlistened).To(BeTrue())
						})

						It("constructs a step from the build's plan", func() {
							waitGroup.Wait()
							Expect(recordedCoreSteps.callCount("load_var")).To(Equal(1))
							stepPlan, _, _ := recordedCoreSteps.argsForCall("load_var", 0)
							Expect(stepPlan).To(Equal(plan))
							Expect(stepPlan).To(Equal(realBuild.PrivatePlan()))
						})

						Context("when getting the build vars succeeds", func() {
							var invokedState chan exec.RunState

							BeforeEach(func() {
								invokedState = make(chan exec.RunState, 1)
								fakeStep.RunStub = func(ctx context.Context, state exec.RunState) (bool, error) {
									invokedState <- state
									return true, nil
								}
							})

							It("runs the step with the build variables", func() {
								state := <-invokedState

								val, found, err := state.Get(vars.Reference{Path: "foo"})
								Expect(err).ToNot(HaveOccurred())
								Expect(found).To(BeTrue())
								Expect(val).To(Equal("bar"))
							})

							Context("when the build is released", func() {
								BeforeEach(func() {
									readyToRelease := make(chan bool)

									go func() {
										<-readyToRelease
										release <- true
									}()

									fakeStep.RunStub = func(context.Context, exec.RunState) (bool, error) {
										close(readyToRelease)
										<-time.After(time.Hour)
										return true, nil
									}
								})

								Context("when this is a job build", func() {
									It("does not finish the build, leaving it running for the next web to resume", func() {
										waitGroup.Wait()
										Expect(realBuild.Reload()).To(BeTrue())
										Expect(realBuild.Status()).To(Equal(db.BuildStatusStarted))
									})
								})

								Context("when this is a check build", func() {
									BeforeEach(useCheckBuild)

									It("finishes the build as errored so in-flight check tracking is cleared", func() {
										waitGroup.Wait()
										Expect(realBuild.Reload()).To(BeTrue())
										Expect(realBuild.Status()).To(Equal(db.BuildStatusErrored))
									})

									It("saves an error event explaining the drain", func() {
										waitGroup.Wait()
										Expect(recorder.events).To(HaveLen(1))
										ev := recorder.events[0]
										Expect(ev.EventType()).To(Equal(event.EventTypeError))
										Expect(ev.(event.Error).Message).To(Equal("build released during drain"))
									})
								})
							})

							Context("when the build is aborted", func() {
								var aborted chan error

								BeforeEach(func() {
									readyToAbort := make(chan bool)
									aborted = make(chan error, 1)

									go func() {
										<-readyToAbort
										abortHandle, _, err := fixture.BuildFactory.Build(realBuild.ID())
										if err != nil {
											aborted <- err
											return
										}
										aborted <- abortHandle.MarkAsAborted()
									}()

									fakeStep.RunStub = func(ctx context.Context, _ exec.RunState) (bool, error) {
										close(readyToAbort)
										select {
										case <-ctx.Done():
										case <-time.After(10 * time.Second):
										}
										return true, nil
									}
								})

								It("cancels the context given to the step", func() {
									waitGroup.Wait()
									Expect(<-aborted).NotTo(HaveOccurred())
									stepCtx, _ := fakeStep.RunArgsForCall(0)
									Expect(stepCtx.Done()).To(BeClosed())
								})
							})

							// The abort signal only fires for aborts that
							// happen after the listener is registered, so a
							// build aborted while no web was tracking it —
							// across a restart, or a re-track after a
							// retriable step error — is only discoverable
							// from the flag on the row.
							Context("when the build was aborted before tracking began", func() {
								BeforeEach(func() {
									startRow := prepareRow
									prepareRow = func() {
										startRow()

										abortHandle, found, err := fixture.BuildFactory.Build(realBuild.ID())
										Expect(err).NotTo(HaveOccurred())
										Expect(found).To(BeTrue())
										Expect(abortHandle.MarkAsAborted()).To(Succeed())
									}

									fakeStep.RunStub = func(ctx context.Context, _ exec.RunState) (bool, error) {
										select {
										case <-ctx.Done():
											return false, ctx.Err()
										case <-time.After(10 * time.Second):
										}
										return true, nil
									}
								})

								It("cancels the context given to the step", func() {
									waitGroup.Wait()
									stepCtx, _ := fakeStep.RunArgsForCall(0)
									Expect(stepCtx.Done()).To(BeClosed())
								})

								It("finishes the build as aborted", func() {
									waitGroup.Wait()
									Expect(realBuild.Reload()).To(BeTrue())
									Expect(realBuild.Status()).To(Equal(db.BuildStatusAborted))
								})
							})

							// NotifySignal coalesces, so a wake-up says only
							// that something changed. One that turns out not
							// to be an abort — a listener reconnect, say —
							// must not cost the build every abort after it.
							Context("when a wake-up that is not an abort arrives first", func() {
								BeforeEach(func() {
									fakeStep.RunStub = func(ctx context.Context, _ exec.RunState) (bool, error) {
										defer GinkgoRecover()

										readsBefore := aborts.flagReadCount()
										aborts.abortSignal().Signal()
										Eventually(aborts.flagReadCount).Should(BeNumerically(">", readsBefore))

										abortHandle, found, err := fixture.BuildFactory.Build(realBuild.ID())
										Expect(err).NotTo(HaveOccurred())
										Expect(found).To(BeTrue())
										Expect(abortHandle.MarkAsAborted()).To(Succeed())

										select {
										case <-ctx.Done():
											return false, ctx.Err()
										case <-time.After(10 * time.Second):
										}
										return true, nil
									}
								})

								It("still cancels the context given to the step", func() {
									waitGroup.Wait()
									stepCtx, _ := fakeStep.RunArgsForCall(0)
									Expect(stepCtx.Done()).To(BeClosed())
								})
							})

							Context("when the build finishes successfully", func() {
								BeforeEach(func() {
									fakeStep.RunReturns(true, nil)
								})

								It("finishes the build", func() {
									waitGroup.Wait()
									Expect(realBuild.Reload()).To(BeTrue())
									Expect(realBuild.Status()).To(Equal(db.BuildStatusSucceeded))
								})
							})

							// A Run build's finish waits for its captures to
							// publish. Leaving the build to the tracker would
							// run its plan again, and a producer whose capture
							// is already publishing cannot be admitted twice.
							Context("when the finish waits on Run output", func() {
								var pending *pendingOutputBuild

								BeforeEach(func() {
									restore := SetRunOutputPendingInterval(10 * time.Millisecond)
									DeferCleanup(restore)
									fakeStep.RunReturns(true, nil)
									pending = &pendingOutputBuild{Build: aborts, answers: []error{atc.ErrRunOutputPending, atc.ErrRunOutputPending}}
									dbBuild = pending
								})

								It("asks again with the same status instead of running the plan again", func() {
									waitGroup.Wait()
									Expect(fakeStep.RunCallCount()).To(Equal(1))
									Expect(pending.finishes()).To(Equal([]db.BuildStatus{db.BuildStatusSucceeded, db.BuildStatusSucceeded, db.BuildStatusSucceeded}))
									Expect(realBuild.Reload()).To(BeTrue())
									Expect(realBuild.Status()).To(Equal(db.BuildStatusSucceeded))
								})

								It("holds the tracking lock until the finish lands", func() {
									waitGroup.Wait()
									expectTrackingLockReleased()
								})

								Context("when the output can no longer be published", func() {
									BeforeEach(func() {
										pending.answers = []error{atc.ErrRunOutputPending, atc.ErrRunOutputLost}
									})

									It("errors the build and says why", func() {
										waitGroup.Wait()
										Expect(pending.finishes()).To(Equal([]db.BuildStatus{db.BuildStatusSucceeded, db.BuildStatusSucceeded, db.BuildStatusErrored}))
										Expect(realBuild.Reload()).To(BeTrue())
										Expect(realBuild.Status()).To(Equal(db.BuildStatusErrored))
										Expect(recorder.events).To(ContainElement(BeAssignableToTypeOf(event.Error{})))
									})
								})

								Context("when the build is aborted while it waits", func() {
									BeforeEach(func() {
										pending.answers = []error{atc.ErrRunOutputPending, atc.ErrRunOutputPending}
										pending.onFinish = func(n int) {
											if n == 1 {
												defer GinkgoRecover()
												abortHandle, _, err := fixture.BuildFactory.Build(realBuild.ID())
												Expect(err).NotTo(HaveOccurred())
												Expect(abortHandle.MarkAsAborted()).To(Succeed())
											}
										}
									})

									It("finishes it aborted and leaves the rest to its build closure", func() {
										waitGroup.Wait()
										Expect(pending.finishes()).To(Equal([]db.BuildStatus{db.BuildStatusSucceeded, db.BuildStatusAborted}))
									})
								})

								// An execution with no closure is closed only by
								// a step that reattaches to it, which waiting
								// never does: the tracker runs the plan again.
								Context("when an execution has no closure once the captures settle", func() {
									BeforeEach(func() {
										pending.answers = []error{atc.ErrRunOutputPending, atc.ErrRunExecutionOpen}
									})

									It("leaves the build started for the tracker", func() {
										waitGroup.Wait()
										Expect(pending.finishes()).To(HaveLen(2))
										Expect(realBuild.Reload()).To(BeTrue())
										Expect(realBuild.Status()).To(Equal(db.BuildStatusStarted))
									})

									It("releases the tracking lock", func() {
										waitGroup.Wait()
										expectTrackingLockReleased()
									})
								})

								// The web asks whether the executions the build
								// ended over are lost with their node, and closes
								// those that are (ADR-0017).
								Context("when the build errored over an execution with no closure, and the web can ask whether it is lost", func() {
									var closer *scriptedLostExecutions
									unresolved := fmt.Errorf("running the task: %w", fmt.Errorf("%w: %w: the pod is gone",
										runtime.ErrExactOutcomeUnresolved, errors.New("no launcher record")))
									spot := atc.BuildInterruption{Reason: "preempted", Pod: "task-abc", Node: "spot-1", CommandStarted: true}

									BeforeEach(func() {
										fakeStep.RunReturns(false, unresolved)
										pending.answers = []error{atc.ErrRunExecutionOpen}
										closer = &scriptedLostExecutions{closed: db.ClosedLostRunExecutions{
											Lost: []db.LostRunExecution{{Interruption: spot, PodKnownDead: true, Ledger: "node spot-1 is gone"}},
										}}
										lostExecutions = closer
									})

									It("closes the lost execution and finishes the build by its interruption, without running the plan again", func() {
										waitGroup.Wait()
										Expect(fakeStep.RunCallCount()).To(Equal(1))
										Expect(closer.asked()).To(Equal([]int{realBuild.ID()}))
										Expect(realBuild.Reload()).To(BeTrue())
										Expect(realBuild.Status()).To(Equal(db.BuildStatusErrored))
										Expect(realBuild.Interruption()).To(Equal(&spot))
									})

									It("says in the build's log what the execution was lost with", func() {
										waitGroup.Wait()
										Expect(recorder.events).To(ContainElement(WithTransform(func(e atc.Event) string {
											if said, ok := e.(event.Error); ok {
												return said.Message
											}
											return ""
										}, ContainSubstring("lost with node spot-1 (preempted): node spot-1 is gone; it is recorded lost and is never run again"))))
									})

									Context("when the execution's pod was not shown dead", func() {
										BeforeEach(func() {
											closer.closed.Lost[0].PodKnownDead = false
										})

										It("finishes the build as one whose lost run may be alive", func() {
											waitGroup.Wait()
											Expect(realBuild.Reload()).To(BeTrue())
											Expect(realBuild.Interruption()).NotTo(BeNil())
											Expect(realBuild.Interruption().LostRunMayBeAlive).To(BeTrue())
										})
									})

									Context("when the build also errored for a reason of its own", func() {
										BeforeEach(func() {
											fakeStep.RunReturns(false, errors.Join(unresolved, errors.New("nope")))
										})

										It("closes the lost execution but finishes the build errored like any other", func() {
											waitGroup.Wait()
											Expect(closer.asked()).To(HaveLen(1))
											Expect(realBuild.Reload()).To(BeTrue())
											Expect(realBuild.Status()).To(Equal(db.BuildStatusErrored))
											Expect(realBuild.Interruption()).To(BeNil())
										})

										Context("and the lost execution's pod was not shown dead", func() {
											BeforeEach(func() {
												closer.closed.Lost[0].PodKnownDead = false
											})

											It("is not a build ended by the interruption, and still says a lost run of it may be alive", func() {
												waitGroup.Wait()
												Expect(realBuild.Reload()).To(BeTrue())
												Expect(realBuild.Status()).To(Equal(db.BuildStatusErrored))
												Expect(realBuild.Interruption()).To(BeNil())
												var alive bool
												Expect(fixture.Conn.QueryRow(`SELECT lost_run_may_be_alive FROM builds WHERE id = $1`, realBuild.ID()).Scan(&alive)).To(Succeed())
												Expect(alive).To(BeTrue())
											})
										})
									})

									Context("when a web before this one closed another execution of the build with its pod not shown dead", func() {
										BeforeEach(func() {
											closer.closed.Lost = []db.LostRunExecution{
												{Interruption: atc.BuildInterruption{Reason: "node_lost", Pod: "task-old", Node: "spot-0", CommandStarted: true},
													PodKnownDead: false, Ledger: "not asked"},
												closer.closed.Lost[0],
											}
										})

										It("finishes the build as one whose lost run may be alive", func() {
											waitGroup.Wait()
											Expect(realBuild.Reload()).To(BeTrue())
											Expect(realBuild.Interruption()).NotTo(BeNil())
											Expect(realBuild.Interruption().LostRunMayBeAlive).To(BeTrue())
										})
									})

									Context("when a step that was run again said its lost execution may be alive, beside the unresolved one", func() {
										BeforeEach(func() {
											replayed := runtime.NewInterruptionError(
												runtime.Interruption{Reason: runtime.InterruptionNodeLost, Pod: "task-old", Node: "spot-0", CommandStarted: true},
												fmt.Errorf("its exact execution is recorded lost: %w", runtime.ErrEarlierRunMayBeAlive))
											fakeStep.RunReturns(false, errors.Join(replayed, unresolved))
										})

										It("finishes the build as one whose lost run may be alive, though this asking closed only the dead one", func() {
											waitGroup.Wait()
											Expect(realBuild.Reload()).To(BeTrue())
											Expect(realBuild.Interruption()).NotTo(BeNil())
											Expect(realBuild.Interruption().LostRunMayBeAlive).To(BeTrue())
										})
									})

									// Asking can take two minutes an execution. A
									// person who aborts the build meanwhile gets an
									// aborted build, not one ended by an interruption
									// whose Run is then admitted again.
									Context("when the build is aborted while the web is asking", func() {
										abort := func() {
											defer GinkgoRecover()
											handle, _, err := fixture.BuildFactory.Build(realBuild.ID())
											Expect(err).NotTo(HaveOccurred())
											Expect(handle.MarkAsAborted()).To(Succeed())
										}

										Context("and the asking then closes the execution as lost", func() {
											BeforeEach(func() {
												closer.during = func(context.Context) { abort() }
												pending.answers = []error{atc.ErrRunExecutionOpen}
											})

											It("finishes the build aborted, with no interruption recorded", func() {
												waitGroup.Wait()
												Expect(pending.finishes()).To(Equal([]db.BuildStatus{db.BuildStatusErrored, db.BuildStatusAborted}))
												Expect(realBuild.Reload()).To(BeTrue())
												Expect(realBuild.Status()).To(Equal(db.BuildStatusAborted))
												Expect(realBuild.Interruption()).To(BeNil())
											})
										})

										Context("and the asking is still waiting", func() {
											var stopped chan struct{}

											BeforeEach(func() {
												restore := SetLostExecutionsAbortInterval(10 * time.Millisecond)
												DeferCleanup(restore)
												stopped = make(chan struct{})
												closer.during = func(ctx context.Context) {
													abort()
													select {
													case <-ctx.Done():
														close(stopped)
													case <-time.After(30 * time.Second):
													}
												}
												closer.closed = db.ClosedLostRunExecutions{Open: 1}
											})

											It("stops the wait and takes the aborted finish", func() {
												waitGroup.Wait()
												Expect(stopped).To(BeClosed())
												Expect(pending.finishes()).To(Equal([]db.BuildStatus{db.BuildStatusErrored, db.BuildStatusAborted}))
											})
										})
									})

									Context("when every open execution turned out to have an outcome on its node, and none is lost", func() {
										BeforeEach(func() {
											closer.closed = db.ClosedLostRunExecutions{Retained: 1}
										})

										It("does not finish the build over an outcome its step never took: it is left for the tracker to run the plan again", func() {
											waitGroup.Wait()
											Expect(closer.asked()).To(HaveLen(1))
											Expect(pending.finishes()).To(HaveLen(1))
											Expect(realBuild.Reload()).To(BeTrue())
											Expect(realBuild.Status()).To(Equal(db.BuildStatusStarted))
										})
									})

									Context("when an execution is still open after the web asked", func() {
										BeforeEach(func() {
											closer.closed = db.ClosedLostRunExecutions{Open: 1}
										})

										It("leaves the build started for the tracker, and asks once", func() {
											waitGroup.Wait()
											Expect(closer.asked()).To(HaveLen(1))
											Expect(pending.finishes()).To(HaveLen(1))
											Expect(realBuild.Reload()).To(BeTrue())
											Expect(realBuild.Status()).To(Equal(db.BuildStatusStarted))
										})
									})

									Context("when the web cannot ask", func() {
										BeforeEach(func() {
											closer.err = errors.New("the database is away")
										})

										It("leaves the build started for the tracker", func() {
											waitGroup.Wait()
											Expect(realBuild.Reload()).To(BeTrue())
											Expect(realBuild.Status()).To(Equal(db.BuildStatusStarted))
										})
									})
								})

								// The plan can end succeeded or failed over an
								// execution with no closure: a `try` or a
								// `timeout` swallowed its step's error, or a
								// fail-fast sibling of a failed step was
								// cancelled before it reattached. Nothing closes
								// it while the plan is run again and again.
								Context("when the build did not error, over an execution with no closure, and the web can ask whether it is lost", func() {
									var closer *scriptedLostExecutions
									spot := atc.BuildInterruption{Reason: "preempted", Pod: "task-abc", Node: "spot-1", CommandStarted: true}

									BeforeEach(func() {
										pending.answers = []error{atc.ErrRunExecutionOpen}
										closer = &scriptedLostExecutions{closed: db.ClosedLostRunExecutions{
											Lost: []db.LostRunExecution{{Interruption: spot, PodKnownDead: true, Ledger: "node spot-1 is gone"}},
										}}
										lostExecutions = closer
									})

									It("closes the lost execution and finishes the build succeeded, as its plan ended, with no interruption", func() {
										waitGroup.Wait()
										Expect(fakeStep.RunCallCount()).To(Equal(1))
										Expect(closer.asked()).To(Equal([]int{realBuild.ID()}))
										Expect(pending.finishes()).To(Equal([]db.BuildStatus{db.BuildStatusSucceeded, db.BuildStatusSucceeded}))
										Expect(realBuild.Reload()).To(BeTrue())
										Expect(realBuild.Status()).To(Equal(db.BuildStatusSucceeded))
										Expect(realBuild.Interruption()).To(BeNil())
										Expect(realBuild.LostRunMayBeAlive()).To(BeFalse())
									})

									Context("and its plan ended failed", func() {
										BeforeEach(func() {
											fakeStep.RunReturns(false, nil)
										})

										It("closes the lost execution and finishes the build failed", func() {
											waitGroup.Wait()
											Expect(closer.asked()).To(HaveLen(1))
											Expect(realBuild.Reload()).To(BeTrue())
											Expect(realBuild.Status()).To(Equal(db.BuildStatusFailed))
											Expect(realBuild.Interruption()).To(BeNil())
										})
									})

									Context("and the lost execution's pod was not shown dead", func() {
										BeforeEach(func() {
											closer.closed.Lost[0].PodKnownDead = false
										})

										It("finishes the build as its plan ended, and says on its row that a lost run of it may be alive", func() {
											waitGroup.Wait()
											Expect(realBuild.Reload()).To(BeTrue())
											Expect(realBuild.Status()).To(Equal(db.BuildStatusSucceeded))
											Expect(realBuild.LostRunMayBeAlive()).To(BeTrue())
										})
									})

									Context("and the execution turned out to have an outcome on its node", func() {
										BeforeEach(func() {
											closer.closed = db.ClosedLostRunExecutions{Retained: 1}
										})

										It("leaves the build started: the plan is run again and its step takes the outcome", func() {
											waitGroup.Wait()
											Expect(pending.finishes()).To(HaveLen(1))
											Expect(realBuild.Reload()).To(BeTrue())
											Expect(realBuild.Status()).To(Equal(db.BuildStatusStarted))
										})
									})

									Context("and the execution is still open after the web asked", func() {
										BeforeEach(func() {
											closer.closed = db.ClosedLostRunExecutions{Open: 1}
										})

										It("leaves the build started for the tracker", func() {
											waitGroup.Wait()
											Expect(closer.asked()).To(HaveLen(1))
											Expect(realBuild.Reload()).To(BeTrue())
											Expect(realBuild.Status()).To(Equal(db.BuildStatusStarted))
										})
									})
								})

								// A step run again over an execution whose
								// outcome its Run recorded, on a node that is
								// gone, ends by the loss of the node: what it
								// left there is gone. Its command was not lost.
								// The build is one an interruption ended only
								// when an execution of it is lost.
								Context("when the plan ended on a step run again over a recorded success whose node is gone", func() {
									var closer *scriptedLostExecutions
									spot := atc.BuildInterruption{Reason: "preempted", Pod: "task-abc", Node: "spot-1", CommandStarted: true}

									BeforeEach(func() {
										fakeStep.RunReturns(false, fmt.Errorf("running the task: %w", runtime.NewInterruptionError(
											runtime.Interruption{Reason: runtime.InterruptionNodeLost, Node: "spot-1", CommandStarted: true},
											&runtime.RecordedOutcomeError{ExitStatus: 0, Node: "spot-1", Cause: "node spot-1 is gone"})))
										pending.answers = nil
										closer = &scriptedLostExecutions{}
										lostExecutions = closer
									})

									Context("and every execution of the build has a recorded outcome", func() {
										It("finishes the build errored for a reason of its own, with no interruption recorded", func() {
											waitGroup.Wait()
											Expect(closer.asked()).To(Equal([]int{realBuild.ID()}))
											Expect(pending.finishes()).To(Equal([]db.BuildStatus{db.BuildStatusErrored}))
											Expect(realBuild.Reload()).To(BeTrue())
											Expect(realBuild.Status()).To(Equal(db.BuildStatusErrored))
											Expect(realBuild.Interruption()).To(BeNil())
										})

										It("says so in the build's log", func() {
											waitGroup.Wait()
											Expect(recorder.events).To(ContainElement(WithTransform(func(e atc.Event) string {
												if said, ok := e.(event.Error); ok {
													return said.Message
												}
												return ""
											}, ContainSubstring("every exact execution of this build has a recorded outcome and none is lost"))))
										})
									})

									Context("and the web has nobody to ask about the build's executions", func() {
										BeforeEach(func() {
											lostExecutions = nil
										})

										It("does not take the interruption on the step's word", func() {
											waitGroup.Wait()
											Expect(realBuild.Reload()).To(BeTrue())
											Expect(realBuild.Status()).To(Equal(db.BuildStatusErrored))
											Expect(realBuild.Interruption()).To(BeNil())
										})
									})

									Context("and another execution of the build is closed as lost", func() {
										BeforeEach(func() {
											closer.closed = db.ClosedLostRunExecutions{
												Lost: []db.LostRunExecution{{Interruption: spot, PodKnownDead: true, Ledger: "node spot-1 is gone"}},
											}
										})

										It("finishes the build by the interruption, asking once", func() {
											waitGroup.Wait()
											Expect(closer.asked()).To(HaveLen(1))
											Expect(realBuild.Reload()).To(BeTrue())
											Expect(realBuild.Status()).To(Equal(db.BuildStatusErrored))
											Expect(realBuild.Interruption()).NotTo(BeNil())
											Expect(realBuild.Interruption().Node).To(Equal("spot-1"))
										})
									})

									Context("and an execution of the build is still open", func() {
										BeforeEach(func() {
											closer.closed = db.ClosedLostRunExecutions{Open: 1}
										})

										It("leaves the build started for the tracker", func() {
											waitGroup.Wait()
											Expect(pending.finishes()).To(BeEmpty())
											Expect(realBuild.Reload()).To(BeTrue())
											Expect(realBuild.Status()).To(Equal(db.BuildStatusStarted))
										})
									})

									Context("and an open execution turned out to have an outcome its step never took", func() {
										BeforeEach(func() {
											closer.closed = db.ClosedLostRunExecutions{Retained: 1}
										})

										It("leaves the build started, so that the plan is run again and takes it", func() {
											waitGroup.Wait()
											Expect(pending.finishes()).To(BeEmpty())
											Expect(realBuild.Reload()).To(BeTrue())
											Expect(realBuild.Status()).To(Equal(db.BuildStatusStarted))
										})
									})
								})

								Context("when the web drains while it waits", func() {
									BeforeEach(func() {
										pending.answers = []error{atc.ErrRunOutputPending}
										pending.onFinish = func(int) { close(release) }
									})

									It("leaves the build started for the next web", func() {
										waitGroup.Wait()
										Expect(pending.finishes()).To(HaveLen(1))
										Expect(realBuild.Reload()).To(BeTrue())
										Expect(realBuild.Status()).To(Equal(db.BuildStatusStarted))
									})
								})
							})

							// A lost run that may be alive is the build's word
							// whatever it ends as. It is written when a step
							// says it, not with the status.
							Context("when a step left a lost run that may be alive and the build ended for another reason", func() {
								stuck := runtime.NewInterruptionError(
									runtime.Interruption{Reason: runtime.InterruptionNodeLost, Pod: "task-abc", Node: "spot-1", CommandStarted: true},
									runtime.ErrEarlierRunMayBeAlive)

								saysMayBeAlive := func() bool {
									GinkgoHelper()
									var alive bool
									Expect(fixture.Conn.QueryRow(`SELECT lost_run_may_be_alive FROM builds WHERE id = $1`, realBuild.ID()).Scan(&alive)).To(Succeed())
									return alive
								}
								told := func(ok bool, err error) func(context.Context, exec.RunState) (bool, error) {
									return func(ctx context.Context, _ exec.RunState) (bool, error) {
										exec.NoteLostRunMayBeAlive(ctx)
										return ok, err
									}
								}

								Context("and it errored for a reason of its own beside it", func() {
									BeforeEach(func() {
										fakeStep.RunReturns(false, errors.Join(stuck, errors.New("nope")))
									})

									It("is errored like any other, not ended by the interruption, and says a lost run of it may be alive", func() {
										waitGroup.Wait()
										Expect(realBuild.Reload()).To(BeTrue())
										Expect(realBuild.Status()).To(Equal(db.BuildStatusErrored))
										Expect(realBuild.Interruption()).To(BeNil())
										Expect(saysMayBeAlive()).To(BeTrue())
									})
								})

								for _, ending := range []struct {
									as     string
									ok     bool
									err    error
									status db.BuildStatus
								}{
									{"failed", false, nil, db.BuildStatusFailed},
									// A try around a waited run_pipeline step.
									{"succeeded", true, nil, db.BuildStatusSucceeded},
									{"errored for a reason of its own", false, errors.New("nope"), db.BuildStatusErrored},
									{"was aborted", false, context.Canceled, db.BuildStatusAborted},
								} {
									Context("and it "+ending.as+", a step of it having been told of one and given no error of it", func() {
										BeforeEach(func() {
											fakeStep.RunStub = told(ending.ok, ending.err)
										})

										It("ends as it would have, and says a lost run of it may be alive", func() {
											waitGroup.Wait()
											Expect(realBuild.Reload()).To(BeTrue())
											Expect(realBuild.Status()).To(Equal(ending.status))
											Expect(realBuild.Interruption()).To(BeNil())
											Expect(saysMayBeAlive()).To(BeTrue())
										})
									})
								}

								// What the engine keeps of it in memory ends with
								// the web. A web that runs the build again reads
								// the row: the run that replays may find nothing
								// of what the one before it could not show dead.
								Context("and a web before this one had written it, and this one's run of the build ends on an interruption alone", func() {
									BeforeEach(func() {
										Expect(realBuild.NoteLostRunMayBeAlive()).To(Succeed())
										fakeStep.RunReturns(false, runtime.NewInterruptionError(
											runtime.Interruption{Reason: runtime.InterruptionNodeLost, Pod: "task-def", Node: "spot-2"},
											errors.New("pod interrupted: node_lost")))
									})

									It("is ended by the interruption as a build whose lost run may be alive, and is not rerun", func() {
										waitGroup.Wait()
										Expect(realBuild.Reload()).To(BeTrue())
										Expect(realBuild.Status()).To(Equal(db.BuildStatusErrored))
										Expect(realBuild.Interruption()).NotTo(BeNil())
										Expect(realBuild.Interruption().LostRunMayBeAlive).To(BeTrue())
										Expect(saysMayBeAlive()).To(BeTrue())
									})
								})

								Context("and a web before this one had written it, and an attempt of `attempts:` fails in this one's run of the build", func() {
									var attempt2 *scriptedStep

									BeforeEach(func() {
										Expect(realBuild.NoteLostRunMayBeAlive()).To(Succeed())
										attempt1 := new(scriptedStep)
										attempt1.RunReturns(false, nil)
										attempt2 = new(scriptedStep)
										attempt2.RunReturns(true, nil)
										plan := exec.RetryUnder([][]atc.PlanID{{"attempt-1"}, {"attempt-2"}}, attempt1, attempt2)
										fakeStep.RunStub = func(ctx context.Context, state exec.RunState) (bool, error) {
											return plan.Run(ctx, state)
										}
									})

									It("makes no further attempt: the row does not say which step left the run", func() {
										waitGroup.Wait()
										Expect(attempt2.RunCallCount()).To(BeZero())
										Expect(realBuild.Reload()).To(BeTrue())
										Expect(realBuild.Status()).To(Equal(db.BuildStatusFailed))
									})
								})

								// The write is made again until it lands: the
								// build may never reach a finish of this web's.
								Context("and the row could not be told when the step said so", func() {
									BeforeEach(func() {
										DeferCleanup(SetLostRunNoteRetry(5 * time.Millisecond))
										flaky := &flakyNoteBuild{Build: dbBuild}
										flaky.failures.Store(3)
										dbBuild = flaky
										written := make(chan struct{})
										fakeStep.RunStub = func(ctx context.Context, _ exec.RunState) (bool, error) {
											exec.NoteLostRunMayBeAlive(ctx)
											// The step is still running when the write
											// lands.
											deadline := time.After(5 * time.Second)
											for {
												var alive bool
												if fixture.Conn.QueryRow(`SELECT lost_run_may_be_alive FROM builds WHERE id = $1`, realBuild.ID()).Scan(&alive) == nil && alive {
													close(written)
													break
												}
												select {
												case <-deadline:
													return false, errors.New("the word was not written while the step ran")
												case <-time.After(5 * time.Millisecond):
												}
											}
											<-written
											return true, nil
										}
									})

									It("is told again until the write lands, while the step is still running", func() {
										waitGroup.Wait()
										Expect(realBuild.Reload()).To(BeTrue())
										Expect(realBuild.Status()).To(Equal(db.BuildStatusSucceeded))
										Expect(saysMayBeAlive()).To(BeTrue())
									})
								})

								// The last write is made as the web lets the build
								// go, and the web waits for it before it exits.
								Context("and the row cannot be told until the web lets the build go", func() {
									BeforeEach(func() {
										DeferCleanup(SetLostRunNoteRetry(time.Hour))
										dbBuild = &releasedNoteBuild{Build: dbBuild, release: release}
										fakeStep.RunStub = told(true, nil)
									})

									It("is waited for by a draining web, which leaves once the word is written", func() {
										drained := make(chan struct{})
										go func() {
											defer close(drained)
											waitGroup.Wait()
										}()
										Consistently(drained, 300*time.Millisecond).ShouldNot(BeClosed())
										Expect(saysMayBeAlive()).To(BeFalse())

										close(release)
										Eventually(drained, 5*time.Second).Should(BeClosed())
										Expect(saysMayBeAlive()).To(BeTrue())
										Expect(realBuild.Reload()).To(BeTrue())
										Expect(realBuild.Status()).To(Equal(db.BuildStatusStarted))
									})
								})

								// The web lets a build go without waiting for its
								// plan, which may say the word afterwards. Nothing
								// is left to wait for that write then: it is made
								// once, and the draining web is not made to wait
								// on a build it no longer tracks.
								Context("and a step says so after the web has let the build go, and the row cannot be told", func() {
									var (
										failing *failingNoteBuild
										said    chan struct{}
									)

									BeforeEach(func() {
										DeferCleanup(SetLostRunNoteRetry(time.Millisecond))
										failing = &failingNoteBuild{Build: dbBuild}
										dbBuild = failing
										said = make(chan struct{})
										time.AfterFunc(30*time.Millisecond, func() { close(release) })
										fakeStep.RunStub = func(ctx context.Context, _ exec.RunState) (bool, error) {
											defer close(said)
											<-release
											time.Sleep(100 * time.Millisecond)
											exec.NoteLostRunMayBeAlive(ctx)
											return true, nil
										}
									})

									It("makes the write once, and starts nothing the draining web would wait for", func() {
										Eventually(said, 5*time.Second).Should(BeClosed())
										waitGroup.Wait()
										Consistently(failing.writes.Load, 200*time.Millisecond, 10*time.Millisecond).Should(BeEquivalentTo(1))
									})
								})

								// of itself when it ends is asked for before
								// the build finishes.
								Context("and a waited run_pipeline step left a child run it asked to stop", func() {
									var (
										observed  atomic.Int32
										endsAfter int32
										end       exec.ChildRunStatus
									)

									leaves := func(ok bool, err error) func(context.Context, exec.RunState) (bool, error) {
										return func(ctx context.Context, _ exec.RunState) (bool, error) {
											exec.NoteStoppedChildRun(ctx, exec.StoppedChildRun{RunID: 42, Number: 7,
												Observe: func(context.Context) (exec.ChildRunStatus, error) {
													if n := observed.Add(1); endsAfter < 0 || n <= endsAfter {
														return exec.ChildRunStatus{RunID: 42, Number: 7, Status: atc.RunStatusRunning}, nil
													}
													return end, nil
												}})
											return ok, err
										}
									}
									word := &atc.RunInterruption{EndedOtherwise: true, LostRunMayBeAlive: true, NotRepeated: "a lost run could not be shown to have ended"}

									BeforeEach(func() {
										DeferCleanup(SetStoppedChildWait(2*time.Millisecond, 5*time.Second))
										observed.Store(0)
										endsAfter = 25
										end = exec.ChildRunStatus{RunID: 42, Number: 7, Status: atc.RunStatusAborted}
										fakeStep.RunStub = leaves(true, nil)
									})

									Context("which takes a while to stop and ends as any stopped run does", func() {
										It("waits for it, finishes as it would have, and says nothing of a lost run", func() {
											waitGroup.Wait()
											Expect(observed.Load()).To(BeNumerically(">", 25))
											Expect(realBuild.Reload()).To(BeTrue())
											Expect(realBuild.Status()).To(Equal(db.BuildStatusSucceeded))
											Expect(saysMayBeAlive()).To(BeFalse())
										})
									})

									for _, ending := range []struct {
										as     string
										ok     bool
										err    error
										status db.BuildStatus
									}{
										{"succeeded", true, nil, db.BuildStatusSucceeded},
										{"failed", false, nil, db.BuildStatusFailed},
										{"was aborted", false, context.Canceled, db.BuildStatusAborted},
									} {
										Context("which takes a while to stop and ends saying a lost run of it may be alive, in a build that "+ending.as, func() {
											BeforeEach(func() {
												end.Interruption = word
												fakeStep.RunStub = leaves(ending.ok, ending.err)
											})

											It("waits for it, and says a lost run of the build may be alive", func() {
												waitGroup.Wait()
												Expect(realBuild.Reload()).To(BeTrue())
												Expect(realBuild.Status()).To(Equal(ending.status))
												Expect(saysMayBeAlive()).To(BeTrue())
											})
										})
									}

									Context("which has not ended when the build has waited as long as it waits", func() {
										BeforeEach(func() {
											DeferCleanup(SetStoppedChildWait(2*time.Millisecond, 60*time.Millisecond))
											endsAfter = -1
										})

										// The build has no record to say it by, and
										// its Run may be an interrupted one all the
										// same, by a sibling job: one admitted in its
										// place would call again beside the child.
										It("finishes as it would have, and its row says a run of it may be alive, so nothing is admitted in its Run's place", func() {
											waitGroup.Wait()
											Expect(realBuild.Reload()).To(BeTrue())
											Expect(realBuild.Status()).To(Equal(db.BuildStatusSucceeded))
											Expect(saysMayBeAlive()).To(BeTrue())
										})
									})

									Context("and the web drains while the build waits for it", func() {
										BeforeEach(func() {
											endsAfter = -1
											fakeStep.RunStub = func(ctx context.Context, state exec.RunState) (bool, error) {
												defer time.AfterFunc(30*time.Millisecond, func() { close(release) })
												return leaves(true, nil)(ctx, state)
											}
										})

										It("is left started for the next web, whose run of the plan attaches to the child again", func() {
											waitGroup.Wait()
											Expect(realBuild.Reload()).To(BeTrue())
											Expect(realBuild.Status()).To(Equal(db.BuildStatusStarted))
											Expect(saysMayBeAlive()).To(BeFalse())
										})
									})
								})

								Context("and no step of it was told of one", func() {
									BeforeEach(func() {
										fakeStep.RunReturns(true, nil)
									})

									It("says nothing", func() {
										waitGroup.Wait()
										Expect(saysMayBeAlive()).To(BeFalse())
									})
								})
							})

							Context("when the build finishes woefully", func() {
								BeforeEach(func() {
									fakeStep.RunReturns(false, nil)
								})

								It("finishes the build", func() {
									waitGroup.Wait()
									Expect(realBuild.Reload()).To(BeTrue())
									Expect(realBuild.Status()).To(Equal(db.BuildStatusFailed))
								})

								It("does not save an error event", func() {
									waitGroup.Wait()
									Expect(recorder.events).To(BeEmpty())
								})
							})

							Context("when the build finishes with error", func() {
								Context("when the error is not retryable", func() {
									BeforeEach(func() {
										fakeStep.RunReturns(false, errors.New("nope"))
									})

									It("finishes the build", func() {
										waitGroup.Wait()
										Expect(realBuild.Reload()).To(BeTrue())
										Expect(realBuild.Status()).To(Equal(db.BuildStatusErrored))
									})

									Context("on a normal (job) build", func() {
										// The step's own LogError wrapper surfaces the error
										// event (at the leaf origin); finish() must NOT emit a
										// second one at the build's root origin, which the UI
										// renders as a duplicate error message (review finding,
										// 2026-07-12).
										It("does not double-emit the error event", func() {
											waitGroup.Wait()
											Expect(recorder.events).To(BeEmpty())
										})
									})

									Context("on a check build (whose check step is not LogError-wrapped)", func() {
										BeforeEach(useCheckBuild)

										It("surfaces the error event so the check reason shows in the UI", func() {
											waitGroup.Wait()
											Expect(recorder.events).To(HaveLen(1))
											ev := recorder.events[0]
											Expect(ev.EventType()).To(Equal(event.EventTypeError))
											Expect(ev.(event.Error).Message).To(Equal("nope"))
										})

										// A check whose pod was lost with its node: the
										// event the engine emits itself carries what was lost.
										Context("when the check's pod was lost", func() {
											lost := runtime.Interruption{Reason: runtime.InterruptionNodeLost, Pod: "check-abc", Node: "spot-1"}

											BeforeEach(func() {
												fakeStep.RunReturns(false, fmt.Errorf("run check: %w",
													runtime.NewInterruptionError(lost, errors.New("pod interrupted: node_lost"))))
											})

											It("errors the build, states the loss and records it on the error event", func() {
												waitGroup.Wait()
												Expect(realBuild.Reload()).To(BeTrue())
												Expect(realBuild.Status()).To(Equal(db.BuildStatusErrored))
												Expect(recorder.events).To(HaveLen(1))
												errored := recorder.events[0].(event.Error)
												Expect(errored.Message).To(Equal(
													"the step's pod check-abc was lost: node spot-1 was lost; its command had not started (pod interrupted: node_lost)"))
												Expect(errored.Interruption).To(Equal(&event.Interruption{
													Reason: "node_lost", Pod: "check-abc", Node: "spot-1",
												}))
											})
										})

										// The engine emits this one itself, so it
										// redacts it as the step's delegate would.
										Context("when the message carries a credential the build interpolated", func() {
											BeforeEach(func() {
												fakeStep.RunStub = func(_ context.Context, state exec.RunState) (bool, error) {
													val, found, err := state.Get(vars.Reference{Path: "foo"})
													Expect(err).NotTo(HaveOccurred())
													Expect(found).To(BeTrue())
													return false, fmt.Errorf("check refused with %s", val)
												}
											})

											It("redacts it from the error event", func() {
												waitGroup.Wait()
												Expect(recorder.events).To(HaveLen(1))
												Expect(recorder.events[0].(event.Error).Message).To(Equal("check refused with ((redacted))"))
											})

											Context("when secret redaction is disabled", func() {
												BeforeEach(func() {
													was := atc.DisableRedactSecrets
													atc.DisableRedactSecrets = true
													DeferCleanup(func() { atc.DisableRedactSecrets = was })
												})

												It("saves the message as it is", func() {
													waitGroup.Wait()
													Expect(recorder.events).To(HaveLen(1))
													Expect(recorder.events[0].(event.Error).Message).To(Equal("check refused with bar"))
												})
											})
										})
									})
								})

							})

							// A job's build that nothing but the loss of a step's pod
							// ended is finished by that interruption: it records
							// it and its rerun is created with the status.
							Context("when the build's step was lost with its node", func() {
								lost := runtime.Interruption{Reason: runtime.InterruptionPreempted, Pod: "task-abc", Node: "spot-1", CommandStarted: true}
								interrupted := func() error {
									return fmt.Errorf("run task: %w", runtime.NewInterruptionError(lost, errors.New("pod interrupted: preempted")))
								}

								pendingReruns := func() []db.Build {
									GinkgoHelper()
									job, found, err := realBuild.Job()
									Expect(err).NotTo(HaveOccurred())
									Expect(found).To(BeTrue())
									pending, err := job.GetPendingBuilds()
									Expect(err).NotTo(HaveOccurred())
									return pending
								}

								Context("and nothing else went wrong", func() {
									var created, refused float64

									BeforeEach(func() {
										fakeStep.RunReturns(false, interrupted())
										created, refused = rerunsCreated("preempted"), rerunsRefused("lost_run_may_be_alive")
									})

									It("counts the rerun by the interruption's reason, and no refusal", func() {
										waitGroup.Wait()
										Expect(rerunsCreated("preempted") - created).To(BeNumerically("==", 1))
										Expect(rerunsRefused("lost_run_may_be_alive") - refused).To(BeZero())
									})

									It("errors the build, records the interruption on it and reruns it", func() {
										waitGroup.Wait()
										Expect(realBuild.Reload()).To(BeTrue())
										Expect(realBuild.Status()).To(Equal(db.BuildStatusErrored))
										Expect(realBuild.Interruption()).To(Equal(&atc.BuildInterruption{
											Reason: "preempted", Pod: "task-abc", Node: "spot-1", CommandStarted: true,
										}))

										reruns := pendingReruns()
										Expect(reruns).To(HaveLen(1))
										Expect(reruns[0].Name()).To(Equal(realBuild.Name() + ".1"))
										Expect(reruns[0].RerunOf()).To(Equal(realBuild.ID()))
										Expect(reruns[0].InterruptedBuildID()).To(Equal(realBuild.ID()))
									})
								})

								// The rerun is a new build: its run_pipeline step
								// is a new call, and would admit a new child
								// beside one that was never seen to end.
								Context("and a waited run_pipeline step of it left a child run it asked to stop", func() {
									var ends atomic.Bool

									BeforeEach(func() {
										ends.Store(false)
										DeferCleanup(SetStoppedChildWait(2*time.Millisecond, 60*time.Millisecond))
										fakeStep.RunStub = func(ctx context.Context, _ exec.RunState) (bool, error) {
											exec.NoteStoppedChildRun(ctx, exec.StoppedChildRun{RunID: 42, Number: 7,
												Observe: func(context.Context) (exec.ChildRunStatus, error) {
													if ends.Load() {
														return exec.ChildRunStatus{RunID: 42, Number: 7, Status: atc.RunStatusAborted}, nil
													}
													return exec.ChildRunStatus{RunID: 42, Number: 7, Status: atc.RunStatusRunning}, nil
												}})
											return false, interrupted()
										}
									})

									Context("which was not seen to end when the build had waited as long as it waits", func() {
										It("errors the build, records the interruption, reruns nothing and says why, and says nothing of a lost run", func() {
											waitGroup.Wait()
											Expect(realBuild.Reload()).To(BeTrue())
											Expect(realBuild.Status()).To(Equal(db.BuildStatusErrored))
											Expect(realBuild.Interruption()).NotTo(BeNil())
											Expect(realBuild.Interruption().StoppedChildRunNotSeenToEnd).To(BeTrue())
											Expect(realBuild.Interruption().LostRunMayBeAlive).To(BeFalse())
											Expect(realBuild.LostRunMayBeAlive()).To(BeFalse())
											Expect(pendingReruns()).To(BeEmpty())
											var said string
											Expect(fixture.Conn.QueryRow(`
												SELECT payload::json->>'message' FROM build_events
												WHERE build_id = $1 AND type = 'error' ORDER BY event_id DESC LIMIT 1
											`, realBuild.ID()).Scan(&said)).To(Succeed())
											Expect(said).To(Equal("this build was lost with node spot-1 (preempted); it is not rerun automatically: " +
												"run #7, which a step of this build asked to stop, was not seen to end, " +
												"and its rerun would admit another run beside it"))
										})
									})

									Context("which the build saw end", func() {
										BeforeEach(func() {
											ends.Store(true)
										})

										It("reruns the build", func() {
											waitGroup.Wait()
											Expect(pendingReruns()).To(HaveLen(1))
										})
									})
								})

								// An observation is a request to the database, and
								// one that does not answer must not hold the build
								// past the time it waits, nor a web that drains.
								Context("and a waited run_pipeline step of it left a child run it asked to stop, whose observation does not answer until it is given up", func() {
									var finished chan struct{}

									BeforeEach(func() {
										fakeStep.RunStub = func(ctx context.Context, _ exec.RunState) (bool, error) {
											exec.NoteStoppedChildRun(ctx, exec.StoppedChildRun{RunID: 42, Number: 7,
												Observe: func(ctx context.Context) (exec.ChildRunStatus, error) {
													<-ctx.Done()
													return exec.ChildRunStatus{}, ctx.Err()
												}})
											return false, interrupted()
										}
									})

									JustBeforeEach(func() {
										finished = make(chan struct{})
										go func() {
											defer GinkgoRecover()
											waitGroup.Wait()
											close(finished)
										}()
									})

									Context("when the build has waited as long as it waits", func() {
										BeforeEach(func() {
											DeferCleanup(SetStoppedChildWait(2*time.Millisecond, 60*time.Millisecond))
										})

										It("gives the observation up and finishes the build as one whose child run was not seen to end", func() {
											Eventually(finished, 10*time.Second).Should(BeClosed())
											Expect(realBuild.Reload()).To(BeTrue())
											Expect(realBuild.Status()).To(Equal(db.BuildStatusErrored))
											Expect(realBuild.Interruption()).NotTo(BeNil())
											Expect(realBuild.Interruption().StoppedChildRunNotSeenToEnd).To(BeTrue())
											Expect(pendingReruns()).To(BeEmpty())
										})
									})

									Context("when the web lets the build go", func() {
										BeforeEach(func() {
											DeferCleanup(SetStoppedChildWait(2*time.Millisecond, time.Hour))
											run := fakeStep.RunStub
											fakeStep.RunStub = func(ctx context.Context, state exec.RunState) (bool, error) {
												defer time.AfterFunc(30*time.Millisecond, func() { close(release) })
												return run(ctx, state)
											}
										})

										It("gives the observation up and leaves the build started for the next web", func() {
											Eventually(finished, 10*time.Second).Should(BeClosed())
											Expect(realBuild.Reload()).To(BeTrue())
											Expect(realBuild.Status()).To(Equal(db.BuildStatusStarted))
											Expect(realBuild.Interruption()).To(BeNil())
										})
									})
								})

								// What a step left with the build in memory ends
								// with the web, and a plan run again does not
								// always reach the step that would leave it again:
								// a fail-fast in_parallel cancels it before it asks
								// the port for anything. The port's own record of
								// the build's calls does not depend on that.
								Context("and the port's record of the build's calls has a child run that was asked to stop, which no step of this run of the plan left with the build", func() {
									stopping := exec.ChildRunStatus{RunID: 42, Number: 7, Status: atc.RunStatusRunning, CancellationRequested: true}

									lastError := func() string {
										GinkgoHelper()
										var said string
										Expect(fixture.Conn.QueryRow(`
											SELECT payload::json->>'message' FROM build_events
											WHERE build_id = $1 AND type = 'error' ORDER BY event_id DESC LIMIT 1
										`, realBuild.ID()).Scan(&said)).To(Succeed())
										return said
									}

									BeforeEach(func() {
										DeferCleanup(SetStoppedChildWait(2*time.Millisecond, 60*time.Millisecond))
										fakeStep.RunReturns(false, interrupted())
										childRuns = &scriptedChildRuns{children: []exec.ChildRunStatus{stopping}}
									})

									Context("and has not ended when the build has waited as long as it waits", func() {
										It("asks as the build, reruns nothing and says why, and says nothing of a lost run", func() {
											waitGroup.Wait()
											Expect(childRuns.requests()[0].BuildID).To(Equal(realBuild.ID()))
											Expect(childRuns.requests()[0].Principal.Build).NotTo(BeNil())
											Expect(childRuns.requests()[0].Principal.Build.BuildID).To(Equal(realBuild.ID()))
											Expect(childRuns.requests()[0].Principal.Build.JobName).To(Equal("some-job"))
											Expect(realBuild.Reload()).To(BeTrue())
											Expect(realBuild.Status()).To(Equal(db.BuildStatusErrored))
											Expect(realBuild.Interruption()).NotTo(BeNil())
											Expect(realBuild.Interruption().StoppedChildRunNotSeenToEnd).To(BeTrue())
											Expect(realBuild.LostRunMayBeAlive()).To(BeFalse())
											Expect(pendingReruns()).To(BeEmpty())
											Expect(lastError()).To(Equal("this build was lost with node spot-1 (preempted); it is not rerun automatically: " +
												"run #7, which a step of this build asked to stop, was not seen to end, " +
												"and its rerun would admit another run beside it"))
										})
									})

									Context("and ends while the build waits", func() {
										BeforeEach(func() {
											childRuns.during = func(n int) {
												if n == 5 {
													ended := stopping
													ended.Status = atc.RunStatusAborted
													childRuns.set(ended)
												}
											}
										})

										It("waits for it and reruns the build", func() {
											waitGroup.Wait()
											Expect(len(childRuns.requests())).To(BeNumerically(">", 5))
											Expect(pendingReruns()).To(HaveLen(1))
											Expect(realBuild.LostRunMayBeAlive()).To(BeFalse())
										})
									})

									Context("and ended saying a lost run of it may be alive", func() {
										BeforeEach(func() {
											ended := stopping
											ended.Status = atc.RunStatusAborted
											ended.Interruption = &atc.RunInterruption{EndedOtherwise: true, LostRunMayBeAlive: true, NotRepeated: "a lost run could not be shown to have ended"}
											childRuns.set(ended)
										})

										It("says a lost run of the build may be alive, and reruns nothing", func() {
											waitGroup.Wait()
											Expect(realBuild.LostRunMayBeAlive()).To(BeTrue())
											Expect(pendingReruns()).To(BeEmpty())
										})
									})

									// A call that does not wait leaves its child
									// running by design, and it was never asked to
									// stop.
									Context("but the only child still running was never asked to stop", func() {
										BeforeEach(func() {
											running := stopping
											running.CancellationRequested = false
											childRuns.set(running)
										})

										It("reruns the build", func() {
											waitGroup.Wait()
											Expect(pendingReruns()).To(HaveLen(1))
										})
									})

									Context("and the port cannot be asked, however often", func() {
										BeforeEach(func() {
											childRuns.err = errors.New("the database is restarting")
										})

										It("reruns nothing and says the child runs could not be asked about, and says nothing of a lost run", func() {
											waitGroup.Wait()
											Expect(len(childRuns.requests())).To(BeNumerically(">", 1))
											Expect(realBuild.Reload()).To(BeTrue())
											Expect(realBuild.Status()).To(Equal(db.BuildStatusErrored))
											Expect(realBuild.LostRunMayBeAlive()).To(BeFalse())
											Expect(pendingReruns()).To(BeEmpty())
											Expect(lastError()).To(Equal("this build was lost with node spot-1 (preempted); it is not rerun automatically: " +
												"the child runs of this build's steps could not be asked about (the database is restarting), " +
												"and its rerun would admit another run beside it"))
										})
									})

									Context("and the web drains while the build waits for it", func() {
										BeforeEach(func() {
											DeferCleanup(SetStoppedChildWait(2*time.Millisecond, 5*time.Second))
											childRuns.during = func(n int) {
												if n == 3 {
													close(release)
												}
											}
										})

										It("is left started, and the next web waits for the same child though its plan leaves nothing with the build", func() {
											waitGroup.Wait()
											Expect(realBuild.Reload()).To(BeTrue())
											Expect(realBuild.Status()).To(Equal(db.BuildStatusStarted))
											Expect(pendingReruns()).To(BeEmpty())

											By("the next web runs the plan again")
											DeferCleanup(SetStoppedChildWait(2*time.Millisecond, 60*time.Millisecond))
											next := NewBuild(dbBuild, stepperFactory, globalSecrets, varSourcePool,
												make(chan bool), new(sync.Map), waitGroup, stepPods)
											SetChildRuns(next, &scriptedChildRuns{children: []exec.ChildRunStatus{stopping}})
											next.Run(lagerctx.NewContext(ctx, logger))
											waitGroup.Wait()
											Expect(realBuild.Reload()).To(BeTrue())
											Expect(realBuild.Status()).To(Equal(db.BuildStatusErrored))
											Expect(realBuild.Interruption().StoppedChildRunNotSeenToEnd).To(BeTrue())
											Expect(pendingReruns()).To(BeEmpty())
										})
									})
								})

								Context("and every step that errored was lost", func() {
									BeforeEach(func() {
										var all error
										all = multierror.Append(all, interrupted())
										all = multierror.Append(all, interrupted())
										fakeStep.RunReturns(false, all)
									})

									It("reruns the build", func() {
										waitGroup.Wait()
										Expect(pendingReruns()).To(HaveLen(1))
									})
								})

								Context("and another step errored for a reason of its own", func() {
									BeforeEach(func() {
										var mixed error
										mixed = multierror.Append(mixed, interrupted())
										mixed = multierror.Append(mixed, errors.New("nope"))
										fakeStep.RunReturns(false, mixed)
									})

									It("errors the build as any other, records no interruption and reruns nothing", func() {
										waitGroup.Wait()
										Expect(realBuild.Reload()).To(BeTrue())
										Expect(realBuild.Status()).To(Equal(db.BuildStatusErrored))
										Expect(realBuild.Interruption()).To(BeNil())
										Expect(pendingReruns()).To(BeEmpty())
									})
								})

								// The step's repeat was refused because the lost run's
								// pod had not ended: the node may still be running the
								// command, and the build is not run beside it either.
								Context("and the lost run may still be running its command", func() {
									var created, refused float64

									It("counts the refusal by why, and no rerun", func() {
										waitGroup.Wait()
										Expect(rerunsRefused("lost_run_may_be_alive") - refused).To(BeNumerically("==", 1))
										Expect(rerunsCreated("preempted") - created).To(BeZero())
									})

									BeforeEach(func() {
										created, refused = rerunsCreated("preempted"), rerunsRefused("lost_run_may_be_alive")
										runs := 0
										refused := exec.RepeatInterrupted(&scriptedStep{RunStub: func(context.Context, exec.RunState) (bool, error) {
											runs++
											if runs == 1 {
												return false, interrupted()
											}
											return false, fmt.Errorf("%w: %w: pod task-abc of the earlier run has not ended",
												runtime.ErrRepeatNotStarted, runtime.ErrEarlierRunMayBeAlive)
										}}, "task", unannouncedRepeats{})
										fakeStep.RunStub = func(ctx context.Context, state exec.RunState) (bool, error) {
											return refused.Run(ctx, state)
										}
									})

									It("errors the build, records the interruption, reruns nothing and says why", func() {
										waitGroup.Wait()
										Expect(realBuild.Reload()).To(BeTrue())
										Expect(realBuild.Status()).To(Equal(db.BuildStatusErrored))
										Expect(realBuild.Interruption()).NotTo(BeNil())
										Expect(pendingReruns()).To(BeEmpty())

										var said string
										Expect(fixture.Conn.QueryRow(`
											SELECT payload::json->>'message' FROM build_events
											WHERE build_id = $1 AND type = 'error' ORDER BY event_id DESC LIMIT 1
										`, realBuild.ID()).Scan(&said)).To(Succeed())
										Expect(said).To(Equal("this build was lost with node spot-1 (preempted); it is not rerun automatically: " +
											"a step's lost run could not be shown to have ended, and nothing is run beside a command that may still be running"))
									})
								})

								// The same refusal under a `try`, which swallows the
								// step's error. The build then ends by another step's
								// interruption, whose own run was shown dead, and that
								// error says nothing of the first: the build's record
								// of its lost runs does.
								Context("and an earlier step's lost run may still be running, its error swallowed by a try", func() {
									BeforeEach(func() {
										runs := 0
										refused := exec.Try(exec.RepeatInterrupted(&scriptedStep{RunStub: func(context.Context, exec.RunState) (bool, error) {
											runs++
											if runs == 1 {
												return false, interrupted()
											}
											return false, fmt.Errorf("%w: %w: pod task-abc of the earlier run has not ended",
												runtime.ErrRepeatNotStarted, runtime.ErrEarlierRunMayBeAlive)
										}}, "task", unannouncedRepeats{}))
										fakeStep.RunStub = func(ctx context.Context, state exec.RunState) (bool, error) {
											ok, err := refused.Run(ctx, state)
											Expect(err).NotTo(HaveOccurred())
											Expect(ok).To(BeTrue())
											return false, interrupted()
										}
									})

									It("errors the build, records the interruption and reruns nothing", func() {
										waitGroup.Wait()
										Expect(realBuild.Reload()).To(BeTrue())
										Expect(realBuild.Status()).To(Equal(db.BuildStatusErrored))
										Expect(realBuild.Interruption()).NotTo(BeNil())
										Expect(pendingReruns()).To(BeEmpty())
									})
								})

								// A step lost its run, and its repeat ended on an
								// ordinary error before it reached the runtime, so
								// nothing showed the lost run dead; a `try` swallowed
								// that error. The build then ends by another step's
								// interruption.
								Context("and an earlier step's lost run was never shown dead, its repeat's ordinary error swallowed by a try", func() {
									BeforeEach(func() {
										runs := 0
										unsettled := exec.Try(exec.RepeatInterrupted(&scriptedStep{RunStub: func(context.Context, exec.RunState) (bool, error) {
											runs++
											if runs == 1 {
												return false, &lossThatStaysAlive{error: interrupted()}
											}
											return false, errors.New("reading the task's config: input/output error")
										}}, "task", unannouncedRepeats{}))
										fakeStep.RunStub = func(ctx context.Context, state exec.RunState) (bool, error) {
											ok, err := unsettled.Run(ctx, state)
											Expect(err).NotTo(HaveOccurred())
											Expect(ok).To(BeTrue())
											return false, interrupted()
										}
									})

									It("errors the build, records the interruption and reruns nothing", func() {
										waitGroup.Wait()
										Expect(realBuild.Reload()).To(BeTrue())
										Expect(realBuild.Status()).To(Equal(db.BuildStatusErrored))
										Expect(realBuild.Interruption()).NotTo(BeNil())
										Expect(pendingReruns()).To(BeEmpty())
									})
								})

								// A web that restarted runs the build's plan from the
								// top, and the plan does not reach every step it reached
								// before. A step it does not reach looked for no pod, and
								// the pod a web before had made for it is still there. So
								// the build's pods are asked about, whatever the plan did.
								Context("in a build a web before this one had made containers for", func() {
									var handles map[atc.PlanID]string

									BeforeEach(func() {
										handles = map[atc.PlanID]string{}
										startRow := prepareRow
										prepareRow = func() {
											startRow()

											dbtest.Setup(fixture.Builder.WithWorker(dbtest.BaseWorker("engine-worker")))
											worker, found, err := fixture.WorkerFactory.GetWorker("engine-worker")
											Expect(err).NotTo(HaveOccurred())
											Expect(found).To(BeTrue())
											for _, plan := range []atc.PlanID{"lost-task", "unreached-task", "attempt-1", "attempt-1/image-get", "attempt-2", "sibling"} {
												container, err := worker.CreateContainer(
													db.NewBuildStepContainerOwner(realBuild.ID(), plan, realBuild.TeamID()),
													db.ContainerMetadata{Type: db.ContainerTypeTask},
												)
												Expect(err).NotTo(HaveOccurred())
												handles[plan] = container.Handle()
											}
										}
									})

									refusal := func() string {
										GinkgoHelper()
										var said string
										Expect(fixture.Conn.QueryRow(`
											SELECT payload::json->>'message' FROM build_events
											WHERE build_id = $1 AND type = 'error' ORDER BY event_id DESC LIMIT 1
										`, realBuild.ID()).Scan(&said)).To(Succeed())
										return said
									}

									loses := func() exec.Step {
										return exec.WithoutInterruptionRepeats(&scriptedStep{RunStub: func(context.Context, exec.RunState) (bool, error) {
											return false, interrupted()
										}})
									}

									// The review gate's case: with a limit, the in_parallel
									// stops scheduling when a step fails, and never runs the
									// step after it.
									Context("and a step of a limited fail-fast in_parallel was never scheduled, its pod from before still running", func() {
										var unreached *scriptedStep

										BeforeEach(func() {
											unreached = new(scriptedStep)
											plan := exec.InParallel([]exec.Step{loses(), unreached}, 1, true)
											fakeStep.RunStub = func(ctx context.Context, state exec.RunState) (bool, error) {
												return plan.Run(ctx, state)
											}
											stepPods.live = func() []string { return []string{handles["unreached-task"]} }
										})

										It("errors the build, records the interruption, reruns nothing and says why", func() {
											waitGroup.Wait()
											Expect(unreached.RunCallCount()).To(BeZero())
											Expect(realBuild.Reload()).To(BeTrue())
											Expect(realBuild.Status()).To(Equal(db.BuildStatusErrored))
											Expect(realBuild.Interruption()).NotTo(BeNil())
											Expect(pendingReruns()).To(BeEmpty())
											Expect(refusal()).To(Equal("this build was lost with node spot-1 (preempted); it is not rerun automatically: " +
												"pod of-" + handles["unreached-task"] + " of the build is not known to have ended, " +
												"and nothing is run beside a command that may still be running"))
											Expect(stepPods.builds()).To(Equal([]int{realBuild.ID()}))
										})
									})

									Context("and a later step of a sequence was never reached, its pod from before still running", func() {
										var unreached *scriptedStep

										BeforeEach(func() {
											unreached = new(scriptedStep)
											plan := exec.OnSuccess(loses(), unreached)
											fakeStep.RunStub = func(ctx context.Context, state exec.RunState) (bool, error) {
												return plan.Run(ctx, state)
											}
											stepPods.live = func() []string { return []string{handles["unreached-task"]} }
										})

										It("reruns nothing", func() {
											waitGroup.Wait()
											Expect(unreached.RunCallCount()).To(BeZero())
											Expect(realBuild.Reload()).To(BeTrue())
											Expect(realBuild.Status()).To(Equal(db.BuildStatusErrored))
											Expect(pendingReruns()).To(BeEmpty())
										})
									})

									// A step cancelled by a failed sibling looked for no pod
									// either. What matters is the pod, and it has ended.
									Context("and every pod of the build is known dead, a cancelled sibling's among them", func() {
										BeforeEach(func() {
											cancelled := &scriptedStep{RunStub: func(ctx context.Context, _ exec.RunState) (bool, error) {
												<-ctx.Done()
												return false, ctx.Err()
											}}
											plan := exec.InParallel([]exec.Step{
												loses(),
												exec.RepeatInterrupted(cancelled, "task", unannouncedRepeats{}),
											}, 2, true)
											fakeStep.RunStub = func(ctx context.Context, state exec.RunState) (bool, error) {
												return plan.Run(ctx, state)
											}
										})

										It("reruns the build", func() {
											waitGroup.Wait()
											Expect(pendingReruns()).To(HaveLen(1))
											Expect(stepPods.builds()).To(Equal([]int{realBuild.ID()}))
										})
									})

									Context("and the build's pods cannot be listed", func() {
										BeforeEach(func() {
											fakeStep.RunReturns(false, interrupted())
											stepPods.fails = errors.New(`pods is forbidden: User "web" cannot list resource "pods"`)
										})

										It("errors the build, reruns nothing and says why", func() {
											waitGroup.Wait()
											Expect(realBuild.Reload()).To(BeTrue())
											Expect(realBuild.Status()).To(Equal(db.BuildStatusErrored))
											Expect(realBuild.Interruption()).NotTo(BeNil())
											Expect(pendingReruns()).To(BeEmpty())
											Expect(refusal()).To(Equal("this build was lost with node spot-1 (preempted); it is not rerun automatically: " +
												`the build's pods could not be asked about (pods is forbidden: User "web" cannot list resource "pods"), ` +
												"and it is not rerun while nobody can say whether one of them is still running"))
										})

										// Nobody answered: that keeps the rerun from
										// being made, and is not the word that a lost
										// run may be alive.
										It("says nothing of a lost run that may be alive, on its row or in its record", func() {
											waitGroup.Wait()
											Expect(realBuild.Reload()).To(BeTrue())
											Expect(realBuild.Interruption()).NotTo(BeNil())
											Expect(realBuild.Interruption().LostRunMayBeAlive).To(BeFalse())
											Expect(realBuild.Interruption().EarlierPodsUnanswered).To(BeTrue())
											Expect(realBuild.LostRunMayBeAlive()).To(BeFalse())
										})
									})

									Context("and the build was aborted while its pods could not be listed", func() {
										BeforeEach(func() {
											fakeStep.RunStub = func(ctx context.Context, _ exec.RunState) (bool, error) {
												abortHandle, found, err := fixture.BuildFactory.Build(realBuild.ID())
												Expect(err).NotTo(HaveOccurred())
												Expect(found).To(BeTrue())
												Expect(abortHandle.MarkAsAborted()).To(Succeed())
												<-ctx.Done()
												return false, ctx.Err()
											}
											stepPods.fails = errors.New("pods is forbidden")
										})

										It("is aborted, and nothing is asked", func() {
											waitGroup.Wait()
											Expect(realBuild.Reload()).To(BeTrue())
											Expect(realBuild.Status()).To(Equal(db.BuildStatusAborted))
											Expect(stepPods.builds()).To(BeEmpty())
										})
									})

									// `attempts:` runs the next attempt in containers of its
									// own. A replayed attempt whose step was not reached has
									// that step's pod from before, and the next attempt
									// would run the command beside it.
									Context("and an attempt of `attempts:` failed", func() {
										var attempt2 *scriptedStep

										BeforeEach(func() {
											attempt1 := new(scriptedStep)
											attempt1.RunReturns(false, nil)
											attempt2 = new(scriptedStep)
											attempt2.RunReturns(true, nil)
											plan := exec.RetryUnder([][]atc.PlanID{{"attempt-1"}, {"attempt-2"}}, attempt1, attempt2)
											fakeStep.RunStub = func(ctx context.Context, state exec.RunState) (bool, error) {
												return plan.Run(ctx, state)
											}
										})

										Context("with a pod of that attempt's step still running", func() {
											BeforeEach(func() {
												stepPods.live = func() []string { return []string{handles["attempt-1"]} }
											})

											It("makes no further attempt, and the build fails", func() {
												waitGroup.Wait()
												Expect(attempt2.RunCallCount()).To(BeZero())
												Expect(realBuild.Reload()).To(BeTrue())
												Expect(realBuild.Status()).To(Equal(db.BuildStatusFailed))
											})
										})

										Context("with a pod of that attempt's image fetch still running", func() {
											BeforeEach(func() {
												stepPods.live = func() []string { return []string{handles["attempt-1/image-get"]} }
											})

											It("makes no further attempt", func() {
												waitGroup.Wait()
												Expect(attempt2.RunCallCount()).To(BeZero())
											})
										})

										Context("with a running pod of the build that no container row names", func() {
											BeforeEach(func() {
												stepPods.live = func() []string { return []string{"a-handle-of-no-row"} }
											})

											It("makes no further attempt", func() {
												waitGroup.Wait()
												Expect(attempt2.RunCallCount()).To(BeZero())
											})
										})

										Context("with the build's pods not to be listed", func() {
											BeforeEach(func() {
												stepPods.fails = errors.New("pods is forbidden")
											})

											It("makes no further attempt, and the build fails", func() {
												waitGroup.Wait()
												Expect(attempt2.RunCallCount()).To(BeZero())
												Expect(realBuild.Reload()).To(BeTrue())
												Expect(realBuild.Status()).To(Equal(db.BuildStatusFailed))
											})
										})

										Context("with a sibling step's pod, and a later attempt's, still running", func() {
											BeforeEach(func() {
												stepPods.live = func() []string { return []string{handles["sibling"], handles["attempt-2"]} }
											})

											It("goes on to the next attempt", func() {
												waitGroup.Wait()
												Expect(attempt2.RunCallCount()).To(Equal(1))
												Expect(realBuild.Reload()).To(BeTrue())
												Expect(realBuild.Status()).To(Equal(db.BuildStatusSucceeded))
											})

											It("says nothing of a lost run: the build is of no Run, and nothing reads the word of one", func() {
												waitGroup.Wait()
												var alive bool
												Expect(fixture.Conn.QueryRow(`SELECT lost_run_may_be_alive FROM builds WHERE id = $1`, realBuild.ID()).Scan(&alive)).To(Succeed())
												Expect(alive).To(BeFalse())
											})
										})

										Context("with every pod of that attempt known dead", func() {
											It("goes on to the next attempt, and does not ask again as the build, which is of no Run, ends", func() {
												waitGroup.Wait()
												Expect(attempt2.RunCallCount()).To(Equal(1))
												Expect(stepPods.builds()).To(Equal([]int{realBuild.ID()}))
												var alive bool
												Expect(fixture.Conn.QueryRow(`SELECT lost_run_may_be_alive FROM builds WHERE id = $1`, realBuild.ID()).Scan(&alive)).To(Succeed())
												Expect(alive).To(BeFalse())
											})
										})
									})

									// A build of a Run says whether a pod of an
									// earlier run of it is not known dead when it
									// ends for a reason of its own too: its Run may
									// be admitted again on another job's account.
									// The word blocks that for good, so it is
									// written only on an answer. A question that
									// could not be put is not an answer.
									Context("and it is a build of a Run that ends for a reason of its own", func() {
										says := func() bool {
											GinkgoHelper()
											var alive bool
											Expect(fixture.Conn.QueryRow(`SELECT lost_run_may_be_alive FROM builds WHERE id = $1`, realBuild.ID()).Scan(&alive)).To(Succeed())
											return alive
										}

										BeforeEach(func() {
											dbBuild = &runOwnedBuild{Build: dbBuild}
											DeferCleanup(SetEarlierPodsAsk(5*time.Millisecond, 80*time.Millisecond))
											DeferCleanup(SetLostExecutionsAbortInterval(5 * time.Millisecond))
										})

										for _, ending := range []struct {
											as     string
											ok     bool
											status db.BuildStatus
										}{
											{"succeeds", true, db.BuildStatusSucceeded},
											{"fails", false, db.BuildStatusFailed},
										} {
											Context("when it "+ending.as, func() {
												BeforeEach(func() {
													fakeStep.RunReturns(ending.ok, nil)
												})

												Context("beside a pod of an earlier run that is not known dead", func() {
													BeforeEach(func() {
														stepPods.live = func() []string { return []string{handles["sibling"]} }
													})

													It("ends as it would have, and says a lost run of it may be alive", func() {
														waitGroup.Wait()
														Expect(realBuild.Reload()).To(BeTrue())
														Expect(realBuild.Status()).To(Equal(ending.status))
														Expect(says()).To(BeTrue())
													})
												})

												// The exec step runtime's pause pod outlives
												// its command, and one recovered after a
												// restart has no exit recorded on it.
												Context("beside a pod that has not ended, of a step whose exact execution is closed with an outcome", func() {
													BeforeEach(func() {
														stepPods.live = func() []string { return []string{handles["sibling"]} }
														dbBuild = &endedExecutionsBuild{Build: dbBuild, plans: map[atc.PlanID]bool{"sibling": true}}
													})

													It("says nothing: that command is known to have ended", func() {
														waitGroup.Wait()
														Expect(stepPods.builds()).To(HaveLen(1))
														Expect(realBuild.Reload()).To(BeTrue())
														Expect(realBuild.Status()).To(Equal(ending.status))
														Expect(says()).To(BeFalse())
													})
												})

												Context("and its pods cannot be listed, however often it asks", func() {
													BeforeEach(func() {
														stepPods.fails = errors.New("pods is forbidden")
													})

													It("asks again for a while, then ends as it would have and says nothing: nobody answered", func() {
														waitGroup.Wait()
														Expect(len(stepPods.builds())).To(BeNumerically(">", 1))
														Expect(realBuild.Reload()).To(BeTrue())
														Expect(realBuild.Status()).To(Equal(ending.status))
														Expect(says()).To(BeFalse())
													})
												})

												Context("and its pods cannot be listed the first time", func() {
													BeforeEach(func() {
														stepPods.fails = errors.New("the API server is restarting")
														stepPods.failsFirst = 1
													})

													It("asks again, and ends on the answer", func() {
														waitGroup.Wait()
														Expect(stepPods.builds()).To(HaveLen(2))
														Expect(realBuild.Reload()).To(BeTrue())
														Expect(realBuild.Status()).To(Equal(ending.status))
														Expect(says()).To(BeFalse())
													})
												})

												Context("and the web drains while it asks", func() {
													BeforeEach(func() {
														stepPods.during = func(ctx context.Context) {
															close(release)
															<-ctx.Done()
														}
													})

													It("is left started for the next web, and says nothing", func() {
														waitGroup.Wait()
														Expect(realBuild.Reload()).To(BeTrue())
														Expect(realBuild.Status()).To(Equal(db.BuildStatusStarted))
														Expect(says()).To(BeFalse())
													})
												})

												// A list that fails at once returns before
												// the question's own abort watch has looked,
												// and one that answers at once leaves no time
												// for it either.
												for _, list := range []struct {
													as    string
													fails error
												}{
													{"fails at once, every time", errors.New("pods is forbidden")},
													{"answers at once", nil},
												} {
													Context("and it is aborted as it asks, of a list that "+list.as, func() {
														BeforeEach(func() {
															DeferCleanup(SetEarlierPodsAsk(5*time.Millisecond, 5*time.Second))
															DeferCleanup(SetLostExecutionsAbortInterval(time.Hour))
															stepPods.fails = list.fails
															stepPods.during = func(context.Context) {
																abortHandle, found, err := fixture.BuildFactory.Build(realBuild.ID())
																Expect(err).NotTo(HaveOccurred())
																Expect(found).To(BeTrue())
																Expect(abortHandle.MarkAsAborted()).To(Succeed())
															}
														})

														It("is finished aborted, and does not go on asking", func() {
															waitGroup.Wait()
															Expect(stepPods.builds()).To(HaveLen(1))
															Expect(realBuild.Reload()).To(BeTrue())
															Expect(realBuild.Status()).To(Equal(db.BuildStatusAborted))
															Expect(says()).To(BeFalse())
														})
													})
												}

												Context("and it is aborted while it asks", func() {
													BeforeEach(func() {
														stepPods.during = func(ctx context.Context) {
															abortHandle, found, err := fixture.BuildFactory.Build(realBuild.ID())
															Expect(err).NotTo(HaveOccurred())
															Expect(found).To(BeTrue())
															Expect(abortHandle.MarkAsAborted()).To(Succeed())
															<-ctx.Done()
														}
													})

													It("stops asking, is finished aborted, and says nothing", func() {
														waitGroup.Wait()
														Expect(stepPods.builds()).To(HaveLen(1))
														Expect(realBuild.Reload()).To(BeTrue())
														Expect(realBuild.Status()).To(Equal(db.BuildStatusAborted))
														Expect(says()).To(BeFalse())
													})
												})
											})
										}

										// A Run's build that an interruption alone ends
										// is asked the same way: its word holds its
										// Run's gate and pauses a queue, so it is
										// written on an answer only.
										Context("when an interruption alone ends it", func() {
											BeforeEach(func() {
												fakeStep.RunReturns(false, interrupted())
											})

											Context("and its pods cannot be listed, however often it asks", func() {
												BeforeEach(func() {
													stepPods.fails = errors.New("pods is forbidden")
												})

												It("asks again for a while, then is ended by the interruption and says nothing of a lost run: nobody answered", func() {
													waitGroup.Wait()
													Expect(len(stepPods.builds())).To(BeNumerically(">", 1))
													Expect(realBuild.Reload()).To(BeTrue())
													Expect(realBuild.Status()).To(Equal(db.BuildStatusErrored))
													Expect(realBuild.Interruption()).NotTo(BeNil())
													Expect(realBuild.Interruption().LostRunMayBeAlive).To(BeFalse())
													Expect(realBuild.Interruption().EarlierPodsUnanswered).To(BeTrue())
													Expect(says()).To(BeFalse())
												})
											})

											Context("and its pods cannot be listed the first time", func() {
												BeforeEach(func() {
													stepPods.fails = errors.New("the API server is restarting")
													stepPods.failsFirst = 1
												})

												It("asks again, and is ended by the interruption on the answer", func() {
													waitGroup.Wait()
													Expect(stepPods.builds()).To(HaveLen(2))
													Expect(realBuild.Reload()).To(BeTrue())
													Expect(realBuild.Status()).To(Equal(db.BuildStatusErrored))
													Expect(realBuild.Interruption()).NotTo(BeNil())
													Expect(realBuild.Interruption().LostRunMayBeAlive).To(BeFalse())
													Expect(realBuild.Interruption().EarlierPodsUnanswered).To(BeFalse())
													Expect(says()).To(BeFalse())
												})
											})

											Context("and the web drains while it asks", func() {
												BeforeEach(func() {
													stepPods.during = func(ctx context.Context) {
														close(release)
														<-ctx.Done()
													}
												})

												It("is left started for the next web, with no interruption recorded and nothing said", func() {
													waitGroup.Wait()
													Expect(realBuild.Reload()).To(BeTrue())
													Expect(realBuild.Status()).To(Equal(db.BuildStatusStarted))
													Expect(realBuild.Interruption()).To(BeNil())
													Expect(says()).To(BeFalse())
												})
											})

											// The build is not known to end while an
											// execution of it is open: the closer asks
											// about that execution's pod, and the build's
											// pods are asked about once it has.
											Context("over an exact execution with no closure, which the web then closes as lost with its pod dead", func() {
												var (
													open        *openExecutionBuild
													askedBefore atomic.Int32
												)

												BeforeEach(func() {
													open = &openExecutionBuild{Build: dbBuild}
													dbBuild = open
													askedBefore.Store(-1)
													lostExecutions = &scriptedLostExecutions{
														closed: db.ClosedLostRunExecutions{Lost: []db.LostRunExecution{{
															Interruption: atc.BuildInterruption{Reason: "preempted", Pod: "task-abc", Node: "spot-1", CommandStarted: true},
															PodKnownDead: true, Ledger: "node spot-1 is gone",
														}}},
														during: func(context.Context) {
															askedBefore.Store(int32(len(stepPods.builds())))
															open.closed.Store(true)
														},
													}
												})

												It("asks about the build's pods only after the execution is closed", func() {
													waitGroup.Wait()
													Expect(askedBefore.Load()).To(BeZero())
													Expect(stepPods.builds()).To(HaveLen(1))
													Expect(realBuild.Reload()).To(BeTrue())
													Expect(realBuild.Status()).To(Equal(db.BuildStatusErrored))
													Expect(says()).To(BeFalse())
												})
											})
										})

										// An execution that is unresolved and still
										// running leaves the build open. Its own live
										// pod is the closer's question; asked about
										// here it would be named, and the word would
										// stay when the build later ended as any other.
										Context("when it succeeds over an exact execution with no closure, whose own pod is still running", func() {
											BeforeEach(func() {
												fakeStep.RunReturns(true, nil)
												stepPods.live = func() []string { return []string{handles["sibling"]} }
												dbBuild = &openExecutionBuild{Build: dbBuild}
											})

											It("is left started, asks nothing about its pods and says nothing", func() {
												waitGroup.Wait()
												Expect(stepPods.builds()).To(BeEmpty())
												Expect(realBuild.Reload()).To(BeTrue())
												Expect(realBuild.Status()).To(Equal(db.BuildStatusStarted))
												Expect(says()).To(BeFalse())
											})
										})

										// The interruption's own question keeps its
										// conservative reading, where it decides a
										// rerun; what it learns is written when it is
										// learnt, because the build may yet be
										// finished some other way.
										Context("when an interruption alone ends it, beside a pod of an earlier run that is not known dead, and it is aborted before its finish lands", func() {
											BeforeEach(func() {
												fakeStep.RunReturns(false, interrupted())
												stepPods.live = func() []string { return []string{handles["sibling"]} }
												DeferCleanup(SetRunOutputPendingInterval(5 * time.Millisecond))
												dbBuild = &pendingInterruptedBuild{Build: dbBuild, onFirst: func() {
													abortHandle, found, err := fixture.BuildFactory.Build(realBuild.ID())
													Expect(err).NotTo(HaveOccurred())
													Expect(found).To(BeTrue())
													Expect(abortHandle.MarkAsAborted()).To(Succeed())
												}}
											})

											It("is finished aborted, and still says a lost run of it may be alive", func() {
												waitGroup.Wait()
												Expect(realBuild.Reload()).To(BeTrue())
												Expect(realBuild.Status()).To(Equal(db.BuildStatusAborted))
												Expect(realBuild.Interruption()).To(BeNil())
												Expect(says()).To(BeTrue())
											})
										})
									})

									Context("and an interruption alone ends the build, which is aborted while its pods are asked about", func() {
										BeforeEach(func() {
											DeferCleanup(SetLostExecutionsAbortInterval(5 * time.Millisecond))
											fakeStep.RunReturns(false, interrupted())
											stepPods.during = func(ctx context.Context) {
												abortHandle, found, err := fixture.BuildFactory.Build(realBuild.ID())
												Expect(err).NotTo(HaveOccurred())
												Expect(found).To(BeTrue())
												Expect(abortHandle.MarkAsAborted()).To(Succeed())
												<-ctx.Done()
											}
										})

										It("stops asking and is finished aborted, with no interruption recorded and no rerun", func() {
											waitGroup.Wait()
											Expect(realBuild.Reload()).To(BeTrue())
											Expect(realBuild.Status()).To(Equal(db.BuildStatusAborted))
											Expect(realBuild.Interruption()).To(BeNil())
											job, found, err := realBuild.Job()
											Expect(err).NotTo(HaveOccurred())
											Expect(found).To(BeTrue())
											queued, err := job.GetPendingBuilds()
											Expect(err).NotTo(HaveOccurred())
											Expect(queued).To(BeEmpty())
										})
									})
								})

								Context("in a build nothing ran before", func() {
									BeforeEach(func() {
										stepPods.fails = errors.New("nothing is to be asked of a build nothing ran before")
									})

									Context("when a step is lost", func() {
										BeforeEach(func() {
											fakeStep.RunReturns(false, interrupted())
										})

										It("reruns the build and lists no pod", func() {
											waitGroup.Wait()
											Expect(pendingReruns()).To(HaveLen(1))
											Expect(stepPods.builds()).To(BeEmpty())
										})
									})

									Context("when an attempt of `attempts:` failed", func() {
										var attempt2 *scriptedStep

										BeforeEach(func() {
											attempt1 := new(scriptedStep)
											attempt1.RunReturns(false, nil)
											attempt2 = new(scriptedStep)
											attempt2.RunReturns(true, nil)
											plan := exec.RetryUnder([][]atc.PlanID{{"attempt-1"}, {"attempt-2"}}, attempt1, attempt2)
											fakeStep.RunStub = func(ctx context.Context, state exec.RunState) (bool, error) {
												return plan.Run(ctx, state)
											}
										})

										It("goes on to the next attempt and lists no pod", func() {
											waitGroup.Wait()
											Expect(attempt2.RunCallCount()).To(Equal(1))
											Expect(stepPods.builds()).To(BeEmpty())
										})
									})
								})

								// An abort that came with the loss: the step ends by
								// its interruption, not by the cancelled context.
								Context("and the build was aborted", func() {
									BeforeEach(func() {
										startRow := prepareRow
										prepareRow = func() {
											startRow()

											abortHandle, found, err := fixture.BuildFactory.Build(realBuild.ID())
											Expect(err).NotTo(HaveOccurred())
											Expect(found).To(BeTrue())
											Expect(abortHandle.MarkAsAborted()).To(Succeed())
										}
										fakeStep.RunReturns(false, interrupted())
									})

									It("reruns nothing", func() {
										waitGroup.Wait()
										Expect(realBuild.Reload()).To(BeTrue())
										Expect(realBuild.IsRunning()).To(BeFalse())
										Expect(pendingReruns()).To(BeEmpty())
									})
								})

								Context("on a check build", func() {
									BeforeEach(func() {
										useCheckBuild()
										fakeStep.RunReturns(false, interrupted())
									})

									It("errors the check, which runs again on its interval and not as a rerun", func() {
										waitGroup.Wait()
										Expect(realBuild.Reload()).To(BeTrue())
										Expect(realBuild.Status()).To(Equal(db.BuildStatusErrored))
										Expect(realBuild.Interruption()).To(Equal(&atc.BuildInterruption{
											Reason: "preempted", Pod: "task-abc", Node: "spot-1", CommandStarted: true,
										}))
										Expect(realBuild.JobID()).To(BeZero())
									})
								})
							})

							Context("when the build finishes with cancelled error", func() {
								BeforeEach(func() {
									fakeStep.RunReturns(false, context.Canceled)
								})

								It("does not save an error event", func() {
									waitGroup.Wait()
									Expect(recorder.events).To(BeEmpty())
								})

								It("finishes the build", func() {
									waitGroup.Wait()
									Expect(realBuild.Reload()).To(BeTrue())
									Expect(realBuild.Status()).To(Equal(db.BuildStatusAborted))
								})
							})

							Context("when the build finishes with a wrapped cancelled error", func() {
								BeforeEach(func() {
									fakeStep.RunReturns(false, fmt.Errorf("but im not a wrapper: %w", context.Canceled))
								})

								It("finishes the build", func() {
									waitGroup.Wait()
									Expect(realBuild.Reload()).To(BeTrue())
									Expect(realBuild.Status()).To(Equal(db.BuildStatusAborted))
								})
							})

							Context("when the build panics", func() {
								BeforeEach(func() {
									fakeStep.RunStub = func(context.Context, exec.RunState) (bool, error) {
										panic("something went wrong")
									}
								})

								It("finishes the build with error", func() {
									waitGroup.Wait()
									Expect(realBuild.Reload()).To(BeTrue())
									Expect(realBuild.Status()).To(Equal(db.BuildStatusErrored))
								})

								It("surfaces the panic as an error event (no LogError wrapper ran)", func() {
									waitGroup.Wait()
									Expect(recorder.events).To(HaveLen(1))
									Expect(recorder.events[0].EventType()).To(Equal(event.EventTypeError))
								})
							})

							It("clears the run state it tracked for the build", func() {
								waitGroup.Wait()

								tracked := 0
								trackedStates.Range(func(any, any) bool {
									tracked++
									return true
								})
								Expect(tracked).To(BeZero())
							})
						})

						Context("when getting the build vars fails", func() {
							BeforeEach(func() {
								dbBuild = variablesErrorBuild{Build: recorder, err: errors.New("ruh roh")}
							})

							It("releases the lock", func() {
								expectTrackingLockReleased()
							})

							It("saves an error event", func() {
								Expect(recorder.events).To(HaveLen(1))
								Expect(recorder.events[0].EventType()).To(Equal(event.EventTypeError))
							})

							// A web that restarted finds the build's plan or its variables
							// unusable and finishes the build without running a step. The
							// port's record still names the child a step of the run before
							// asked to stop, and what that child said as it ended.
							Context("and a child run a step asked to stop before the restart ended saying a lost run of it may be alive", func() {
								BeforeEach(func() {
									childRuns = &scriptedChildRuns{children: []exec.ChildRunStatus{{
										RunID: 42, Number: 7, Status: atc.RunStatusAborted, CancellationRequested: true,
										Interruption: &atc.RunInterruption{Reason: "node_lost", Node: "spot-1", EndedOtherwise: true, LostRunMayBeAlive: true},
									}}}
								})

								It("finishes the build errored and says on its row that a lost run of it may be alive", func() {
									Expect(realBuild.Reload()).To(BeTrue())
									Expect(realBuild.Status()).To(Equal(db.BuildStatusErrored))
									Expect(realBuild.LostRunMayBeAlive()).To(BeTrue())
								})
							})
						})
					})

					Context("when converting the plan to a step fails", func() {
						BeforeEach(func() {
							// A build only gets a supported schema when it starts,
							// so a build that never started is the real form of the
							// unsupported-schema state.
							prepareRow = func() {}
						})

						It("releases the lock", func() {
							expectTrackingLockReleased()
						})

						It("saves an error event", func() {
							Expect(recorder.events).To(HaveLen(1))
							Expect(recorder.events[0].EventType()).To(Equal(event.EventTypeError))
						})

						// A web that restarted finds the build's plan or its variables
						// unusable and finishes the build without running a step. The
						// port's record still names the child a step of the run before
						// asked to stop, and what that child said as it ended.
						Context("and a child run a step asked to stop before the restart ended saying a lost run of it may be alive", func() {
							BeforeEach(func() {
								childRuns = &scriptedChildRuns{children: []exec.ChildRunStatus{{
									RunID: 42, Number: 7, Status: atc.RunStatusAborted, CancellationRequested: true,
									Interruption: &atc.RunInterruption{Reason: "node_lost", Node: "spot-1", EndedOtherwise: true, LostRunMayBeAlive: true},
								}}}
							})

							It("finishes the build errored and says on its row that a lost run of it may be alive", func() {
								Expect(realBuild.Reload()).To(BeTrue())
								Expect(realBuild.Status()).To(Equal(db.BuildStatusErrored))
								Expect(realBuild.LostRunMayBeAlive()).To(BeTrue())
							})
						})
					})
				})

				Context("when listening for aborts fails", func() {
					BeforeEach(func() {
						dbBuild = &abortListenerRecordingBuild{Build: recorder, err: errors.New("nope")}
					})

					It("releases the lock", func() {
						expectTrackingLockReleased()
					})
				})
			})

			Context("when the build has already finished", func() {
				BeforeEach(func() {
					prepareRow = func() {
						started, err := realBuild.Start(plan)
						Expect(err).NotTo(HaveOccurred())
						Expect(started).To(BeTrue())
						Expect(realBuild.Finish(db.BuildStatusSucceeded)).To(Succeed())
						Expect(realBuild.Reload()).To(BeTrue())
					}
				})

				It("does not build the step", func() {
					Expect(stepperFactory.stepperCalls).To(BeZero())
				})

				It("releases the lock", func() {
					expectTrackingLockReleased()
				})
			})

			Context("when the build is no longer in the database", func() {
				BeforeEach(func() {
					prepareRow = func() {
						deleted, err := realBuild.Delete()
						Expect(err).NotTo(HaveOccurred())
						Expect(deleted).To(BeTrue())
					}
				})

				It("does not build the step", func() {
					Expect(stepperFactory.stepperCalls).To(BeZero())
				})

				It("releases the lock", func() {
					expectTrackingLockReleased()
				})
			})
		})

		Context("when acquiring the lock fails", func() {
			BeforeEach(func() {
				dbBuild = trackingLockErrorBuild{Build: recorder, err: errors.New("no lock for you")}
			})

			It("does not build the step", func() {
				Expect(stepperFactory.stepperCalls).To(BeZero())
			})
		})
	})
})

// unannouncedRepeats makes the delegate of a step whose repeats nobody reads.
type unannouncedRepeats struct{}

func (unannouncedRepeats) BuildStepDelegate(exec.RunState) exec.BuildStepDelegate {
	return unannouncedRepeat{}
}

type unannouncedRepeat struct{ exec.BuildStepDelegate }

func (unannouncedRepeat) PreparingRepeat(lager.Logger, runtime.Interruption, int, int) {}
func (unannouncedRepeat) RepeatingInterrupted(lager.Logger, int, int)                  {}

// lossThatStaysAlive is an interrupted run's error whose run is never shown
// dead.
type lossThatStaysAlive struct{ error }

func (l *lossThatStaysAlive) Unwrap() error { return l.error }

func (l *lossThatStaysAlive) ConfirmLostRunDead(context.Context) error {
	return errors.New("the pod has not ended and has not left the API")
}
