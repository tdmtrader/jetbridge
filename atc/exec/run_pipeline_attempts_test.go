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
	"github.com/concourse/concourse/atc/db"
	"github.com/concourse/concourse/atc/engine"
	"github.com/concourse/concourse/atc/event"
	"github.com/concourse/concourse/atc/exec"
	"github.com/concourse/concourse/vars"
)

// attemptsPort is the port as the attempts of one waited call see it: each
// attempt is a plan of its own, and each readmission of it a run of its own.
type attemptsPort struct {
	// ends is how the run of each readmission of each attempt ends.
	ends map[atc.PlanID][]exec.ChildRunStatus

	// superseded is the attempts a later attempt already has a run for, and
	// how many runs each has of its own: the port admits no more for them.
	superseded map[atc.PlanID]int

	// readmitted is what the port's record says the earlier attempts of
	// each attempt's step admitted in place of interrupted ones.
	readmitted map[atc.PlanID]int

	admitted []string
	runs     []exec.ChildRunStatus
	// requests is every call that was given a run.
	requests []exec.ChildRunRequest
}

func (p *attemptsPort) AdmitChildRun(_ context.Context, request exec.ChildRunRequest) (exec.ChildRun, error) {
	if has, over := p.superseded[request.PlanID]; over && request.Readmission >= has && len(request.Before) > 0 {
		return exec.ChildRun{Superseded: true}, nil
	}
	if request.ReattachOnly {
		return exec.ChildRun{Absent: true}, nil
	}
	ends := p.ends[request.PlanID]
	if request.Readmission >= len(ends) {
		return exec.ChildRun{}, errors.New("no run scripted for this readmission")
	}
	p.admitted = append(p.admitted, string(request.PlanID))
	p.requests = append(p.requests, request)
	p.runs = append(p.runs, ends[request.Readmission])
	return exec.ChildRun{RunID: len(p.runs), Number: len(p.runs), EarlierReadmissions: p.readmitted[request.PlanID]}, nil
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
		wait     bool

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
		wait = true
	})

	JustBeforeEach(func() {
		fixture := useExecDB()
		team, pipeline, job, build := createExecJobBuild(fixture, "some-team", atc.PipelineRef{Name: "parent-pipeline"},
			atc.Config{Jobs: atc.JobConfigs{{Name: "some-job"}}}, "some-user")
		attempt := func(planID atc.PlanID) exec.Step {
			return exec.NewRunPipelineStep(planID, atc.RunPipelinePlan{Name: "unit-tests", Wait: wait},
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

	// A web that restarted runs the plan again from the top. An attempt a
	// later one has followed is over: the port gives it no run it did not
	// have, and the step fails without one, so the later attempt is reached
	// and attaches to its own.
	Context("when the port says a later attempt of the step already has a run", func() {
		BeforeEach(func() {
			port.superseded = map[atc.PlanID]int{"first": 0}
			port.ends["first"] = []exec.ChildRunStatus{succeeded}
			port.ends["second"] = []exec.ChildRunStatus{succeeded}
		})

		It("admits nothing for the earlier attempt and goes on to the later one", func() {
			Expect(stepErr).NotTo(HaveOccurred())
			Expect(stepOk).To(BeTrue())
			Expect(port.admitted).To(Equal([]string{"second"}))
			Expect(lostRuns.MayBeAlive()).To(BeFalse())
		})
	})

	// The earlier attempt, run again, has its interrupted Run and asks for
	// one in its place; the port admits none. Nothing was admitted, so
	// nothing is counted against the step: the later attempt has the two it
	// always had.
	Context("when the port says so of a run in place of the earlier attempt's interrupted one", func() {
		BeforeEach(func() {
			port.superseded = map[atc.PlanID]int{"first": 1}
			port.ends["first"] = []exec.ChildRunStatus{interrupted()}
			port.ends["second"] = []exec.ChildRunStatus{interrupted(), interrupted(), succeeded}
		})

		It("counts nothing for the run that was not admitted", func() {
			Expect(stepErr).NotTo(HaveOccurred())
			Expect(port.admitted).To(Equal([]string{"first", "second", "second", "second"}))
			Expect(stepOk).To(BeTrue())
		})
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

	// A child Run can succeed past a step that left a lost run that may be
	// alive: under a `try`, an attempt gone past, a hook. The step succeeds,
	// and the build is told all the same: another job of the build's own Run
	// may end interrupted, and that Run is not admitted again beside the
	// command.
	Context("when the first attempt's child Run succeeded, and says a lost run of it may be alive", func() {
		BeforeEach(func() {
			port.ends["first"] = []exec.ChildRunStatus{mayBeAlive(atc.RunStatusSucceeded, true)}
		})

		It("succeeds", func() {
			Expect(stepErr).NotTo(HaveOccurred())
			Expect(stepOk).To(BeTrue())
			Expect(port.admitted).To(Equal([]string{"first"}))
		})

		It("tells the build that a lost run may be alive", func() {
			Expect(lostRuns.MayBeAlive()).To(BeTrue())
		})
	})

	// A call that does not wait admits its child and returns. It is held for
	// no earlier attempt's child and gives way to no later attempt's: it
	// names neither to the port.
	Context("when the step does not wait, and its first attempt admitted nothing", func() {
		BeforeEach(func() {
			wait = false
			port.ends["second"] = []exec.ChildRunStatus{succeeded}
		})

		It("names no other attempt's call with the one it makes next", func() {
			Expect(port.admitted).To(Equal([]string{"second"}))
			Expect(port.requests).To(HaveLen(1))
			Expect(port.requests[0].After).To(BeEmpty())
			Expect(port.requests[0].Before).To(BeEmpty())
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

	// The count is the build's memory, rebuilt by a web that restarted as it
	// runs the attempts again. An attempt that is cut short before it has
	// followed its runs again -- a step beside it that fails fast, a timeout
	// -- counts nothing here. The port's record of the earlier calls has
	// them all the same, and is what the step goes by.
	Context("when a web that restarted did not follow again the Runs the first attempt spent, and the port's record has them", func() {
		BeforeEach(func() {
			port.ends["first"] = []exec.ChildRunStatus{{Status: atc.RunStatusFailed}}
			port.ends["second"] = []exec.ChildRunStatus{interrupted(), succeeded}
			port.ends["third"] = []exec.ChildRunStatus{succeeded}
			port.readmitted = map[atc.PlanID]int{"second": 2, "third": 2}
		})

		It("admits none in place of the second attempt's interrupted Run: the budget is the step's whichever web counts", func() {
			Expect(stepErr).NotTo(HaveOccurred())
			Expect(port.admitted).To(Equal([]string{"first", "second", "third"}))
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
	// named is the earlier calls each call named when it first asked, and
	// follows the later ones.
	named   map[atc.PlanID][]atc.PlanID
	follows map[atc.PlanID][]atc.PlanID
}

func (p *siblingsPort) AdmitChildRun(_ context.Context, request exec.ChildRunRequest) (exec.ChildRun, error) {
	if wait, held := p.after[request.PlanID]; held && request.Readmission == 0 {
		<-wait
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.named == nil {
		p.named = map[atc.PlanID][]atc.PlanID{}
	}
	if p.follows == nil {
		p.follows = map[atc.PlanID][]atc.PlanID{}
	}
	if _, asked := p.named[request.PlanID]; !asked {
		p.named[request.PlanID] = request.After
		p.follows[request.PlanID] = request.Before
	}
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

		It("names, with each call, every call the step made before it, in either `attempts:`", func() {
			Expect(port.named["x1"]).To(BeEmpty())
			Expect(port.named["x2"]).To(Equal([]atc.PlanID{"x1"}))
			Expect(port.named["y1"]).To(Equal([]atc.PlanID{"x1", "x2"}))
			Expect(port.named["y2"]).To(Equal([]atc.PlanID{"x1", "x2", "y1"}))
		})

		It("names, with each call, every call the step makes after it, in either `attempts:`", func() {
			Expect(port.follows["x1"]).To(Equal([]atc.PlanID{"x2", "y1", "y2"}))
			Expect(port.follows["x2"]).To(Equal([]atc.PlanID{"y1", "y2"}))
			Expect(port.follows["y1"]).To(Equal([]atc.PlanID{"y2"}))
			Expect(port.follows["y2"]).To(BeEmpty())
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

		It("names, with each call, the call of the step made in the same place before it", func() {
			Expect(port.named["across-1/0"]).To(BeEmpty())
			Expect(port.named["across-2/0"]).To(Equal([]atc.PlanID{"across-1/0"}))
			Expect(port.named["across-2/1"]).To(Equal([]atc.PlanID{"across-1/1"}))
		})

		It("names, with each call, the call of the step made in the same place after it", func() {
			Expect(port.follows["across-1/0"]).To(Equal([]atc.PlanID{"across-2/0"}))
			Expect(port.follows["across-1/1"]).To(Equal([]atc.PlanID{"across-2/1"}))
			Expect(port.follows["across-2/0"]).To(BeEmpty())
		})

		It("counts each across the attempts, on its own", func() {
			Expect(stepErr).NotTo(HaveOccurred())
			Expect(stepOk).To(BeFalse())
			Expect(port.admitted).To(ConsistOf("across-1/0", "across-1/0", "across-1/0", "across-1/1", "across-2/0", "across-2/1", "across-2/1"))
		})
	})
})

// stoppingPort is the port as the attempts of a waited call under a
// `timeout` see it: a child whose wait was cut short is asked to stop and
// takes a while to, and the port admits no run for a later attempt of the
// step while an earlier one's has not ended, or beside one that says a lost
// run of it may be alive (ChildRunRequest.After).
type stoppingPort struct {
	mu sync.Mutex

	// stopsAfter is how many observations after it was asked to stop the
	// first attempt's run takes to end, -1 for never; stopped is how it
	// ends.
	stopsAfter int
	stopped    exec.ChildRunStatus

	runs     []*stoppingRun
	admitted []string
	// beside is set when a run was admitted while another had not ended.
	beside bool
}

type stoppingRun struct {
	plan      atc.PlanID
	asked     bool
	sinceStop int
	first     bool
}

func (p *stoppingPort) status(id int) exec.ChildRunStatus {
	run := p.runs[id-1]
	end := exec.ChildRunStatus{Status: atc.RunStatusSucceeded}
	if run.first {
		end = p.stopped
		if !run.asked || p.stopsAfter < 0 || run.sinceStop <= p.stopsAfter {
			end = exec.ChildRunStatus{Status: atc.RunStatusRunning}
		}
	}
	end.RunID, end.Number = id, id
	return end
}

func (p *stoppingPort) AdmitChildRun(_ context.Context, request exec.ChildRunRequest) (exec.ChildRun, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, earlier := range request.After {
		for id, run := range p.runs {
			if run.plan != earlier {
				continue
			}
			if status := p.status(id + 1); !status.Terminal() || status.Interruption.MayBeAlive() {
				return exec.ChildRun{Earlier: &status}, nil
			}
		}
	}
	for id := range p.runs {
		if !p.status(id + 1).Terminal() {
			p.beside = true
		}
	}
	p.runs = append(p.runs, &stoppingRun{plan: request.PlanID, first: len(p.runs) == 0})
	p.admitted = append(p.admitted, string(request.PlanID))
	return exec.ChildRun{RunID: len(p.runs), Number: len(p.runs)}, nil
}

func (p *stoppingPort) ObserveChildRun(_ context.Context, observation exec.ChildRunObservation) (exec.ChildRunStatus, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	run := p.runs[observation.RunID-1]
	if run.asked {
		run.sinceStop++
	}
	return p.status(observation.RunID), nil
}

func (p *stoppingPort) CancelChildRun(_ context.Context, cancellation exec.ChildRunCancellation) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.runs[cancellation.RunID-1].asked = true
	return nil
}

// A child Run whose wait was cut short is asked to stop, and stopping takes
// longer than anyone waits at the step: its pods have a grace period, its
// captures settle, its cancellation is worked through. It is not a lost run.
// The next attempt of the step waits for it, reads what it says of itself,
// and only then admits a run of its own (ADR-0017).
var _ = Describe("attempts over a waited run_pipeline step under a timeout", func() {
	var (
		ctx      context.Context
		port     *stoppingPort
		lostRuns *exec.LostRuns
		fixture  *execDBFixture
		build    db.Build

		secondAttempt string

		stepOk  bool
		stepErr error
	)

	BeforeEach(func() {
		observeInterval := exec.RunPipelineObserveInterval
		exec.RunPipelineObserveInterval = time.Millisecond
		DeferCleanup(func() { exec.RunPipelineObserveInterval = observeInterval })

		ctx = lagerctx.NewContext(context.Background(), lagertest.NewTestLogger("run-pipeline-stopping"))
		ctx, lostRuns = exec.WithLostRuns(ctx)
		port = &stoppingPort{stopsAfter: 40, stopped: exec.ChildRunStatus{Status: atc.RunStatusAborted}}
		secondAttempt = "10s"
	})

	JustBeforeEach(func() {
		fixture = useExecDB()
		team, pipeline, job, realBuild := createExecJobBuild(fixture, "some-team", atc.PipelineRef{Name: "parent-pipeline"},
			atc.Config{Jobs: atc.JobConfigs{{Name: "some-job"}}}, "some-user")
		build = realBuild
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
		stepOk, stepErr = exec.RetryUnder(
			[][]atc.PlanID{{"within-1", "call-1"}, {"within-2", "call-2"}},
			exec.Timeout(call("call-1"), "30ms"),
			exec.Timeout(call("call-2"), secondAttempt),
		).Run(ctx, state)
	})

	Context("when the first attempt's child takes a while to stop, and ends as any stopped run does", func() {
		It("makes the next attempt, which admits its child only once the first has ended", func() {
			Expect(stepErr).NotTo(HaveOccurred())
			Expect(stepOk).To(BeTrue())
			Expect(port.admitted).To(Equal([]string{"call-1", "call-2"}))
			Expect(port.beside).To(BeFalse())
			Expect(execBuildLog(fixture, build, event.OriginSourceStdout)).To(ContainSubstring(
				"waiting for run #1, of an earlier attempt, to end\n"))
		})

		It("tells the build of no lost run", func() {
			Expect(lostRuns.MayBeAlive()).To(BeFalse())
		})
	})

	Context("when the first attempt's child ends saying a lost run of it may be alive", func() {
		BeforeEach(func() {
			port.stopped = exec.ChildRunStatus{Status: atc.RunStatusAborted, Interruption: &atc.RunInterruption{
				EndedOtherwise: true, LostRunMayBeAlive: true,
				NotRepeated: "a lost run of a step of job unit could not be shown to have ended",
			}}
		})

		It("admits nothing for the next attempt, and tells the build", func() {
			Expect(stepErr).NotTo(HaveOccurred())
			Expect(stepOk).To(BeFalse())
			Expect(port.admitted).To(Equal([]string{"call-1"}))
			Expect(lostRuns.MayBeAlive()).To(BeTrue())
			Expect(execBuildLog(fixture, build, event.OriginSourceStderr)).To(ContainSubstring(
				"run #1, of an earlier attempt, aborted; no run is admitted beside it: a lost run of a step of job unit could not be shown to have ended\n"))
		})
	})

	Context("when the first attempt's child has not ended by the time the next attempt's own time runs out", func() {
		BeforeEach(func() {
			port.stopsAfter = -1
			secondAttempt = "60ms"
		})

		It("admits nothing beside it, and tells the build of no lost run", func() {
			Expect(stepErr).NotTo(HaveOccurred())
			Expect(stepOk).To(BeFalse())
			Expect(port.admitted).To(Equal([]string{"call-1"}))
			Expect(lostRuns.MayBeAlive()).To(BeFalse())
			Expect(lostRuns.StoppedChildRuns()).To(HaveLen(1))
		})
	})
})
