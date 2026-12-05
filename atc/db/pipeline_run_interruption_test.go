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
