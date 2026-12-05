package exec_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"time"

	"code.cloudfoundry.org/clock"
	"code.cloudfoundry.org/lager/v3"
	"github.com/concourse/concourse/atc"
	"github.com/concourse/concourse/atc/db"
	"github.com/concourse/concourse/atc/db/lock"
	"github.com/concourse/concourse/atc/engine"
	"github.com/concourse/concourse/atc/event"
	"github.com/concourse/concourse/atc/exec"
	"github.com/concourse/concourse/atc/imageresolver"
	"github.com/concourse/concourse/atc/imageresolver/imageresolvertesting"
	"github.com/concourse/concourse/atc/metric"
	"github.com/concourse/concourse/atc/resource"
	"github.com/concourse/concourse/atc/runtime"
	"github.com/concourse/concourse/atc/runtime/runtimetest"
	"github.com/concourse/concourse/atc/worker"
	"github.com/concourse/concourse/tracing"
	"github.com/concourse/concourse/vars"
	"github.com/jackc/pgerrcode"
	"github.com/jackc/pgx/v5/pgconn"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"go.opentelemetry.io/otel/trace"
	"golang.org/x/time/rate"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

// saveVersionsErrorScope preserves a healthy PostgreSQL-backed scope while
// replacing only the method needed to exercise CheckStep's persistence errors.
type saveVersionsErrorScope struct {
	db.ResourceConfigScope
	err error
}

func (scope saveVersionsErrorScope) SaveVersions(db.SpanContext, []atc.Version) error {
	return scope.err
}

// releaseCountingLock counts releases of whatever lock the real delegate
// handed out; nothing in PostgreSQL distinguishes "released" from "never held"
// for the no-op lock a non-resource check gets.
type releaseCountingLock struct {
	lock.Lock
	releases *int
}

func (l releaseCountingLock) Release() error {
	*l.releases++
	return l.Lock.Release()
}

// recordingCheckDelegate keeps every behavior of the real delegate, recording
// the arguments the build event stream does not carry and providing the two
// fault injections PostgreSQL cannot perform on demand.
type recordingCheckDelegate struct {
	exec.CheckDelegate

	onScope     func(db.ResourceConfig, db.ResourceConfigScope)
	wrapScope   func(db.ResourceConfigScope) db.ResourceConfigScope
	onWaitToRun func(db.ResourceConfigScope)
	pointErr    error

	beforeSelectWorkerCount int
	containerOwnerCount     int
	configs                 []db.ResourceConfig
	pointedScopes           []db.ResourceConfigScope
	startTimeUpdates        []checkStartTimeUpdate
	endTimeUpdates          []bool
	lockReleases            int
	span                    trace.Span
}

type checkStartTimeUpdate struct {
	scope       db.ResourceConfigScope
	nestedCheck bool
}

func (delegate *recordingCheckDelegate) StartSpan(ctx context.Context, component string, attrs tracing.Attrs) (context.Context, trace.Span) {
	ctx, span := delegate.CheckDelegate.StartSpan(ctx, component, attrs)
	delegate.span = span
	return ctx, span
}

func (delegate *recordingCheckDelegate) BeforeSelectWorker(logger lager.Logger) error {
	delegate.beforeSelectWorkerCount++
	return delegate.CheckDelegate.BeforeSelectWorker(logger)
}

func (delegate *recordingCheckDelegate) ContainerOwner(planID atc.PlanID) db.ContainerOwner {
	delegate.containerOwnerCount++
	return delegate.CheckDelegate.ContainerOwner(planID)
}

func (delegate *recordingCheckDelegate) FindOrCreateScope(config db.ResourceConfig) (db.ResourceConfigScope, error) {
	scope, err := delegate.CheckDelegate.FindOrCreateScope(config)
	if err != nil {
		return nil, err
	}

	delegate.configs = append(delegate.configs, config)
	if delegate.onScope != nil {
		delegate.onScope(config, scope)
	}
	if delegate.wrapScope != nil {
		return delegate.wrapScope(scope), nil
	}
	return scope, nil
}

func (delegate *recordingCheckDelegate) WaitToRun(ctx context.Context, scope db.ResourceConfigScope) (lock.Lock, bool, error) {
	if delegate.onWaitToRun != nil {
		delegate.onWaitToRun(scope)
	}

	acquired, run, err := delegate.CheckDelegate.WaitToRun(ctx, scope)
	if acquired == nil {
		return nil, run, err
	}
	return releaseCountingLock{Lock: acquired, releases: &delegate.lockReleases}, run, err
}

func (delegate *recordingCheckDelegate) UpdateScopeLastCheckEndTime(scope db.ResourceConfigScope, succeeded bool) (bool, error) {
	delegate.endTimeUpdates = append(delegate.endTimeUpdates, succeeded)
	return delegate.CheckDelegate.UpdateScopeLastCheckEndTime(scope, succeeded)
}

func (delegate *recordingCheckDelegate) PointToCheckedConfig(scope db.ResourceConfigScope) error {
	delegate.pointedScopes = append(delegate.pointedScopes, scope)
	if delegate.pointErr != nil {
		return delegate.pointErr
	}
	return delegate.CheckDelegate.PointToCheckedConfig(scope)
}

func (delegate *recordingCheckDelegate) UpdateScopeLastCheckStartTime(scope db.ResourceConfigScope, nestedCheck bool) (bool, int, error) {
	delegate.startTimeUpdates = append(delegate.startTimeUpdates, checkStartTimeUpdate{
		scope:       scope,
		nestedCheck: nestedCheck,
	})
	return delegate.CheckDelegate.UpdateScopeLastCheckStartTime(scope, nestedCheck)
}

