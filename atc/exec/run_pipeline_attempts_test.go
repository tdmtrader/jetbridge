package exec_test

import (
	"context"
	"errors"
	"sync"
	"time"

	"code.cloudfoundry.org/clock"
	"code.cloudfoundry.org/lager/v3/lagerctx"
	"code.cloudfoundry.org/lager/v3/lagertest"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/concourse/concourse/atc"
	"github.com/concourse/concourse/atc/engine"
	"github.com/concourse/concourse/atc/exec"
	"github.com/concourse/concourse/vars"
)

// attemptsPort is the port as the attempts of one waited call see it: each
// attempt is a plan of its own, and each readmission of it a run of its own.
type attemptsPort struct {
	// ends is how the run of each readmission of each attempt ends.
	ends map[atc.PlanID][]exec.ChildRunStatus

	admitted []string
	runs     []exec.ChildRunStatus
}

func (p *attemptsPort) AdmitChildRun(_ context.Context, request exec.ChildRunRequest) (exec.ChildRun, error) {
	if request.ReattachOnly {
		return exec.ChildRun{Absent: true}, nil
	}
	ends := p.ends[request.PlanID]
	if request.Readmission >= len(ends) {
		return exec.ChildRun{}, errors.New("no run scripted for this readmission")
	}
	p.admitted = append(p.admitted, string(request.PlanID))
	p.runs = append(p.runs, ends[request.Readmission])
	return exec.ChildRun{RunID: len(p.runs), Number: len(p.runs)}, nil
}

func (p *attemptsPort) ObserveChildRun(_ context.Context, observation exec.ChildRunObservation) (exec.ChildRunStatus, error) {
	end := p.runs[observation.RunID-1]
	end.RunID, end.Number = observation.RunID, observation.RunID
	return end, nil
}

func (p *attemptsPort) CancelChildRun(context.Context, exec.ChildRunCancellation) error { return nil }

