package exec_test

import (
	"context"
	"errors"
	"fmt"
	"time"

	"code.cloudfoundry.org/clock"
	"github.com/concourse/concourse/atc"
	"github.com/concourse/concourse/atc/db"
	"github.com/concourse/concourse/atc/engine"
	"github.com/concourse/concourse/atc/event"
	. "github.com/concourse/concourse/atc/exec"
	"github.com/concourse/concourse/atc/runtime"
	"github.com/concourse/concourse/vars"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

var _ = Describe("LogErrorStep", func() {
	var (
		ctx    context.Context
		cancel func()

		fakeStep *scriptedStep

		fixture         *execDBFixture
		build           db.Build
		delegateFactory BuildStepDelegateFactory

		state RunState

		step Step
	)

	BeforeEach(func() {
		ctx, cancel = context.WithCancel(context.Background())

		fakeStep = new(scriptedStep)

		fixture = useExecDB()
		_, _, _, build = createExecJobBuild(
			fixture,
			"log-error-team",
			atc.PipelineRef{Name: "some-pipeline"},
			atc.Config{Jobs: atc.JobConfigs{{Name: "some-job"}}},
			"some-user",
		)

		delegateFactory = buildStepDelegateFactory(func(state RunState) BuildStepDelegate {
			return engine.NewBuildStepDelegate(build, "some-plan-id", state, clock.NewClock(), false)
		})

		state = NewRunState(noopStepper, vars.StaticVariables{})

		step = LogError(fakeStep, delegateFactory)
	})

	AfterEach(func() {
		cancel()
	})

	Describe("Run", func() {
		var runOk bool
		var runErr error

		JustBeforeEach(func() {
			runOk, runErr = step.Run(ctx, state)
		})

		Context("when the inner step does not error", func() {
			BeforeEach(func() {
				fakeStep.RunReturns(true, nil)
			})

			It("returns true", func() {
				Expect(runOk).Should(BeTrue())
			})

			It("returns nil", func() {
				Expect(runErr).To(BeNil())
			})

			It("does not log", func() {
				Expect(execBuildErrorMessages(fixture, build)).To(BeEmpty())
			})
		})

		Context("when the inner step has failed", func() {
			BeforeEach(func() {
				fakeStep.RunReturns(false, nil)
			})

			It("returns false", func() {
				Expect(runOk).Should(BeFalse())
			})

			It("returns nil", func() {
				Expect(runErr).To(BeNil())
			})

			It("does not log", func() {
				Expect(execBuildErrorMessages(fixture, build)).To(BeEmpty())
			})
		})

		Context("when aborted", func() {
			var canceled = fmt.Errorf("wrapped: %w", context.Canceled)

			BeforeEach(func() {
				fakeStep.RunReturns(false, canceled)
			})

			It("propagates the error", func() {
				Expect(runErr).To(Equal(canceled))
			})

			It("logs 'interrupted'", func() {
				Expect(execBuildErrorMessages(fixture, build)).To(Equal([]string{"interrupted"}))
			})
		})

		Context("when timed out", func() {
			var timedOut = fmt.Errorf("wrapped: %w", context.DeadlineExceeded)

			BeforeEach(func() {
				cancel()
				ctx, cancel = context.WithTimeout(context.Background(), time.Nanosecond)
				<-ctx.Done()
				fakeStep.RunReturns(false, timedOut)
			})

			It("propagates the error", func() {
				Expect(runErr).To(Equal(timedOut))
			})

			It("logs 'timeout exceeded'", func() {
				Expect(execBuildErrorMessages(fixture, build)).To(Equal([]string{"timeout exceeded"}))
			})
		})

		// Only the step's own context decides whether it timed out. A
		// deadline from some budget underneath it is an error like any other,
		// and an abort during one is still an abort.
		Context("when the inner step reports a deadline that is not its own", func() {
			var foreign = fmt.Errorf("recording the exact outcome: %w", context.DeadlineExceeded)

			BeforeEach(func() {
				fakeStep.RunReturns(false, foreign)
			})

			It("logs the error itself, not 'timeout exceeded'", func() {
				Expect(execBuildErrorMessages(fixture, build)).To(Equal([]string{foreign.Error()}))
			})
		})

		Context("when aborted while the inner step reports a deadline that is not its own", func() {
			BeforeEach(func() {
				cancel()
				fakeStep.RunReturns(false, errors.Join(
					fmt.Errorf("recording the exact outcome: %w", context.DeadlineExceeded), context.Canceled))
			})

			It("logs 'interrupted'", func() {
				Expect(execBuildErrorMessages(fixture, build)).To(Equal([]string{"interrupted"}))
			})
		})

		// A step whose pod was lost with its node errors the build as any
		// other error does. The build says so in one plain sentence, the
		// error event carries what was lost, and the typed cause is still on
		// the error the engine receives.
		Context("when the inner step's pod was lost", func() {
			lost := runtime.Interruption{Reason: runtime.InterruptionPreempted, Pod: "task-abc", Node: "spot-1", CommandStarted: true}
			interrupted := fmt.Errorf("exec in pod: %w", runtime.NewInterruptionError(lost, errors.New("pod task-abc is being deleted")))

			BeforeEach(func() {
				fakeStep.RunReturns(false, interrupted)
			})

			It("propagates the error with its typed cause", func() {
				Expect(runErr).To(Equal(interrupted))
				got, ok := runtime.InterruptionOf(runErr)
				Expect(ok).To(BeTrue())
				Expect(got).To(Equal(lost))
			})

			It("states the interruption plainly, without the transport's wrapping", func() {
				Expect(execBuildErrorMessages(fixture, build)).To(Equal([]string{
					"the step's pod task-abc was lost: it was preempted on node spot-1; its command had started (pod task-abc is being deleted)",
				}))
			})

			It("records the interruption on the error event", func() {
				var recorded []*event.Interruption
				for _, e := range execBuildEvents(fixture, build) {
					if errored, ok := e.(event.Error); ok {
						recorded = append(recorded, errored.Interruption)
					}
				}
				Expect(recorded).To(Equal([]*event.Interruption{{
					Reason: "preempted", Pod: "task-abc", Node: "spot-1", CommandStarted: true,
				}}))
			})

			Context("when the step was aborted as well", func() {
				BeforeEach(func() {
					cancel()
				})

				It("logs 'interrupted', the abort's word, and records no pod loss", func() {
					Expect(execBuildErrorMessages(fixture, build)).To(Equal([]string{"interrupted"}))
					for _, e := range execBuildEvents(fixture, build) {
						if errored, ok := e.(event.Error); ok {
							Expect(errored.Interruption).To(BeNil())
						}
					}
				})
			})
		})

		Context("when the inner step returns any other error", func() {
			disaster := errors.New("disaster")

			BeforeEach(func() {
				fakeStep.RunReturns(false, disaster)
			})

			It("propagates the error", func() {
				Expect(runErr).To(Equal(disaster))
			})

			It("logs the error", func() {
				Expect(execBuildErrorMessages(fixture, build)).To(Equal([]string{"disaster"}))
			})
		})
	})
})
