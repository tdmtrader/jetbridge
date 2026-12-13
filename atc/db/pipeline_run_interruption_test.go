package db_test

import (
	"context"

	"github.com/concourse/concourse/atc"
	"github.com/concourse/concourse/atc/db"
	"github.com/concourse/concourse/atc/db/dbtest"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

// A Run whose builds ended errored by nothing but the loss of step pods with
// their nodes is an interrupted Run: its terminal publication says so, and
// says when no Run may be admitted automatically in its place (ADR-0017).
var _ = Describe("a Run ended by an interruption", func() {
	var (
		ctx     context.Context
		factory db.PipelineRunFactory
		plan    atc.Plan

		spot1 = atc.BuildInterruption{Reason: "preempted", Pod: "task-abc", Node: "spot-1", CommandStarted: true}
		spot2 = atc.BuildInterruption{Reason: "node_lost", Pod: "task-def", Node: "spot-2"}
	)

	BeforeEach(func() {
		ctx = context.Background()
		factory = db.NewPipelineRunFactory(dbConn, lockFactory)
		plan = atc.Plan{ID: "the-plan", Task: &atc.TaskPlan{Name: "unit"}}
	})

	// runOf admits a Run of a template with the given jobs, each started by
	// the Run's own trigger, and returns it with its builds by job name.
	runOf := func(jobs ...atc.JobConfig) (db.PipelineRun, map[string]db.Build) {
		GinkgoHelper()
		for i := range jobs {
			jobs[i].PlanSequence = []atc.Step{{Config: &atc.GetStep{Name: "source", Trigger: true}}}
		}
		template, _, err := defaultTeam.SavePipeline(atc.PipelineRef{Name: "lost-template"}, atc.Config{
			Template: true,
			Resources: atc.ResourceConfigs{{
				Name: "source", Type: "some-base-resource-type", Source: atc.Source{"repository": "example"},
			}},
			Jobs: jobs,
		}, 0, false)
		Expect(err).NotTo(HaveOccurred())
		creation, err := dbtest.CreateRun(dbConn, factory, ctx, template, db.RunParams{}, "creator")
		Expect(err).NotTo(HaveOccurred())
		Expect(creation.EntryBuilds).To(HaveLen(len(jobs)))

		builds := map[string]db.Build{}
		for _, build := range creation.EntryBuilds {
			started, err := build.Start(plan)
			Expect(err).NotTo(HaveOccurred())
			Expect(started).To(BeTrue())
			Expect(build.Reload()).To(BeTrue())
			builds[build.RunJobName()] = build
		}
		return creation.Run, builds
	}

	// published finalizes the Run, as the Run results component does once
	// the scheduler has nothing left to start, and reads it back.
	var publishedRun func(db.PipelineRun) db.PipelineRun
	published := func(run db.PipelineRun) db.PipelineRun {
		GinkgoHelper()
		_, err := dbConn.Exec(`UPDATE jobs SET last_scheduled=schedule_requested WHERE pipeline_id=(SELECT id FROM pipelines WHERE pipeline_run_id=$1)`, run.ID())
		Expect(err).NotTo(HaveOccurred())
		completed, err := dbtest.FinalizeRun(ctx, dbConn, factory, run.ID())
		Expect(err).NotTo(HaveOccurred())
		Expect(completed).To(BeTrue())
		reloaded, found, err := factory.GetRunByID(run.ID())
		Expect(err).NotTo(HaveOccurred())
		Expect(found).To(BeTrue())
		return reloaded
	}

	publishedRun = published

	lose := func(build db.Build, ended db.InterruptedBuild) {
		GinkgoHelper()
		outcome, err := build.FinishInterrupted(ended)
		Expect(err).NotTo(HaveOccurred())
		Expect(outcome.Build).To(BeNil(), "a Run's build is never rerun automatically")
	}

	It("ends errored and says what it was lost with and in which job, and that a Run may be admitted in its place", func() {
		run, builds := runOf(atc.JobConfig{Name: "entry"})
		lose(builds["entry"], db.InterruptedBuild{Interruption: spot1})

		run = published(run)
		Expect(run.Status()).To(Equal(atc.RunStatusErrored))
		Expect(run.Interruption()).To(Equal(&atc.RunInterruption{Reason: "preempted", Pod: "task-abc", Node: "spot-1", Job: "entry"}))
	})

	It("records no interruption on a Run that errored for a reason of its own", func() {
		run, builds := runOf(atc.JobConfig{Name: "entry"})
		Expect(builds["entry"].Finish(db.BuildStatusErrored)).To(Succeed())

		run = published(run)
		Expect(run.Status()).To(Equal(atc.RunStatusErrored))
		Expect(run.Interruption()).To(BeNil())
	})

	It("records no interruption on a Run that succeeded", func() {
		run, builds := runOf(atc.JobConfig{Name: "entry"})
		Expect(builds["entry"].Finish(db.BuildStatusSucceeded)).To(Succeed())

		run = published(run)
		Expect(run.Status()).To(Equal(atc.RunStatusSucceeded))
		Expect(run.Interruption()).To(BeNil())
	})

	It("is not interrupted when one job was lost and another errored for a reason of its own", func() {
		run, builds := runOf(atc.JobConfig{Name: "lost"}, atc.JobConfig{Name: "broken"})
		lose(builds["lost"], db.InterruptedBuild{Interruption: spot1})
		Expect(builds["broken"].Finish(db.BuildStatusErrored)).To(Succeed())

		run = published(run)
		Expect(run.Status()).To(Equal(atc.RunStatusErrored))
		Expect(run.Interruption()).To(BeNil())
	})

	It("is not interrupted when one job was lost and another was aborted", func() {
		run, builds := runOf(atc.JobConfig{Name: "lost"}, atc.JobConfig{Name: "stopped"})
		lose(builds["lost"], db.InterruptedBuild{Interruption: spot1})
		_, err := dbConn.Exec(`UPDATE builds SET status='aborted', aborted=true, completed=true, end_time=now() WHERE id=$1`, builds["stopped"].ID())
		Expect(err).NotTo(HaveOccurred())

		run = published(run)
		Expect(run.Status()).To(Equal(atc.RunStatusErrored))
		Expect(run.Interruption()).To(BeNil())
	})

	It("is interrupted when one job was lost and another failed: a failure is no error", func() {
		run, builds := runOf(atc.JobConfig{Name: "lost"}, atc.JobConfig{Name: "red"})
		lose(builds["lost"], db.InterruptedBuild{Interruption: spot2})
		Expect(builds["red"].Finish(db.BuildStatusFailed)).To(Succeed())

		run = published(run)
		Expect(run.Status()).To(Equal(atc.RunStatusErrored))
		Expect(run.Interruption()).To(Equal(&atc.RunInterruption{Reason: "node_lost", Pod: "task-def", Node: "spot-2", Job: "lost"}))
	})

	It("names the first lost build when two jobs were lost", func() {
		run, builds := runOf(atc.JobConfig{Name: "a"}, atc.JobConfig{Name: "b"})
		first, second := builds["a"], builds["b"]
		if second.ID() < first.ID() {
			first, second = second, first
		}
		lose(second, db.InterruptedBuild{Interruption: spot2})
		lose(first, db.InterruptedBuild{Interruption: spot1})

		run = published(run)
		Expect(run.Interruption()).To(Equal(&atc.RunInterruption{Reason: "preempted", Pod: "task-abc", Node: "spot-1", Job: first.RunJobName()}))
	})

	Describe("says that no Run is admitted in its place", func() {
		It("when a lost run of a step may still be running its command", func() {
			run, builds := runOf(atc.JobConfig{Name: "entry"})
			lose(builds["entry"], db.InterruptedBuild{Interruption: spot1, CommandMayBeAlive: true})

			run = published(run)
			Expect(run.Interruption()).NotTo(BeNil())
			Expect(run.Interruption().NotRepeated).To(Equal(
				"a lost run of a step of job entry could not be shown to have ended, and nothing is run beside a command that may still be running"))
			Expect(run.Interruption().LostRunMayBeAlive).To(BeTrue())
		})

		It("when a pod the build was given before is not known dead", func() {
			run, builds := runOf(atc.JobConfig{Name: "entry"})
			lose(builds["entry"], db.InterruptedBuild{Interruption: spot1, EarlierPodMayBeAlive: "a pod of an earlier run of it is not known dead"})

			run = published(run)
			Expect(run.Interruption()).NotTo(BeNil())
			Expect(run.Interruption().NotRepeated).To(ContainSubstring("could not be shown to have ended"))
			Expect(run.Interruption().LostRunMayBeAlive).To(BeTrue())
		})

		// Pods that could not be asked about are not a lost run that may be
		// alive: the Run is an interrupted Run like any other.
		It("but not when the lost build's pods could only not be asked about", func() {
			run, builds := runOf(atc.JobConfig{Name: "entry"})
			lose(builds["entry"], db.InterruptedBuild{Interruption: spot1, EarlierPodsUnanswered: "the build's pods could not be asked about (pods is forbidden)"})

			run = published(run)
			Expect(run.Interruption()).NotTo(BeNil())
			Expect(run.Interruption().Interrupted()).To(BeTrue())
			Expect(run.Interruption().NotRepeated).To(BeEmpty())
			Expect(run.Interruption().LostRunMayBeAlive).To(BeFalse())
		})

		It("when the lost build's job says repeat_on_node_loss: false", func() {
			off := false
			run, builds := runOf(atc.JobConfig{Name: "entry", RepeatOnNodeLoss: &off})
			lose(builds["entry"], db.InterruptedBuild{Interruption: spot1})

			run = published(run)
			Expect(run.Interruption()).NotTo(BeNil())
			Expect(run.Interruption().NotRepeated).To(Equal("job entry of its template says repeat_on_node_loss: false"))
			Expect(run.Interruption().LostRunMayBeAlive).To(BeFalse())
		})

		It("for the run that may be alive before the job that turned repeats off, and whichever job says so", func() {
			off := false
			run, builds := runOf(atc.JobConfig{Name: "quiet", RepeatOnNodeLoss: &off}, atc.JobConfig{Name: "stuck"})
			lose(builds["quiet"], db.InterruptedBuild{Interruption: spot1})
			lose(builds["stuck"], db.InterruptedBuild{Interruption: spot2, CommandMayBeAlive: true})

			run = published(run)
			Expect(run.Interruption()).NotTo(BeNil())
			Expect(run.Interruption().NotRepeated).To(HavePrefix("a lost run of a step of job stuck could not be shown to have ended"))
		})
	})

	// A lost run that may be alive is a fact about the Run whatever else
	// ended it: every waiter reads it before it admits anything in the Run's
	// place.
	Describe("a lost run that may be alive, in a Run that something else ended too", func() {
		It("is said by a Run one of whose jobs was lost that way while another errored for a reason of its own", func() {
			run, builds := runOf(atc.JobConfig{Name: "stuck"}, atc.JobConfig{Name: "broken"})
			lose(builds["stuck"], db.InterruptedBuild{Interruption: spot1, CommandMayBeAlive: true})
			Expect(builds["broken"].Finish(db.BuildStatusErrored)).To(Succeed())

			run = published(run)
			Expect(run.Status()).To(Equal(atc.RunStatusErrored))
			Expect(run.Interruption()).NotTo(BeNil())
			Expect(run.Interruption().LostRunMayBeAlive).To(BeTrue())
			Expect(run.Interruption().Interrupted()).To(BeFalse(), "something else ended it too")
			Expect(run.Interruption().NotRepeated).To(HavePrefix("a lost run of a step of job stuck could not be shown to have ended"))
		})

		It("is said whichever of the two builds is the older", func() {
			run, builds := runOf(atc.JobConfig{Name: "a"}, atc.JobConfig{Name: "b"})
			first, second := builds["a"], builds["b"]
			if second.ID() < first.ID() {
				first, second = second, first
			}
			Expect(first.Finish(db.BuildStatusErrored)).To(Succeed())
			lose(second, db.InterruptedBuild{Interruption: spot1, CommandMayBeAlive: true})

			run = published(run)
			Expect(run.Interruption()).NotTo(BeNil())
			Expect(run.Interruption().LostRunMayBeAlive).To(BeTrue())
		})

		DescribeTable("is said by a Run whose one build said so and then ended for another reason",
			func(ended db.BuildStatus, published atc.RunStatus) {
				run, builds := runOf(atc.JobConfig{Name: "entry"})
				Expect(builds["entry"].NoteLostRunMayBeAlive()).To(Succeed())
				Expect(builds["entry"].Finish(ended)).To(Succeed())
				Expect(builds["entry"].Reload()).To(BeTrue())
				Expect(builds["entry"].Interruption()).To(BeNil(), "the build was not ended by an interruption")

				run = publishedRun(run)
				Expect(run.Status()).To(Equal(published))
				Expect(run.Interruption()).NotTo(BeNil())
				Expect(run.Interruption().LostRunMayBeAlive).To(BeTrue())
				Expect(run.Interruption().Interrupted()).To(BeFalse())
				Expect(run.Interruption().NotRepeated).To(HavePrefix("a lost run of a step of job entry could not be shown to have ended"))
			},
			Entry("errored", db.BuildStatusErrored, atc.RunStatusErrored),
			Entry("failed", db.BuildStatusFailed, atc.RunStatusFailed),
			Entry("aborted", db.BuildStatusAborted, atc.RunStatusAborted),
			Entry("succeeded: the Run is a succeeded Run, and keeps the record", db.BuildStatusSucceeded, atc.RunStatusSucceeded),
		)

		It("is read back from the build's row, by a web that runs the build again", func() {
			_, builds := runOf(atc.JobConfig{Name: "entry"})
			Expect(builds["entry"].LostRunMayBeAlive()).To(BeFalse())
			Expect(builds["entry"].NoteLostRunMayBeAlive()).To(Succeed())
			Expect(builds["entry"].NoteLostRunMayBeAlive()).To(Succeed())
			Expect(builds["entry"].LostRunMayBeAlive()).To(BeTrue())
		})

		// A job that wraps a waited run_pipeline step in a try succeeds
		// though the child left a command that may be alive. Admitting the
		// Run again would admit that child again, beside it.
		It("keeps a Run from being admitted again when a job of it succeeded having said so and another job was interrupted", func() {
			run, builds := runOf(atc.JobConfig{Name: "calls"}, atc.JobConfig{Name: "lost"})
			Expect(builds["calls"].NoteLostRunMayBeAlive()).To(Succeed())
			Expect(builds["calls"].Finish(db.BuildStatusSucceeded)).To(Succeed())
			lose(builds["lost"], db.InterruptedBuild{Interruption: spot1})

			run = publishedRun(run)
			Expect(run.Status()).To(Equal(atc.RunStatusErrored))
			Expect(run.Interruption()).NotTo(BeNil())
			Expect(run.Interruption().Interrupted()).To(BeTrue(), "nothing but the interruption ended it")
			Expect(run.Interruption().LostRunMayBeAlive).To(BeTrue())
			Expect(run.Interruption().NotRepeated).To(HavePrefix("a lost run of a step of job calls could not be shown to have ended"))
		})

		It("says so of a build that said it after it was finished by someone else", func() {
			run, builds := runOf(atc.JobConfig{Name: "entry"})
			Expect(builds["entry"].Finish(db.BuildStatusFailed)).To(Succeed())
			Expect(builds["entry"].NoteLostRunMayBeAlive()).To(Succeed())
			Expect(builds["entry"].NoteLostRunMayBeAlive()).To(Succeed())

			Expect(publishedRun(run).Interruption().MayBeAlive()).To(BeTrue())
		})

		// A person aborted the build while it was being lost. The Run is
		// not admitted again against that.
		It("is not an interrupted Run when the build an interruption ended had been aborted", func() {
			run, builds := runOf(atc.JobConfig{Name: "entry"})
			Expect(builds["entry"].MarkAsAborted()).To(Succeed())
			lose(builds["entry"], db.InterruptedBuild{Interruption: spot1})

			Expect(publishedRun(run).Interruption()).To(BeNil())
		})

		It("is not said by a Run that errored for a reason of its own beside a loss that was shown dead", func() {
			run, builds := runOf(atc.JobConfig{Name: "lost"}, atc.JobConfig{Name: "broken"})
			lose(builds["lost"], db.InterruptedBuild{Interruption: spot1})
			Expect(builds["broken"].Finish(db.BuildStatusErrored)).To(Succeed())

			Expect(published(run).Interruption()).To(BeNil())
		})
	})

	// A web of an earlier release finished an interrupted build without
	// saying whether its lost run had ended. Nobody knows, so nothing is
	// admitted beside it.
	Describe("a build's record written by a web that did not say whether a lost run may be alive", func() {
		It("is read as a lost run that may be alive", func() {
			run, builds := runOf(atc.JobConfig{Name: "entry"})
			lose(builds["entry"], db.InterruptedBuild{Interruption: spot1})
			_, err := dbConn.Exec(`UPDATE builds SET interruption = interruption - 'lost_run_may_be_alive' WHERE id=$1`, builds["entry"].ID())
			Expect(err).NotTo(HaveOccurred())

			run = published(run)
			Expect(run.Interruption()).NotTo(BeNil())
			Expect(run.Interruption().LostRunMayBeAlive).To(BeTrue())
			Expect(run.Interruption().NotRepeated).To(ContainSubstring("did not say whether"))
		})

		It("is read as one that ended when the record says so", func() {
			run, builds := runOf(atc.JobConfig{Name: "entry"})
			lose(builds["entry"], db.InterruptedBuild{Interruption: spot1})
			var said bool
			Expect(dbConn.QueryRow(`SELECT interruption ? 'lost_run_may_be_alive' FROM builds WHERE id=$1`, builds["entry"].ID()).Scan(&said)).To(Succeed())
			Expect(said).To(BeTrue(), "a web of this release always says")

			run = published(run)
			Expect(run.Interruption()).To(Equal(&atc.RunInterruption{Reason: "preempted", Pod: "task-abc", Node: "spot-1", Job: "entry"}))
		})
	})

	// A waited run_pipeline step of the build asked its child run to stop,
	// and the build ended by an interruption without seeing that run end. A
	// Run admitted in this one's place would make the call again and admit a
	// child beside that one.
	Describe("a build that did not see a child run it asked to stop end", func() {
		It("makes its Run one that nothing is admitted in the place of", func() {
			run, builds := runOf(atc.JobConfig{Name: "entry"})
			lose(builds["entry"], db.InterruptedBuild{
				Interruption:    spot1,
				StoppedChildRun: "run #9 of unit-tests, which a step of the build asked to stop, was not seen to end",
			})

			run = published(run)
			Expect(run.Interruption()).NotTo(BeNil())
			Expect(run.Interruption().Interrupted()).To(BeTrue())
			Expect(run.Interruption().LostRunMayBeAlive).To(BeTrue())
			Expect(run.Interruption().NotRepeated).To(ContainSubstring("asked to stop was not seen to end"))
			Expect(run.Interruption().Job).To(Equal("entry"))
		})
	})

	It("counts a lost build whose job is no longer in its pipeline as one whose job turned repeats off", func() {
		_, builds := runOf(atc.JobConfig{Name: "entry"})
		build := builds["entry"]
		_, err := dbConn.Exec(`UPDATE jobs SET active=false WHERE id=$1`, build.JobID())
		Expect(err).NotTo(HaveOccurred())
		lose(build, db.InterruptedBuild{Interruption: spot1})

		Expect(build.Reload()).To(BeTrue())
		Expect(build.Interruption()).NotTo(BeNil())
		Expect(build.Interruption().RepeatOff).To(BeTrue())
	})

	Describe("the build's own record", func() {
		It("says a lost run may be alive and that the job turned repeats off, for a Run's build", func() {
			off := false
			_, builds := runOf(atc.JobConfig{Name: "entry", RepeatOnNodeLoss: &off})
			build := builds["entry"]
			lose(build, db.InterruptedBuild{Interruption: spot1, CommandMayBeAlive: true})

			Expect(build.Reload()).To(BeTrue())
			Expect(build.Interruption()).To(Equal(&atc.BuildInterruption{
				Reason: "preempted", Pod: "task-abc", Node: "spot-1", CommandStarted: true,
				LostRunMayBeAlive: true, RepeatOff: true,
			}))
		})

		It("says a lost run may be alive for a job's build too", func() {
			build, err := defaultJob.CreateBuild(defaultBuildCreatedBy)
			Expect(err).NotTo(HaveOccurred())
			started, err := build.Start(plan)
			Expect(err).NotTo(HaveOccurred())
			Expect(started).To(BeTrue())

			_, err = build.FinishInterrupted(db.InterruptedBuild{Interruption: spot2, EarlierPodMayBeAlive: "a pod of an earlier run of it is not known dead"})
			Expect(err).NotTo(HaveOccurred())

			Expect(build.Reload()).To(BeTrue())
			Expect(build.Interruption()).To(Equal(&atc.BuildInterruption{Reason: "node_lost", Pod: "task-def", Node: "spot-2", LostRunMayBeAlive: true}))
		})
	})
})