// `attempts:` over a waited run_pipeline step makes each attempt a call of
// its own, with a child Run of its own. Nothing an attempt would admit may
// run beside a lost run that may be alive, and the Runs admitted in place of
// interrupted ones are counted for the step, not for each attempt (ADR-0017).
var _ = Describe("attempts over a waited run_pipeline step", func() {
	var (
		ctx      context.Context
		port     *attemptsPort
		lostRuns *exec.LostRuns

		stepOk  bool
		stepErr error

		spot = atc.RunInterruption{Reason: "preempted", Pod: "unit-abc", Node: "spot-1", Job: "unit"}
	)

	interrupted := func() exec.ChildRunStatus {
		lost := spot
		return exec.ChildRunStatus{Status: atc.RunStatusErrored, Interruption: &lost}
	}
	mayBeAlive := func(status atc.RunStatus, otherwise bool) exec.ChildRunStatus {
		lost := spot
		lost.LostRunMayBeAlive, lost.EndedOtherwise = true, otherwise
		lost.NotRepeated = "a lost run of a step of job unit could not be shown to have ended, and nothing is run beside a command that may still be running"
		return exec.ChildRunStatus{Status: status, Interruption: &lost}
	}
	succeeded := exec.ChildRunStatus{Status: atc.RunStatusSucceeded}

	BeforeEach(func() {
		observeInterval := exec.RunPipelineObserveInterval
		exec.RunPipelineObserveInterval = time.Millisecond
		DeferCleanup(func() { exec.RunPipelineObserveInterval = observeInterval })

		ctx = lagerctx.NewContext(context.Background(), lagertest.NewTestLogger("run-pipeline-attempts"))
		ctx, lostRuns = exec.WithLostRuns(ctx)
		port = &attemptsPort{ends: map[atc.PlanID][]exec.ChildRunStatus{}}
	})

	JustBeforeEach(func() {
		fixture := useExecDB()
		team, pipeline, job, build := createExecJobBuild(fixture, "some-team", atc.PipelineRef{Name: "parent-pipeline"},
			atc.Config{Jobs: atc.JobConfigs{{Name: "some-job"}}}, "some-user")
		attempt := func(planID atc.PlanID) exec.Step {
			return exec.NewRunPipelineStep(planID, atc.RunPipelinePlan{Name: "unit-tests", Wait: true},
				exec.StepMetadata{
					TeamID: team.ID(), TeamName: team.Name(), JobID: job.ID(), JobName: job.Name(),
					BuildID: build.ID(), BuildName: build.Name(), PipelineID: pipeline.ID(), PipelineName: pipeline.Name(),
				},
				runPipelineStepDelegateFactory(func(state exec.RunState) exec.RunPipelineStepDelegate {
					return engine.NewRunPipelineStepDelegate(build, planID, state, clock.NewClock())
				}),
				port,
			)
		}
		state := exec.NewRunState(noopStepper, vars.StaticVariables{})
		stepOk, stepErr = exec.RetryUnder([][]atc.PlanID{{"first"}, {"second"}, {"third"}},
			attempt("first"), attempt("second"), attempt("third")).Run(ctx, state)
	})

	Context("when the first attempt's child Run was interrupted and left a lost run that may be alive", func() {
		BeforeEach(func() {
			port.ends["first"] = []exec.ChildRunStatus{mayBeAlive(atc.RunStatusErrored, false)}
			port.ends["second"] = []exec.ChildRunStatus{succeeded}
		})

		It("makes no further attempt: its child would run beside that command", func() {
			Expect(stepErr).NotTo(HaveOccurred())
			Expect(stepOk).To(BeFalse())
			Expect(port.admitted).To(Equal([]string{"first"}))
		})

		It("tells the build that a lost run may be alive", func() {
			Expect(lostRuns.MayBeAlive()).To(BeTrue())
		})
	})

	Context("when the first attempt's child Run failed, and says a lost run of it may be alive", func() {
		BeforeEach(func() {
			port.ends["first"] = []exec.ChildRunStatus{mayBeAlive(atc.RunStatusFailed, true)}
			port.ends["second"] = []exec.ChildRunStatus{succeeded}
		})

		It("makes no further attempt", func() {
			Expect(stepErr).NotTo(HaveOccurred())
			Expect(stepOk).To(BeFalse())
			Expect(port.admitted).To(Equal([]string{"first"}))
			Expect(lostRuns.MayBeAlive()).To(BeTrue())
		})
	})

	Context("when the first attempt's child Run errored for a reason of its own, and says a lost run of it may be alive", func() {
		BeforeEach(func() {
			port.ends["first"] = []exec.ChildRunStatus{mayBeAlive(atc.RunStatusErrored, true), succeeded}
			port.ends["second"] = []exec.ChildRunStatus{succeeded}
		})

		It("admits nothing in its place and makes no further attempt", func() {
			Expect(stepOk).To(BeFalse())
			Expect(port.admitted).To(Equal([]string{"first"}))
		})
	})

	Context("when the first attempt spent the Runs admitted in place of interrupted ones", func() {
		BeforeEach(func() {
			port.ends["first"] = []exec.ChildRunStatus{interrupted(), interrupted(), interrupted()}
			port.ends["second"] = []exec.ChildRunStatus{interrupted(), succeeded}
			port.ends["third"] = []exec.ChildRunStatus{succeeded}
		})

		It("gives the next attempt its one child and none in place of an interrupted one: the budget is the step's", func() {
			Expect(stepErr).NotTo(HaveOccurred())
			Expect(port.admitted).To(Equal([]string{"first", "first", "first", "second", "third"}))
			Expect(stepOk).To(BeTrue())
		})
	})

	Context("when the first attempt spent one of them and the second is interrupted twice", func() {
		BeforeEach(func() {
			port.ends["first"] = []exec.ChildRunStatus{interrupted(), {Status: atc.RunStatusFailed}}
			port.ends["second"] = []exec.ChildRunStatus{interrupted(), interrupted(), succeeded}
			port.ends["third"] = []exec.ChildRunStatus{succeeded}
		})

		It("admits one more in place of an interrupted one, and no third", func() {
			Expect(port.admitted).To(Equal([]string{"first", "first", "second", "second", "third"}))
			Expect(stepOk).To(BeTrue())
		})
	})
})

