package exec_test

import (
	"context"
	"errors"
	"fmt"

	"github.com/concourse/concourse/atc"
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

		// A web that restarted runs the attempts from the top, and an attempt
		// it replays does not reach every step it reached before. The pod a
		// web before had made for a step it does not reach is still there,
		// and the next attempt has containers of its own. So the pods of the
		// attempt that ended are asked about before the next is made.
		Context("in a build that was run before", func() {
			var (
				lostRuns *LostRuns
				asked    [][]atc.PlanID
				answer   func(context.Context) (string, error)
				counted  interruptionCounts
			)

			BeforeEach(func() {
				asked = nil
				counted = readInterruptionCounts()
				answer = func(context.Context) (string, error) { return "", nil }
				ctx, lostRuns = WithLostRuns(ctx)
				lostRuns.BuildWasRunBefore(func(ctx context.Context, under []atc.PlanID) (string, error) {
					asked = append(asked, under)
					return answer(ctx)
				})
				step = RetryUnder([][]atc.PlanID{{"a1", "a1-task"}, {"a2"}, {"a3"}}, attempt1, attempt2, attempt3)
				attempt2.RunReturns(true, nil)
			})

			Context("when attempt 1 fails with a pod of its steps not known dead", func() {
				BeforeEach(func() {
					attempt1.RunReturns(false, nil)
					answer = func(context.Context) (string, error) { return "pod task-from-before", nil }
				})

				It("asks about the pods of that attempt, makes no further attempt and fails", func() {
					Expect(stepErr).NotTo(HaveOccurred())
					Expect(stepOk).To(BeFalse())
					Expect(attempt2.RunCallCount()).To(Equal(0))
					Expect(asked).To(Equal([][]atc.PlanID{{"a1", "a1-task"}}))
				})

				It("counts the question as asked before an attempt, and answered with a pod not known dead", func() {
					Expect(counted.since(earlierPodsQuestionsFamily, map[string]string{"before": "attempt", "answer": "not_known_dead"})).To(BeNumerically("==", 1))
					Expect(counted.since(earlierPodsQuestionsFamily, nil)).To(BeNumerically("==", 1))
				})
			})

			Context("when attempt 1 errors with a pod of its steps not known dead", func() {
				early := errors.New("fetching the task's image: connection reset")

				BeforeEach(func() {
					attempt1.RunReturns(false, early)
					answer = func(context.Context) (string, error) { return "pod task-from-before", nil }
				})

				It("makes no further attempt and returns that error", func() {
					Expect(stepErr).To(Equal(early))
					Expect(attempt2.RunCallCount()).To(Equal(0))
				})
			})

			Context("when attempt 1 fails and its pods cannot be asked about", func() {
				BeforeEach(func() {
					attempt1.RunReturns(false, nil)
					answer = func(context.Context) (string, error) { return "", errors.New("pods is forbidden") }
				})

				It("makes no further attempt and fails", func() {
					Expect(stepErr).NotTo(HaveOccurred())
					Expect(stepOk).To(BeFalse())
					Expect(attempt2.RunCallCount()).To(Equal(0))
				})
			})

			Context("when the build is aborted while attempt 1's pods are asked about", func() {
				BeforeEach(func() {
					attempt1.RunReturns(false, nil)
					answer = func(ctx context.Context) (string, error) {
						cancel()
						return "", ctx.Err()
					}
				})

				It("ends by the cancellation", func() {
					Expect(stepErr).To(Equal(context.Canceled))
					Expect(attempt2.RunCallCount()).To(Equal(0))
				})
			})

			Context("when attempt 1 fails and every pod of its steps is known dead", func() {
				BeforeEach(func() {
					attempt1.RunReturns(false, nil)
				})

				It("goes on to the next attempt", func() {
					Expect(stepOk).To(BeTrue())
					Expect(attempt2.RunCallCount()).To(Equal(1))
					Expect(asked).To(Equal([][]atc.PlanID{{"a1", "a1-task"}}))
				})
			})

			Context("when attempt 1 succeeds", func() {
				BeforeEach(func() {
					attempt1.RunReturns(true, nil)
				})

				It("asks about no pod", func() {
					Expect(stepOk).To(BeTrue())
					Expect(asked).To(BeEmpty())
				})
			})

			Context("when every attempt fails", func() {
				BeforeEach(func() {
					attempt1.RunReturns(false, nil)
					attempt2.RunReturns(false, nil)
					attempt3.RunReturns(false, nil)
				})

				It("asks after each attempt but the last, which nothing follows", func() {
					Expect(stepOk).To(BeFalse())
					Expect(attempt3.RunCallCount()).To(Equal(1))
					Expect(asked).To(Equal([][]atc.PlanID{{"a1", "a1-task"}, {"a2"}}))
				})
			})

			// An attempt whose plans nobody told is asked about as the
			// whole build is.
			Context("when the attempts' plans are not known", func() {
				BeforeEach(func() {
					step = Retry(attempt1, attempt2, attempt3)
					attempt1.RunReturns(false, nil)
				})

				It("asks about every pod of the build", func() {
					Expect(asked).To(Equal([][]atc.PlanID{nil}))
				})
			})

			// The attempts of a step inside another's attempt: the inner
			// record is a part of the build's.
			Context("when the attempts are inside an attempt of another step", func() {
				BeforeEach(func() {
					inner := RetryUnder([][]atc.PlanID{{"a1"}, {"a2"}}, attempt1, attempt2)
					step = RetryUnder([][]atc.PlanID{{"outer"}}, inner)
					attempt1.RunReturns(false, nil)
					answer = func(context.Context) (string, error) { return "pod task-from-before", nil }
				})

				It("asks, and makes no further attempt", func() {
					Expect(attempt2.RunCallCount()).To(Equal(0))
					Expect(asked).To(Equal([][]atc.PlanID{{"a1"}}))
				})
			})
		})

		Context("in a build nothing ran before, when attempt 1 fails", func() {
			BeforeEach(func() {
				ctx, _ = WithLostRuns(ctx)
				attempt1.RunReturns(false, nil)
				attempt2.RunReturns(true, nil)
			})

			It("goes on to the next attempt", func() {
				Expect(stepOk).To(BeTrue())
				Expect(attempt2.RunCallCount()).To(Equal(1))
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
