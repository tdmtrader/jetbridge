package exec_test

import (
	"context"
	"errors"
	"fmt"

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

// A step interrupted by the loss of its pod is run again in place, on another
// node, up to InterruptionRepeats times. The build goes on: nothing is logged
// as an error unless the step ends with one.
var _ = Describe("RepeatInterruptedStep", func() {
	var (
		ctx    context.Context
		cancel func()

		inner *scriptedStep
		// repeats is the repeat each run of the inner step was told it is.
		repeats []*runtime.Repeat
		// results is what each run of the inner step returns, in order.
		results []scriptedResult

		fixture         *execDBFixture
		build           db.Build
		delegateFactory BuildStepDelegateFactory
		state           RunState

		step   Step
		runOk  bool
		runErr error

		// counted is what the collectors read before the step ran.
		counted interruptionCounts
	)

	lostOn := func(node string, reason runtime.InterruptionReason, started bool) error {
		return fmt.Errorf("run task: %w", runtime.NewInterruptionError(runtime.Interruption{
			Reason: reason, Pod: "task-" + node, Node: node, CommandStarted: started,
		}, errors.New("pod interrupted")))
	}

	BeforeEach(func() {
		ctx, cancel = context.WithCancel(context.Background())
		repeats, results = nil, nil
		counted = readInterruptionCounts()

		inner = new(scriptedStep)
		inner.RunStub = func(ctx context.Context, _ RunState) (bool, error) {
			repeats = append(repeats, runtime.RepeatFrom(ctx))
			result := results[len(repeats)-1]
			// As the runtime does once it has set a repeat up, and not for
			// one it refuses.
			if runtime.RepeatFrom(ctx) != nil && !result.refusedAtSetUp() {
				runtime.RepeatStarted(ctx)
			}
			if result.then != nil {
				result.then()
			}
			return result.ok, result.err
		}

		fixture = useExecDB()
		_, _, _, build = createExecJobBuild(
			fixture,
			"repeat-interrupted-team",
			atc.PipelineRef{Name: "some-pipeline"},
			atc.Config{Jobs: atc.JobConfigs{{Name: "some-job"}}},
			"some-user",
		)
		delegateFactory = buildStepDelegateFactory(func(state RunState) BuildStepDelegate {
			return engine.NewBuildStepDelegate(build, "some-plan-id", state, clock.NewClock(), false)
		})
		state = NewRunState(noopStepper, vars.StaticVariables{})

		step = LogError(RepeatInterrupted(inner, "task", delegateFactory), delegateFactory)
	})

	AfterEach(func() { cancel() })

	JustBeforeEach(func() {
		runOk, runErr = step.Run(ctx, state)
	})

	// A web that restarted has no count of its own. The runtime says which
	// run of the step the lost one was, from what that run's Job or pod
	// carries, and the step counts on from it.
	Context("when the first run this web sees lost was already the step's repeat", func() {
		lostAsRepeat := func(node string, number int) error {
			return numberedLoss{error: lostOn(node, runtime.InterruptionNodeLost, true), number: number}
		}

		Context("repeat 1", func() {
			BeforeEach(func() {
				results = []scriptedResult{
					{err: lostAsRepeat("spot-2", 1)},
					{err: lostOn("spot-3", runtime.InterruptionNodeLost, true)},
				}
			})

			It("runs the step once more, as repeat 2, and no more", func() {
				Expect(inner.RunCallCount()).To(Equal(2))
				Expect(repeats[1].Number).To(Equal(2))
				Expect(repeats[1].LostNodes).To(Equal([]string{"spot-2"}))
			})

			It("says repeat 2 of 2 in the build log", func() {
				Expect(execBuildLog(fixture, build, event.OriginSourceStderr)).To(ContainSubstring("(repeat 2 of 2)"))
			})

			// The build is told what this web saw, and what the pod says of
			// the runs before: never that this web ran the step three times.
			It("says in the error the build shows which repeat was lost, and claims no run this web did not see", func() {
				Expect(runErr).To(MatchError(ContainSubstring(
					"the pod lost was that of the step's repeat 2 of 2, counted on from the repeat the pod of an earlier run carries; " +
						"this web saw the step's pod lost 2 times (nodes spot-2, spot-3); it is not run again")))
				Expect(runErr).NotTo(MatchError(ContainSubstring("was run 3 times")))
			})
		})

		Context("repeat 2, the last", func() {
			BeforeEach(func() {
				results = []scriptedResult{{err: lostAsRepeat("spot-3", 2)}}
			})

			It("is not run again", func() {
				Expect(inner.RunCallCount()).To(Equal(1))
				_, interrupted := runtime.InterruptionOf(runErr)
				Expect(interrupted).To(BeTrue())
				// This web ran the step no more than once, and says no more.
				Expect(runErr).To(MatchError(ContainSubstring(
					"the pod lost was that of the step's repeat 2 of 2, counted on from the repeat the pod of an earlier run carries; " +
						"this web saw the step's pod lost once (node spot-3); it is not run again")))
				Expect(runErr).NotTo(MatchError(ContainSubstring("was run 3 times")))
			})

			It("is counted as a step whose repeats are spent, with the one loss this web saw", func() {
				Expect(counted.since(stepInterruptionsFamily, nil)).To(BeNumerically("==", 1))
				Expect(counted.since(stepRepeatsFamily, nil)).To(BeZero())
				Expect(counted.since(stepOutcomesFamily, outcome("budget_spent"))).To(BeNumerically("==", 1))
			})
		})
	})

	Context("when the step's pod is lost once and the second run succeeds", func() {
		BeforeEach(func() {
			results = []scriptedResult{
				{err: lostOn("spot-1", runtime.InterruptionPreempted, true)},
				{ok: true},
			}
		})

		It("runs the step again and returns the second run's result", func() {
			Expect(runErr).ToNot(HaveOccurred())
			Expect(runOk).To(BeTrue())
			Expect(inner.RunCallCount()).To(Equal(2))
		})

		It("tells the first run nothing and the second that it is repeat 1, with the lost node", func() {
			Expect(repeats).To(HaveLen(2))
			Expect(repeats[0]).To(BeNil())
			Expect(repeats[1].Number).To(Equal(1))
			Expect(repeats[1].LostNodes).To(Equal([]string{"spot-1"}))
			Expect(repeats[1].ID).ToNot(BeEmpty())
		})

		It("says in the build log what was lost and, once the repeat is set up, that the step is running again, and logs no error", func() {
			Expect(execBuildLog(fixture, build, event.OriginSourceStderr)).To(Equal(
				"the step's pod task-spot-1 was lost: it was preempted on node spot-1; its command had started; " +
					"preparing to run the step again (repeat 1 of 2)\n" +
					"running the step again on another node (repeat 1 of 2)\n"))
			Expect(execBuildErrorMessages(fixture, build)).To(BeEmpty())
		})

		It("counts the interruption by its reason, the repeat started, and the step as recovered", func() {
			Expect(counted.since(stepInterruptionsFamily, map[string]string{"reason": "preempted", "command_started": "true"})).To(BeNumerically("==", 1))
			Expect(counted.since(stepInterruptionsFamily, nil)).To(BeNumerically("==", 1))
			Expect(counted.since(stepRepeatsFamily, map[string]string{"reason": "preempted", "type": "task"})).To(BeNumerically("==", 1))
			Expect(counted.since(stepOutcomesFamily, outcome("recovered"))).To(BeNumerically("==", 1))
			Expect(counted.since(stepOutcomesFamily, nil)).To(BeNumerically("==", 1))
		})
	})

	Context("when the command had not started", func() {
		BeforeEach(func() {
			results = []scriptedResult{
				{err: lostOn("spot-1", runtime.InterruptionNodeLost, false)},
				{ok: true},
			}
		})

		It("runs the step again all the same", func() {
			Expect(runErr).ToNot(HaveOccurred())
			Expect(runOk).To(BeTrue())
			Expect(inner.RunCallCount()).To(Equal(2))
		})

		It("counts the interruption as one whose command had not started", func() {
			Expect(counted.since(stepInterruptionsFamily, map[string]string{"reason": "node_lost", "command_started": "false"})).To(BeNumerically("==", 1))
		})
	})

	Context("when the second run fails", func() {
		BeforeEach(func() {
			results = []scriptedResult{
				{err: lostOn("spot-1", runtime.InterruptionEvicted, true)},
				{ok: false},
			}
		})

		It("returns the failure and runs nothing more", func() {
			Expect(runErr).ToNot(HaveOccurred())
			Expect(runOk).To(BeFalse())
			Expect(inner.RunCallCount()).To(Equal(2))
		})

		// The repeat did what a repeat is for: the command ran to its end.
		It("counts the step as recovered: the failure is the command's own", func() {
			Expect(counted.since(stepOutcomesFamily, outcome("recovered"))).To(BeNumerically("==", 1))
		})
	})

	Context("when the pod is lost on every run", func() {
		BeforeEach(func() {
			results = []scriptedResult{
				{err: lostOn("spot-1", runtime.InterruptionPreempted, true)},
				{err: lostOn("spot-2", runtime.InterruptionNodeLost, true)},
				{err: lostOn("spot-3", runtime.InterruptionPreempted, false)},
			}
		})

		It("runs the step three times in all: twice again, and no more", func() {
			Expect(inner.RunCallCount()).To(Equal(InterruptionRepeats + 1))
		})

		It("counts each interruption, the two repeats started, and the step once as one whose repeats are spent", func() {
			Expect(counted.since(stepInterruptionsFamily, nil)).To(BeNumerically("==", 3))
			Expect(counted.since(stepInterruptionsFamily, map[string]string{"reason": "preempted", "command_started": "false"})).To(BeNumerically("==", 1))
			Expect(counted.since(stepRepeatsFamily, nil)).To(BeNumerically("==", 2))
			Expect(counted.since(stepRepeatsFamily, map[string]string{"reason": "node_lost", "type": "task"})).To(BeNumerically("==", 1))
			Expect(counted.since(stepOutcomesFamily, outcome("budget_spent"))).To(BeNumerically("==", 1))
			Expect(counted.since(stepOutcomesFamily, nil)).To(BeNumerically("==", 1))
		})

		It("carries every lost node forward to the next run", func() {
			Expect(repeats[1].Number).To(Equal(1))
			Expect(repeats[1].LostNodes).To(Equal([]string{"spot-1"}))
			Expect(repeats[2].Number).To(Equal(2))
			Expect(repeats[2].LostNodes).To(Equal([]string{"spot-1", "spot-2"}))
		})

		// The runtime knows what a run made by its ID, not by its number:
		// a web that restarted counts from 1 again.
		It("gives each repeat an ID of its own", func() {
			Expect(repeats[1].ID).ToNot(BeEmpty())
			Expect(repeats[2].ID).ToNot(BeEmpty())
			Expect(repeats[2].ID).ToNot(Equal(repeats[1].ID))
		})

		It("ends errored with the last interruption still its typed cause", func() {
			Expect(runErr).To(HaveOccurred())
			lost, ok := runtime.InterruptionOf(runErr)
			Expect(ok).To(BeTrue())
			Expect(lost).To(Equal(runtime.Interruption{
				Reason: runtime.InterruptionPreempted, Pod: "task-spot-3", Node: "spot-3",
			}))
		})

		It("names every lost node in the error the build shows, and records the interruption on it", func() {
			var messages []string
			var recorded []*event.Interruption
			for _, e := range execBuildEvents(fixture, build) {
				if errored, ok := e.(event.Error); ok {
					messages = append(messages, errored.Message)
					recorded = append(recorded, errored.Interruption)
				}
			}
			Expect(messages).To(Equal([]string{
				"the step's pod task-spot-3 was lost: it was preempted on node spot-3; its command had not started; " +
					"the step was run 3 times and lost its pod each time (nodes spot-1, spot-2, spot-3); it is not run again",
			}))
			Expect(recorded).To(Equal([]*event.Interruption{{Reason: "preempted", Pod: "task-spot-3", Node: "spot-3"}}))
		})

		It("logs each loss and each repeat", func() {
			Expect(execBuildLog(fixture, build, event.OriginSourceStderr)).To(Equal(
				"the step's pod task-spot-1 was lost: it was preempted on node spot-1; its command had started; " +
					"preparing to run the step again (repeat 1 of 2)\n" +
					"running the step again on another node (repeat 1 of 2)\n" +
					"the step's pod task-spot-2 was lost: node spot-2 was lost; its command had started; " +
					"preparing to run the step again (repeat 2 of 2)\n" +
					"running the step again on another node (repeat 2 of 2)\n"))
		})
	})

	Context("when the same node is lost twice", func() {
		BeforeEach(func() {
			results = []scriptedResult{
				{err: lostOn("spot-1", runtime.InterruptionPodDeleted, true)},
				{err: lostOn("spot-1", runtime.InterruptionPodDeleted, true)},
				{ok: true},
			}
		})

		It("names it once among the nodes to keep away from", func() {
			Expect(repeats[2].Number).To(Equal(2))
			Expect(repeats[2].LostNodes).To(Equal([]string{"spot-1"}))
		})
	})

	Context("when the step errors for any other reason", func() {
		disaster := errors.New("disaster")

		BeforeEach(func() {
			results = []scriptedResult{{err: disaster}}
		})

		It("is not run again", func() {
			Expect(runErr).To(Equal(disaster))
			Expect(inner.RunCallCount()).To(Equal(1))
		})

		It("counts nothing: no pod was lost", func() {
			Expect(counted.since(stepInterruptionsFamily, nil)).To(BeZero())
			Expect(counted.since(stepOutcomesFamily, nil)).To(BeZero())
		})
	})

	Context("when the step fails", func() {
		BeforeEach(func() {
			results = []scriptedResult{{ok: false}}
		})

		It("is not run again", func() {
			Expect(runErr).ToNot(HaveOccurred())
			Expect(runOk).To(BeFalse())
			Expect(inner.RunCallCount()).To(Equal(1))
		})
	})

	Context("when a repeat errors for another reason", func() {
		disaster := errors.New("disaster")

		BeforeEach(func() {
			results = []scriptedResult{
				{err: lostOn("spot-1", runtime.InterruptionPreempted, true)},
				{err: disaster},
			}
		})

		It("ends with that error, which is not an interruption", func() {
			Expect(runErr).To(Equal(disaster))
			_, interrupted := runtime.InterruptionOf(runErr)
			Expect(interrupted).To(BeFalse())
			Expect(inner.RunCallCount()).To(Equal(2))
		})

		It("counts the step as ended by an error of the repeat's own", func() {
			Expect(counted.since(stepOutcomesFamily, outcome("errored"))).To(BeNumerically("==", 1))
			Expect(counted.since(stepOutcomesFamily, nil)).To(BeNumerically("==", 1))
		})
	})

	Context("when the build is aborted while the pod is lost", func() {
		BeforeEach(func() {
			results = []scriptedResult{
				{err: lostOn("spot-1", runtime.InterruptionPreempted, true), then: func() { cancel() }},
			}
		})

		It("is not run again, and says nothing of a repeat", func() {
			Expect(inner.RunCallCount()).To(Equal(1))
			Expect(execBuildLog(fixture, build, event.OriginSourceStderr)).To(BeEmpty())
			Expect(execBuildErrorMessages(fixture, build)).To(Equal([]string{"interrupted"}))
		})

		It("counts the interruption, no repeat, and the step as cancelled", func() {
			Expect(counted.since(stepInterruptionsFamily, nil)).To(BeNumerically("==", 1))
			Expect(counted.since(stepRepeatsFamily, nil)).To(BeZero())
			Expect(counted.since(stepOutcomesFamily, outcome("cancelled"))).To(BeNumerically("==", 1))
		})
	})

	Context("when the step is past its timeout", func() {
		BeforeEach(func() {
			var expire func()
			ctx, expire = context.WithTimeout(ctx, 0)
			DeferCleanup(expire)
			results = []scriptedResult{
				{err: lostOn("spot-1", runtime.InterruptionPreempted, true)},
			}
		})

		It("is not run again", func() {
			Expect(inner.RunCallCount()).To(Equal(1))
			Expect(execBuildErrorMessages(fixture, build)).To(Equal([]string{"timeout exceeded"}))
		})

		It("counts the step as timed out", func() {
			Expect(counted.since(stepInterruptionsFamily, nil)).To(BeNumerically("==", 1))
			Expect(counted.since(stepOutcomesFamily, outcome("timed_out"))).To(BeNumerically("==", 1))
		})
	})

	Context("when a repeat cannot read an input that was held on the lost node", func() {
		BeforeEach(func() {
			results = []scriptedResult{
				{err: lostOn("spot-1", runtime.InterruptionNodeLost, true)},
				{err: fmt.Errorf("streaming input: %w: artifact not found on node spot-1 or any peer (key=abc)", runtime.ErrInputLost)},
			}
		})

		It("does not run the step a third time", func() {
			Expect(inner.RunCallCount()).To(Equal(2))
		})

		// The input could not be streamed before the runtime was asked for
		// the repeat: nothing was set up.
		It("counts no repeat started, and the step as one whose input was lost", func() {
			Expect(counted.since(stepRepeatsFamily, nil)).To(BeZero())
			Expect(counted.since(stepOutcomesFamily, outcome("input_lost"))).To(BeNumerically("==", 1))
		})

		// The repeat's pod was made on another node, and could not fetch
		// the input there.
		Context("on the repeat's own pod, after the runtime had set the repeat up", func() {
			BeforeEach(func() {
				results[1] = scriptedResult{afterSetUp: true, err: fmt.Errorf(
					"%w: the step's inputs could not be fetched on node spot-2: init failed", runtime.ErrInputLost)}
			})

			It("counts the repeat started, and says the repeat could not run, not that the step could not be run again", func() {
				Expect(counted.since(stepRepeatsFamily, nil)).To(BeNumerically("==", 1))
				Expect(counted.since(stepOutcomesFamily, outcome("input_lost"))).To(BeNumerically("==", 1))
				Expect(execBuildLog(fixture, build, event.OriginSourceStderr)).To(HaveSuffix(
					"running the step again on another node (repeat 1 of 2)\n"))
				Expect(execBuildErrorMessages(fixture, build)).To(Equal([]string{
					"the step's pod task-spot-1 was lost: node spot-1 was lost; its command had started; " +
						"the repeat could not run because an input it reads was lost with node spot-1 " +
						"(an input is no longer readable: the step's inputs could not be fetched on node spot-2: init failed)",
				}))
			})
		})

		It("ends errored with the interruption still its typed cause", func() {
			lost, ok := runtime.InterruptionOf(runErr)
			Expect(ok).To(BeTrue())
			Expect(lost.Node).To(Equal("spot-1"))
			Expect(errors.Is(runErr, runtime.ErrInputLost)).To(BeTrue())
		})

		It("says the input was lost with the node", func() {
			Expect(execBuildErrorMessages(fixture, build)).To(Equal([]string{
				"the step's pod task-spot-1 was lost: node spot-1 was lost; its command had started; " +
					"the step could not be run again because an input it reads was lost with node spot-1 " +
					"(streaming input: an input is no longer readable: artifact not found on node spot-1 or any peer (key=abc))",
			}))
		})
	})

	Context("when the runtime refuses to run the step again", func() {
		BeforeEach(func() {
			results = []scriptedResult{
				{err: lostOn("spot-1", runtime.InterruptionNodeLost, false)},
				{err: fmt.Errorf("find or create container: %w", runtime.ErrNeverRepeated)},
			}
		})

		It("ends errored with the interruption its typed cause, having run nothing a second time", func() {
			Expect(inner.RunCallCount()).To(Equal(2))
			lost, ok := runtime.InterruptionOf(runErr)
			Expect(ok).To(BeTrue())
			Expect(lost.Node).To(Equal("spot-1"))
		})

		It("counts the step as one that is never repeated", func() {
			Expect(counted.since(stepOutcomesFamily, outcome("never_repeated"))).To(BeNumerically("==", 1))
		})
	})

	// The runtime could not start the repeat: the earlier run could not be
	// shown to be dead, what it left could not be removed, or no node can
	// take the repeat. Nothing ran. The step's cause is still the
	// interruption, so whatever reruns builds can tell, and the line says why.
	Context("when the runtime cannot start the repeat", func() {
		BeforeEach(func() {
			results = []scriptedResult{
				{err: lostOn("spot-1", runtime.InterruptionNodeLost, true)},
				{err: fmt.Errorf("find or create container: %w: pod task-spot-1 of the earlier run has not ended and its node spot-1 still exists: the node may still be running the command", runtime.ErrRepeatNotStarted)},
				{ok: true},
			}
		})

		It("ends errored with the interruption as its typed cause, and is not tried again", func() {
			Expect(inner.RunCallCount()).To(Equal(2))
			interruption, ok := runtime.InterruptionOf(runErr)
			Expect(ok).To(BeTrue(), "got %v", runErr)
			Expect(interruption.Node).To(Equal("spot-1"))
			Expect(interruption.Reason).To(Equal(runtime.InterruptionNodeLost))
			Expect(errors.Is(runErr, runtime.ErrRepeatNotStarted)).To(BeTrue())
		})

		It("says why the step was not run again", func() {
			Expect(runErr).To(MatchError(ContainSubstring("the step was not run again")))
			Expect(runErr).To(MatchError(ContainSubstring("its node spot-1 still exists: the node may still be running the command")))
			Expect(execBuildErrorMessages(fixture, build)).To(ConsistOf(ContainSubstring("may still be running the command")))
		})

		It("counts the step as one whose repeat was not started", func() {
			Expect(counted.since(stepOutcomesFamily, outcome("not_started"))).To(BeNumerically("==", 1))
			Expect(counted.since(stepOutcomesFamily, nil)).To(BeNumerically("==", 1))
		})

		It("says in the build log what was lost and that a repeat was being prepared, and never that the step is running again", func() {
			Expect(execBuildLog(fixture, build, event.OriginSourceStderr)).To(Equal(
				"the step's pod task-spot-1 was lost: node spot-1 was lost; its command had started; " +
					"preparing to run the step again (repeat 1 of 2)\n"))
		})

		It("counts no repeat started", func() {
			Expect(counted.since(stepInterruptionsFamily, nil)).To(BeNumerically("==", 1))
			Expect(counted.since(stepRepeatsFamily, nil)).To(BeZero())
		})

		// The runtime set the repeat up and made its pod, and no node took
		// the pod: the repeat was started and never ran.
		Context("after the runtime had set it up, because its pod was never scheduled", func() {
			BeforeEach(func() {
				results[1] = scriptedResult{afterSetUp: true, err: fmt.Errorf("run task: %w",
					runtime.NoNodeForRepeat(fmt.Errorf("%w: its pod, kept off spot-1, was not scheduled: pod scheduling timeout", runtime.ErrRepeatNotStarted)))}
			})

			It("says the repeat was set up and did not run, not that the step was not run again", func() {
				Expect(execBuildLog(fixture, build, event.OriginSourceStderr)).To(Equal(
					"the step's pod task-spot-1 was lost: node spot-1 was lost; its command had started; " +
						"preparing to run the step again (repeat 1 of 2)\n" +
						"running the step again on another node (repeat 1 of 2)\n"))
				Expect(runErr).To(MatchError(ContainSubstring(
					"the repeat was set up and did not run (run task: the step could not be run again: its pod, kept off spot-1, was not scheduled: pod scheduling timeout)")))
				Expect(runErr).NotTo(MatchError(ContainSubstring("the step was not run again")))
			})

			It("counts the repeat started, and the step as one no node took", func() {
				Expect(counted.since(stepRepeatsFamily, nil)).To(BeNumerically("==", 1))
				Expect(counted.since(stepOutcomesFamily, outcome("no_node"))).To(BeNumerically("==", 1))
			})
		})

		Context("because the earlier run could not be shown dead", func() {
			BeforeEach(func() {
				results[1].err = fmt.Errorf("find or create container: %w: %w: pod task-spot-1 has not ended",
					runtime.ErrRepeatNotStarted, runtime.ErrEarlierRunMayBeAlive)
			})

			It("counts it as an earlier run that may be alive", func() {
				Expect(counted.since(stepOutcomesFamily, outcome("earlier_run_may_be_alive"))).To(BeNumerically("==", 1))
				Expect(counted.since(stepOutcomesFamily, nil)).To(BeNumerically("==", 1))
			})
		})

		Context("because no node could take it", func() {
			BeforeEach(func() {
				results[1].err = fmt.Errorf("find or create container: %w",
					runtime.NoNodeForRepeat(fmt.Errorf("%w: no node is ready and schedulable with a ready artifact daemon, so its pod would never be scheduled", runtime.ErrRepeatNotStarted)))
			})

			It("counts it as no node, and says what it said", func() {
				Expect(counted.since(stepOutcomesFamily, outcome("no_node"))).To(BeNumerically("==", 1))
				Expect(counted.since(stepOutcomesFamily, nil)).To(BeNumerically("==", 1))
				Expect(runErr).To(MatchError(ContainSubstring(
					"(find or create container: the step could not be run again: no node is ready and schedulable with a ready artifact daemon, so its pod would never be scheduled)")))
			})
		})
	})

	// A task that is run again runs its image check again. That check is a
	// step of its own: the task's repeat is not the check's, or the runtime
	// would take the check's finished Job for a lost run and remove it, and
	// two steps would carry one identity.
	Context("when the step runs another step inside itself", func() {
		var nestedRepeats []*runtime.Repeat

		BeforeEach(func() {
			nestedRepeats = nil
			nested := new(scriptedStep)
			nestedRuns := 0
			nested.RunStub = func(ctx context.Context, _ RunState) (bool, error) {
				nestedRuns++
				nestedRepeats = append(nestedRepeats, runtime.RepeatFrom(ctx))
				// Under the task's repeat the image check loses its own pod once.
				if nestedRuns == 2 {
					return false, lostOn("spot-9", runtime.InterruptionEvicted, false)
				}
				return true, nil
			}
			image := RepeatInterrupted(nested, "check", delegateFactory)
			results = []scriptedResult{
				{err: lostOn("spot-1", runtime.InterruptionPreempted, true)},
				{ok: true},
			}
			inner.RunStub = func(ctx context.Context, state RunState) (bool, error) {
				repeats = append(repeats, runtime.RepeatFrom(ctx))
				if ok, err := image.Run(ctx, state); err != nil || !ok {
					return ok, err
				}
				result := results[len(repeats)-1]
				return result.ok, result.err
			}
		})

		It("gives the inner step no repeat of the outer step's, and its own when it is interrupted", func() {
			Expect(runErr).ToNot(HaveOccurred())
			Expect(runOk).To(BeTrue())
			Expect(repeats).To(HaveLen(2))
			Expect(repeats[1].Number).To(Equal(1))

			// Under the first run; under the task's repeat; its own repeat.
			Expect(nestedRepeats).To(HaveLen(3))
			Expect(nestedRepeats[0]).To(BeNil())
			Expect(nestedRepeats[1]).To(BeNil())
			Expect(nestedRepeats[2].Number).To(Equal(1))
			Expect(nestedRepeats[2].LostNodes).To(Equal([]string{"spot-9"}))
			Expect(nestedRepeats[2].ID).ToNot(Equal(repeats[1].ID))
		})
	})

	// A step that runs other steps (a task fetching its image) reaches the
	// end of an inner step's repeats as an interruption of its own. It does
	// not multiply the budget.
	Context("when a step inside this one already spent its repeats", func() {
		BeforeEach(func() {
			spent := new(scriptedStep)
			spent.RunStub = func(ctx context.Context, _ RunState) (bool, error) {
				// Each repeat was set up by the runtime, and lost in turn.
				runtime.RepeatStarted(ctx)
				return false, lostOn("spot-1", runtime.InterruptionPreempted, true)
			}
			image := RepeatInterrupted(spent, "get", delegateFactory)
			results = []scriptedResult{{}}
			inner.RunStub = func(ctx context.Context, state RunState) (bool, error) {
				repeats = append(repeats, runtime.RepeatFrom(ctx))
				return image.Run(ctx, state)
			}
		})

		It("is not run again", func() {
			Expect(inner.RunCallCount()).To(Equal(1))
			_, ok := runtime.InterruptionOf(runErr)
			Expect(ok).To(BeTrue())
		})

		// The inner step lost the pods and says how it ended; the step
		// around it lost none of its own.
		It("counts the inner step's three interruptions and one outcome, and nothing for the step around it", func() {
			Expect(counted.since(stepInterruptionsFamily, nil)).To(BeNumerically("==", 3))
			Expect(counted.since(stepRepeatsFamily, map[string]string{"reason": "preempted", "type": "get"})).To(BeNumerically("==", 2))
			Expect(counted.since(stepOutcomesFamily, outcome("budget_spent"))).To(BeNumerically("==", 1))
			Expect(counted.since(stepOutcomesFamily, nil)).To(BeNumerically("==", 1))
		})
	})

	// A job that says `repeat_on_node_loss: false` has its steps made with
	// WithoutInterruptionRepeats: an interrupted step ends as it did before
	// there were repeats, errored with the interruption as its cause.
	Context("when the job turned repeats off", func() {
		BeforeEach(func() {
			step = LogError(WithoutInterruptionRepeats(RepeatInterrupted(inner, "task", delegateFactory)), delegateFactory)
			results = []scriptedResult{
				{err: lostOn("spot-1", runtime.InterruptionPreempted, true)},
				{ok: true},
			}
		})

		It("is not run again, and ends errored with the interruption as its typed cause", func() {
			Expect(inner.RunCallCount()).To(Equal(1))
			interruption, ok := runtime.InterruptionOf(runErr)
			Expect(ok).To(BeTrue())
			Expect(interruption.Node).To(Equal("spot-1"))
			Expect(interruption.Reason).To(Equal(runtime.InterruptionPreempted))
		})

		It("says nothing of a repeat", func() {
			Expect(execBuildLog(fixture, build, event.OriginSourceStderr)).To(BeEmpty())
			var ended *InterruptedStepError
			Expect(errors.As(runErr, &ended)).To(BeFalse())
		})

		It("counts the interruption once, no repeat, and the step as one with repeats off", func() {
			Expect(counted.since(stepInterruptionsFamily, map[string]string{"reason": "preempted", "command_started": "true"})).To(BeNumerically("==", 1))
			Expect(counted.since(stepInterruptionsFamily, nil)).To(BeNumerically("==", 1))
			Expect(counted.since(stepRepeatsFamily, nil)).To(BeZero())
			Expect(counted.since(stepOutcomesFamily, outcome("repeats_off"))).To(BeNumerically("==", 1))
			Expect(counted.since(stepOutcomesFamily, nil)).To(BeNumerically("==", 1))
		})

		Context("when a step it runs inside itself would repeat", func() {
			var nested *scriptedStep

			BeforeEach(func() {
				nested = new(scriptedStep)
				nested.RunReturns(false, lostOn("spot-2", runtime.InterruptionNodeLost, false))
				image := RepeatInterrupted(nested, "get", delegateFactory)
				results = []scriptedResult{{}}
				inner.RunStub = func(ctx context.Context, state RunState) (bool, error) {
					repeats = append(repeats, runtime.RepeatFrom(ctx))
					return image.Run(ctx, state)
				}
			})

			It("does not run that step again either", func() {
				Expect(nested.RunCallCount()).To(Equal(1))
				Expect(inner.RunCallCount()).To(Equal(1))
				interruption, ok := runtime.InterruptionOf(runErr)
				Expect(ok).To(BeTrue())
				Expect(interruption.Node).To(Equal("spot-2"))
			})
		})
	})

	// An interruption says the pod was being taken, not that its command has
	// ended. A step that is run again has its earlier run shown dead by the
	// repeat's setup; one that is not run again has nothing after it to do
	// so, and the build's rerun would be the second command beside it. So the
	// step that gives up asks the runtime to show its last lost run dead.
	Describe("the last lost run of a step that is not run again", func() {
		var (
			confirmed []string
			stillRuns error
		)

		lostRunOn := func(node string) error {
			return &confirmableLoss{
				error: lostOn(node, runtime.InterruptionPreempted, true),
				confirm: func(context.Context) error {
					confirmed = append(confirmed, node)
					return stillRuns
				},
			}
		}

		BeforeEach(func() {
			confirmed, stillRuns = nil, nil
		})

		Context("when the step's repeats are spent", func() {
			BeforeEach(func() {
				results = []scriptedResult{
					{err: lostRunOn("spot-1")}, {err: lostRunOn("spot-2")}, {err: lostRunOn("spot-3")},
				}
			})

			It("is shown dead before the step ends, and no run a repeat disposes of is asked about", func() {
				Expect(confirmed).To(Equal([]string{"spot-3"}))
				Expect(InterruptedRunMayBeAlive(runErr)).To(BeFalse())
				_, only := EndedByInterruption(runErr)
				Expect(only).To(BeTrue())
			})

			Context("when it cannot be shown dead", func() {
				BeforeEach(func() {
					stillRuns = errors.New("pod task-spot-3 has not ended and has not left the API")
				})

				It("ends by the interruption, with a run that may still be alive", func() {
					Expect(InterruptedRunMayBeAlive(runErr)).To(BeTrue())
					Expect(runErr).To(MatchError(runtime.ErrEarlierRunMayBeAlive))
					interruption, only := EndedByInterruption(runErr)
					Expect(only).To(BeTrue())
					Expect(interruption.Node).To(Equal("spot-3"))
				})

				It("says so in the error the build shows", func() {
					Expect(execBuildErrorMessages(fixture, build)).To(ConsistOf(SatisfyAll(
						ContainSubstring("it is not run again"),
						ContainSubstring("the earlier run may still be running"),
						ContainSubstring("pod task-spot-3 has not ended and has not left the API"),
					)))
				})
			})
		})

		// A repeat can end before the runtime sets it up, which is where the
		// run before it is shown dead: a task reads its config file first, and
		// that file can have been lost with the node.
		for name, early := range map[string]error{
			"on an input lost with the node":   fmt.Errorf("loading the task's config: %w", runtime.ErrInputLost),
			"as a step that is never repeated": fmt.Errorf("an exact execution: %w", runtime.ErrNeverRepeated),
			"as a repeat that was not started": fmt.Errorf("no node can take it: %w", runtime.ErrRepeatNotStarted),
		} {
			Context("when the repeat ends before it runs, "+name, func() {
				BeforeEach(func() {
					results = []scriptedResult{{err: lostRunOn("spot-1")}, {err: early}}
				})

				It("shows the run before it dead before the step ends", func() {
					Expect(confirmed).To(Equal([]string{"spot-1"}))
					Expect(InterruptedRunMayBeAlive(runErr)).To(BeFalse())
					Expect(runErr).To(MatchError(early))
					_, only := EndedByInterruption(runErr)
					Expect(only).To(BeTrue())
				})

				Context("when it cannot be shown dead", func() {
					BeforeEach(func() {
						stillRuns = fmt.Errorf("%w: pod task-spot-1 has not ended and has not left the API", runtime.ErrEarlierRunMayBeAlive)
					})

					It("ends beside a run that may still be alive, so its build is not rerun", func() {
						Expect(InterruptedRunMayBeAlive(runErr)).To(BeTrue())
						Expect(runErr).To(MatchError(early))
						interruption, only := EndedByInterruption(runErr)
						Expect(only).To(BeTrue())
						Expect(interruption.Node).To(Equal("spot-1"))
					})
				})
			})
		}

		Context("when the job turned repeats off", func() {
			BeforeEach(func() {
				step = LogError(WithoutInterruptionRepeats(inner), delegateFactory)
				results = []scriptedResult{{err: lostRunOn("spot-1")}}
			})

			It("is shown dead before the step ends, and the step's error is the interruption as it was", func() {
				Expect(confirmed).To(Equal([]string{"spot-1"}))
				Expect(InterruptedRunMayBeAlive(runErr)).To(BeFalse())
				var ended *InterruptedStepError
				Expect(errors.As(runErr, &ended)).To(BeFalse())
				_, only := EndedByInterruption(runErr)
				Expect(only).To(BeTrue())
			})

			Context("when it cannot be shown dead", func() {
				BeforeEach(func() {
					stillRuns = errors.New("pod task-spot-1 has not ended and has not left the API")
				})

				It("ends by the interruption, with a run that may still be alive", func() {
					Expect(InterruptedRunMayBeAlive(runErr)).To(BeTrue())
					interruption, only := EndedByInterruption(runErr)
					Expect(only).To(BeTrue())
					Expect(interruption.Node).To(Equal("spot-1"))
					Expect(execBuildErrorMessages(fixture, build)).To(ConsistOf(SatisfyAll(
						ContainSubstring("the step is not run again"),
						ContainSubstring("the earlier run may still be running"),
					)))
				})
			})

			Context("when a step inside it already asked and was refused", func() {
				BeforeEach(func() {
					stillRuns = errors.New("still there")
					nested := new(scriptedStep)
					nested.RunReturns(false, lostRunOn("spot-2"))
					image := WithoutInterruptionRepeats(nested)
					results = []scriptedResult{{}}
					inner.RunStub = func(ctx context.Context, state RunState) (bool, error) {
						return image.Run(ctx, state)
					}
				})

				It("does not ask again", func() {
					Expect(confirmed).To(Equal([]string{"spot-2"}))
					Expect(InterruptedRunMayBeAlive(runErr)).To(BeTrue())
				})
			})
		})

		Context("when the step is run again and ends", func() {
			BeforeEach(func() {
				results = []scriptedResult{{err: lostRunOn("spot-1")}, {ok: true}}
			})

			It("is left to the repeat's setup", func() {
				Expect(runErr).ToNot(HaveOccurred())
				Expect(confirmed).To(BeEmpty())
			})
		})

		// An aborted build is not rerun, and its end does not wait on a pod.
		Context("when the build is aborted", func() {
			BeforeEach(func() {
				step = LogError(WithoutInterruptionRepeats(inner), delegateFactory)
				results = []scriptedResult{{err: lostRunOn("spot-1"), then: func() { cancel() }}}
			})

			It("is not asked about", func() {
				Expect(confirmed).To(BeEmpty())
			})
		})

		Context("when the build is aborted with the step's repeats spent", func() {
			BeforeEach(func() {
				results = []scriptedResult{
					{err: lostRunOn("spot-1")}, {err: lostRunOn("spot-2")},
					{err: lostRunOn("spot-3"), then: func() { cancel() }},
				}
			})

			It("is not asked about", func() {
				Expect(confirmed).To(BeEmpty())
			})
		})

		Context("when the step is past its timeout", func() {
			BeforeEach(func() {
				var expire func()
				ctx, expire = context.WithTimeout(ctx, 0)
				DeferCleanup(expire)
				step = LogError(WithoutInterruptionRepeats(inner), delegateFactory)
				results = []scriptedResult{{err: lostRunOn("spot-1")}}
			})

			It("is not asked about", func() {
				Expect(confirmed).To(BeEmpty())
			})
		})

		Context("when a runtime has no way to show a lost run dead", func() {
			BeforeEach(func() {
				step = LogError(WithoutInterruptionRepeats(inner), delegateFactory)
				results = []scriptedResult{{err: lostOn("spot-1", runtime.InterruptionPreempted, true)}}
			})

			It("ends by the interruption as it was", func() {
				Expect(InterruptedRunMayBeAlive(runErr)).To(BeFalse())
				_, only := EndedByInterruption(runErr)
				Expect(only).To(BeTrue())
			})
		})
	})

	Describe("with attempts", func() {
		var attempt2 *scriptedStep

		BeforeEach(func() {
			attempt2 = new(scriptedStep)
			attempt2.RunReturns(true, nil)
			step = Retry(
				LogError(RepeatInterrupted(inner, "task", delegateFactory), delegateFactory),
				LogError(RepeatInterrupted(attempt2, "task", delegateFactory), delegateFactory),
			)
		})

		Context("when the first attempt's pod is lost and its repeat succeeds", func() {
			BeforeEach(func() {
				results = []scriptedResult{
					{err: lostOn("spot-1", runtime.InterruptionPreempted, true)},
					{ok: true},
				}
			})

			It("spends no attempt on the interruption", func() {
				Expect(runErr).ToNot(HaveOccurred())
				Expect(runOk).To(BeTrue())
				Expect(inner.RunCallCount()).To(Equal(2))
				Expect(attempt2.RunCallCount()).To(Equal(0))
			})
		})

		Context("when the first attempt's pod is lost and its repeat fails", func() {
			BeforeEach(func() {
				results = []scriptedResult{
					{err: lostOn("spot-1", runtime.InterruptionPreempted, true)},
					{ok: false},
				}
			})

			It("counts one failed attempt, not two, and goes on to the next", func() {
				Expect(inner.RunCallCount()).To(Equal(2))
				Expect(attempt2.RunCallCount()).To(Equal(1))
				Expect(runOk).To(BeTrue())
			})
		})

		Context("when the first attempt spends its repeats", func() {
			BeforeEach(func() {
				results = []scriptedResult{
					{err: lostOn("spot-1", runtime.InterruptionPreempted, true)},
					{err: lostOn("spot-2", runtime.InterruptionPreempted, true)},
					{err: lostOn("spot-3", runtime.InterruptionPreempted, true)},
				}
			})

			It("is one errored attempt, and the next attempt starts with its own repeats", func() {
				Expect(inner.RunCallCount()).To(Equal(3))
				Expect(attempt2.RunCallCount()).To(Equal(1))
				attemptCtx, _ := attempt2.RunArgsForCall(0)
				Expect(runtime.RepeatFrom(attemptCtx)).To(BeNil())
				Expect(runOk).To(BeTrue())
			})
		})
	})
})

type scriptedResult struct {
	ok   bool
	err  error
	then func()
	// afterSetUp is for an err that says the repeat did not run and came
	// after the runtime had set it up: its pod was never scheduled, or
	// could not fetch an input.
	afterSetUp bool
}

// refusedAtSetUp is whether the runtime refused to set the repeat up.
func (result scriptedResult) refusedAtSetUp() bool {
	if result.afterSetUp {
		return false
	}
	return errors.Is(result.err, runtime.ErrRepeatNotStarted) || errors.Is(result.err, runtime.ErrNeverRepeated) ||
		errors.Is(result.err, runtime.ErrInputLost)
}

// confirmableLoss is an interruption as a runtime that can show the lost run
// dead returns it (runtime.ConfirmLostRunDead).
type confirmableLoss struct {
	error
	confirm func(context.Context) error
}

func (l *confirmableLoss) Unwrap() error { return l.error }

func (l *confirmableLoss) ConfirmLostRunDead(ctx context.Context) error { return l.confirm(ctx) }

// A fail-fast in_parallel cancels its other steps when one fails, and drops
// what a cancelled step returns. A step cancelled with its pod lost has shown
// nothing of that pod, and the build then ends by its sibling's interruption:
// the word that a run may still be alive has to survive the cancellation, or
// the build is rerun beside it.
var _ = Describe("An interrupted step cancelled by a failed sibling of a fail-fast in_parallel", func() {
	lost := func(node string, confirm func(context.Context) error) error {
		return &confirmableLoss{
			error: fmt.Errorf("run task: %w", runtime.NewInterruptionError(runtime.Interruption{
				Reason: runtime.InterruptionPreempted, Pod: "task-" + node, Node: node, CommandStarted: true,
			}, errors.New("pod interrupted"))),
			confirm: confirm,
		}
	}
	dead := func(context.Context) error { return nil }

	run := func(first, second Step) error {
		state := NewRunState(noopStepper, vars.StaticVariables{})
		ok, err := InParallel([]Step{first, second}, 2, true).Run(context.Background(), state)
		Expect(ok).To(BeFalse())
		return err
	}

	wantNoRerun := func(err error) {
		_, only := EndedByInterruption(err)
		Expect(only).To(BeTrue())
		Expect(InterruptedRunMayBeAlive(err)).To(BeTrue())
	}

	It("keeps the mark of a step cancelled while it waited to show its lost run dead", func() {
		waiting := make(chan struct{})
		first := new(scriptedStep)
		first.RunStub = func(context.Context, RunState) (bool, error) {
			<-waiting
			return false, lost("spot-1", dead)
		}
		second := new(scriptedStep)
		second.RunReturns(false, lost("spot-2", func(ctx context.Context) error {
			close(waiting)
			<-ctx.Done()
			return fmt.Errorf("waiting for pod task-spot-2 to end: %w", ctx.Err())
		}))

		wantNoRerun(run(WithoutInterruptionRepeats(first), WithoutInterruptionRepeats(second)))
	})

	It("marks a step that lost its pod after it was cancelled, which is asked nothing", func() {
		asked := false
		first := new(scriptedStep)
		first.RunReturns(false, lost("spot-1", dead))
		second := new(scriptedStep)
		second.RunStub = func(ctx context.Context, _ RunState) (bool, error) {
			<-ctx.Done()
			return false, lost("spot-2", func(context.Context) error { asked = true; return nil })
		}

		err := run(WithoutInterruptionRepeats(first), RepeatInterrupted(second, "task", nil))
		wantNoRerun(err)
		Expect(asked).To(BeFalse())
	})

	It("marks a step whose first run was lost and whose repeat was cancelled before the runtime saw it", func() {
		firstLost := make(chan struct{})
		first := new(scriptedStep)
		first.RunStub = func(context.Context, RunState) (bool, error) {
			<-firstLost
			return false, lost("spot-1", dead)
		}
		asked := false
		runs := 0
		second := new(scriptedStep)
		second.RunStub = func(ctx context.Context, _ RunState) (bool, error) {
			runs++
			if runs == 1 {
				return false, lost("spot-2", func(context.Context) error { asked = true; return nil })
			}
			// The repeat: cancelled while it fetches its config, before
			// any container is asked for.
			close(firstLost)
			<-ctx.Done()
			return false, fmt.Errorf("fetching the task's config: %w", ctx.Err())
		}
		factory := buildStepDelegateFactory(func(RunState) BuildStepDelegate { return unannouncedRepeats{} })

		err := run(WithoutInterruptionRepeats(first), RepeatInterrupted(second, "task", factory))
		wantNoRerun(err)
		Expect(runs).To(Equal(2))
		Expect(asked).To(BeFalse())
	})

	It("still drops the error of a cancelled step that lost nothing", func() {
		first := new(scriptedStep)
		first.RunReturns(false, lost("spot-1", dead))
		second := new(scriptedStep)
		second.RunStub = func(ctx context.Context, _ RunState) (bool, error) {
			<-ctx.Done()
			return false, ctx.Err()
		}

		err := run(WithoutInterruptionRepeats(first), WithoutInterruptionRepeats(second))
		_, only := EndedByInterruption(err)
		Expect(only).To(BeTrue())
		Expect(InterruptedRunMayBeAlive(err)).To(BeFalse())
	})
})

// The runtime shows an earlier run dead when it sets a repeat up, but a
// repeat can end without reaching the runtime, in any way at all. Whatever
// way the step ends, each run it lost is asked about, and the build's own
// record is told of one that may still be alive.
var _ = Describe("A step that lost a run, however it then ends", func() {
	var (
		ctx       context.Context
		lostRuns  *LostRuns
		confirmed []string
		stillRuns error
	)

	lost := func(node string) error {
		return &confirmableLoss{
			error: fmt.Errorf("run task: %w", runtime.NewInterruptionError(runtime.Interruption{
				Reason: runtime.InterruptionPreempted, Pod: "task-" + node, Node: node, CommandStarted: true,
			}, errors.New("pod interrupted"))),
			confirm: func(context.Context) error {
				confirmed = append(confirmed, node)
				return stillRuns
			},
		}
	}

	// run runs a step whose runs return results in order.
	run := func(results ...scriptedResult) (bool, error) {
		runs := 0
		inner := new(scriptedStep)
		inner.RunStub = func(context.Context, RunState) (bool, error) {
			result := results[runs]
			runs++
			return result.ok, result.err
		}
		factory := buildStepDelegateFactory(func(RunState) BuildStepDelegate { return unannouncedRepeats{} })
		return RepeatInterrupted(inner, "task", factory).Run(ctx, NewRunState(noopStepper, vars.StaticVariables{}))
	}

	BeforeEach(func() {
		ctx, lostRuns = WithLostRuns(context.Background())
		confirmed, stillRuns = nil, nil
	})

	ordinary := errors.New("reading the task's config: input/output error")

	for name, repeat := range map[string]scriptedResult{
		"with an ordinary error before it reached the runtime": {err: ordinary},
		"by succeeding, as a get answered from a cache does":   {ok: true},
		"by failing": {ok: false},
	} {
		Context("when its repeat ends "+name, func() {
			It("asks about the lost run, and ends as the repeat did", func() {
				ok, err := run(scriptedResult{err: lost("spot-1")}, repeat)
				Expect(ok).To(Equal(repeat.ok))
				if repeat.err == nil {
					Expect(err).NotTo(HaveOccurred())
				} else {
					Expect(err).To(Equal(repeat.err))
				}
				Expect(confirmed).To(Equal([]string{"spot-1"}))
				Expect(lostRuns.MayBeAlive()).To(BeFalse())
			})

			It("tells the build of a lost run that cannot be shown dead, and still ends as the repeat did", func() {
				stillRuns = errors.New("pod task-spot-1 has not ended and has not left the API")
				ok, err := run(scriptedResult{err: lost("spot-1")}, repeat)
				Expect(ok).To(Equal(repeat.ok))
				if repeat.err == nil {
					Expect(err).NotTo(HaveOccurred())
				} else {
					Expect(err).To(Equal(repeat.err))
				}
				Expect(lostRuns.MayBeAlive()).To(BeTrue())
			})
		})
	}

	It("asks about every run it lost, not only the last", func() {
		_, err := run(scriptedResult{err: lost("spot-1")}, scriptedResult{err: lost("spot-2")}, scriptedResult{err: ordinary})
		Expect(err).To(Equal(ordinary))
		Expect(confirmed).To(Equal([]string{"spot-1", "spot-2"}))
	})

	It("asks nothing of a step that lost no run", func() {
		_, err := run(scriptedResult{err: ordinary})
		Expect(err).To(Equal(ordinary))
		Expect(confirmed).To(BeEmpty())
		Expect(lostRuns.MayBeAlive()).To(BeFalse())
	})

	It("does not ask twice about the last run of a step whose repeats are spent", func() {
		_, err := run(scriptedResult{err: lost("spot-1")}, scriptedResult{err: lost("spot-2")}, scriptedResult{err: lost("spot-3")})
		Expect(err).To(HaveOccurred())
		Expect(confirmed).To(Equal([]string{"spot-3", "spot-1", "spot-2"}))
		Expect(lostRuns.MayBeAlive()).To(BeFalse())
	})
})

// A repeat's pod takes the place of the lost one, under the step's name. The
// runtime disposed of the lost run in setting the repeat up, and says so;
// asking about it again would have the runtime take the repeat's pod for it.
var _ = Describe("A step whose repeat the runtime set up", func() {
	It("asks about no run the repeat's setup disposed of, however the repeat ends", func() {
		for _, repeat := range []scriptedResult{{ok: true}, {ok: false}, {err: errors.New("the pod's image could not be pulled")},
			{err: fmt.Errorf("fetching an input: %w", runtime.ErrInputLost)}} {
			ctx, lostRuns := WithLostRuns(context.Background())
			var confirmed []string
			runs := 0
			inner := new(scriptedStep)
			inner.RunStub = func(ctx context.Context, _ RunState) (bool, error) {
				runs++
				if runs == 1 {
					return false, &confirmableLoss{
						error: fmt.Errorf("run task: %w", runtime.NewInterruptionError(runtime.Interruption{
							Reason: runtime.InterruptionPreempted, Pod: "task", Node: "spot-1", CommandStarted: true,
						}, errors.New("pod interrupted"))),
						confirm: func(context.Context) error {
							confirmed = append(confirmed, "spot-1")
							return nil
						},
					}
				}
				runtime.LostRunsDisposed(ctx)
				return repeat.ok, repeat.err
			}
			factory := buildStepDelegateFactory(func(RunState) BuildStepDelegate { return unannouncedRepeats{} })
			ok, _ := RepeatInterrupted(inner, "task", factory).Run(ctx, NewRunState(noopStepper, vars.StaticVariables{}))
			Expect(ok).To(Equal(repeat.ok))
			Expect(runs).To(Equal(2))
			Expect(confirmed).To(BeEmpty(), "the repeat ended with %v", repeat.err)
			Expect(lostRuns.MayBeAlive()).To(BeFalse())
		}
	})

	It("still asks about the run the repeat itself then lost", func() {
		ctx, _ := WithLostRuns(context.Background())
		var confirmed []string
		lost := func(node string) error {
			return &confirmableLoss{
				error: fmt.Errorf("run task: %w", runtime.NewInterruptionError(runtime.Interruption{
					Reason: runtime.InterruptionPreempted, Pod: "task", Node: node, CommandStarted: true,
				}, errors.New("pod interrupted"))),
				confirm: func(context.Context) error {
					confirmed = append(confirmed, node)
					return nil
				},
			}
		}
		runs := 0
		inner := new(scriptedStep)
		inner.RunStub = func(ctx context.Context, _ RunState) (bool, error) {
			runs++
			switch runs {
			case 1:
				return false, lost("spot-1")
			case 2:
				runtime.LostRunsDisposed(ctx)
				return false, lost("spot-2")
			default:
				return false, errors.New("reading the task's config: input/output error")
			}
		}
		factory := buildStepDelegateFactory(func(RunState) BuildStepDelegate { return unannouncedRepeats{} })
		_, err := RepeatInterrupted(inner, "task", factory).Run(ctx, NewRunState(noopStepper, vars.StaticVariables{}))
		Expect(err).To(HaveOccurred())
		Expect(confirmed).To(Equal([]string{"spot-2"}))
	})
})

// A step past its timeout ends as a timeout whatever its error was, and
// waits on no pod. A run lost as the timeout expired was not shown dead; the
// build is told before the error is dropped.
var _ = Describe("A step that loses its pod as its timeout expires", func() {
	lostAtTimeout := func() *scriptedStep {
		inner := new(scriptedStep)
		inner.RunStub = func(ctx context.Context, _ RunState) (bool, error) {
			<-ctx.Done()
			return false, &confirmableLoss{
				error: fmt.Errorf("run task: %w", runtime.NewInterruptionError(runtime.Interruption{
					Reason: runtime.InterruptionPreempted, Pod: "task", Node: "spot-1", CommandStarted: true,
				}, ctx.Err())),
				confirm: func(context.Context) error {
					defer GinkgoRecover()
					Fail("a step past its timeout waited on a pod")
					return nil
				},
			}
		}
		return inner
	}
	factory := buildStepDelegateFactory(func(RunState) BuildStepDelegate { return unannouncedRepeats{} })

	for name, wrap := range map[string]func(Step) Step{
		"a step that is repeated":      func(step Step) Step { return RepeatInterrupted(step, "task", factory) },
		"a step whose repeats are off": WithoutInterruptionRepeats,
	} {
		It("ends as a timeout and tells the build its lost run may be alive: "+name, func() {
			ctx, lostRuns := WithLostRuns(context.Background())
			ok, err := Timeout(wrap(lostAtTimeout()), "20ms").Run(ctx, NewRunState(noopStepper, vars.StaticVariables{}))
			Expect(ok).To(BeFalse())
			Expect(err).NotTo(HaveOccurred())
			Expect(lostRuns.MayBeAlive()).To(BeTrue())
		})
	}

	It("tells the build nothing of a step that timed out with its pod where it was", func() {
		inner := new(scriptedStep)
		inner.RunStub = func(ctx context.Context, _ RunState) (bool, error) {
			<-ctx.Done()
			return false, ctx.Err()
		}
		ctx, lostRuns := WithLostRuns(context.Background())
		ok, err := Timeout(RepeatInterrupted(inner, "task", factory), "20ms").Run(ctx, NewRunState(noopStepper, vars.StaticVariables{}))
		Expect(ok).To(BeFalse())
		Expect(err).NotTo(HaveOccurred())
		Expect(lostRuns.MayBeAlive()).To(BeFalse())
	})
})

// numberedLoss is an interruption whose runtime says which run of the step
// was lost (runtime.LostRunCounter).
type numberedLoss struct {
	error
	number int
}

func (e numberedLoss) Unwrap() error      { return e.error }
func (e numberedLoss) LostRunRepeat() int { return e.number }

// A web that restarted runs every step of a started build from the top, and
// a step's runtime looks for a pod the web before it left before it makes
// one. The plan does not bring every step that far: a failed sibling of a
// fail-fast in_parallel cancels one, or keeps it from being scheduled at
// all, and its error, if it has one, is dropped. Nothing the steps say tells
// the build of the pod such a step has from before, so the build's record
// asks the runtime about the pods themselves.
var _ = Describe("The pods of a build that was run before", func() {
	lost := fmt.Errorf("run task: %w", runtime.NewInterruptionError(runtime.Interruption{
		Reason: runtime.InterruptionPreempted, Pod: "task-spot-1", Node: "spot-1", CommandStarted: true,
	}, errors.New("pod interrupted")))
	loses := func() Step {
		step := new(scriptedStep)
		step.RunReturns(false, lost)
		return WithoutInterruptionRepeats(step)
	}

	var (
		ctx      context.Context
		lostRuns *LostRuns
		asked    [][]atc.PlanID
		answer   func() (string, error)
	)
	BeforeEach(func() {
		asked = nil
		answer = func() (string, error) { return "pod task-from-before", nil }
		ctx, lostRuns = WithLostRuns(context.Background())
		lostRuns.BuildWasRunBefore(func(_ context.Context, under []atc.PlanID) (string, error) {
			asked = append(asked, under)
			return answer()
		})
	})

	It("are asked about after a limited fail-fast in_parallel never scheduled a step, whose error says nothing", func() {
		unreached := new(scriptedStep)
		state := NewRunState(noopStepper, vars.StaticVariables{})
		_, err := InParallel([]Step{loses(), unreached}, 1, true).Run(ctx, state)
		Expect(unreached.RunCallCount()).To(BeZero())
		_, only := EndedByInterruption(err)
		Expect(only).To(BeTrue())
		Expect(InterruptedRunMayBeAlive(err)).To(BeFalse())
		Expect(lostRuns.MayBeAlive()).To(BeFalse())

		why, alive := lostRuns.EarlierPodMayBeAlive(ctx, nil)
		Expect(alive).To(BeTrue())
		Expect(why).To(Equal("pod task-from-before of the build is not known to have ended"))
		Expect(asked).To(Equal([][]atc.PlanID{nil}))
	})

	It("are asked about after a sibling was cancelled before its runtime looked, its error dropped", func() {
		cancelled := new(scriptedStep)
		cancelled.RunStub = func(ctx context.Context, _ RunState) (bool, error) {
			<-ctx.Done()
			return false, fmt.Errorf("listing the pods the step's earlier runs left: %w", ctx.Err())
		}
		state := NewRunState(noopStepper, vars.StaticVariables{})
		_, err := InParallel([]Step{loses(), RepeatInterrupted(cancelled, "task", nil)}, 2, true).Run(ctx, state)
		_, only := EndedByInterruption(err)
		Expect(only).To(BeTrue())

		_, alive := lostRuns.EarlierPodMayBeAlive(ctx, nil)
		Expect(alive).To(BeTrue())
	})

	It("are every one known dead when the runtime names none", func() {
		answer = func() (string, error) { return "", nil }
		counted := readInterruptionCounts()
		why, alive := lostRuns.EarlierPodMayBeAlive(ctx, nil)
		Expect(alive).To(BeFalse())
		Expect(why).To(BeEmpty())
		Expect(counted.since(earlierPodsQuestionsFamily, map[string]string{"before": "rerun", "answer": "known_dead"})).To(BeNumerically("==", 1))
		Expect(counted.since(earlierPodsQuestionsFamily, nil)).To(BeNumerically("==", 1))
	})

	It("are counted as not known dead when the runtime names one", func() {
		counted := readInterruptionCounts()
		lostRuns.EarlierPodMayBeAlive(ctx, nil)
		Expect(counted.since(earlierPodsQuestionsFamily, map[string]string{"before": "rerun", "answer": "not_known_dead"})).To(BeNumerically("==", 1))
		Expect(counted.since(earlierPodsQuestionsFamily, nil)).To(BeNumerically("==", 1))
	})

	It("are taken as possibly alive when they cannot be asked about", func() {
		answer = func() (string, error) { return "", errors.New("pods is forbidden") }
		why, alive := lostRuns.EarlierPodMayBeAlive(ctx, nil)
		Expect(alive).To(BeTrue())
		Expect(why).To(Equal("the build's pods could not be asked about (pods is forbidden)"))
	})

	It("are counted as not asked about when the listing fails, and when nothing asks the runtime", func() {
		counted := readInterruptionCounts()
		answer = func() (string, error) { return "", errors.New("pods is forbidden") }
		lostRuns.EarlierPodMayBeAlive(ctx, nil)
		Expect(counted.since(earlierPodsQuestionsFamily, map[string]string{"before": "rerun", "answer": "could_not_ask"})).To(BeNumerically("==", 1))

		_, none := WithLostRuns(context.Background())
		none.BuildWasRunBefore(nil)
		none.EarlierPodMayBeAlive(ctx, nil)
		Expect(counted.since(earlierPodsQuestionsFamily, map[string]string{"before": "rerun", "answer": "could_not_ask"})).To(BeNumerically("==", 2))
		Expect(counted.since(earlierPodsQuestionsFamily, nil)).To(BeNumerically("==", 2))
	})

	It("are taken as possibly alive when nothing asks the runtime", func() {
		ctx, lostRuns = WithLostRuns(context.Background())
		lostRuns.BuildWasRunBefore(nil)
		_, alive := lostRuns.EarlierPodMayBeAlive(ctx, nil)
		Expect(alive).To(BeTrue())
	})

	It("are asked about under the plans given", func() {
		lostRuns.EarlierPodMayBeAlive(ctx, []atc.PlanID{"attempt-1", "attempt-1-task"})
		Expect(asked).To(Equal([][]atc.PlanID{{"attempt-1", "attempt-1-task"}}))
	})

	It("are not asked about in a build nothing ran before, nor by no record", func() {
		_, fresh := WithLostRuns(context.Background())
		_, alive := fresh.EarlierPodMayBeAlive(ctx, nil)
		Expect(alive).To(BeFalse())

		var none *LostRuns
		counted := readInterruptionCounts()
		_, alive = none.EarlierPodMayBeAlive(ctx, nil)
		Expect(alive).To(BeFalse())
		Expect(asked).To(BeEmpty())
		_, alive = fresh.EarlierPodMayBeAlive(ctx, nil)
		Expect(alive).To(BeFalse())
		Expect(counted.since(earlierPodsQuestionsFamily, nil)).To(BeZero())
	})

	// A build its user aborted ends aborted, as it did: the cancellation is
	// the step's error, untouched, and nothing is asked.
	It("leave the error of an aborted build as the cancellation it was", func() {
		state := NewRunState(noopStepper, vars.StaticVariables{})
		aborted, abort := context.WithCancel(ctx)
		abort()
		waits := func() Step {
			step := new(scriptedStep)
			step.RunStub = func(ctx context.Context, _ RunState) (bool, error) {
				<-ctx.Done()
				return false, ctx.Err()
			}
			return RepeatInterrupted(step, "task", nil)
		}
		_, err := waits().Run(aborted, state)
		Expect(errors.Is(err, context.Canceled)).To(BeTrue())
		_, err = InParallel([]Step{waits(), loses()}, 2, true).Run(aborted, state)
		Expect(err).To(Equal(context.Canceled))
		Expect(asked).To(BeEmpty())
	})
})
