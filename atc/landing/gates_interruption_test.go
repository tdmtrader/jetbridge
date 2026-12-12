package landing_test

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/concourse/concourse/atc"
	"github.com/concourse/concourse/atc/landing"
	"github.com/google/uuid"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

// A gate whose Run was interrupted -- lost with a node and for no other
// reason -- gets another Run in its place on a budget of its own, which is
// not the no-verdict retry and never pauses the queue (ADR-0017).
var _ = Describe("A gate whose Run was interrupted", func() {
	var ctx context.Context
	shaA := "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	shaB := "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	spot := atc.RunInterruption{Reason: "preempted", Pod: "gate-abc", Node: "spot-1", Job: "gate"}

	pass := func() {
		GinkgoHelper()
		Expect(engine.Run(ctx)).To(Succeed())
	}
	gateRun := func(number int) int {
		GinkgoHelper()
		return runIDByNumber("gate-tests", number)
	}
	runsOfGate := func() int {
		GinkgoHelper()
		var n int
		Expect(dbConn.QueryRow(`SELECT count(*) FROM pipeline_runs r JOIN pipelines p ON p.id = r.template_pipeline_id WHERE p.name = 'gate-tests'`).Scan(&n)).To(Succeed())
		return n
	}
	status := func() atc.LandingQueueStatus {
		GinkgoHelper()
		reloaded, found, err := queues.Queue(ctx, team.ID(), "trunk")
		Expect(err).NotTo(HaveOccurred())
		Expect(found).To(BeTrue())
		queue = reloaded
		status, err := queues.Status(ctx, queue)
		Expect(err).NotTo(HaveOccurred())
		return status
	}
	gate := func() atc.LandingGate {
		GinkgoHelper()
		for _, e := range status().Entries {
			if e.ID == "fix-1" {
				Expect(e.Gates).To(HaveLen(1))
				return e.Gates[0]
			}
		}
		Fail("no entry fix-1")
		return atc.LandingGate{}
	}
	// interrupt ends a gate Run the way the finalizer ends an interrupted
	// one: errored, with what it was lost with.
	interrupt := func(runID int, lost atc.RunInterruption) {
		GinkgoHelper()
		finishRun(runID, atc.RunStatusErrored)
		body, err := json.Marshal(lost)
		Expect(err).NotTo(HaveOccurred())
		_, err = dbConn.Exec(`UPDATE pipeline_runs SET interruption = $2 WHERE id = $1`, runID, body)
		Expect(err).NotTo(HaveOccurred())
	}
	noVerdicts := func() int {
		GinkgoHelper()
		var n int
		Expect(dbConn.QueryRow(`SELECT no_verdicts FROM landing_gates`).Scan(&n)).To(Succeed())
		return n
	}

	BeforeEach(func() {
		ctx = context.Background()
		savePipeline("gate-tests", atc.Config{Template: true,
			Params: []atc.ParamSchema{{Name: "repository", Type: atc.ParamTypeString, Required: true}, {Name: "trunk", Type: atc.ParamTypeString, Required: true}, {Name: "entries", Type: atc.ParamTypeString, Required: true}},
			Jobs: atc.JobConfigs{{Name: "gate", PlanSequence: []atc.Step{
				{Config: &atc.TaskStep{Name: "gate", TaskID: uuid.NewString(),
					RunInputs: []atc.RunInput{{Name: "composition", Input: "composition"}},
					Config:    &atc.TaskConfig{Platform: "linux", Run: atc.TaskRunConfig{Path: "true"}, Inputs: []atc.TaskInputConfig{{Name: "composition"}}}}},
			}}}})
		Expect(queues.SetQueue(ctx, team.ID(), "trunk", atc.LandingQueueConfig{
			Repository: "https://example.test/repo.git", Trunk: "core", Compose: "landing-compose", Land: "landing-land",
			Gates: []atc.LandingQueueGate{{Template: "gate-tests"}},
		})).To(Succeed())
		status()

		_, err := queues.Submit(ctx, queue.ID, atc.LandingSubmission{ID: "fix-1", Commit: shaA}, "someone")
		Expect(err).NotTo(HaveOccurred())
		pass()
		finishRun(runIDByNumber("landing-compose", 1), atc.RunStatusSucceeded, "composition")
		pass()
		Expect(runsOfGate()).To(Equal(1))
	})

	It("gets another Run in its place, bound to the same composition, spending no no-verdict retry and pausing nothing", func() {
		interrupt(gateRun(1), spot)
		pass()

		Expect(runsOfGate()).To(Equal(2))
		Expect(status().Paused).To(BeFalse())
		Expect(noVerdicts()).To(BeZero())
		current := gate()
		Expect(current.Verdict).To(Equal(atc.LandingGatePending))
		Expect(current.Run).To(Equal(2))
		Expect(current.Interruptions).To(Equal(1))
		Expect(current.LastError).To(Equal("gate gate-tests Run #1 was lost with node spot-1 (preempted); another Run was admitted in its place (1 of 2)"))
		var bound int
		Expect(dbConn.QueryRow(`SELECT count(*) FROM pipeline_run_inputs WHERE run_id = $1 AND source_run_id = $2`, gateRun(2), runIDByNumber("landing-compose", 1)).Scan(&bound)).To(Succeed())
		Expect(bound).To(Equal(1))
	})

	It("passes and lands when the Run admitted in its place succeeds", func() {
		interrupt(gateRun(1), spot)
		pass()
		finishRun(gateRun(2), atc.RunStatusSucceeded)
		pass()
		Expect(gate().Verdict).To(Equal(atc.LandingGatePassed))

		landRun := runIDByNumber("landing-land", 1)
		finishRun(landRun, atc.RunStatusSucceeded, "verdict")
		results.verdicts[landRun] = landing.Verdict{Outcome: landing.VerdictLanded, SHA: shaB}
		pass()
		Expect(entry("fix-1").State).To(Equal(atc.LandingEntryLanded))
	})

	It("keeps its whole no-verdict retry after two interrupted Runs, and falls back to it on the third", func() {
		interrupt(gateRun(1), spot)
		pass()
		interrupt(gateRun(2), spot)
		pass()
		Expect(runsOfGate()).To(Equal(3))
		Expect(gate().Interruptions).To(Equal(2))
		Expect(noVerdicts()).To(BeZero())
		Expect(status().Paused).To(BeFalse())

		By("the third interrupted Run is a no verdict like any errored Run: one retry")
		interrupt(gateRun(3), spot)
		pass()
		Expect(runsOfGate()).To(Equal(4))
		Expect(noVerdicts()).To(Equal(1))
		Expect(status().Paused).To(BeFalse())
		Expect(gate().LastError).To(Equal("gate gate-tests Run #3 was lost with node spot-1 (preempted); 2 Runs were already admitted in place of interrupted ones; retrying once"))

		By("and then the queue pauses")
		interrupt(gateRun(4), spot)
		pass()
		Expect(runsOfGate()).To(Equal(4))
		Expect(status().Paused).To(BeTrue())
		Expect(status().PauseReason).To(ContainSubstring("gate gate-tests Run #4 was lost with node spot-1 (preempted)"))
		Expect(gate().Verdict).To(Equal(atc.LandingGateNoVerdict))
	})

	It("has its interruption budget back when the queue is resumed", func() {
		for run := 1; run <= 4; run++ {
			interrupt(gateRun(run), spot)
			pass()
		}
		Expect(status().Paused).To(BeTrue())

		resumed, err := queues.Resume(ctx, queue.ID)
		Expect(err).NotTo(HaveOccurred())
		Expect(resumed).To(BeTrue())
		pass()
		Expect(runsOfGate()).To(Equal(5))
		Expect(gate().Interruptions).To(BeZero())

		interrupt(gateRun(5), spot)
		pass()
		Expect(runsOfGate()).To(Equal(6))
		Expect(noVerdicts()).To(BeZero())
		Expect(status().Paused).To(BeFalse())
	})

	It("still spends the no-verdict retry on a Run that errored for a reason of its own, and an interruption after it spends none", func() {
		finishRun(gateRun(1), atc.RunStatusErrored)
		pass()
		Expect(noVerdicts()).To(Equal(1))
		Expect(gate().Interruptions).To(BeZero())

		interrupt(gateRun(2), spot)
		pass()
		Expect(runsOfGate()).To(Equal(3))
		Expect(noVerdicts()).To(Equal(1))
		Expect(gate().Interruptions).To(Equal(1))
		Expect(status().Paused).To(BeFalse())
	})

	It("is given no Run beside a lost run that may still be running its command: the queue pauses at once", func() {
		lost := spot
		lost.NotRepeated = "a lost run of a step of job gate could not be shown to have ended, and nothing is run beside a command that may still be running"
		lost.LostRunMayBeAlive = true
		interrupt(gateRun(1), lost)
		pass()
		pass()

		Expect(runsOfGate()).To(Equal(1), "neither the interruption budget nor the no-verdict retry admits a Run beside it")
		Expect(status().Paused).To(BeTrue())
		Expect(status().PauseReason).To(Equal("gate gate-tests Run #1 was lost with node spot-1 (preempted); no Run is admitted in its place: " + lost.NotRepeated + ", so the queue is paused"))
		Expect(gate().Verdict).To(Equal(atc.LandingGateNoVerdict))
		Expect(gate().Interruptions).To(BeZero())
		Expect(entry("fix-1").State).To(Equal(atc.LandingEntryInFlight))
	})

	DescribeTable("is given no Run, not the no-verdict retry either, when its Run ended for another reason beside a lost run that may be alive",
		func(ended atc.RunStatus) {
			finishRun(gateRun(1), ended)
			body, err := json.Marshal(atc.RunInterruption{
				Reason: "node_lost", Pod: "task-abc", Node: "spot-1", Job: "gate", EndedOtherwise: true, LostRunMayBeAlive: true,
				NotRepeated: "a lost run of a step of job gate could not be shown to have ended, and nothing is run beside a command that may still be running",
			})
			Expect(err).NotTo(HaveOccurred())
			_, err = dbConn.Exec(`UPDATE pipeline_runs SET interruption = $2 WHERE id = $1`, gateRun(1), body)
			Expect(err).NotTo(HaveOccurred())
			pass()
			pass()

			Expect(runsOfGate()).To(Equal(1), "the no-verdict retry is a Run beside it too")
			Expect(status().Paused).To(BeTrue())
			Expect(status().PauseReason).To(HavePrefix(fmt.Sprintf("gate gate-tests Run #1 %s; no Run is admitted in its place: a lost run of a step of job gate could not be shown to have ended", ended)))
			Expect(entry("fix-1").State).To(Equal(atc.LandingEntryInFlight))
		},
		Entry("errored", atc.RunStatusErrored),
		Entry("aborted", atc.RunStatusAborted),
	)

	It("is a no verdict like any errored Run when its template's job says repeat_on_node_loss: false", func() {
		lost := spot
		lost.NotRepeated = "job gate of its template says repeat_on_node_loss: false"
		interrupt(gateRun(1), lost)
		pass()

		Expect(runsOfGate()).To(Equal(2), "today's one retry")
		Expect(noVerdicts()).To(Equal(1))
		Expect(gate().Interruptions).To(BeZero())
		Expect(gate().LastError).To(Equal("gate gate-tests Run #1 was lost with node spot-1 (preempted); no Run is admitted in its place on that account: " + lost.NotRepeated + "; retrying once"))

		interrupt(gateRun(2), lost)
		pass()
		Expect(runsOfGate()).To(Equal(2))
		Expect(status().Paused).To(BeTrue())
	})

	It("settles an interrupted Run once across a restarted web", func() {
		interrupt(gateRun(1), spot)
		pass()
		engine = newEngine()
		pass()
		pass()
		Expect(runsOfGate()).To(Equal(2))
		Expect(gate().Interruptions).To(Equal(1))
	})
})
