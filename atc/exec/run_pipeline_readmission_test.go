package exec_test

import (
	"context"
	"errors"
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

// childPort is the port as a waited call that admits more than one child
// sees it: each readmission is a run of its own, each run ends as scripted,
// and the port keeps what was asked of it and in what order.
type childPort struct {
	// ends is how the run of each readmission ends, by readmission.
	ends []exec.ChildRunStatus
	// replayed marks the readmissions the port already holds a run for.
	replayed map[int]bool

	requests []exec.ChildRunRequest
	// lookedFor is the readmissions asked for with ReattachOnly.
	lookedFor []int
	// running is the run ids admitted and not yet observed terminal.
	running map[int]bool
	// beside is set when a run was admitted while another was running.
	beside bool
	log    []string
}

func (p *childPort) run(readmission int) exec.ChildRun {
	return exec.ChildRun{RunID: 100 + readmission, Number: 7 + readmission, Replayed: p.replayed[readmission]}
}

func (p *childPort) AdmitChildRun(_ context.Context, request exec.ChildRunRequest) (exec.ChildRun, error) {
	if request.ReattachOnly {
		p.lookedFor = append(p.lookedFor, request.Readmission)
		if !p.replayed[request.Readmission] {
			return exec.ChildRun{Absent: true}, nil
		}
	}
	p.requests = append(p.requests, request)
	if request.Readmission >= len(p.ends) {
		return exec.ChildRun{}, errors.New("no run scripted for this readmission")
	}
	if len(p.running) > 0 {
		p.beside = true
	}
	if p.running == nil {
		p.running = map[int]bool{}
	}
	run := p.run(request.Readmission)
	p.running[run.RunID] = true
	return run, nil
}

func (p *childPort) ObserveChildRun(_ context.Context, observation exec.ChildRunObservation) (exec.ChildRunStatus, error) {
	end := p.ends[observation.RunID-100]
	end.RunID, end.Number = observation.RunID, observation.RunID-100+7
	delete(p.running, observation.RunID)
	return end, nil
}

func (p *childPort) CancelChildRun(context.Context, exec.ChildRunCancellation) error { return nil }

// A waited run_pipeline step whose child Run was interrupted admits another
// in its place, at most twice, one child at a time (ADR-0017).
var _ = Describe("RunPipelineStep waiting on a child run that was interrupted", func() {
	var (
		ctx     context.Context
		fixture *execDBFixture
		build   db.Build
		port    *childPort
		plan    atc.RunPipelinePlan
		state   exec.RunState

		stepOk  bool
		stepErr error

		observeInterval time.Duration

		spot = &atc.RunInterruption{Reason: "preempted", Pod: "unit-abc", Node: "spot-1", Job: "unit"}
	)

	interrupted := func() exec.ChildRunStatus {
		return exec.ChildRunStatus{Status: atc.RunStatusErrored, Interruption: spot}
	}
	ended := func(status atc.RunStatus) exec.ChildRunStatus { return exec.ChildRunStatus{Status: status} }

	BeforeEach(func() {
		observeInterval = exec.RunPipelineObserveInterval
		exec.RunPipelineObserveInterval = time.Millisecond
		DeferCleanup(func() { exec.RunPipelineObserveInterval = observeInterval })

		ctx = lagerctx.NewContext(context.Background(), lagertest.NewTestLogger("run-pipeline-readmission"))
		fixture = useExecDB()
		state = exec.NewRunState(noopStepper, vars.StaticVariables{})
		port = &childPort{}
		plan = atc.RunPipelinePlan{Name: "unit-tests", Wait: true}
	})

	JustBeforeEach(func() {
		team, pipeline, job, realBuild := createExecJobBuild(fixture, "some-team", atc.PipelineRef{Name: "parent-pipeline"},
			atc.Config{Jobs: atc.JobConfigs{{Name: "some-job"}}}, "some-user")
		build = realBuild
		step := exec.NewRunPipelineStep("58", plan,
			exec.StepMetadata{
				TeamID: team.ID(), TeamName: team.Name(), JobID: job.ID(), JobName: job.Name(),
				BuildID: build.ID(), BuildName: build.Name(), PipelineID: pipeline.ID(), PipelineName: pipeline.Name(),
			},
			runPipelineStepDelegateFactory(func(state exec.RunState) exec.RunPipelineStepDelegate {
				return engine.NewRunPipelineStepDelegate(build, "58", state, clock.NewClock())
			}),
			port,
		)
		stepOk, stepErr = step.Run(ctx, state)
	})

	readmissions := func() []int {
		var asked []int
		for _, request := range port.requests {
			asked = append(asked, request.Readmission)
		}
		return asked
	}

	Context("once, and the run admitted in its place succeeds", func() {
		BeforeEach(func() {
			port.ends = []exec.ChildRunStatus{interrupted(), ended(atc.RunStatusSucceeded)}
		})

		It("succeeds, having admitted the second run only after the first had ended", func() {
			Expect(stepErr).NotTo(HaveOccurred())
			Expect(stepOk).To(BeTrue())
			Expect(readmissions()).To(Equal([]int{0, 1}))
			Expect(port.beside).To(BeFalse())
		})

		It("asks for the same call each time: the same build, plan, template and digest", func() {
			Expect(port.requests).To(HaveLen(2))
			first, second := port.requests[0], port.requests[1]
			second.Readmission = 0
			Expect(second).To(Equal(first))
		})

		It("says in the build's log what was lost and that another run was admitted", func() {
			Expect(execBuildLog(fixture, build, event.OriginSourceStdout)).To(Equal(
				"admitted run #7 of some-team/unit-tests\n" +
					"run #7 was lost with node spot-1 (preempted); admitting another run in its place (1 of 2)\n" +
					"admitted run #8 of some-team/unit-tests\n" +
					"run #8 succeeded\n"))
			Expect(execBuildLog(fixture, build, event.OriginSourceStderr)).To(BeEmpty())
		})

		It("records the run that succeeded as the plan's result, for a later call's inputs", func() {
			var runID int
			Expect(state.Result("58", &runID)).To(BeTrue())
			Expect(runID).To(Equal(101))
		})
	})

	Context("three times", func() {
		BeforeEach(func() {
			port.ends = []exec.ChildRunStatus{interrupted(), interrupted(), interrupted(), ended(atc.RunStatusSucceeded)}
		})

		It("admits two runs in place of interrupted ones and no third, and fails as it does for any errored child", func() {
			Expect(stepErr).NotTo(HaveOccurred())
			Expect(stepOk).To(BeFalse())
			Expect(readmissions()).To(Equal([]int{0, 1, 2}))
			Expect(port.lookedFor).To(Equal([]int{3}), "it looks for a run a web before it admitted, and admits none")
			Expect(port.beside).To(BeFalse())
			Expect(execBuildLog(fixture, build, event.OriginSourceStderr)).To(Equal(
				"run #9 errored: it was lost with node spot-1 (preempted); no run is admitted in its place: 2 runs were already admitted in place of interrupted ones\n"))
		})
	})

	Context("and the run admitted in its place fails", func() {
		BeforeEach(func() {
			port.ends = []exec.ChildRunStatus{interrupted(), ended(atc.RunStatusFailed)}
		})

		It("fails with that run's status", func() {
			Expect(stepErr).NotTo(HaveOccurred())
			Expect(stepOk).To(BeFalse())
			Expect(execBuildLog(fixture, build, event.OriginSourceStderr)).To(Equal("run #8 failed\n"))
		})
	})

	Context("when the child errored for a reason of its own", func() {
		BeforeEach(func() {
			port.ends = []exec.ChildRunStatus{ended(atc.RunStatusErrored), ended(atc.RunStatusSucceeded)}
		})

		It("admits nothing in its place", func() {
			Expect(stepOk).To(BeFalse())
			Expect(readmissions()).To(Equal([]int{0}))
			Expect(execBuildLog(fixture, build, event.OriginSourceStderr)).To(Equal("run #7 errored\n"))
		})
	})

	Context("beside a lost run that may still be running its command", func() {
		BeforeEach(func() {
			lost := *spot
			lost.NotRepeated = "a lost run of a step of job unit could not be shown to have ended, and nothing is run beside a command that may still be running"
			lost.LostRunMayBeAlive = true
			port.ends = []exec.ChildRunStatus{{Status: atc.RunStatusErrored, Interruption: &lost}, ended(atc.RunStatusSucceeded)}
		})

		It("admits nothing in its place and says why", func() {
			Expect(stepErr).NotTo(HaveOccurred())
			Expect(stepOk).To(BeFalse())
			Expect(readmissions()).To(Equal([]int{0}))
			Expect(execBuildLog(fixture, build, event.OriginSourceStderr)).To(Equal(
				"run #7 errored: it was lost with node spot-1 (preempted); no run is admitted in its place: " +
					"a lost run of a step of job unit could not be shown to have ended, and nothing is run beside a command that may still be running\n"))
		})
	})

	Context("when the child's template turned repeats off", func() {
		BeforeEach(func() {
			lost := *spot
			lost.NotRepeated = "job unit of its template says repeat_on_node_loss: false"
			port.ends = []exec.ChildRunStatus{{Status: atc.RunStatusErrored, Interruption: &lost}, ended(atc.RunStatusSucceeded)}
		})

		It("admits nothing in its place", func() {
			Expect(stepOk).To(BeFalse())
			Expect(readmissions()).To(Equal([]int{0}))
			Expect(execBuildLog(fixture, build, event.OriginSourceStderr)).To(ContainSubstring(
				"no run is admitted in its place: job unit of its template says repeat_on_node_loss: false"))
		})
	})

	Context("in a job that says repeat_on_node_loss: false", func() {
		BeforeEach(func() {
			plan.NoRepeatOnNodeLoss = true
			port.ends = []exec.ChildRunStatus{interrupted(), ended(atc.RunStatusSucceeded)}
		})

		It("admits nothing in its place", func() {
			Expect(stepOk).To(BeFalse())
			Expect(readmissions()).To(Equal([]int{0}))
			Expect(execBuildLog(fixture, build, event.OriginSourceStderr)).To(Equal(
				"run #7 errored: it was lost with node spot-1 (preempted); no run is admitted in its place: this build's job says repeat_on_node_loss: false\n"))
		})
	})

	// A web that restarted runs the step from the top: it re-attaches to the
	// first run, finds it interrupted, and re-attaches to the run already
	// admitted in its place instead of admitting a third.
	Context("when a web before this one had already admitted a run in its place", func() {
		BeforeEach(func() {
			port.replayed = map[int]bool{0: true, 1: true}
			port.ends = []exec.ChildRunStatus{interrupted(), ended(atc.RunStatusSucceeded)}
		})

		It("re-attaches to both and admits no further run", func() {
			Expect(stepOk).To(BeTrue())
			Expect(readmissions()).To(Equal([]int{0, 1}))
			Expect(execBuildLog(fixture, build, event.OriginSourceStdout)).To(Equal(
				"re-attached to run #7 of some-team/unit-tests\n" +
					"run #7 was lost with node spot-1 (preempted); admitting another run in its place (1 of 2)\n" +
					"re-attached to run #8 of some-team/unit-tests\n" +
					"run #8 succeeded\n"))
		})
	})

	// How many runs a step admits in place of interrupted ones limits what
	// it admits, never what it is attached to again: a run a web before
	// this one admitted is the call's, whatever this web would have
	// admitted. A web that counted otherwise -- another budget, another
	// order of replay -- is not a reason to leave its run unwatched.
	Context("when a web before this one had admitted more runs in its place than this one would", func() {
		BeforeEach(func() {
			port.replayed = map[int]bool{0: true, 1: true, 2: true, 3: true}
			port.ends = []exec.ChildRunStatus{interrupted(), interrupted(), interrupted(), ended(atc.RunStatusSucceeded)}
		})

		It("re-attaches to each of them, and ends as the last one did", func() {
			Expect(stepErr).NotTo(HaveOccurred())
			Expect(stepOk).To(BeTrue())
			Expect(readmissions()).To(Equal([]int{0, 1, 2, 3}))
			Expect(port.lookedFor).To(Equal([]int{3}))
			Expect(execBuildLog(fixture, build, event.OriginSourceStdout)).To(ContainSubstring(
				"run #9 was lost with node spot-1 (preempted); 2 runs were already admitted in place of interrupted ones, and the run already admitted in its place is followed\n" +
					"re-attached to run #10 of some-team/unit-tests\n" +
					"run #10 succeeded\n"))
		})
	})

	Context("when a web before this one had admitted as many as this one would, and the last was interrupted too", func() {
		BeforeEach(func() {
			port.replayed = map[int]bool{0: true, 1: true, 2: true}
			port.ends = []exec.ChildRunStatus{interrupted(), interrupted(), interrupted(), ended(atc.RunStatusSucceeded)}
		})

		It("admits no further run", func() {
			Expect(stepOk).To(BeFalse())
			Expect(readmissions()).To(Equal([]int{0, 1, 2}))
			Expect(port.lookedFor).To(Equal([]int{3}))
		})
	})
})
