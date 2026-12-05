package composition_test

import (
	"context"
	"time"

	"code.cloudfoundry.org/lager/v3/lagerctx"
	"code.cloudfoundry.org/lager/v3/lagertest"
	"github.com/concourse/concourse/atc"
	"github.com/concourse/concourse/atc/atccmd"
	"github.com/concourse/concourse/atc/db"
	"github.com/concourse/concourse/atc/engine"
	"github.com/concourse/concourse/atc/exec"
	"github.com/concourse/concourse/atc/worker"
	"github.com/concourse/concourse/vars"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

// One child of a waited run_pipeline step runs at a time across the attempts
// of an `attempts:`, and that is three things joined: the engine names the
// plans of each attempt, the step tells the port which calls of it came
// before this one and which come after, and this package keeps the rule from
// the calls it recorded. Each is specified on its own with the other two
// stood in for. Here nothing is: the engine builds the steps from a plan, the
// web's own adapter carries the requests, and the service admits real Runs.
var _ = Describe("the attempts of a waited run_pipeline step, built by the engine over the real service", func() {
	var (
		build     db.Build
		plan      atc.Plan
		calls     []atc.PlanID
		runPlan   func() (bool, error)
		runsCount = func() int { return countOf("SELECT count(*) FROM pipeline_runs") }
	)

	// ends a Run: nothing in this suite runs one to its end. A Run that was
	// asked to stop ends aborted and no other way; one that was not can end
	// errored with the interruption it was lost to.
	ends := func(runID int, status string, interruption any) {
		GinkgoHelper()
		_, err := dbConn.Exec(`ALTER TABLE pipeline_runs DISABLE TRIGGER run_terminal_result_match`)
		Expect(err).NotTo(HaveOccurred())
		defer func() {
			_, err := dbConn.Exec(`ALTER TABLE pipeline_runs ENABLE TRIGGER run_terminal_result_match`)
			Expect(err).NotTo(HaveOccurred())
		}()
		_, err = dbConn.Exec(`UPDATE pipeline_runs SET status = $2, completed_at = now(), result_manifest = '{}', interruption = $3 WHERE id = $1`,
			runID, status, interruption)
		Expect(err).NotTo(HaveOccurred())
	}
	askedToStop := func(runID int) bool {
		var asked bool
		Expect(dbConn.QueryRow(`SELECT cancel_requested_at IS NOT NULL FROM pipeline_runs WHERE id = $1`, runID).Scan(&asked)).To(Succeed())
		return asked
	}
	runOf := func(plan atc.PlanID, ordinal int) int {
		var runID int
		err := dbConn.QueryRow(`SELECT i.run_id FROM composition_iterations i JOIN composition_calls c ON c.id = i.call_id
			WHERE c.build_id = $1 AND c.plan_id = $2 AND i.ordinal = $3`, build.ID(), string(plan), ordinal).Scan(&runID)
		if err != nil {
			return 0
		}
		return runID
	}

	BeforeEach(func() {
		observeInterval := exec.RunPipelineObserveInterval
		exec.RunPipelineObserveInterval = 20 * time.Millisecond
		DeferCleanup(func() { exec.RunPipelineObserveInterval = observeInterval })

		caller, _, err := defaultTeam.SavePipeline(atc.PipelineRef{Name: "caller"}, atc.Config{
			Jobs: atc.JobConfigs{{Name: "call"}},
		}, db.ConfigVersion(0), false)
		Expect(err).NotTo(HaveOccurred())
		job, found, err := caller.Job("call")
		Expect(err).NotTo(HaveOccurred())
		Expect(found).To(BeTrue())
		build, err = job.CreateBuild("composer")
		Expect(err).NotTo(HaveOccurred())

		// `attempts: 2` over `timeout:` over a waited run_pipeline, as the
		// planner lays it out: each attempt a plan of its own.
		planFactory := atc.NewPlanFactory(0)
		attempt := func() atc.Plan {
			call := planFactory.NewPlan(atc.RunPipelinePlan{Name: "template", Wait: true})
			calls = append(calls, call.ID)
			return planFactory.NewPlan(atc.TimeoutPlan{Step: call, Duration: "2s"})
		}
		calls = nil
		plan = planFactory.NewPlan(atc.RetryPlan{attempt(), attempt()})

		started, err := build.Start(plan)
		Expect(err).NotTo(HaveOccurred())
		Expect(started).To(BeTrue())
		Expect(build.Reload()).To(BeTrue())

		// A web's run of the build's plan, from the top, with nothing kept
		// from the one before it.
		runPlan = func() (bool, error) {
			core := engine.NewCoreStepFactory(worker.Pool{}, worker.Streamer{}, lockFactory, teamFactory, nil, nil, nil,
				atc.ContainerLimits{}, atc.ContainerLimits{}, 0, 0, 0, 0,
				engine.WithChildRunAdmitter(atccmd.NewChildRunAdmitter(service)))
			stepper, err := engine.NewStepperFactory(core, "http://web.example", nil, nil, lockFactory, nil, nil, nil).StepperForBuild(build)
			Expect(err).NotTo(HaveOccurred())
			ctx := lagerctx.NewContext(context.Background(), lagertest.NewTestLogger("attempts"))
			ctx, _ = exec.WithLostRuns(ctx)
			return exec.NewRunState(stepper, vars.StaticVariables{}).Run(ctx, plan)
		}
	})

	type ended struct {
		ok  bool
		err error
	}
	running := func() chan ended {
		done := make(chan ended, 1)
		go func() {
			defer GinkgoRecover()
			ok, err := runPlan()
			done <- ended{ok, err}
		}()
		return done
	}

	It("admits the next attempt's Run only once the first attempt's, which was asked to stop, has ended", func() {
		first := running()

		By("the first attempt admits its Run, and its wait is cut short by its timeout")
		Eventually(func() int { return runOf(calls[0], 1) }, 10*time.Second, 20*time.Millisecond).ShouldNot(BeZero())
		firstRun := runOf(calls[0], 1)
		Eventually(func() bool { return askedToStop(firstRun) }, 10*time.Second, 20*time.Millisecond).Should(BeTrue())

		By("the second attempt is given no Run while the first's has not ended")
		Consistently(runsCount, 500*time.Millisecond, 20*time.Millisecond).Should(Equal(1))

		By("the first Run ends, and the second attempt's is admitted")
		ends(firstRun, "aborted", nil)
		Eventually(func() int { return runOf(calls[1], 1) }, 10*time.Second, 20*time.Millisecond).ShouldNot(BeZero())
		Expect(runOf(calls[1], 1)).NotTo(Equal(firstRun))

		var done ended
		Eventually(first, 15*time.Second).Should(Receive(&done))
		Expect(done.err).NotTo(HaveOccurred())
		Expect(done.ok).To(BeFalse())
		Expect(runsCount()).To(Equal(2))
	})

	// The first attempt's Run was lost with its node just as the attempt's
	// wait was cut short, before the step saw it end: it ended interrupted,
	// not stopped. The second attempt's Run is admitted, rightly. A web that
	// restarted then runs the first attempt again: it finds its Run
	// interrupted with nothing of its own spent, and would admit another in
	// its place beside the second attempt's.
	It("admits no Run in place of the first attempt's interrupted one when the plan is run again after the second attempt has its own", func() {
		// The step looks at its child once as it starts to wait, and not
		// again before its timeout.
		exec.RunPipelineObserveInterval = time.Hour
		first := running()

		Eventually(func() int { return runOf(calls[0], 1) }, 10*time.Second, 20*time.Millisecond).ShouldNot(BeZero())
		firstRun := runOf(calls[0], 1)
		time.Sleep(200 * time.Millisecond)
		ends(firstRun, "errored", `{"reason":"preempted","pod":"unit-abc","node":"spot-1","job":"entry"}`)

		Eventually(func() int { return runOf(calls[1], 1) }, 10*time.Second, 20*time.Millisecond).ShouldNot(BeZero())
		secondRun := runOf(calls[1], 1)
		var done ended
		Eventually(first, 15*time.Second).Should(Receive(&done))
		Expect(done.err).NotTo(HaveOccurred())
		Expect(done.ok).To(BeFalse())
		Expect(runsCount()).To(Equal(2))
		Expect(askedToStop(secondRun)).To(BeTrue(), "the second attempt's Run was asked to stop, and has not ended")

		By("a web that restarted runs the plan again from the top")
		exec.RunPipelineObserveInterval = 20 * time.Millisecond
		ok, err := runPlan()
		Expect(err).NotTo(HaveOccurred())
		Expect(ok).To(BeFalse())
		Expect(runsCount()).To(Equal(2), "a Run was admitted in place of the first attempt's while the second attempt's had not ended")
		Expect(runOf(calls[0], 2)).To(BeZero())
		Expect(runOf(calls[1], 1)).To(Equal(secondRun))
	})
})
