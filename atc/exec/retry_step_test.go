package exec_test

import (
	"context"
	"errors"
	"fmt"

	"github.com/concourse/concourse/atc/runtime"

	. "github.com/concourse/concourse/atc/exec"
	"github.com/concourse/concourse/vars"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

var _ = Describe("Retry Step", func() {
	var (
		ctx    context.Context
		cancel func()

		attempt1 *scriptedStep
		attempt2 *scriptedStep
		attempt3 *scriptedStep

		state RunState

		step Step
	)

	BeforeEach(func() {
		ctx, cancel = context.WithCancel(context.Background())

		attempt1 = new(scriptedStep)
		attempt2 = new(scriptedStep)
		attempt3 = new(scriptedStep)

		state = NewRunState(noopStepper, vars.StaticVariables{})

		step = Retry(attempt1, attempt2, attempt3)
	})

	Describe("Run", func() {
		var stepOk bool
		var stepErr error

		JustBeforeEach(func() {
			stepOk, stepErr = step.Run(ctx, state)
		})

		Context("when attempt 1 succeeds", func() {
			BeforeEach(func() {
				attempt1.RunReturns(true, nil)
			})

			It("returns nil having only run the first attempt", func() {
				Expect(stepErr).ToNot(HaveOccurred())

				Expect(attempt1.RunCallCount()).To(Equal(1))
				Expect(attempt2.RunCallCount()).To(Equal(0))
				Expect(attempt3.RunCallCount()).To(Equal(0))
			})

			It("succeeds", func() {
				Expect(stepOk).To(BeTrue())
			})
		})

		Context("when attempt 1 fails, and attempt 2 succeeds", func() {
			BeforeEach(func() {
				attempt1.RunReturns(false, nil)
				attempt2.RunReturns(true, nil)
			})

			It("returns nil having only run the first and second attempts", func() {
				Expect(stepErr).ToNot(HaveOccurred())

				Expect(attempt1.RunCallCount()).To(Equal(1))
				Expect(attempt2.RunCallCount()).To(Equal(1))
				Expect(attempt3.RunCallCount()).To(Equal(0))
			})

			It("succeeds", func() {
				Expect(stepOk).To(BeTrue())
			})
		})

		// The next attempt would run the command beside the one that may
		// still be running.
		Context("when attempt 1 ends beside a lost run that may still be running its command", func() {
			BeforeEach(func() {
				attempt1.RunReturns(false, fmt.Errorf("the step was not run again: %w", runtime.ErrEarlierRunMayBeAlive))
				attempt2.RunReturns(true, nil)
			})

			It("makes no further attempt and returns that error", func() {
				Expect(stepErr).To(MatchError(runtime.ErrEarlierRunMayBeAlive))
				Expect(stepOk).To(BeFalse())
				Expect(attempt1.RunCallCount()).To(Equal(1))
				Expect(attempt2.RunCallCount()).To(Equal(0))
			})
		})

		// The word is not always in the attempt's error: a step that lost its
		// pod as its timeout expired ends with none, and a repeat that failed
		// before it reached the runtime ends with its own.
		Context("when attempt 1 loses its pod as its timeout expires, and ends as a timeout", func() {
			var lostRuns *LostRuns

			BeforeEach(func() {
				ctx, lostRuns = WithLostRuns(ctx)
				lostAtTimeout := new(scriptedStep)
				lostAtTimeout.RunStub = func(ctx context.Context, _ RunState) (bool, error) {
					<-ctx.Done()
					return false, runtime.NewInterruptionError(runtime.Interruption{
						Reason: runtime.InterruptionPreempted, Pod: "task", Node: "spot-1", CommandStarted: true,
					}, ctx.Err())
				}
				timedOut := Timeout(WithoutInterruptionRepeats(lostAtTimeout), "20ms")
				attempt1.RunStub = func(ctx context.Context, state RunState) (bool, error) { return timedOut.Run(ctx, state) }
				attempt2.RunReturns(true, nil)
			})

			It("makes no further attempt, fails, and the build is told", func() {
				Expect(stepErr).NotTo(HaveOccurred())
				Expect(stepOk).To(BeFalse())
				Expect(attempt2.RunCallCount()).To(Equal(0))
				Expect(lostRuns.MayBeAlive()).To(BeTrue())
			})
		})

		// A web that restarted runs the attempts from the top. An attempt
		// that ends before its runtime looked for the pod the web before had
		// made for it leaves that pod asked about by nobody, and the next
		// attempt has a container of its own.
		Context("when attempt 1 ends in an error before its runtime looked for its earlier run", func() {
			var lostRuns *LostRuns
			early := errors.New("fetching the task's image: connection reset")

			wrapped := func(answers bool) {
				inner := new(scriptedStep)
				inner.RunStub = func(ctx context.Context, _ RunState) (bool, error) {
					if answers {
						runtime.EarlierRunsAnswered(ctx)
					}
					return false, early
				}
				step := RepeatInterrupted(inner, "task", nil)
				attempt1.RunStub = func(ctx context.Context, state RunState) (bool, error) { return step.Run(ctx, state) }
				attempt2.RunReturns(true, nil)
			}

			Context("in a build that was run before", func() {
				BeforeEach(func() {
					ctx, lostRuns = WithLostRuns(ctx)
					lostRuns.BuildWasRunBefore()
					wrapped(false)
				})

				It("makes no further attempt, returns that error, and the build is told", func() {
					Expect(stepErr).To(Equal(early))
					Expect(attempt2.RunCallCount()).To(Equal(0))
					Expect(lostRuns.EarlierRunNotAsked()).To(BeTrue())
				})
			})

			Context("in a build that was run before, when its runtime had answered", func() {
				BeforeEach(func() {
					ctx, lostRuns = WithLostRuns(ctx)
					lostRuns.BuildWasRunBefore()
					wrapped(true)
				})

				It("goes on to the next attempt", func() {
					Expect(stepErr).NotTo(HaveOccurred())
					Expect(stepOk).To(BeTrue())
					Expect(attempt2.RunCallCount()).To(Equal(1))
					Expect(lostRuns.EarlierRunNotAsked()).To(BeFalse())
				})
			})

			Context("in a build nothing ran before", func() {
				BeforeEach(func() {
					ctx, lostRuns = WithLostRuns(ctx)
					wrapped(false)
				})

				It("goes on to the next attempt", func() {
					Expect(stepOk).To(BeTrue())
					Expect(attempt2.RunCallCount()).To(Equal(1))
					Expect(lostRuns.EarlierRunNotAsked()).To(BeFalse())
				})
			})
		})

		// A put or a get that times out says so and fails with no error: the
		// timeout is swallowed where it is logged. One that timed out while
		// its runtime was still reading the pod of an earlier run asked
		// about no pod either.
		Context("when attempt 1 times out, failing with no error, before its runtime looked for its earlier run", func() {
			var lostRuns *LostRuns

			wrapped := func(answers bool) {
				inner := new(scriptedStep)
				inner.RunStub = func(ctx context.Context, _ RunState) (bool, error) {
					if answers {
						runtime.EarlierRunsAnswered(ctx)
					}
					return false, nil
				}
				step := RepeatInterrupted(inner, "put", nil)
				attempt1.RunStub = func(ctx context.Context, state RunState) (bool, error) { return step.Run(ctx, state) }
				attempt2.RunReturns(true, nil)
			}

			Context("in a build that was run before", func() {
				BeforeEach(func() {
					ctx, lostRuns = WithLostRuns(ctx)
					lostRuns.BuildWasRunBefore()
					wrapped(false)
				})

				It("makes no further attempt, fails, and the build is told", func() {
					Expect(stepErr).NotTo(HaveOccurred())
					Expect(stepOk).To(BeFalse())
					Expect(attempt2.RunCallCount()).To(Equal(0))
					Expect(lostRuns.EarlierRunNotAsked()).To(BeTrue())
				})
			})

			Context("in a build that was run before, when its runtime had answered", func() {
				BeforeEach(func() {
					ctx, lostRuns = WithLostRuns(ctx)
					lostRuns.BuildWasRunBefore()
					wrapped(true)
				})

				It("goes on to the next attempt", func() {
					Expect(stepOk).To(BeTrue())
					Expect(attempt2.RunCallCount()).To(Equal(1))
					Expect(lostRuns.EarlierRunNotAsked()).To(BeFalse())
				})
			})

			Context("in a build nothing ran before", func() {
				BeforeEach(func() {
					ctx, lostRuns = WithLostRuns(ctx)
					wrapped(false)
				})

				It("goes on to the next attempt", func() {
					Expect(stepOk).To(BeTrue())
					Expect(attempt2.RunCallCount()).To(Equal(1))
					Expect(lostRuns.EarlierRunNotAsked()).To(BeFalse())
				})
			})
		})

		Context("when attempt 1's repeat fails before the runtime, its lost run never shown dead", func() {
			early := errors.New("reading the task's config: input/output error")

			BeforeEach(func() {
				ctx, _ = WithLostRuns(ctx)
				runs := 0
				inner := new(scriptedStep)
				inner.RunStub = func(context.Context, RunState) (bool, error) {
					runs++
					if runs == 1 {
						return false, &confirmableLoss{
							error: runtime.NewInterruptionError(runtime.Interruption{
								Reason: runtime.InterruptionPreempted, Pod: "task", Node: "spot-1", CommandStarted: true,
							}, errors.New("pod interrupted")),
							confirm: func(context.Context) error { return errors.New("the pod has not ended") },
						}
					}
					return false, early
				}
				factory := buildStepDelegateFactory(func(RunState) BuildStepDelegate { return unannouncedRepeats{} })
				repeated := RepeatInterrupted(inner, "task", factory)
				attempt1.RunStub = func(ctx context.Context, state RunState) (bool, error) { return repeated.Run(ctx, state) }
				attempt2.RunReturns(true, nil)
			})

			It("makes no further attempt and returns the attempt's own error", func() {
				Expect(stepErr).To(Equal(early))
				Expect(attempt2.RunCallCount()).To(Equal(0))
			})
		})

		// An attempt elsewhere in the build that left a run alive does not
		// stop this step's attempts.
		Context("when the build already holds a lost run that may be alive, from another step", func() {
			BeforeEach(func() {
				ctx, _ = WithLostRuns(ctx)
				elsewhere := WithoutInterruptionRepeats(&scriptedStep{RunStub: func(context.Context, RunState) (bool, error) {
					return false, &confirmableLoss{
						error: runtime.NewInterruptionError(runtime.Interruption{
							Reason: runtime.InterruptionPreempted, Pod: "other", Node: "spot-9", CommandStarted: true,
						}, errors.New("pod interrupted")),
						confirm: func(context.Context) error { return errors.New("the pod has not ended") },
					}
				}})
				_, _ = elsewhere.Run(ctx, state)
				attempt1.RunReturns(false, errors.New("nope"))
				attempt2.RunReturns(true, nil)
			})

			It("goes on to the next attempt", func() {
				Expect(stepErr).NotTo(HaveOccurred())
				Expect(stepOk).To(BeTrue())
				Expect(attempt2.RunCallCount()).To(Equal(1))
			})
		})

		Context("when attempt 1 errors, and attempt 2 succeeds", func() {
			BeforeEach(func() {
				attempt1.RunReturns(false, errors.New("nope"))
				attempt2.RunReturns(true, nil)
			})

			It("returns nil having only run the first and second attempts", func() {
				Expect(stepErr).ToNot(HaveOccurred())

				Expect(attempt1.RunCallCount()).To(Equal(1))
				Expect(attempt2.RunCallCount()).To(Equal(1))
				Expect(attempt3.RunCallCount()).To(Equal(0))
			})

			It("succeeds", func() {
				Expect(stepOk).To(BeTrue())
			})
		})

		Context("when attempt 1 errors, and attempt 2 is interrupted", func() {
			BeforeEach(func() {
				attempt1.RunReturns(false, errors.New("nope"))
				attempt2.RunStub = func(c context.Context, r RunState) (bool, error) {
					cancel()
					return false, c.Err()
				}
			})

			It("returns the context error having only run the first and second attempts", func() {
				Expect(stepErr).To(Equal(context.Canceled))

				Expect(attempt1.RunCallCount()).To(Equal(1))
				Expect(attempt2.RunCallCount()).To(Equal(1))
				Expect(attempt3.RunCallCount()).To(Equal(0))
			})

			It("fails", func() {
				Expect(stepOk).To(BeFalse())
			})
		})

		Context("when attempt 1 errors, attempt 2 times out, and attempt 3 succeeds", func() {
			BeforeEach(func() {
				attempt1.RunReturns(false, errors.New("nope"))
				attempt2.RunStub = func(c context.Context, r RunState) (bool, error) {
					timeout, subCancel := context.WithTimeout(c, 0)
					defer subCancel()
					<-timeout.Done()
					return false, timeout.Err()
				}
				attempt3.RunReturns(true, nil)
			})

			It("returns nil after running all 3 steps", func() {
				Expect(stepErr).ToNot(HaveOccurred())

				Expect(attempt1.RunCallCount()).To(Equal(1))
				Expect(attempt2.RunCallCount()).To(Equal(1))
				Expect(attempt3.RunCallCount()).To(Equal(1))
			})

			It("succeeds", func() {
				Expect(stepOk).To(BeTrue())
			})
		})

		Context("when attempt 1 fails, attempt 2 fails, and attempt 3 succeeds", func() {
			BeforeEach(func() {
				attempt1.RunReturns(false, nil)
				attempt2.RunReturns(false, nil)
				attempt3.RunReturns(true, nil)
			})

			It("returns nil after running all 3 steps", func() {
				Expect(stepErr).ToNot(HaveOccurred())

				Expect(attempt1.RunCallCount()).To(Equal(1))
				Expect(attempt2.RunCallCount()).To(Equal(1))
				Expect(attempt3.RunCallCount()).To(Equal(1))
			})

			It("succeeds", func() {
				Expect(stepOk).To(BeTrue())
			})
		})

		Context("when attempt 1 fails, attempt 2 fails, and attempt 3 errors", func() {
			disaster := errors.New("nope")

			BeforeEach(func() {
				attempt1.RunReturns(false, nil)
				attempt2.RunReturns(false, nil)
				attempt3.RunReturns(false, disaster)
			})

			It("returns the error", func() {
				Expect(stepErr).To(Equal(disaster))

				Expect(attempt1.RunCallCount()).To(Equal(1))
				Expect(attempt2.RunCallCount()).To(Equal(1))
				Expect(attempt3.RunCallCount()).To(Equal(1))
			})

			It("fails", func() {
				Expect(stepOk).To(BeFalse())
			})
		})

		Context("when attempt 1 fails, attempt 2 fails, and attempt 3 fails", func() {
			BeforeEach(func() {
				attempt1.RunReturns(false, nil)
				attempt2.RunReturns(false, nil)
				attempt3.RunReturns(false, nil)
			})

			It("returns nil having only run the first and second attempts", func() {
				Expect(stepErr).ToNot(HaveOccurred())

				Expect(attempt1.RunCallCount()).To(Equal(1))
				Expect(attempt2.RunCallCount()).To(Equal(1))
				Expect(attempt3.RunCallCount()).To(Equal(1))
			})

			It("fails", func() {
				Expect(stepOk).To(BeFalse())
			})
		})
	})
})
