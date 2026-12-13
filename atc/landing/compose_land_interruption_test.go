package landing_test

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/concourse/concourse/atc"
	"github.com/concourse/concourse/atc/landing"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

// A queue's compose Run that was interrupted is composed again and its entry
// is not ejected; its land Run that was interrupted pauses the queue, because
// it may have pushed the trunk (ADR-0017).
var _ = Describe("A queue whose compose or land Run was interrupted", func() {
	var ctx context.Context
	sha := "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	spot := atc.RunInterruption{Reason: "preempted", Pod: "task-abc", Node: "spot-1", Job: "compose"}

	pass := func() {
		GinkgoHelper()
		Expect(engine.Run(ctx)).To(Succeed())
	}
	runsOf := func(template string) int {
		GinkgoHelper()
		var n int
		Expect(dbConn.QueryRow(`SELECT count(*) FROM pipeline_runs r JOIN pipelines p ON p.id = r.template_pipeline_id WHERE p.name = $1`, template).Scan(&n)).To(Succeed())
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
	entry := func() atc.LandingEntry {
		GinkgoHelper()
		for _, e := range status().Entries {
			if e.ID == "fix-1" {
				return e
			}
		}
		Fail("no entry fix-1")
		return atc.LandingEntry{}
	}
	interrupt := func(runID int, lost atc.RunInterruption) {
		GinkgoHelper()
		finishRun(runID, atc.RunStatusErrored)
		body, err := json.Marshal(lost)
		Expect(err).NotTo(HaveOccurred())
		_, err = dbConn.Exec(`UPDATE pipeline_runs SET interruption = $2 WHERE id = $1`, runID, body)
		Expect(err).NotTo(HaveOccurred())
	}

	// besideALostRun ends the Run with the status something else gave it,
	// saying a lost run of it may be alive.
	besideALostRun := func(runID int, status atc.RunStatus) {
		GinkgoHelper()
		finishRun(runID, status)
		body, err := json.Marshal(atc.RunInterruption{
			Reason: "node_lost", Pod: "task-abc", Node: "spot-1", Job: "work", EndedOtherwise: true, LostRunMayBeAlive: true,
			NotRepeated: "a lost run of a step of job work could not be shown to have ended, and nothing is run beside a command that may still be running",
		})
		Expect(err).NotTo(HaveOccurred())
		_, err = dbConn.Exec(`UPDATE pipeline_runs SET interruption = $2 WHERE id = $1`, runID, body)
		Expect(err).NotTo(HaveOccurred())
	}

	BeforeEach(func() {
		ctx = context.Background()
		Expect(queues.SetQueue(ctx, team.ID(), "trunk", atc.LandingQueueConfig{
			Repository: "https://example.test/repo.git", Trunk: "core", Compose: "landing-compose", Land: "landing-land",
		})).To(Succeed())
		status()
		_, err := queues.Submit(ctx, queue.ID, atc.LandingSubmission{ID: "fix-1", Commit: sha}, "someone")
		Expect(err).NotTo(HaveOccurred())
		pass()
		Expect(runsOf("landing-compose")).To(Equal(1))
	})

	Describe("the compose Run", func() {
		It("is composed again in its place, and the entry is not ejected", func() {
			interrupt(runIDByNumber("landing-compose", 1), spot)
			pass()

			Expect(runsOf("landing-compose")).To(Equal(2))
			Expect(status().Paused).To(BeFalse())
			current := entry()
			Expect(current.State).To(Equal(atc.LandingEntryInFlight))
			Expect(current.ComposeRun).To(Equal(2))
		})

		It("is composed again at most twice for one entry, and the entry is then ejected as for any compose Run that did not succeed", func() {
			interrupt(runIDByNumber("landing-compose", 1), spot)
			pass()
			interrupt(runIDByNumber("landing-compose", 2), spot)
			pass()
			Expect(runsOf("landing-compose")).To(Equal(3))

			interrupt(runIDByNumber("landing-compose", 3), spot)
			pass()
			Expect(runsOf("landing-compose")).To(Equal(3))
			current := entry()
			Expect(current.State).To(Equal(atc.LandingEntryEjected))
			Expect(current.SettleReason).To(ContainSubstring("was lost with node spot-1 (preempted); 2 compose Runs were already admitted in place of interrupted ones"))
		})

		It("is not composed beside a lost run that may be alive: the queue is paused naming it, and composes again when resumed", func() {
			alive := spot
			alive.LostRunMayBeAlive = true
			alive.NotRepeated = "a lost run of a step of job compose could not be shown to have ended, and nothing is run beside a command that may still be running"
			interrupt(runIDByNumber("landing-compose", 1), alive)
			pass()
			pass()

			Expect(runsOf("landing-compose")).To(Equal(1))
			paused := status()
			Expect(paused.Paused).To(BeTrue())
			Expect(paused.PauseReason).To(ContainSubstring("was lost with node spot-1 (preempted); nothing is composed in its place"))
			Expect(entry().State).To(Equal(atc.LandingEntryQueued))

			resumed, err := queues.Resume(ctx, queue.ID)
			Expect(err).NotTo(HaveOccurred())
			Expect(resumed).To(BeTrue())
			status()
			pass()
			Expect(runsOf("landing-compose")).To(Equal(2))
		})

		It("is ejected, as before, when the compose template's job says repeat_on_node_loss: false", func() {
			off := spot
			off.NotRepeated = "job compose of its template says repeat_on_node_loss: false"
			interrupt(runIDByNumber("landing-compose", 1), off)
			pass()

			Expect(runsOf("landing-compose")).To(Equal(1))
			Expect(entry().State).To(Equal(atc.LandingEntryEjected))
		})

		It("is ejected, as before, when it errored for a reason of its own", func() {
			finishRun(runIDByNumber("landing-compose", 1), atc.RunStatusErrored)
			pass()

			Expect(runsOf("landing-compose")).To(Equal(1))
			Expect(entry().State).To(Equal(atc.LandingEntryEjected))
		})

		DescribeTable("pauses the queue and composes nothing when the Run ended for another reason beside a lost run that may be alive",
			func(ended atc.RunStatus) {
				besideALostRun(runIDByNumber("landing-compose", 1), ended)
				pass()
				pass()

				Expect(runsOf("landing-compose")).To(Equal(1))
				paused := status()
				Expect(paused.Paused).To(BeTrue())
				Expect(paused.PauseReason).To(HavePrefix(fmt.Sprintf("compose Run %d %s; nothing is composed in its place: a lost run of a step of job work could not be shown to have ended",
					runIDByNumber("landing-compose", 1), ended)))
				Expect(entry().State).To(Equal(atc.LandingEntryQueued))
			},
			Entry("errored", atc.RunStatusErrored),
			Entry("failed", atc.RunStatusFailed),
			Entry("aborted", atc.RunStatusAborted),
		)
	})

	Describe("the land Run", func() {
		BeforeEach(func() {
			finishRun(runIDByNumber("landing-compose", 1), atc.RunStatusSucceeded, "composition")
			pass()
			Expect(runsOf("landing-land")).To(Equal(1))
		})

		It("pauses the queue naming the interruption, admits no land Run in its place and does not eject the entry", func() {
			interrupt(runIDByNumber("landing-land", 1), spot)
			pass()
			pass()

			Expect(runsOf("landing-land")).To(Equal(1), "a land Run was admitted in place of one that may have pushed")
			Expect(runsOf("landing-compose")).To(Equal(1))
			paused := status()
			Expect(paused.Paused).To(BeTrue())
			Expect(paused.PauseReason).To(HavePrefix("land Run "))
			Expect(paused.PauseReason).To(ContainSubstring("was lost with node spot-1 (preempted) and may have pushed core before it was lost"))
			Expect(entry().State).To(Equal(atc.LandingEntryInFlight))
		})

		It("admits another land Run of the same candidate once a person resumes the queue", func() {
			interrupt(runIDByNumber("landing-land", 1), spot)
			pass()

			resumed, err := queues.Resume(ctx, queue.ID)
			Expect(err).NotTo(HaveOccurred())
			Expect(resumed).To(BeTrue())
			status()
			pass()

			Expect(runsOf("landing-land")).To(Equal(2))
			Expect(runsOf("landing-compose")).To(Equal(1))
			Expect(entry().State).To(Equal(atc.LandingEntryInFlight))
		})

		It("leaves an entry a person can eject, as the pause says, and the queue goes on with no land Run in its place", func() {
			interrupt(runIDByNumber("landing-land", 1), spot)
			pass()
			Expect(status().Paused).To(BeTrue())

			ejection, err := queues.Eject(ctx, queue.ID, "fix-1", "alice", "core already holds the candidate")
			Expect(err).NotTo(HaveOccurred())
			Expect(ejection.Resumed).To(BeTrue())
			pass()
			pass()

			Expect(status().Paused).To(BeFalse())
			Expect(entry().State).To(Equal(atc.LandingEntryEjected))
			Expect(runsOf("landing-land")).To(Equal(1))
			Expect(runsOf("landing-compose")).To(Equal(1))
		})

		It("is given another land Run at once, as before, when it errored for a reason of its own", func() {
			finishRun(runIDByNumber("landing-land", 1), atc.RunStatusErrored)
			pass()
			pass()

			Expect(runsOf("landing-land")).To(Equal(2))
			Expect(status().Paused).To(BeFalse())
		})

		DescribeTable("pauses the queue and is given no land Run at once when it ended for another reason beside a lost run that may be alive",
			func(ended atc.RunStatus) {
				besideALostRun(runIDByNumber("landing-land", 1), ended)
				pass()
				pass()

				Expect(runsOf("landing-land")).To(Equal(1), "a land Run was admitted beside a command that may still be running")
				paused := status()
				Expect(paused.Paused).To(BeTrue())
				Expect(paused.PauseReason).To(HavePrefix(fmt.Sprintf("land Run %d %s and may have pushed core", runIDByNumber("landing-land", 1), ended)))
				Expect(paused.PauseReason).To(ContainSubstring("do not resume until its node is known to be gone"))
				Expect(entry().State).To(Equal(atc.LandingEntryInFlight))
			},
			Entry("errored", atc.RunStatusErrored),
			Entry("failed", atc.RunStatusFailed),
			Entry("aborted", atc.RunStatusAborted),
		)

		// A land Run can succeed without landing: its verdict says so. One
		// that succeeded past a step that left a lost run possibly alive
		// (under a `try`, say) is not followed by anything in its place.
		Describe("that succeeded beside a lost run that may be alive", func() {
			var landRun int

			succeedBesideALostRun := func() {
				GinkgoHelper()
				landRun = runIDByNumber("landing-land", 1)
				finishRun(landRun, atc.RunStatusSucceeded, "verdict")
				body, err := json.Marshal(atc.RunInterruption{
					Reason: "node_lost", Pod: "task-abc", Node: "spot-1", Job: "work", EndedOtherwise: true, LostRunMayBeAlive: true,
					NotRepeated: "a lost run of a step of job work could not be shown to have ended, and nothing is run beside a command that may still be running",
				})
				Expect(err).NotTo(HaveOccurred())
				// As finishRun does: the fixture's manifest is not one the
				// terminal-result check would pass.
				_, err = dbConn.Exec(`ALTER TABLE pipeline_runs DISABLE TRIGGER run_terminal_result_match`)
				Expect(err).NotTo(HaveOccurred())
				defer func() {
					_, err := dbConn.Exec(`ALTER TABLE pipeline_runs ENABLE TRIGGER run_terminal_result_match`)
					Expect(err).NotTo(HaveOccurred())
				}()
				_, err = dbConn.Exec(`UPDATE pipeline_runs SET interruption = $2 WHERE id = $1`, landRun, body)
				Expect(err).NotTo(HaveOccurred())
			}
			itHolds := func(was string) {
				GinkgoHelper()
				pass()
				pass()

				Expect(runsOf("landing-land")).To(Equal(1), "a land Run was admitted beside a command that may still be running")
				Expect(runsOf("landing-compose")).To(Equal(1), "the entry was composed again beside a command that may still be running")
				paused := status()
				Expect(paused.Paused).To(BeTrue())
				Expect(paused.PauseReason).To(HavePrefix(fmt.Sprintf("land Run %d %s and may have pushed core", landRun, was)))
				Expect(paused.PauseReason).To(ContainSubstring("do not resume until its node is known to be gone"))
				Expect(entry().State).To(Equal(atc.LandingEntryInFlight))
			}

			It("pauses the queue when its verdict cannot be read", func() {
				succeedBesideALostRun()
				itHolds("succeeded with a verdict that could not be read")
			})

			It("pauses the queue when its verdict is that the landing failed", func() {
				succeedBesideALostRun()
				results.verdicts[landRun] = landing.Verdict{Outcome: landing.VerdictFailed, Reason: "push refused"}
				itHolds("succeeded without landing (failed push refused)")
			})

			It("pauses the queue and composes nothing when its verdict is that the trunk moved", func() {
				succeedBesideALostRun()
				results.verdicts[landRun] = landing.Verdict{Outcome: landing.VerdictMoved}
				itHolds("succeeded without landing (moved)")
			})

			It("lands the entry when its verdict is that it landed: nothing is admitted in its place", func() {
				succeedBesideALostRun()
				results.verdicts[landRun] = landing.Verdict{Outcome: landing.VerdictLanded, SHA: sha}
				pass()

				Expect(entry().State).To(Equal(atc.LandingEntryLanded))
				Expect(status().Paused).To(BeFalse())
			})
		})
	})
})