var _ = Describe("CheckStep", func() {
	var (
		ctx    context.Context
		cancel context.CancelFunc

		planID                atc.PlanID
		runState              exec.RunState
		fixture               *execDBFixture
		resourceConfigFactory db.ResourceConfigFactory
		expectedConfig        db.ResourceConfig
		resourceConfig        db.ResourceConfig
		resourceConfigScope   db.ResourceConfigScope
		realBuild             db.Build
		realPipeline          db.Pipeline
		delegate              *recordingCheckDelegate
		delegateFactory       exec.CheckDelegateFactory
		delegateOpts          []engine.DelegateOption
		defaultTimeout        time.Duration = 0

		scopeWrapper            func(db.ResourceConfigScope) db.ResourceConfigScope
		waitToRunHook           func(db.ResourceConfigScope)
		pointToCheckedConfigErr error

		stepper      exec.Stepper
		imageStepper *imageFetchStepper

		fakePool        *scriptedPool
		chosenWorker    *runtimetest.Worker
		chosenContainer *runtimetest.WorkerContainer

		stepMetadata      exec.StepMetadata
		checkStep         exec.Step
		checkPlan         atc.CheckPlan
		containerMetadata db.ContainerMetadata

		stepOk  bool
		stepErr error

		expectedOwner db.ContainerOwner

		checkStepOpts []exec.CheckStepOption
	)

	BeforeEach(func() {
		ctx, cancel = context.WithCancel(context.Background())
		fixture = useExecDB()
		currentTeam, pipeline, _, build := createExecJobBuild(
			fixture,
			"some-team",
			atc.PipelineRef{Name: "some-pipeline"},
			atc.Config{
				Jobs: atc.JobConfigs{{Name: "some-job"}},
				Resources: atc.ResourceConfigs{{
					Name:   "some-resource",
					Type:   "some-base-type",
					Source: atc.Source{"some": "super-secret-source"},
				}},
				ResourceTypes: atc.ResourceTypes{{
					Name:   "some-resource-type",
					Type:   "some-base-type",
					Source: atc.Source{"some": "super-secret-source"},
				}},
			},
			"some-user",
		)
		realBuild = build
		realPipeline = pipeline
		resourceConfigFactory = fixture.ResourceConfigFactory
		var err error
		expectedConfig, err = resourceConfigFactory.FindOrCreateResourceConfig(
			"some-base-type",
			atc.Source{"some": "super-secret-source"},
			nil,
		)
		Expect(err).NotTo(HaveOccurred())
		resourceConfig = expectedConfig
		resourceConfigScope, err = resourceConfig.FindOrCreateScope(currentTeam.ID(), nil)
		Expect(err).NotTo(HaveOccurred())

		planID = "some-plan-id"

		imageStepper = new(imageFetchStepper)
		stepper = noopStepper

		runState = exec.NewRunState(func(plan atc.Plan) exec.Step {
			return stepper(plan)
		}, vars.StaticVariables{"source-var": "super-secret-source"})

		scopeWrapper = nil
		waitToRunHook = nil
		pointToCheckedConfigErr = nil

		delegateOpts = nil
		delegateFactory = checkDelegateFactory(func(state exec.RunState) exec.CheckDelegate {
			delegate = &recordingCheckDelegate{
				CheckDelegate: engine.NewCheckDelegate(
					realBuild,
					atc.Plan{ID: planID, Check: &checkPlan},
					state,
					clock.NewClock(),
					db.NewResourceCheckRateLimiter(rate.Inf, 0, time.Minute, nil, time.Minute, clock.NewClock()),
					delegateOpts...,
				),
				onScope: func(config db.ResourceConfig, scope db.ResourceConfigScope) {
					resourceConfig = config
					resourceConfigScope = scope
				},
				wrapScope:   scopeWrapper,
				onWaitToRun: waitToRunHook,
				pointErr:    pointToCheckedConfigErr,
			}
			return delegate
		})

		stepMetadata = exec.StepMetadata{
			TeamID:  currentTeam.ID(),
			BuildID: realBuild.ID(),
		}
		expectedOwner = db.NewBuildStepContainerOwner(stepMetadata.BuildID, planID, stepMetadata.TeamID)

		chosenWorker = runtimetest.NewWorker("worker").
			WithContainer(
				expectedOwner,
				runtimetest.NewContainer().WithProcess(
					runtime.ProcessSpec{
						Path: "/opt/resource/check",
					},
					runtimetest.ProcessStub{},
				),
				nil,
			)
		chosenContainer = chosenWorker.Containers[0]
		fakePool = new(scriptedPool)
		fakePool.FindOrSelectWorkerReturns(chosenWorker, nil)

		containerMetadata = db.ContainerMetadata{}

		checkPlan = atc.CheckPlan{
			Name:   "some-name",
			Type:   "some-base-type",
			Source: atc.Source{"some": "((source-var))"},
			TypeImage: atc.TypeImage{
				BaseType: "some-base-type",
			},
		}

		containerMetadata = db.ContainerMetadata{
			User: "test-user",
		}

	})

	AfterEach(func() {
		cancel()
	})

	JustBeforeEach(func() {
		checkStep = exec.NewCheckStep(
			planID,
			checkPlan,
			stepMetadata,
			resourceConfigFactory,
			containerMetadata,
			fakePool,
			delegateFactory,
			defaultTimeout,
			checkStepOpts...,
		)

		stepOk, stepErr = checkStep.Run(ctx, runState)
	})

	Context("with a reasonable configuration", func() {
		It("emits an Initializing event", func() {
			Expect(execBuildEventTypes(fixture, realBuild)).To(ContainElement(event.EventTypeInitializeCheck))
		})

		Context("when not running", func() {
			BeforeEach(func() {
				checkPlan.Interval = atc.CheckEvery{Never: true}
			})

			It("doesn't run the step and succeeds", func() {
				Expect(stepErr).ToNot(HaveOccurred())
				Expect(stepOk).To(BeTrue())

				Expect(chosenContainer.RunningProcesses()).To(BeEmpty())
			})

			Context("when there is a latest version", func() {
				BeforeEach(func() {
					Expect(resourceConfigScope.SaveVersions(
						db.SpanContext{},
						[]atc.Version{{"some": "latest-version"}},
					)).To(Succeed())
				})

				It("stores the latest version as the step result", func() {
					var val atc.Version
					Expect(runState.Result(planID, &val)).To(BeTrue())
					Expect(val).To(Equal(atc.Version{"some": "latest-version"}))
				})
			})

			Context("when there is no version", func() {
				It("does not store a version", func() {
					var dst any
					Expect(runState.Result(planID, &dst)).To(BeFalse())
				})
			})

			Context("when only another team's history of the config has a version", func() {
				BeforeEach(func() {
					_, _, _, otherBuild := createExecJobBuild(
						fixture,
						"other-team",
						atc.PipelineRef{Name: "some-pipeline"},
						atc.Config{Jobs: atc.JobConfigs{{Name: "some-job"}}},
						"some-user",
					)

					// That team's task image check of the same config.
					theirs, err := engine.NewCheckDelegate(
						otherBuild,
						atc.Plan{ID: planID, Check: &atc.CheckPlan{}},
						exec.NewRunState(noopStepper, vars.StaticVariables{}),
						clock.NewClock(),
						db.NewResourceCheckRateLimiter(rate.Inf, 0, time.Minute, nil, time.Minute, clock.NewClock()),
					).FindOrCreateScope(expectedConfig)
					Expect(err).NotTo(HaveOccurred())
					Expect(theirs.SaveVersions(
						db.SpanContext{},
						[]atc.Version{{"some": "their-version"}},
					)).To(Succeed())
				})

				It("does not store that team's version", func() {
					var dst any
					Expect(runState.Result(planID, &dst)).To(BeFalse())
				})
			})
		})

		Context("running", func() {
			var invokedResource resource.Resource

			BeforeEach(func() {
				invokedResource = resource.Resource{}

				chosenContainer.ProcessDefs[0].Stub.Do = func(_ context.Context, p *runtimetest.Process) error {
					return json.NewDecoder(p.Stdin()).Decode(&invokedResource)
				}
			})

			Context("when given a from version", func() {
				BeforeEach(func() {
					checkPlan.FromVersion = atc.Version{"from": "version"}
				})

				It("constructs the resource with the version", func() {
					Expect(invokedResource.Version).To(Equal(checkPlan.FromVersion))
				})
			})

			Context("when not given a from version", func() {
				BeforeEach(func() {
					checkPlan.FromVersion = nil
					waitToRunHook = func(scope db.ResourceConfigScope) {
						// Persisting the version as the run is granted proves LatestVersion
						// is queried after WaitToRun rather than before it.
						Expect(scope.SaveVersions(db.SpanContext{}, []atc.Version{{"latest": "version"}})).To(Succeed())
					}
				})

				It("finds the latest version itself - it's a strong, independent check step who dont need no plan", func() {
					Expect(invokedResource.Version).To(Equal(atc.Version{"latest": "version"}))
				})
			})

			Describe("worker selection", func() {
				var ctx context.Context
				var workerSpec worker.Spec

				JustBeforeEach(func() {
					Expect(fakePool.FindOrSelectWorkerCallCount()).To(Equal(1))
					ctx, _, _, workerSpec = fakePool.FindOrSelectWorkerArgsForCall(0)
				})

				It("get container owner from delegate", func() {
					Expect(delegate.containerOwnerCount).To(Equal(1))
				})

				It("doesn't enforce a timeout", func() {
					_, ok := ctx.Deadline()
					Expect(ok).To(BeFalse())
				})

				It("calls SelectWorker with the correct WorkerSpec", func() {
					Expect(workerSpec.TeamID).To(Equal(stepMetadata.TeamID))
				})

				It("emits a BeforeSelectWorker event", func() {
					Expect(delegate.beforeSelectWorkerCount).To(Equal(1))
				})

				It("emits a SelectedWorker event", func() {
					Expect(persistedSelectedWorkers(fixture, realBuild)).To(Equal([]string{"worker"}))
				})

				Context("when selecting a worker fails", func() {
					BeforeEach(func() {
						fakePool.FindOrSelectWorkerReturns(nil, errors.New("nope"))
					})

					It("returns an err", func() {
						Expect(stepErr).To(MatchError(ContainSubstring("nope")))
					})
				})
			})

			Describe("running the check step", func() {
				Context("when the resource type is declared with a direct image:", func() {
					BeforeEach(func() {
						checkPlan.Type = "shared-name"
						checkPlan.TypeImage = atc.TypeImage{
							ImageRef: "registry.example/team-a/tool@sha256:aaa",
						}
						delegateOpts = []engine.DelegateOption{
							engine.WithResourceFactories(fixture.ResourceConfigFactory, fixture.ResourceCacheFactory, nil),
						}
					})

					It("checks in that image", func() {
						Expect(stepErr).ToNot(HaveOccurred())
						Expect(chosenContainer.Spec.ImageSpec.ImageURL).To(Equal("registry.example/team-a/tool@sha256:aaa"))
					})

					// The runtime's check eligibility owns the pod by the
					// type whose image runs: the plan's, never a name.
					It("names the plan's resource type on the container spec", func() {
						Expect(stepErr).ToNot(HaveOccurred())
						Expect(chosenContainer.Spec.StepResourceType).To(Equal("shared-name"))
					})

					It("creates the resource config under the pinned image", func() {
						pinned := resourceConfig.CreatedByResourceCache()
						Expect(pinned).ToNot(BeNil())
						Expect(pinned.Version()).To(Equal(atc.Version{"digest": "sha256:aaa"}))
						Expect(resourceConfig.OriginBaseResourceType().Name).To(Equal("registry-image"))

						otherType, otherSource, otherVersion := db.PinnedImage("registry.example/team-b/tool@sha256:bbb")
						otherPinned, err := fixture.ResourceCacheFactory.FindOrCreateResourceCache(
							db.ForBuild(realBuild.ID()), otherType, otherVersion, otherSource, nil, nil,
						)
						Expect(err).NotTo(HaveOccurred())
						otherImage, err := fixture.ResourceConfigFactory.FindOrCreateResourceConfig(
							"shared-name",
							atc.Source{"some": "super-secret-source"},
							otherPinned,
						)
						Expect(err).NotTo(HaveOccurred())
						Expect(otherImage.ID()).NotTo(Equal(resourceConfig.ID()))
					})
				})

				Context("when using a custom resource type", func() {
					var (
						fetchedImageArtifact *runtimetest.Volume
						imageResourceCache   db.ResourceCache
					)

					BeforeEach(func() {
						checkPlan.TypeImage.GetPlan = &atc.Plan{
							ID: "1/image-get",
							Get: &atc.GetPlan{
								Name:   "some-custom-type",
								Type:   "another-custom-type",
								Source: atc.Source{"some-custom": "((source-var))"},
								Params: atc.Params{"some-custom": "((params-var))"},
							},
						}

						checkPlan.TypeImage.CheckPlan = &atc.Plan{
							ID: "1/image-check",
							Check: &atc.CheckPlan{
								Name:   "some-custom-type",
								Type:   "another-custom-type",
								Source: atc.Source{"some-custom": "((source-var))"},
							},
						}

						checkPlan.Type = "some-custom-type"

						fetchedImageArtifact = runtimetest.NewVolume("some-volume")

						var err error
						imageResourceCache, err = fixture.ResourceCacheFactory.FindOrCreateResourceCache(
							db.ForBuild(realBuild.ID()),
							"another-custom-type",
							atc.Version{"some": "image-version"},
							atc.Source{"some-custom": "super-secret-source"},
							nil,
							nil,
						)
						Expect(err).NotTo(HaveOccurred())

						imageStepper.artifact = fetchedImageArtifact
						imageStepper.cache = imageResourceCache
						stepper = imageStepper.step
					})

					It("fetches the resource type image", func() {
						Expect(imageStepper.ranPlans).To(Equal([]atc.Plan{
							*checkPlan.TypeImage.CheckPlan,
							*checkPlan.TypeImage.GetPlan,
						}))
						Expect(chosenContainer.Spec.ImageSpec.Privileged).To(BeFalse())
					})

					It("sets the image spec in the container spec", func() {
						Expect(chosenContainer.Spec.ImageSpec).To(Equal(runtime.ImageSpec{
							ImageArtifact:    fetchedImageArtifact,
							ResourceType:     "some-custom-type",
							FetchedImageType: "another-custom-type",
						}))
					})

					It("creates the resource config using the image resource cache", func() {
						Expect(resourceConfig.CreatedByResourceCache()).NotTo(BeNil())
						Expect(resourceConfig.CreatedByResourceCache().ID()).To(Equal(imageResourceCache.ID()))
						expectedCustomConfig, err := fixture.ResourceConfigFactory.FindOrCreateResourceConfig(
							"some-custom-type",
							atc.Source{"some": "super-secret-source"},
							imageResourceCache,
						)
						Expect(err).NotTo(HaveOccurred())
						Expect(resourceConfig.ID()).To(Equal(expectedCustomConfig.ID()))
					})

					Context("when the resource type is privileged", func() {
						BeforeEach(func() {
							checkPlan.TypeImage.Privileged = true
						})

						It("fetches the image with privileged", func() {
							Expect(chosenContainer.Spec.ImageSpec.Privileged).To(BeTrue())
						})
					})

					Context("when the timeout is bogus", func() {
						BeforeEach(func() {
							checkPlan.Timeout = "bogus"
						})

						It("fails miserably", func() {
							Expect(stepErr).To(MatchError(ContainSubstring("parse timeout: time: invalid duration \"bogus\"")))
						})
					})
				})

				Context("when there is default check timeout", func() {
					BeforeEach(func() {
						defaultTimeout = time.Minute * 30
					})

					It("enforces it on the check", func() {
						t, ok := chosenContainer.ContextOfRun().Deadline()
						Expect(ok).To(BeTrue())
						Expect(t).To(BeTemporally("~", time.Now().Add(time.Minute*30), time.Minute))
					})
				})

				Context("when there is default check timeout and the plan specifies a timeout also", func() {
					BeforeEach(func() {
						defaultTimeout = time.Minute * 30
						checkPlan.Timeout = "1h"
					})

					It("enforces the plan's timeout on the check", func() {
						t, ok := chosenContainer.ContextOfRun().Deadline()
						Expect(ok).To(BeTrue())
						Expect(t).To(BeTemporally("~", time.Now().Add(time.Hour), time.Minute))
					})
				})

				Context("when the plan is for a resource", func() {
					BeforeEach(func() {
						checkPlan.Resource = "some-resource"
					})

					It("points the resource or resource type to the scope", func() {
						resource, found, err := realPipeline.Resource("some-resource")
						Expect(err).NotTo(HaveOccurred())
						Expect(found).To(BeTrue())
						Expect(resource.ResourceConfigScopeID()).To(Equal(resourceConfigScope.ID()))
					})

					It("uses build step container owner", func() {
						Expect(chosenContainer.RunningProcesses()).To(HaveLen(1))
					})

					It("update scope's check start time", func() {
						Expect(delegate.startTimeUpdates).To(HaveLen(1))
						Expect(delegate.startTimeUpdates[0].scope.ID()).To(Equal(resourceConfigScope.ID()))
						Expect(delegate.startTimeUpdates[0].nestedCheck).To(BeFalse())
					})
				})

				Context("when the plan is nested", func() {
					BeforeEach(func() {
						checkPlan.Resource = ""
						checkPlan.ResourceType = "some-resource-type"
					})

					It("points the resource or resource type to the scope", func() {
						resourceType, found, err := realPipeline.ResourceType("some-resource-type")
						Expect(err).NotTo(HaveOccurred())
						Expect(found).To(BeTrue())
						Expect(resourceType.ResourceConfigScopeID()).To(Equal(resourceConfigScope.ID()))
					})

					It("uses delegate's container owner", func() {
						Expect(delegate.containerOwnerCount).To(Equal(1))
						Expect(chosenContainer.RunningProcesses()).To(HaveLen(1))
					})

					It("update scope's check start time", func() {
						Expect(delegate.startTimeUpdates).To(HaveLen(1))
						Expect(delegate.startTimeUpdates[0].scope.ID()).To(Equal(resourceConfigScope.ID()))
						Expect(delegate.startTimeUpdates[0].nestedCheck).To(BeTrue())
					})
				})

				Context("when the plan specifies a timeout", func() {
					BeforeEach(func() {
						checkPlan.Timeout = "1ms"

						chosenContainer.ProcessDefs[0].Stub.Do = func(ctx context.Context, _ *runtimetest.Process) error {
							select {
							case <-ctx.Done():
								return fmt.Errorf("wrapped: %w", ctx.Err())
							case <-time.After(100 * time.Millisecond):
								return nil
							}
						}
					})

					It("fails without error", func() {
						Expect(stepOk).To(BeFalse())
						Expect(stepErr).To(BeNil())
					})

					It("emits an Errored event", func() {
						Expect(execBuildErrorMessages(fixture, realBuild)).To(Equal([]string{exec.TimeoutLogMessage}))
					})
				})

				// A check that loses its pod as its timeout expires ends as a
				// timeout, with no error, and waits on no pod. Nothing showed
				// the lost run dead, so the build is told: a sibling's
				// interruption must not rerun the build beside it.
				Context("when the check's pod is lost as its timeout expires", func() {
					var lostRuns *exec.LostRuns

					BeforeEach(func() {
						checkPlan.Timeout = "1ms"
						ctx, lostRuns = exec.WithLostRuns(ctx)

						chosenContainer.ProcessDefs[0].Stub.Do = func(ctx context.Context, _ *runtimetest.Process) error {
							<-ctx.Done()
							return runtime.NewInterruptionError(runtime.Interruption{
								Reason: runtime.InterruptionPreempted, Pod: "check-pod", Node: "spot-1", CommandStarted: true,
							}, ctx.Err())
						}
					})

					It("ends as a timeout, and tells the build its lost run may still be alive", func() {
						Expect(stepOk).To(BeFalse())
						Expect(stepErr).To(BeNil())
						Expect(execBuildErrorMessages(fixture, realBuild)).To(Equal([]string{exec.TimeoutLogMessage}))
						Expect(lostRuns.MayBeAlive()).To(BeTrue())
					})
				})

				// A deadline that is not the step's own -- a ledger or witness budget
				// that stalled underneath the process -- is not the step timing out. A
				// step that failed on it would decide an outcome nobody proved.
				Context("when the process reports a deadline that is not the step's own", func() {
					BeforeEach(func() {
						chosenContainer.ProcessDefs[0].Stub.Do = func(context.Context, *runtimetest.Process) error {
							return fmt.Errorf("recording the exact outcome: %w", context.DeadlineExceeded)
						}
					})

					It("errors rather than failing on a timeout", func() {
						Expect(stepErr).To(MatchError(ContainSubstring("recording the exact outcome")))
						Expect(execBuildErrorMessages(fixture, realBuild)).NotTo(ContainElement(exec.TimeoutLogMessage))
					})
				})

				Context("when aborted while the process reports a deadline that is not the step's own", func() {
					BeforeEach(func() {
						cancel()
						chosenContainer.ProcessDefs[0].Stub.Do = func(ctx context.Context, _ *runtimetest.Process) error {
							return errors.Join(fmt.Errorf("recording the exact outcome: %w", context.DeadlineExceeded), ctx.Err())
						}
					})

					It("reports the abort", func() {
						Expect(errors.Is(stepErr, context.Canceled)).To(BeTrue(), "%v", stepErr)
					})
				})

				Context("uses containerspec", func() {
					It("with certs volume mount", func() {
						Expect(chosenContainer.Spec.CertsBindMount).To(BeTrue())
					})

					It("uses base type for image", func() {
						Expect(chosenContainer.Spec.ImageSpec).To(Equal(runtime.ImageSpec{
							ResourceType: "some-base-type",
						}))
					})

					It("does not set the workdir", func() {
						Expect(chosenContainer.Spec.Dir).To(Equal(""))
					})

					Context("when tracing is enabled", func() {
						var spanRecorder *tracetest.SpanRecorder
						var runSpanContext trace.SpanContext

						BeforeEach(func() {
							spanRecorder = new(tracetest.SpanRecorder)
							tp := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(spanRecorder), sdktrace.WithSyncer(tracetest.NewInMemoryExporter()))
							tracing.ConfigureTraceProvider(tp)

							chosenContainer.ProcessDefs[0].Stub.Do = func(ctx context.Context, _ *runtimetest.Process) error {
								runSpanContext = tracing.FromContext(ctx).SpanContext()
								return nil
							}
						})

						AfterEach(func() {
							tracing.Configured = false
						})

						It("populates the TRACEPARENT env var", func() {
							Expect(chosenContainer.Spec.Env).To(ContainElement(MatchRegexp(`TRACEPARENT=.+`)))
						})

						It("propagates the step span into the container run", func() {
							ended := spanRecorder.Ended()
							Expect(ended).To(HaveLen(1))
							Expect(runSpanContext).To(Equal(ended[0].SpanContext()))
						})

						It("adds state-transition span events", func() {
							ended := spanRecorder.Ended()
							Expect(ended).To(HaveLen(1))
							eventNames := []string{}
							for _, e := range ended[0].Events() {
								eventNames = append(eventNames, e.Name)
							}
							Expect(eventNames).To(ContainElement("step.initializing"))
							Expect(eventNames).To(ContainElement("step.starting"))
							Expect(eventNames).To(ContainElement("step.finished"))
						})
					})
				})
			})

			Context("with tracing configured", func() {
				var tracedVersion atc.Version

				BeforeEach(func() {
					exporter := tracetest.NewInMemoryExporter()
					tp := sdktrace.NewTracerProvider(sdktrace.WithSyncer(exporter))
					tracing.ConfigureTraceProvider(tp)

					tracedVersion = atc.Version{"trace": "persisted"}
					chosenContainer.ProcessDefs[0].Stub.Output = []atc.Version{tracedVersion}
				})

				AfterEach(func() {
					tracing.Configured = false
				})

				It("propagates span context to scope", func() {
					version, found, err := resourceConfigScope.FindVersion(tracedVersion)
					Expect(err).NotTo(HaveOccurred())
					Expect(found).To(BeTrue())
					reloaded, err := version.Reload()
					Expect(err).NotTo(HaveOccurred())
					Expect(reloaded).To(BeTrue())
					traceID := delegate.span.SpanContext().TraceID().String()
					traceParent := version.SpanContext().Get("traceparent")
					Expect(traceParent).To(ContainSubstring(traceID))
				})
			})

			Context("having RunCheckStep succeed", func() {
				BeforeEach(func() {
					chosenContainer.ProcessDefs[0].Stub.Output = []atc.Version{
						{"version": "1"},
						{"version": "2"},
					}
				})

				It("succeeds", func() {
					Expect(stepOk).To(BeTrue())
				})

				It("saves the versions to the config scope", func() {
					Expect(delegate.configs).To(HaveLen(1))
					config := delegate.configs[0]
					Expect(config.ID()).To(Equal(expectedConfig.ID()))
					Expect(config.OriginBaseResourceType().Name).To(Equal("some-base-type"))
					Expect(resourceConfigScope.ResourceConfig().ID()).To(Equal(config.ID()))

					for _, expectedVersion := range []atc.Version{{"version": "1"}, {"version": "2"}} {
						version, found, err := resourceConfigScope.FindVersion(expectedVersion)
						Expect(err).NotTo(HaveOccurred())
						Expect(found).To(BeTrue())
						reloaded, err := version.Reload()
						Expect(err).NotTo(HaveOccurred())
						Expect(reloaded).To(BeTrue())
						Expect(atc.Version(version.Version())).To(Equal(expectedVersion))
					}
				})

				It("stores the latest version as the step result", func() {
					var val atc.Version
					Expect(runState.Result(planID, &val)).To(BeTrue())
					persistedVersion, found, err := resourceConfigScope.FindVersion(atc.Version{"version": "2"})
					Expect(err).NotTo(HaveOccurred())
					Expect(found).To(BeTrue())
					reloaded, err := persistedVersion.Reload()
					Expect(err).NotTo(HaveOccurred())
					Expect(reloaded).To(BeTrue())
					Expect(val).To(Equal(atc.Version(persistedVersion.Version())))
				})

				It("emits a successful Finished event", func() {
					Expect(execBuildFinishEvents(fixture, realBuild)).To(HaveLen(1))
					Expect(execBuildFinishEvents(fixture, realBuild)[0].Succeeded).To(BeTrue())
				})

				Context("when no versions are returned", func() {
					BeforeEach(func() {
						chosenContainer.ProcessDefs[0].Stub.Output = []atc.Version{}
					})

					It("succeeds", func() {
						Expect(stepErr).ToNot(HaveOccurred())
						Expect(stepOk).To(BeTrue())
					})

					It("does not store a version", func() {
						var dst any
						Expect(runState.Result(planID, &dst)).To(BeFalse())
					})
				})

				Context("before running the check", func() {
					var (
						lastCheckAtRun db.LastCheck
						lastCheckErr   error
					)

					BeforeEach(func() {
						chosenContainer.ProcessDefs[0].Stub.Do = func(_ context.Context, _ *runtimetest.Process) error {
							lastCheckAtRun, lastCheckErr = resourceConfigScope.LastCheck()
							return nil
						}
					})

					It("updates the scope's last check start time", func() {
						Expect(lastCheckErr).NotTo(HaveOccurred())
						Expect(lastCheckAtRun.StartTime).To(BeTemporally("~", time.Now(), time.Minute))
						Expect(chosenContainer.RunningProcesses()).To(HaveLen(1))
					})
				})

				Context("after saving", func() {
					It("updates the scope's last check end time", func() {
						lastCheck, err := resourceConfigScope.LastCheck()
						Expect(err).NotTo(HaveOccurred())
						Expect(lastCheck.EndTime).To(BeTemporally(">=", lastCheck.StartTime))
						Expect(lastCheck.Succeeded).To(BeTrue())
					})

					It("releases the lock", func() {
						_, found, err := resourceConfigScope.FindVersion(atc.Version{"version": "2"})
						Expect(err).NotTo(HaveOccurred())
						Expect(found).To(BeTrue())
						Expect(delegate.lockReleases).To(Equal(1))
					})
				})
			})

			Context("having the check step erroring", func() {
				BeforeEach(func() {
					chosenContainer.ProcessDefs[0].Stub.Err = "run-check-step-err"
				})

				It("errors", func() {
					Expect(stepErr).To(MatchError(ContainSubstring("run-check-step-err")))
				})

				It("updates the scope's last check end time", func() {
					lastCheck, err := resourceConfigScope.LastCheck()
					Expect(err).NotTo(HaveOccurred())
					Expect(lastCheck.EndTime).To(BeTemporally("~", time.Now(), time.Minute))
					Expect(lastCheck.Succeeded).To(BeFalse())
				})

				// Finished is for script success/failure, whereas this is an error
				It("does not emit a Finished event", func() {
					Expect(execBuildFinishEvents(fixture, realBuild)).To(BeEmpty())
				})
			})

			// A check whose pod is lost is run again inside the step: under
			// the lock it already holds, past the interval gate it already
			// passed, and before the scope is told the check ended. Told at
			// the interruption, the scope would say a check just ended and
			// the step, run again from the top, would not run at all.
			Context("when the check's pod is lost with its node", func() {
				var (
					runs    int
					repeats []*runtime.Repeat
					lost    int
				)

				BeforeEach(func() {
					runs, repeats = 0, nil
					chosenContainer.ProcessDefs[0].Stub.Call = func(_ context.Context, process *runtimetest.Process) (runtime.ProcessResult, error) {
						runs++
						repeats = append(repeats, chosenContainer.Spec.Repeat)
						if runs <= lost {
							return runtime.ProcessResult{}, runtime.NewInterruptionError(runtime.Interruption{
								Reason: runtime.InterruptionPreempted, Pod: "check-pod", Node: fmt.Sprintf("spot-%d", runs), CommandStarted: true,
							}, errors.New("pod interrupted"))
						}
						_, _ = io.WriteString(process.Stdout(), `[{"ref":"v1"}]`)
						return runtime.ProcessResult{}, nil
					}
					// One process for each run the budget allows.
					definition := chosenContainer.ProcessDefs[0]
					chosenContainer.ProcessDefs = append(chosenContainer.ProcessDefs, definition, definition)
				})

				Context("once", func() {
					BeforeEach(func() { lost = 1 })

					It("runs the check again in a container that is a repeat, and succeeds", func() {
						Expect(stepErr).ToNot(HaveOccurred())
						Expect(stepOk).To(BeTrue())
						Expect(runs).To(Equal(2))
						Expect(fakePool.FindOrSelectWorkerCallCount()).To(Equal(2))
						Expect(repeats[0]).To(BeNil())
						Expect(repeats[1].Number).To(Equal(1))
						Expect(repeats[1].LostNodes).To(Equal([]string{"spot-1"}))
					})

					It("tells the scope the check ended once, and that it succeeded", func() {
						Expect(delegate.endTimeUpdates).To(Equal([]bool{true}))
						lastCheck, err := resourceConfigScope.LastCheck()
						Expect(err).NotTo(HaveOccurred())
						Expect(lastCheck.Succeeded).To(BeTrue())
					})

					It("says so in the check's log, and holds the lock throughout", func() {
						Expect(execBuildLog(fixture, realBuild, event.OriginSourceStderr)).To(ContainSubstring("running the step again on another node (repeat 1 of 2)"))
						Expect(delegate.lockReleases).To(Equal(1))
					})
				})

				Context("three times", func() {
					BeforeEach(func() { lost = 3 })

					It("ends errored with the interruption as its typed cause", func() {
						Expect(runs).To(Equal(3))
						interruption, ok := runtime.InterruptionOf(stepErr)
						Expect(ok).To(BeTrue(), "got %v", stepErr)
						Expect(interruption.Node).To(Equal("spot-3"))
						Expect(stepErr).To(MatchError(ContainSubstring("nodes spot-1, spot-2, spot-3")))
					})

					It("tells the scope the check ended once, and that it did not succeed", func() {
						Expect(delegate.endTimeUpdates).To(Equal([]bool{false}))
					})
				})

				// A check that gives up has no repeat after it to show its
				// last lost run dead, and the build it runs in (a get's
				// resource type, a task's image) may be rerun.
				Context("three times, by a runtime that can show a lost run dead", func() {
					var confirmed []string

					BeforeEach(func() {
						lost = 3
						confirmed = nil
						call := chosenContainer.ProcessDefs[0].Stub.Call
						for i := range chosenContainer.ProcessDefs {
							chosenContainer.ProcessDefs[i].Stub.Call = func(ctx context.Context, process *runtimetest.Process) (runtime.ProcessResult, error) {
								result, err := call(ctx, process)
								if err == nil {
									return result, nil
								}
								node := fmt.Sprintf("spot-%d", runs)
								return result, &confirmableLoss{error: err, confirm: func(context.Context) error {
									confirmed = append(confirmed, node)
									return errors.New("still there")
								}}
							}
						}
					})

					It("asks for the last one, and ends with a run that may still be alive when it is not", func() {
						Expect(confirmed).To(Equal([]string{"spot-3"}))
						Expect(exec.InterruptedRunMayBeAlive(stepErr)).To(BeTrue())
						_, only := exec.EndedByInterruption(stepErr)
						Expect(only).To(BeTrue())
					})
				})

				Context("under a step that turned repeats off", func() {
					BeforeEach(func() {
						lost = 1
						ctx = exec.ContextWithoutInterruptionRepeats(ctx)
					})

					It("is not run again, and tells the scope once", func() {
						Expect(runs).To(Equal(1))
						_, ok := runtime.InterruptionOf(stepErr)
						Expect(ok).To(BeTrue(), "got %v", stepErr)
						Expect(delegate.endTimeUpdates).To(Equal([]bool{false}))
					})
				})

				Context("when the step it runs inside is itself a repeat", func() {
					BeforeEach(func() {
						lost = 1
						ctx = runtime.WithRepeat(ctx, runtime.Repeat{Number: 2, ID: "the-task's", LostNodes: []string{"task-node"}})
					})

					It("does not take the outer step's repeat for its own", func() {
						Expect(repeats[0]).To(BeNil())
						Expect(repeats[1].Number).To(Equal(1))
						Expect(repeats[1].ID).ToNot(Equal("the-task's"))
						Expect(repeats[1].LostNodes).To(Equal([]string{"spot-1"}))
					})
				})
			})

			Context("with a script failure", func() {
				BeforeEach(func() {
					chosenContainer.ProcessDefs[0].Stub.ExitStatus = 42
				})

				It("does not error", func() {
					// don't return an error - the script output has already been
					// printed, and emitting an errored event would double it up
					Expect(stepErr).ToNot(HaveOccurred())
				})

				It("updates the scope's last check end time", func() {
					lastCheck, err := resourceConfigScope.LastCheck()
					Expect(err).NotTo(HaveOccurred())
					Expect(lastCheck.EndTime).To(BeTemporally("~", time.Now(), time.Minute))
					Expect(lastCheck.Succeeded).To(BeFalse())
				})

				It("emits a failed Finished event", func() {
					Expect(execBuildFinishEvents(fixture, realBuild)).To(HaveLen(1))
					Expect(execBuildFinishEvents(fixture, realBuild)[0].Succeeded).To(BeFalse())
				})
			})

			Context("having SaveVersions failing", func() {
				var expectedErr error

				BeforeEach(func() {
					expectedErr = errors.New("save-versions-err")
					scopeWrapper = func(scope db.ResourceConfigScope) db.ResourceConfigScope {
						return saveVersionsErrorScope{ResourceConfigScope: scope, err: expectedErr}
					}
				})

				It("errors", func() {
					Expect(stepErr).To(HaveOccurred())
					Expect(errors.Is(stepErr, expectedErr)).To(BeTrue())
				})
			})

			Context("when SaveVersions fails with FK violation (scope deleted by GC)", func() {
				BeforeEach(func() {
					scopeWrapper = func(scope db.ResourceConfigScope) db.ResourceConfigScope {
						return saveVersionsErrorScope{
							ResourceConfigScope: scope,
							err: fmt.Errorf(
								"save versions: %w",
								&pgconn.PgError{Code: pgerrcode.ForeignKeyViolation},
							),
						}
					}
				})

				It("does not error", func() {
					Expect(stepErr).NotTo(HaveOccurred())
				})

				It("finishes with failure (non-fatal)", func() {
					Expect(execBuildFinishEvents(fixture, realBuild)).To(HaveLen(1))
					Expect(execBuildFinishEvents(fixture, realBuild)[0].Succeeded).To(BeFalse())
				})
			})
		})
	})

	Context("having credentials in the config", func() {
		BeforeEach(func() {
			checkPlan.Source = atc.Source{"some": "((missing-cred))"}
		})

		Context("having cred evaluation failing", func() {
			It("errors", func() {
				Expect(stepErr).To(HaveOccurred())
			})
		})
	})

	Context("when PointToCheckedConfig fails with FK violation (scope deleted by GC)", func() {
		BeforeEach(func() {
			pointToCheckedConfigErr = &pgconn.PgError{Code: pgerrcode.ForeignKeyViolation}
		})

		It("does not error", func() {
			Expect(stepErr).NotTo(HaveOccurred())
		})

		It("finishes with failure (non-fatal)", func() {
			Expect(execBuildFinishEvents(fixture, realBuild)).To(HaveLen(1))
			Expect(execBuildFinishEvents(fixture, realBuild)[0].Succeeded).To(BeFalse())
		})
	})

	// MO-02, MO-03, MO-04: Check metrics
	Describe("Check Metrics", func() {
		BeforeEach(func() {
			// Drain any leftover metric state from other tests
			metric.Metrics.ChecksStarted.Delta()
			metric.Metrics.ChecksFinishedWithSuccess.Delta()
			metric.Metrics.ChecksFinishedWithError.Delta()
		})

		Context("when a check succeeds with versions", func() {
			BeforeEach(func() {
				chosenContainer.ProcessDefs[0].Stub.Output = []atc.Version{
					{"version": "1"},
				}
			})

			// MO-02: ChecksStarted incremented at execution start
			It("increments ChecksStarted", func() {
				Expect(stepOk).To(BeTrue())
				Expect(metric.Metrics.ChecksStarted.Delta()).To(BeNumerically("==", 1))
			})

			// MO-03: ChecksFinishedWithSuccess incremented on success
			It("increments ChecksFinishedWithSuccess", func() {
				Expect(stepOk).To(BeTrue())
				Expect(metric.Metrics.ChecksFinishedWithSuccess.Delta()).To(BeNumerically("==", 1))
			})

			It("does not increment ChecksFinishedWithError", func() {
				Expect(stepOk).To(BeTrue())
				Expect(metric.Metrics.ChecksFinishedWithError.Delta()).To(BeNumerically("==", 0))
			})
		})

		Context("when a check fails with non-zero exit", func() {
			BeforeEach(func() {
				chosenContainer.ProcessDefs[0].Stub.ExitStatus = 1
			})

			// MO-04: ChecksFinishedWithError incremented on failure
			It("increments ChecksFinishedWithError", func() {
				Expect(stepOk).To(BeFalse())
				Expect(metric.Metrics.ChecksFinishedWithError.Delta()).To(BeNumerically("==", 1))
			})

			It("increments ChecksStarted", func() {
				Expect(stepOk).To(BeFalse())
				Expect(metric.Metrics.ChecksStarted.Delta()).To(BeNumerically("==", 1))
			})

			It("does not increment ChecksFinishedWithSuccess", func() {
				Expect(stepOk).To(BeFalse())
				Expect(metric.Metrics.ChecksFinishedWithSuccess.Delta()).To(BeNumerically("==", 0))
			})
		})

		Context("when a check times out", func() {
			BeforeEach(func() {
				checkPlan.Timeout = "1ms"

				chosenContainer.ProcessDefs[0].Stub.Do = func(ctx context.Context, _ *runtimetest.Process) error {
					select {
					case <-ctx.Done():
						return fmt.Errorf("wrapped: %w", ctx.Err())
					case <-time.After(100 * time.Millisecond):
						return nil
					}
				}
			})

			It("increments ChecksFinishedWithError on timeout", func() {
				Expect(stepOk).To(BeFalse())
				Expect(metric.Metrics.ChecksFinishedWithError.Delta()).To(BeNumerically("==", 1))
			})

			It("increments ChecksStarted", func() {
				Expect(stepOk).To(BeFalse())
				Expect(metric.Metrics.ChecksStarted.Delta()).To(BeNumerically("==", 1))
			})
		})

		Context("when WaitToRun returns run=false", func() {
			BeforeEach(func() {
				checkPlan.Interval = atc.CheckEvery{Never: true}
			})

			It("does not increment ChecksStarted", func() {
				Expect(stepOk).To(BeTrue())
				Expect(metric.Metrics.ChecksStarted.Delta()).To(BeNumerically("==", 0))
			})
		})
	})

	Context("native resolution for registry-image", func() {
		var fakeResolver *imageresolvertesting.FakeResolver

		BeforeEach(func() {
			fakeResolver = new(imageresolvertesting.FakeResolver)
			checkStepOpts = []exec.CheckStepOption{exec.WithCheckResolver(fakeResolver)}

			checkPlan = atc.CheckPlan{
				Name: "some-registry-image",
				Type: "registry-image",
				Source: atc.Source{
					"repository": "gcr.io/my-project/my-image",
					"tag":        "latest",
				},
				TypeImage: atc.TypeImage{
					BaseType: "registry-image",
				},
			}
		})

		AfterEach(func() {
			checkStepOpts = nil
		})

		Context("when the resolver succeeds", func() {
			BeforeEach(func() {
				fakeResolver.ResolveReturns("sha256:abc123def456", nil)
			})

			It("resolves natively without creating a container", func() {
				Expect(stepErr).ToNot(HaveOccurred())
				Expect(stepOk).To(BeTrue())

				Expect(fakeResolver.ResolveCallCount()).To(Equal(1))
				_, repo, tag, opts := fakeResolver.ResolveArgsForCall(0)
				auth := opts.Auth
				Expect(repo).To(Equal("gcr.io/my-project/my-image"))
				Expect(tag).To(Equal("latest"))
				Expect(auth).To(BeNil())

				// Should NOT have selected a worker or created a container.
				Expect(fakePool.FindOrSelectWorkerCallCount()).To(Equal(0))
			})

			It("saves the resolved version", func() {
				expectedVersion := atc.Version{"digest": "sha256:abc123def456"}
				version, found, err := resourceConfigScope.FindVersion(expectedVersion)
				Expect(err).NotTo(HaveOccurred())
				Expect(found).To(BeTrue())
				reloaded, err := version.Reload()
				Expect(err).NotTo(HaveOccurred())
				Expect(reloaded).To(BeTrue())
				Expect(atc.Version(version.Version())).To(Equal(expectedVersion))
			})

			It("stores the result in run state", func() {
				var val atc.Version
				Expect(runState.Result(planID, &val)).To(BeTrue())
				Expect(val).To(Equal(atc.Version{"digest": "sha256:abc123def456"}))
			})

			It("updates check timestamps and metrics", func() {
				Expect(metric.Metrics.ChecksStarted.Delta()).To(BeNumerically(">=", 1))
				Expect(metric.Metrics.ChecksFinishedWithSuccess.Delta()).To(BeNumerically(">=", 1))
			})
		})

		Context("with explicit username/password", func() {
			BeforeEach(func() {
				checkPlan.Source = atc.Source{
					"repository": "private.registry.io/image",
					"username":   "my-user",
					"password":   "my-pass",
				}
				fakeResolver.ResolveReturns("sha256:deadbeef", nil)
			})

			It("passes BasicAuth to the resolver", func() {
				Expect(stepErr).ToNot(HaveOccurred())
				Expect(fakeResolver.ResolveCallCount()).To(Equal(1))
				_, _, _, opts := fakeResolver.ResolveArgsForCall(0)
				auth := opts.Auth
				Expect(auth).ToNot(BeNil())
				Expect(auth.Username).To(Equal("my-user"))
				Expect(auth.Password).To(Equal("my-pass"))
				Expect(opts.Insecure).To(BeFalse())
			})
		})

		Context("with insecure: true", func() {
			BeforeEach(func() {
				checkPlan.Source = atc.Source{
					"repository": "registry.example:5000/image",
					"insecure":   true,
				}
				fakeResolver.ResolveReturns("sha256:deadbeef", nil)
			})

			It("tells the resolver the registry is insecure", func() {
				Expect(stepErr).ToNot(HaveOccurred())
				Expect(fakeResolver.ResolveCallCount()).To(Equal(1))
				_, _, _, opts := fakeResolver.ResolveArgsForCall(0)
				Expect(opts.Insecure).To(BeTrue())
			})
		})

		Context("when the resolver fails", func() {
			BeforeEach(func() {
				fakeResolver.ResolveReturns("", errors.New("UNAUTHORIZED"))
			})

			It("returns an error and does not save versions", func() {
				Expect(stepErr).To(HaveOccurred())
				Expect(stepErr.Error()).To(ContainSubstring("UNAUTHORIZED"))
				_, found, err := resourceConfigScope.FindVersion(atc.Version{"digest": "sha256:abc123def456"})
				Expect(err).NotTo(HaveOccurred())
				Expect(found).To(BeFalse())
			})

			It("increments the error metric", func() {
				Expect(metric.Metrics.ChecksFinishedWithError.Delta()).To(BeNumerically(">=", 1))
			})
		})

		// A registry that accepts the connection and never answers would hold
		// the resource checking lock for as long as the resolve runs.
		Context("when the registry accepts the connection and never answers", func() {
			var resolveCtxErr error

			BeforeEach(func() {
				resolveCtxErr = nil
				checkPlan.Timeout = "100ms"
				fakeResolver.ResolveStub(func(rctx context.Context, _ string, _ string, _ imageresolver.Options) (string, error) {
					select {
					case <-rctx.Done():
						resolveCtxErr = rctx.Err()
						return "", fmt.Errorf("wrapped: %w", rctx.Err())
					case <-time.After(5 * time.Second):
						return "", errors.New("the resolve was not bounded by the check timeout")
					}
				})
			})

			It("bounds the resolve by the check timeout and errors the check as timed out", func() {
				Expect(resolveCtxErr).To(Equal(context.DeadlineExceeded))
				Expect(stepErr).ToNot(HaveOccurred())
				Expect(stepOk).To(BeFalse())
				Expect(execBuildErrorMessages(fixture, realBuild)).To(Equal([]string{exec.TimeoutLogMessage}))
			})
		})

		// A slice, not a map: every parallel process must build the same tree.
		for _, unresolved := range []struct {
			field string
			value any
		}{
			{"semver_constraint", "~1.2"},
			{"ca_certs", []any{"-----BEGIN CERTIFICATE-----"}},
		} {
			field, value := unresolved.field, unresolved.value
			Context("when the source sets "+field, func() {
				BeforeEach(func() {
					checkPlan.Source = atc.Source{
						"repository": "gcr.io/my-project/my-image",
						field:        value,
					}
				})

				It("runs the registry-image resource's check in a container instead of resolving natively", func() {
					Expect(fakeResolver.ResolveCallCount()).To(Equal(0))
					Expect(fakePool.FindOrSelectWorkerCallCount()).To(Equal(1))
				})
			})
		}

		Context("when the type is not registry-image", func() {
			BeforeEach(func() {
				checkPlan.Type = "git"
				checkPlan.Source = atc.Source{"uri": "https://example.com/repo.git"}
				checkPlan.TypeImage = atc.TypeImage{BaseType: "git"}
			})

			It("falls back to container-based check", func() {
				// The resolver should NOT be called.
				Expect(fakeResolver.ResolveCallCount()).To(Equal(0))
				// A worker should be selected for the container check.
				Expect(fakePool.FindOrSelectWorkerCallCount()).To(Equal(1))
			})
		})
	})
})
