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
		stepOk, stepErr = exec.Retry(attempt("first"), attempt("second"), attempt("third")).Run(ctx, state)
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