// siblingsPort is the port as two waited calls of the same template see it,
// side by side in each attempt of one `attempts:`. Each call is a plan of its
// own; held is the runs a web before this one admitted for it, which are
// found again and not admitted.
type siblingsPort struct {
	mu   sync.Mutex
	ends map[atc.PlanID][]exec.ChildRunStatus
	held map[atc.PlanID]int

	// after holds a call's first asking until the named call's step ended.
	after map[atc.PlanID]chan struct{}

	admitted   []string
	reattached []string
	runs       []exec.ChildRunStatus
}

func (p *siblingsPort) AdmitChildRun(_ context.Context, request exec.ChildRunRequest) (exec.ChildRun, error) {
	if wait, held := p.after[request.PlanID]; held && request.Readmission == 0 {
		<-wait
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	ends := p.ends[request.PlanID]
	found := request.Readmission < p.held[request.PlanID]
	if request.ReattachOnly && !found {
		return exec.ChildRun{Absent: true}, nil
	}
	if request.Readmission >= len(ends) {
		return exec.ChildRun{}, errors.New("no run scripted for this readmission")
	}
	if found {
		p.reattached = append(p.reattached, string(request.PlanID))
	} else {
		p.admitted = append(p.admitted, string(request.PlanID))
	}
	p.runs = append(p.runs, ends[request.Readmission])
	return exec.ChildRun{RunID: len(p.runs), Number: len(p.runs), Replayed: found}, nil
}

func (p *siblingsPort) ObserveChildRun(_ context.Context, observation exec.ChildRunObservation) (exec.ChildRunStatus, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	end := p.runs[observation.RunID-1]
	end.RunID, end.Number = observation.RunID, observation.RunID
	return end, nil
}

func (p *siblingsPort) CancelChildRun(context.Context, exec.ChildRunCancellation) error { return nil }

// thenClose is a step that closes done once its step has ended.
type thenClose struct {
	exec.Step
	done chan struct{}
}

func (s thenClose) Run(ctx context.Context, state exec.RunState) (bool, error) {
	defer close(s.done)
	return s.Step.Run(ctx, state)
}

// Two waited calls of the same template under one `attempts:` are two steps,
// each with its own count of the Runs admitted in place of interrupted ones:
// what one of them spent is not the other's, whichever of them a web that
// restarted comes to first (ADR-0017).
var _ = Describe("two waited run_pipeline steps of one template under one `attempts:`", func() {
	var (
		ctx  context.Context
		port *siblingsPort

		lostRuns *exec.LostRuns
		// plan is the steps the calls are in.
		plan func(call func(atc.PlanID) exec.Step) exec.Step

		stepOk  bool
		stepErr error

		spot = atc.RunInterruption{Reason: "preempted", Pod: "unit-abc", Node: "spot-1", Job: "unit"}
	)

	interrupted := func() exec.ChildRunStatus {
		lost := spot
		return exec.ChildRunStatus{Status: atc.RunStatusErrored, Interruption: &lost}
	}
	succeeded := exec.ChildRunStatus{Status: atc.RunStatusSucceeded}

	BeforeEach(func() {
		observeInterval := exec.RunPipelineObserveInterval
		exec.RunPipelineObserveInterval = time.Millisecond
		DeferCleanup(func() { exec.RunPipelineObserveInterval = observeInterval })

		plan = func(call func(atc.PlanID) exec.Step) exec.Step {
			// The second call of the first attempt is come to only once
			// the first has ended: the order a web that restarted may
			// replay in.
			firstEnded := make(chan struct{})
			port.after["b1"] = firstEnded
			return exec.RetryUnder(
				[][]atc.PlanID{{"both-1", "a1", "b1"}, {"both-2", "a2", "b2"}},
				exec.InParallel([]exec.Step{thenClose{call("a1"), firstEnded}, call("b1")}, 2, false),
				exec.InParallel([]exec.Step{call("a2"), call("b2")}, 2, false),
			)
		}

		ctx = lagerctx.NewContext(context.Background(), lagertest.NewTestLogger("run-pipeline-siblings"))
		ctx, lostRuns = exec.WithLostRuns(ctx)
		port = &siblingsPort{
			ends:  map[atc.PlanID][]exec.ChildRunStatus{},
			held:  map[atc.PlanID]int{},
			after: map[atc.PlanID]chan struct{}{},
		}
	})

	JustBeforeEach(func() {
		fixture := useExecDB()
		team, pipeline, job, build := createExecJobBuild(fixture, "some-team", atc.PipelineRef{Name: "parent-pipeline"},
			atc.Config{Jobs: atc.JobConfigs{{Name: "some-job"}}}, "some-user")
		call := func(planID atc.PlanID) exec.Step {
			return exec.NewRunPipelineStep(planID, atc.RunPipelinePlan{Name: "unit-tests", Wait: true},
				exec.StepMetadata{
					TeamID: team.ID(), TeamName: team.Name(), JobID: job.ID(), JobName: job.Name(),
					BuildID: build.ID(), BuildName: build.Name(), PipelineID: pipeline.ID(), PipelineName: pipeline.Name(),
				},
				runPipelineStepDelegateFactory(func(state exec.RunState) exec.RunPipelineStepDelegate {
					return engine.NewRunPipelineStepDelegate(build, planID, state, clock.NewClock())
				}),
				port,
			)
		}
		state := exec.NewRunState(noopStepper, vars.StaticVariables{})
		stepOk, stepErr = plan(call).Run(ctx, state)
	})

	Context("when a web that restarted replays the one that was interrupted twice before it comes to the other", func() {
		BeforeEach(func() {
			port.ends["a1"] = []exec.ChildRunStatus{interrupted(), interrupted(), succeeded}
			port.held["a1"] = 3
			port.ends["b1"] = []exec.ChildRunStatus{interrupted(), succeeded}
			port.held["b1"] = 2
		})

		It("re-attaches the other to the run already admitted in place of its interrupted one, and admits nothing", func() {
			Expect(stepErr).NotTo(HaveOccurred())
			Expect(stepOk).To(BeTrue())
			Expect(port.reattached).To(Equal([]string{"a1", "a1", "a1", "b1", "b1"}))
			Expect(port.admitted).To(BeEmpty())
		})
	})

	Context("when both are interrupted for the first time", func() {
		BeforeEach(func() {
			port.ends["a1"] = []exec.ChildRunStatus{interrupted(), interrupted(), succeeded}
			port.ends["b1"] = []exec.ChildRunStatus{interrupted(), interrupted(), succeeded}
		})

		It("gives each its own two Runs in place of interrupted ones", func() {
			Expect(stepErr).NotTo(HaveOccurred())
			Expect(stepOk).To(BeTrue())
			Expect(port.admitted).To(Equal([]string{"a1", "a1", "a1", "b1", "b1", "b1"}))
		})
	})

	Context("when one of them spent its two in the first attempt", func() {
		BeforeEach(func() {
			port.ends["a1"] = []exec.ChildRunStatus{interrupted(), interrupted(), interrupted()}
			port.ends["b1"] = []exec.ChildRunStatus{succeeded}
			port.ends["a2"] = []exec.ChildRunStatus{interrupted(), succeeded}
			port.ends["b2"] = []exec.ChildRunStatus{interrupted(), succeeded}
		})

		It("admits none in its place in the next attempt, and one in the other's", func() {
			Expect(stepErr).NotTo(HaveOccurred())
			Expect(stepOk).To(BeFalse())
			Expect(port.admitted).To(ConsistOf("a1", "a1", "a1", "b1", "a2", "b2", "b2"))
		})
	})

	// A step that swallows the call's outcome does not swallow what the
	// child said of itself: the build is told where no `try`, hook or
	// cancelled sibling stands between (exec.LostRuns), and keeps the word
	// though it goes on to succeed.
	for _, wrapped := range []struct {
		in   string
		plan func(call exec.Step) exec.Step
		ok   bool
	}{
		{"a `try`", func(call exec.Step) exec.Step { return exec.Try(call) }, true},
		{"an `ensure`", func(call exec.Step) exec.Step { return exec.Ensure(call, exec.IdentityStep{}) }, false},
		{"an `on_failure`", func(call exec.Step) exec.Step { return exec.OnFailure(call, exec.IdentityStep{}) }, false},
		{"a `try` over an in_parallel", func(call exec.Step) exec.Step {
			return exec.Try(exec.InParallel([]exec.Step{call, exec.IdentityStep{}}, 2, true))
		}, true},
		{"a `try` over a `timeout`", func(call exec.Step) exec.Step { return exec.Try(exec.Timeout(call, "1h")) }, true},
	} {
		Context("when a call whose child Run says a lost run of it may be alive is under "+wrapped.in, func() {
			BeforeEach(func() {
				plan = func(call func(atc.PlanID) exec.Step) exec.Step { return wrapped.plan(call("a1")) }
				lost := spot
				lost.LostRunMayBeAlive, lost.EndedOtherwise = true, true
				lost.NotRepeated = "a lost run of a step of job unit could not be shown to have ended"
				port.ends["a1"] = []exec.ChildRunStatus{{Status: atc.RunStatusFailed, Interruption: &lost}}
			})

			It("tells the build all the same", func() {
				Expect(stepErr).NotTo(HaveOccurred())
				Expect(stepOk).To(Equal(wrapped.ok))
				Expect(lostRuns.MayBeAlive()).To(BeTrue())
				Expect(port.admitted).To(Equal([]string{"a1"}))
			})
		})
	}

	// The attempts of a step inside an attempt of another are attempts of
	// the same step: what one spent, none of the others has.
	Context("when the step's attempts are inside an attempt of another `attempts:`", func() {
		BeforeEach(func() {
			plan = func(call func(atc.PlanID) exec.Step) exec.Step {
				return exec.RetryUnder(
					[][]atc.PlanID{{"inner-1", "x1", "x2"}, {"inner-2", "y1", "y2"}},
					exec.RetryUnder([][]atc.PlanID{{"x1"}, {"x2"}}, call("x1"), call("x2")),
					exec.RetryUnder([][]atc.PlanID{{"y1"}, {"y2"}}, call("y1"), call("y2")),
				)
			}
			port.ends["x1"] = []exec.ChildRunStatus{interrupted(), {Status: atc.RunStatusFailed}}
			port.ends["x2"] = []exec.ChildRunStatus{interrupted(), interrupted(), succeeded}
			port.ends["y1"] = []exec.ChildRunStatus{interrupted(), succeeded}
			port.ends["y2"] = []exec.ChildRunStatus{succeeded}
		})

		It("counts them as one step's, across both", func() {
			Expect(stepErr).NotTo(HaveOccurred())
			Expect(port.admitted).To(Equal([]string{"x1", "x1", "x2", "x2", "y1", "y2"}))
			Expect(stepOk).To(BeTrue())
		})
	})

	// A step made while the build runs -- one an across makes -- has the id
	// of a plan of its attempt before a "/", and is the same step in each
	// attempt by what follows it.
	Context("when the steps are made while the build runs, under a plan of each attempt", func() {
		BeforeEach(func() {
			plan = func(call func(atc.PlanID) exec.Step) exec.Step {
				return exec.RetryUnder(
					[][]atc.PlanID{{"across-1"}, {"across-2"}},
					exec.InParallel([]exec.Step{call("across-1/0"), call("across-1/1")}, 1, false),
					exec.InParallel([]exec.Step{call("across-2/0"), call("across-2/1")}, 1, false),
				)
			}
			port.ends["across-1/0"] = []exec.ChildRunStatus{interrupted(), interrupted(), interrupted()}
			port.ends["across-1/1"] = []exec.ChildRunStatus{succeeded}
			port.ends["across-2/0"] = []exec.ChildRunStatus{interrupted(), succeeded}
			port.ends["across-2/1"] = []exec.ChildRunStatus{interrupted(), succeeded}
		})

		It("counts each across the attempts, on its own", func() {
			Expect(stepErr).NotTo(HaveOccurred())
			Expect(stepOk).To(BeFalse())
			Expect(port.admitted).To(ConsistOf("across-1/0", "across-1/0", "across-1/0", "across-1/1", "across-2/0", "across-2/1", "across-2/1"))
		})
	})
})
