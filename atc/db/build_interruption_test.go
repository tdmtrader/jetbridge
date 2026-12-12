package db_test

import (
	"context"
	"encoding/json"
	"sync"
	"time"

	"github.com/concourse/concourse/atc"
	"github.com/concourse/concourse/atc/db"
	"github.com/concourse/concourse/atc/db/dbtest"
	"github.com/concourse/concourse/atc/event"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

// A build that ends because a step's pod was lost with its node records the
// interruption and is rerun automatically (ADR-0016).
var _ = Describe("a build finished by an interruption", func() {
	var (
		job  db.Job
		plan atc.Plan

		spot1 = atc.BuildInterruption{Reason: "preempted", Pod: "task-abc", Node: "spot-1", CommandStarted: true}
		spot2 = atc.BuildInterruption{Reason: "node_lost", Pod: "task-def", Node: "spot-2"}
		spot3 = atc.BuildInterruption{Reason: "evicted", Pod: "task-ghi", Node: "spot-3", CommandStarted: true}
	)

	BeforeEach(func() {
		job = defaultJob
		plan = atc.Plan{ID: "the-plan", Task: &atc.TaskPlan{Name: "unit"}}
	})

	start := func(build db.Build) db.Build {
		GinkgoHelper()
		started, err := build.Start(plan)
		Expect(err).NotTo(HaveOccurred())
		Expect(started).To(BeTrue())
		Expect(build.Reload()).To(BeTrue())
		return build
	}

	startedBuild := func() db.Build {
		GinkgoHelper()
		build, err := job.CreateBuild(defaultBuildCreatedBy)
		Expect(err).NotTo(HaveOccurred())
		return start(build)
	}

	// The events of a completed build, in order, without its status events.
	errorEvents := func(build db.Build) []event.Error {
		GinkgoHelper()
		source, err := build.Events(0)
		Expect(err).NotTo(HaveOccurred())
		defer db.Close(source)

		var errored []event.Error
		for {
			envelope, err := source.Next()
			if err != nil {
				Expect(err).To(Equal(db.ErrEndOfBuildEventStream))
				return errored
			}
			if envelope.Event != event.EventTypeError {
				continue
			}
			var e event.Error
			Expect(json.Unmarshal(*envelope.Data, &e)).To(Succeed())
			errored = append(errored, e)
		}
	}

	automaticReruns := func() int {
		GinkgoHelper()
		var count int
		Expect(dbConn.QueryRow(`SELECT COUNT(*) FROM builds WHERE interrupted_build_id IS NOT NULL`).Scan(&count)).To(Succeed())
		return count
	}

	reload := func(build db.Build) db.Build {
		GinkgoHelper()
		Expect(build.Reload()).To(BeTrue())
		return build
	}

	Describe("a job's build", func() {
		var (
			build   db.Build
			outcome db.InterruptionRerun
		)

		BeforeEach(func() {
			build = startedBuild()
			var err error
			outcome, err = build.FinishInterrupted(db.InterruptedBuild{Interruption: spot1})
			Expect(err).NotTo(HaveOccurred())
			reload(build)
		})

		It("ends errored and keeps what it was lost with", func() {
			Expect(build.Status()).To(Equal(db.BuildStatusErrored))
			Expect(build.IsCompleted()).To(BeTrue())
			Expect(build.Interruption()).To(Equal(&spot1))
			Expect(build.InterruptedBuildID()).To(BeZero())
		})

		It("is rerun as a person's rerun would be, marked as made for it", func() {
			rerun := outcome.Build
			Expect(rerun).NotTo(BeNil())
			Expect(outcome.NotRerun).To(BeEmpty())
			Expect(outcome.Refusal).To(BeEmpty())
			Expect(rerun.Name()).To(Equal(build.Name() + ".1"))
			Expect(rerun.RerunOf()).To(Equal(build.ID()))
			Expect(rerun.RerunNumber()).To(Equal(1))
			Expect(rerun.Status()).To(Equal(db.BuildStatusPending))
			Expect(rerun.IsScheduled()).To(BeFalse())
			Expect(rerun.InterruptedBuildID()).To(Equal(build.ID()))
			Expect(rerun.Interruption()).To(BeNil())
			Expect(rerun.CreatedBy()).To(BeNil())

			pending, err := job.GetPendingBuilds()
			Expect(err).NotTo(HaveOccurred())
			Expect(pending).To(HaveLen(1))
			Expect(pending[0].ID()).To(Equal(rerun.ID()))
		})

		It("asks for the job to be scheduled", func() {
			before := job.ScheduleRequestedTime()
			second := startedBuild()
			_, err := second.FinishInterrupted(db.InterruptedBuild{Interruption: spot1})
			Expect(err).NotTo(HaveOccurred())
			Expect(job.Reload()).To(BeTrue())
			Expect(job.ScheduleRequestedTime()).To(BeTemporally(">", before))
		})

		It("says in its log what it was lost with and which rerun was started", func() {
			Expect(errorEvents(build)).To(Equal([]event.Error{{
				Message: "this build was lost with node spot-1 (preempted); rerun 1.1 was started automatically with the same inputs (automatic rerun 1 of 2)",
				Origin:  event.Origin{ID: "the-plan"},
				Time:    errorEvents(build)[0].Time,
			}}))
		})

		It("is rerun once, however many times it is finished", func() {
			again, found, err := job.Build(build.Name())
			Expect(err).NotTo(HaveOccurred())
			Expect(found).To(BeTrue())

			second, err := again.FinishInterrupted(db.InterruptedBuild{Interruption: spot2})
			Expect(err).NotTo(HaveOccurred())
			Expect(second.Build).To(BeNil())

			third, err := reload(build).FinishInterrupted(db.InterruptedBuild{Interruption: spot2})
			Expect(err).NotTo(HaveOccurred())
			Expect(third.Build).To(BeNil())

			Expect(automaticReruns()).To(Equal(1))
			Expect(reload(build).Interruption()).To(Equal(&spot1))
			Expect(errorEvents(build)).To(HaveLen(1))
		})

		// The web UI draws a step's errors, and nothing for a plan's root
		// that is an in_parallel or a hook.
		It("says so as an error of the step that was lost, after that step's own", func() {
			second := startedBuild()
			lostStep := event.Error{
				Message:      "the step's pod task-abc was lost: it was preempted on node spot-1; its command had started",
				Origin:       event.Origin{ID: "the-lost-step"},
				Interruption: &event.Interruption{Reason: "preempted", Pod: "task-abc", Node: "spot-1", CommandStarted: true},
			}
			Expect(second.SaveEvent(event.Error{Message: "nope", Origin: event.Origin{ID: "another-step"}})).To(Succeed())
			Expect(second.SaveEvent(lostStep)).To(Succeed())

			_, err := second.FinishInterrupted(db.InterruptedBuild{Interruption: spot1})
			Expect(err).NotTo(HaveOccurred())

			said := errorEvents(second)
			Expect(said).To(HaveLen(3))
			Expect(said[1]).To(Equal(lostStep))
			Expect(said[2].Origin).To(Equal(event.Origin{ID: "the-lost-step"}))
			Expect(said[2].Message).To(ContainSubstring("rerun 2.1 was started automatically"))
		})

		Describe("beside other transactions of its job", func() {
			var (
				holder   db.DbConn
				observer db.DbConn
				held     db.Tx
			)

			// blocked is how many transactions are waiting for a row another
			// holds. The suite's runner has a postmaster of its own, and a
			// wait for a row is a wait for its holder's transaction, or for
			// the row behind an earlier waiter.
			blocked := func() int {
				var waiting int
				err := observer.QueryRow(`
					SELECT COUNT(*) FROM pg_locks WHERE NOT granted AND locktype IN ('transactionid', 'tuple')
				`).Scan(&waiting)
				Expect(err).NotTo(HaveOccurred())
				return waiting
			}

			BeforeEach(func() {
				holder = postgresRunner.OpenConn()
				DeferCleanup(func() { Expect(holder.Close()).To(Succeed()) })
				observer = postgresRunner.OpenConn()
				DeferCleanup(func() { Expect(observer.Close()).To(Succeed()) })

			})

			// Another transaction of the job holds the job's row, as a
			// finishing or a rerun-creating one does.
			hold := func() {
				GinkgoHelper()
				var err error
				held, err = holder.Begin()
				Expect(err).NotTo(HaveOccurred())
				DeferCleanup(func() { _ = held.Rollback() })
				_, err = held.Exec(`SELECT 1 FROM jobs WHERE id = $1 FOR UPDATE`, job.ID())
				Expect(err).NotTo(HaveOccurred())
			}

			type finished struct {
				db.InterruptionRerun
				err error
			}
			finishing := func(build db.Build, interruption atc.BuildInterruption) chan finished {
				outcomes := make(chan finished, 1)
				go func() {
					outcome, err := build.FinishInterrupted(db.InterruptedBuild{Interruption: interruption})
					outcomes <- finished{outcome, err}
				}()
				return outcomes
			}
			rerunOf := func(outcomes chan finished) db.InterruptionRerun {
				GinkgoHelper()
				var outcome finished
				Eventually(outcomes, "60s").Should(Receive(&outcome))
				Expect(outcome.err).NotTo(HaveOccurred())
				return outcome.InterruptionRerun
			}

			It("does not deadlock with one that makes the build the job's next build", func() {
				racing := startedBuild()
				hold()
				outcome := finishing(racing, spot1)
				Eventually(blocked, "60s").Should(BeNumerically(">=", 1))

				// What another build's finish does to the job
				// (updateNextBuildForJob): a foreign key check on the build.
				_, err := held.Exec(`UPDATE jobs SET next_build_id = $1 WHERE id = $2`, racing.ID(), job.ID())
				Expect(err).NotTo(HaveOccurred())
				Expect(held.Commit()).To(Succeed())

				Expect(rerunOf(outcome).Build).NotTo(BeNil())
			})

			It("does not deadlock with one that makes a rerun of the build", func() {
				racing := startedBuild()
				hold()
				outcome := finishing(racing, spot1)
				Eventually(blocked, "60s").Should(BeNumerically(">=", 1))

				// What a person's rerun of the still running build inserts.
				_, err := held.Exec(`
					INSERT INTO builds (name, status, team_id, pipeline_id, job_id, rerun_of, rerun_number)
					VALUES ($1, 'pending', $2, $3, $4, $5, 9)
				`, racing.Name()+".9", defaultTeam.ID(), defaultPipeline.ID(), job.ID(), racing.ID())
				Expect(err).NotTo(HaveOccurred())
				Expect(held.Commit()).To(Succeed())

				Expect(rerunOf(outcome).Build).NotTo(BeNil())
			})

			It("counts the budget one build at a time when two builds of one original end together", func() {
				// 2 was rerun automatically once (2.1) and once by a
				// person (2.2); both reruns are lost at the same moment.
				original := startedBuild()
				first, err := original.FinishInterrupted(db.InterruptedBuild{Interruption: spot1})
				Expect(err).NotTo(HaveOccurred())
				automatic := start(first.Build)
				manual, err := job.RerunBuild(original, "someone")
				Expect(err).NotTo(HaveOccurred())
				start(manual)

				otherConn := postgresRunner.OpenConn()
				DeferCleanup(func() { Expect(otherConn.Close()).To(Succeed()) })
				manualElsewhere, found, err := db.NewBuildFactory(otherConn, lockFactory, 0, time.Hour).Build(manual.ID())
				Expect(err).NotTo(HaveOccurred())
				Expect(found).To(BeTrue())

				hold()
				one := finishing(automatic, spot2)
				two := finishing(manualElsewhere, spot3)
				Eventually(blocked, "10s").Should(Equal(2))
				Expect(held.Commit()).To(Succeed())

				outcomes := []db.InterruptionRerun{rerunOf(one), rerunOf(two)}
				var made, refused int
				for _, outcome := range outcomes {
					if outcome.Build != nil {
						made++
					} else {
						refused++
						Expect(outcome.NotRerun).To(ContainSubstring("was already rerun automatically 2 times"))
					}
				}
				Expect(made).To(Equal(1))
				Expect(refused).To(Equal(1))

				var ofOriginal int
				Expect(dbConn.QueryRow(`
					SELECT COUNT(*) FROM builds WHERE rerun_of = $1 AND interrupted_build_id IS NOT NULL
				`, original.ID()).Scan(&ofOriginal)).To(Succeed())
				Expect(ofOriginal).To(Equal(db.InterruptionReruns))
			})
		})

		It("is rerun once when two webs finish it at the same time", func() {
			racing := startedBuild()

			otherConn := postgresRunner.OpenConn()
			DeferCleanup(func() { Expect(otherConn.Close()).To(Succeed()) })
			otherBuild, found, err := db.NewBuildFactory(otherConn, lockFactory, 0, time.Hour).Build(racing.ID())
			Expect(err).NotTo(HaveOccurred())
			Expect(found).To(BeTrue())

			// Each web holds its own copy of the build, read before either
			// finished it. The loser either waits for the winner's row lock
			// and finds the build completed, or fails on the event the
			// winner already wrote; neither creates a second rerun.
			var wg sync.WaitGroup
			reruns := make(chan db.Build, 2)
			for _, copy := range []db.Build{racing, otherBuild} {
				wg.Add(1)
				go func(copy db.Build) {
					defer GinkgoRecover()
					defer wg.Done()
					outcome, err := copy.FinishInterrupted(db.InterruptedBuild{Interruption: spot1})
					if err == nil && outcome.Build != nil {
						reruns <- outcome.Build
					}
				}(copy)
			}
			wg.Wait()
			close(reruns)

			Expect(reruns).To(HaveLen(1))
			var made int
			Expect(dbConn.QueryRow(`SELECT COUNT(*) FROM builds WHERE interrupted_build_id = $1`, racing.ID()).Scan(&made)).To(Succeed())
			Expect(made).To(Equal(1))
			Expect(reload(racing).Status()).To(Equal(db.BuildStatusErrored))
		})

		It("leaves the job showing the original until the rerun ends, then the rerun", func() {
			finished, next, err := job.FinishedAndNextBuild()
			Expect(err).NotTo(HaveOccurred())
			Expect(finished.ID()).To(Equal(build.ID()))
			Expect(next.ID()).To(Equal(outcome.Build.ID()))

			Expect(start(outcome.Build).Finish(db.BuildStatusSucceeded)).To(Succeed())

			finished, next, err = job.FinishedAndNextBuild()
			Expect(err).NotTo(HaveOccurred())
			Expect(finished.ID()).To(Equal(outcome.Build.ID()))
			Expect(finished.Status()).To(Equal(db.BuildStatusSucceeded))
			Expect(next).To(BeNil())
		})

		It("gives the rerun the inputs the original had", func() {
			_, ready, err := outcome.Build.AdoptRerunInputsAndPipes()
			Expect(err).NotTo(HaveOccurred())
			Expect(ready).To(Equal(build.InputsReady()))
		})
	})

	Describe("the budget", func() {
		It("is two automatic reruns of one original, and the last says every node that was lost", func() {
			original := startedBuild()
			first, err := original.FinishInterrupted(db.InterruptedBuild{Interruption: spot1})
			Expect(err).NotTo(HaveOccurred())
			Expect(first.Build.Name()).To(Equal("1.1"))

			second, err := start(first.Build).FinishInterrupted(db.InterruptedBuild{Interruption: spot2})
			Expect(err).NotTo(HaveOccurred())
			Expect(second.Build.Name()).To(Equal("1.2"))
			Expect(second.Build.RerunOf()).To(Equal(original.ID()))
			Expect(second.Build.InterruptedBuildID()).To(Equal(first.Build.ID()))
			Expect(errorEvents(first.Build)[0].Message).To(Equal(
				"this build was lost with node spot-2 (node_lost); rerun 1.2 was started automatically with the same inputs (automatic rerun 2 of 2)"))

			third, err := start(second.Build).FinishInterrupted(db.InterruptedBuild{Interruption: spot3})
			Expect(err).NotTo(HaveOccurred())
			Expect(third.Build).To(BeNil())
			Expect(third.NotRerun).To(Equal(
				"this build was lost with node spot-3 (evicted); it is not rerun automatically: " +
					"build 1 was already rerun automatically 2 times, and its runs were lost with " +
					"1: node spot-1 (preempted), 1.1: node spot-2 (node_lost), 1.2: node spot-3 (evicted)"))
			Expect(errorEvents(second.Build)[0].Message).To(Equal(third.NotRerun))
			Expect(reload(second.Build).Status()).To(Equal(db.BuildStatusErrored))
			Expect(automaticReruns()).To(Equal(2))
		})

		It("is each original's own", func() {
			one := startedBuild()
			two := startedBuild()
			first, err := one.FinishInterrupted(db.InterruptedBuild{Interruption: spot1})
			Expect(err).NotTo(HaveOccurred())
			_, err = start(first.Build).FinishInterrupted(db.InterruptedBuild{Interruption: spot1})
			Expect(err).NotTo(HaveOccurred())

			other, err := two.FinishInterrupted(db.InterruptedBuild{Interruption: spot2})
			Expect(err).NotTo(HaveOccurred())
			Expect(other.Build.Name()).To(Equal("2.1"))
		})

		It("is not spent by a rerun a person made, and a person's rerun is rerun like any build", func() {
			original := startedBuild()
			Expect(original.Finish(db.BuildStatusFailed)).To(Succeed())

			manual1, err := job.RerunBuild(original, "someone")
			Expect(err).NotTo(HaveOccurred())
			manual2, err := job.RerunBuild(original, "someone")
			Expect(err).NotTo(HaveOccurred())
			Expect(manual2.InterruptedBuildID()).To(BeZero())

			first, err := start(manual1).FinishInterrupted(db.InterruptedBuild{Interruption: spot1})
			Expect(err).NotTo(HaveOccurred())
			Expect(first.Build.Name()).To(Equal("1.3"))

			second, err := start(manual2).FinishInterrupted(db.InterruptedBuild{Interruption: spot2})
			Expect(err).NotTo(HaveOccurred())
			Expect(second.Build.Name()).To(Equal("1.4"))

			third, err := start(first.Build).FinishInterrupted(db.InterruptedBuild{Interruption: spot3})
			Expect(err).NotTo(HaveOccurred())
			Expect(third.Build).To(BeNil())
			Expect(third.NotRerun).To(ContainSubstring("build 1 was already rerun automatically 2 times"))
			Expect(third.Refusal).To(Equal(db.RerunRefusedBudgetSpent))
		})
	})

	Describe("what is never rerun", func() {
		expectNotRerun := func(build db.Build, why string, refusal db.InterruptionRerunRefusal) {
			GinkgoHelper()
			outcome, err := build.FinishInterrupted(db.InterruptedBuild{Interruption: spot1})
			Expect(err).NotTo(HaveOccurred())
			Expect(outcome.Build).To(BeNil())
			Expect(outcome.Refusal).To(Equal(refusal))
			Expect(automaticReruns()).To(BeZero())

			reload(build)
			Expect(build.Status()).To(Equal(db.BuildStatusErrored))
			// The build's record says when its job turned repeats off.
			recorded := spot1
			recorded.RepeatOff = why == "its job says repeat_on_node_loss: false" || why == "its job is no longer in the pipeline"
			Expect(build.Interruption()).To(Equal(&recorded))

			if why == "" {
				Expect(outcome.NotRerun).To(BeEmpty())
				Expect(errorEvents(build)).To(BeEmpty())
				return
			}
			Expect(outcome.NotRerun).To(Equal("this build was lost with node spot-1 (preempted); it is not rerun automatically: " + why))
			Expect(errorEvents(build)).To(HaveLen(1))
			Expect(errorEvents(build)[0].Message).To(Equal(outcome.NotRerun))
		}

		It("a build of a job that says repeat_on_node_loss: false", func() {
			off := false
			config := defaultPipelineConfig
			config.Jobs = atc.JobConfigs{{Name: "some-job", RepeatOnNodeLoss: &off}}
			_, _, err := defaultTeam.SavePipeline(defaultPipelineRef, config, defaultPipeline.ConfigVersion(), false)
			Expect(err).NotTo(HaveOccurred())

			expectNotRerun(startedBuild(), "its job says repeat_on_node_loss: false", db.RerunRefusedOptedOut)
		})

		It("a build one of whose lost runs may still be running its command", func() {
			build := startedBuild()
			outcome, err := build.FinishInterrupted(db.InterruptedBuild{Interruption: spot1, CommandMayBeAlive: true})
			Expect(err).NotTo(HaveOccurred())
			Expect(outcome.Build).To(BeNil())
			Expect(outcome.NotRerun).To(Equal("this build was lost with node spot-1 (preempted); it is not rerun automatically: " +
				"a step's lost run could not be shown to have ended, and nothing is run beside a command that may still be running"))
			Expect(outcome.Refusal).To(Equal(db.RerunRefusedLostRunMayBeAlive))
			Expect(automaticReruns()).To(BeZero())
			recorded := spot1
			recorded.LostRunMayBeAlive = true
			Expect(reload(build).Interruption()).To(Equal(&recorded))
			Expect(errorEvents(build)[0].Message).To(Equal(outcome.NotRerun))
		})

		It("a build that was run before, a pod of which is not known dead", func() {
			build := startedBuild()
			outcome, err := build.FinishInterrupted(db.InterruptedBuild{
				Interruption:         spot1,
				EarlierPodMayBeAlive: "pod task-abc of the build is not known to have ended",
			})
			Expect(err).NotTo(HaveOccurred())
			Expect(outcome.Build).To(BeNil())
			Expect(outcome.NotRerun).To(Equal("this build was lost with node spot-1 (preempted); it is not rerun automatically: " +
				"pod task-abc of the build is not known to have ended, " +
				"and nothing is run beside a command that may still be running"))
			Expect(outcome.Refusal).To(Equal(db.RerunRefusedEarlierPods))
			Expect(automaticReruns()).To(BeZero())
			Expect(errorEvents(build)[0].Message).To(Equal(outcome.NotRerun))
		})

		// A question that got no answer refuses the rerun and is not the
		// word that a lost run may be alive: the two are different facts,
		// in the record and on the row.
		It("a build that was run before, whose pods could not be asked about, which says nothing of a lost run", func() {
			build := startedBuild()
			outcome, err := build.FinishInterrupted(db.InterruptedBuild{
				Interruption:          spot1,
				EarlierPodsUnanswered: "the build's pods could not be asked about (pods is forbidden)",
			})
			Expect(err).NotTo(HaveOccurred())
			Expect(outcome.Build).To(BeNil())
			Expect(outcome.NotRerun).To(Equal("this build was lost with node spot-1 (preempted); it is not rerun automatically: " +
				"the build's pods could not be asked about (pods is forbidden), " +
				"and it is not rerun while nobody can say whether one of them is still running"))
			Expect(automaticReruns()).To(BeZero())
			recorded := spot1
			recorded.EarlierPodsUnanswered = true
			Expect(reload(build).Interruption()).To(Equal(&recorded))
			Expect(build.LostRunMayBeAlive()).To(BeFalse())
			Expect(errorEvents(build)[0].Message).To(Equal(outcome.NotRerun))
		})

		// The rerun is a new build, and its run_pipeline step would admit a
		// new child beside the one that was never seen to end.
		It("a build whose step asked a child run to stop that was not seen to end, which says nothing of a lost run", func() {
			build := startedBuild()
			outcome, err := build.FinishInterrupted(db.InterruptedBuild{
				Interruption:    spot1,
				StoppedChildRun: "run #7, which a step of this build asked to stop, was not seen to end",
			})
			Expect(err).NotTo(HaveOccurred())
			Expect(outcome.Build).To(BeNil())
			Expect(outcome.NotRerun).To(Equal("this build was lost with node spot-1 (preempted); it is not rerun automatically: " +
				"run #7, which a step of this build asked to stop, was not seen to end, " +
				"and its rerun would admit another run beside it"))
			Expect(automaticReruns()).To(BeZero())
			recorded := spot1
			recorded.StoppedChildRunNotSeenToEnd = true
			Expect(reload(build).Interruption()).To(Equal(&recorded))
			Expect(build.LostRunMayBeAlive()).To(BeFalse())
		})

		// Left started, such a build would be tracked, lost and finished
		// again for as long as the config stays unreadable.
		It("a build of a job whose config cannot be read, which is still finished", func() {
			build := startedBuild()
			_, err := dbConn.Exec(`UPDATE jobs SET config = 'not a config', nonce = NULL WHERE id = $1`, job.ID())
			Expect(err).NotTo(HaveOccurred())

			outcome, err := build.FinishInterrupted(db.InterruptedBuild{Interruption: spot1})
			Expect(err).NotTo(HaveOccurred())
			Expect(outcome.Build).To(BeNil())
			Expect(outcome.NotRerun).To(HavePrefix("this build was lost with node spot-1 (preempted); it is not rerun automatically: " +
				"its job's config could not be read ("))
			Expect(outcome.Refusal).To(Equal(db.RerunRefusedConfigUnreadable))
			Expect(automaticReruns()).To(BeZero())
			Expect(reload(build).Status()).To(Equal(db.BuildStatusErrored))
			Expect(errorEvents(build)[0].Message).To(Equal(outcome.NotRerun))
		})

		It("a build its user aborted", func() {
			build := startedBuild()
			Expect(build.MarkAsAborted()).To(Succeed())
			expectNotRerun(build, "", db.RerunRefusedAborted)
		})

		It("a build of a paused job, and not when the job is unpaused either", func() {
			build := startedBuild()
			Expect(job.Pause("someone")).To(Succeed())
			expectNotRerun(build, "its job is paused", db.RerunRefusedJobPaused)

			Expect(job.Unpause()).To(Succeed())
			Expect(automaticReruns()).To(BeZero())
		})

		It("a build of a paused pipeline", func() {
			build := startedBuild()
			Expect(defaultPipeline.Pause("someone")).To(Succeed())
			expectNotRerun(build, "its pipeline is paused", db.RerunRefusedPipelinePaused)
		})

		It("a build of an archived pipeline", func() {
			build := startedBuild()
			Expect(defaultPipeline.Archive()).To(Succeed())
			expectNotRerun(build, "its pipeline is archived", db.RerunRefusedPipelineArchived)
		})

		It("a build whose job has been removed from the pipeline", func() {
			build := startedBuild()
			config := defaultPipelineConfig
			config.Jobs = atc.JobConfigs{{Name: "another-job"}}
			_, _, err := defaultTeam.SavePipeline(defaultPipelineRef, config, defaultPipeline.ConfigVersion(), false)
			Expect(err).NotTo(HaveOccurred())

			expectNotRerun(build, "its job is no longer in the pipeline", db.RerunRefusedJobRemoved)
		})

		It("a build with no job", func() {
			build, err := defaultTeam.CreateStartedBuild(plan, defaultBuildCreatedBy)
			Expect(err).NotTo(HaveOccurred())
			expectNotRerun(build, "", db.RerunRefusedNoJob)
		})

		It("a Run's build, which records the interruption for its Run", func() {
			factory := db.NewPipelineRunFactory(dbConn, lockFactory)
			template, _, err := defaultTeam.SavePipeline(atc.PipelineRef{Name: "lost-template"}, atc.Config{
				Template: true,
				Resources: atc.ResourceConfigs{{
					Name: "source", Type: "some-base-resource-type", Source: atc.Source{"repository": "example"},
				}},
				Jobs: atc.JobConfigs{{Name: "entry", PlanSequence: []atc.Step{{Config: &atc.GetStep{Name: "source", Trigger: true}}}}},
			}, 0, false)
			Expect(err).NotTo(HaveOccurred())
			creation, err := dbtest.CreateRun(dbConn, factory, context.Background(), template, db.RunParams{}, "creator")
			Expect(err).NotTo(HaveOccurred())
			Expect(creation.EntryBuilds).To(HaveLen(1))

			build := start(creation.EntryBuilds[0])
			_, owned := build.PipelineRunID()
			Expect(owned).To(BeTrue())

			expectNotRerun(build, "", db.RerunRefusedRunBuild)
		})
	})
})

var _ = Describe("Whether a build has a container for a step", func() {
	It("is false until one is made, and true from then on", func() {
		build, err := defaultJob.CreateBuild(defaultBuildCreatedBy)
		Expect(err).NotTo(HaveOccurred())

		has, err := build.HasStepContainers()
		Expect(err).NotTo(HaveOccurred())
		Expect(has).To(BeFalse())

		_, err = defaultWorker.CreateContainer(
			db.NewBuildStepContainerOwner(build.ID(), "some-plan", defaultTeam.ID()),
			db.ContainerMetadata{Type: db.ContainerTypeTask},
		)
		Expect(err).NotTo(HaveOccurred())

		has, err = build.HasStepContainers()
		Expect(err).NotTo(HaveOccurred())
		Expect(has).To(BeTrue())
	})

	It("is false for a build beside one that has a container", func() {
		with, err := defaultJob.CreateBuild(defaultBuildCreatedBy)
		Expect(err).NotTo(HaveOccurred())
		without, err := defaultJob.CreateBuild(defaultBuildCreatedBy)
		Expect(err).NotTo(HaveOccurred())
		_, err = defaultWorker.CreateContainer(
			db.NewBuildStepContainerOwner(with.ID(), "some-plan", defaultTeam.ID()),
			db.ContainerMetadata{Type: db.ContainerTypeTask},
		)
		Expect(err).NotTo(HaveOccurred())

		has, err := without.HasStepContainers()
		Expect(err).NotTo(HaveOccurred())
		Expect(has).To(BeFalse())
	})
})

var _ = Describe("The plans a build's step containers were made for", func() {
	It("is each container's plan by its handle, and none of another build's", func() {
		build, err := defaultJob.CreateBuild(defaultBuildCreatedBy)
		Expect(err).NotTo(HaveOccurred())
		other, err := defaultJob.CreateBuild(defaultBuildCreatedBy)
		Expect(err).NotTo(HaveOccurred())

		plans, err := build.StepContainerPlans()
		Expect(err).NotTo(HaveOccurred())
		Expect(plans).To(BeEmpty())

		task, err := defaultWorker.CreateContainer(
			db.NewBuildStepContainerOwner(build.ID(), "task-plan", defaultTeam.ID()),
			db.ContainerMetadata{Type: db.ContainerTypeTask},
		)
		Expect(err).NotTo(HaveOccurred())
		image, err := defaultWorker.CreateContainer(
			db.NewBuildStepContainerOwner(build.ID(), "task-plan/image-get", defaultTeam.ID()),
			db.ContainerMetadata{Type: db.ContainerTypeGet},
		)
		Expect(err).NotTo(HaveOccurred())
		_, err = defaultWorker.CreateContainer(
			db.NewBuildStepContainerOwner(other.ID(), "other-plan", defaultTeam.ID()),
			db.ContainerMetadata{Type: db.ContainerTypeTask},
		)
		Expect(err).NotTo(HaveOccurred())

		plans, err = build.StepContainerPlans()
		Expect(err).NotTo(HaveOccurred())
		Expect(plans).To(Equal(map[string]atc.PlanID{
			task.Handle():  "task-plan",
			image.Handle(): "task-plan/image-get",
		}))
	})
})
