package db_test

import (
	"context"
	"time"

	"github.com/concourse/concourse/atc"
	"github.com/concourse/concourse/atc/db"
	"github.com/concourse/concourse/atc/db/dbtest"
	"github.com/concourse/concourse/hangar/executioncontrol"
	"github.com/concourse/concourse/hangar/output"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

// A Run's exact execution whose pod is gone and whose outcome nobody
// recorded is closed as lost: the build may then end by the interruption,
// the Run publishes as interrupted, and an outcome that turns up later is
// refused (ADR-0017).
var _ = Describe("an exact execution closed as lost", func() {
	var (
		ctx     context.Context
		factory db.PipelineRunFactory
		run     db.PipelineRun
		build   db.Build

		spot = atc.BuildInterruption{Reason: "preempted", Pod: "task-abc", Node: "spot-1", CommandStarted: true}
		dead = db.LostRunExecution{Interruption: spot, PodKnownDead: true, Ledger: "node spot-1 is gone"}
	)

	inTx := func(fn func(db.Tx) error) error {
		GinkgoHelper()
		tx, err := dbConn.Begin()
		Expect(err).NotTo(HaveOccurred())
		defer db.Rollback(tx)
		if err := fn(tx); err != nil {
			return err
		}
		return tx.Commit()
	}

	witness := func(admission db.RunExecutionAdmission, kind executioncontrol.AcknowledgementKind, sequence int) executioncontrol.Acknowledgement {
		ack := executioncontrol.Acknowledgement{
			ProtocolVersion: executioncontrol.ProtocolVersion, Kind: kind,
			Identity: admission.Identity, LedgerSequence: executioncontrol.LedgerSequence(sequence),
			NodeUID: "node-uid", PodUID: "pod-uid", ProcessIdentity: "task-process",
			ObservedAt: output.NewTimestamp(time.Now()),
		}
		if kind != executioncontrol.AcknowledgementStart {
			ack.Outcome = &executioncontrol.ExitOutcome{ExitCode: 0}
		}
		return ack
	}

	admit := func(started bool) db.RunExecutionAdmission {
		GinkgoHelper()
		var admission db.RunExecutionAdmission
		Expect(inTx(func(tx db.Tx) error {
			var err error
			admission, _, err = factory.AdmitRunExecution(ctx, tx, db.RunExecutionRequest{
				BuildID: build.ID(), PlanID: "task-step", Kind: db.ContainerTypeTask, NodeName: "spot-1", NodeUID: "node-uid",
			})
			if err != nil || !started {
				return err
			}
			return factory.RecordRunExecutionWitness(ctx, tx, build.ID(), admission.PlanID, witness(admission, executioncontrol.AcknowledgementStart, 1))
		})).To(Succeed())
		return admission
	}

	lose := func(lost db.LostRunExecution) *db.LostRunExecution {
		GinkgoHelper()
		var stands *db.LostRunExecution
		Expect(inTx(func(tx db.Tx) error {
			var err error
			stands, err = factory.RecordLostRunExecution(ctx, tx, build.ID(), "task-step", lost)
			return err
		})).To(Succeed())
		return stands
	}

	open := func() []db.OpenRunExecution {
		GinkgoHelper()
		var executions []db.OpenRunExecution
		Expect(inTx(func(tx db.Tx) error {
			var err error
			executions, err = factory.OpenRunExecutions(ctx, tx, build.ID())
			return err
		})).To(Succeed())
		return executions
	}

	BeforeEach(func() {
		ctx = context.Background()
		consumer, err := db.HangarConsumerPrefixHeld("lost-execution-test")
		Expect(err).NotTo(HaveOccurred())
		hangarActivateEpoch(ctx, db.NewHangarOutputRepository(consumer))

		template, _, err := defaultTeam.SavePipeline(atc.PipelineRef{Name: "lost-executions"}, atc.Config{
			Template: true,
			Jobs: atc.JobConfigs{{Name: "entry", PlanSequence: []atc.Step{{Config: &atc.TaskStep{
				Name: "task", Config: &atc.TaskConfig{Platform: "linux", Run: atc.TaskRunConfig{Path: "true"}},
			}}}}},
		}, 0, false)
		Expect(err).NotTo(HaveOccurred())
		factory = db.NewPipelineRunFactory(dbConn, lockFactory)
		var creation db.RunCreation
		Expect(inTx(func(tx db.Tx) error {
			var err error
			creation, err = factory.CreateRunInTx(ctx, tx, template, db.RunParams{}, "creator", db.RunCreationOpts{HangarOutput: true})
			return err
		})).To(Succeed())
		Expect(creation.EntryBuilds).To(HaveLen(1))
		run, build = creation.Run, creation.EntryBuilds[0]
		started, err := build.Start(atc.Plan{ID: "the-plan", Task: &atc.TaskPlan{Name: "task"}})
		Expect(err).NotTo(HaveOccurred())
		Expect(started).To(BeTrue())
	})

	It("lists a started execution with no closure as open, with the start the Run retained", func() {
		admission := admit(true)
		executions := open()
		Expect(executions).To(HaveLen(1))
		Expect(executions[0].Admission).To(Equal(admission))
		Expect(executions[0].Start).NotTo(BeNil())
		Expect(executions[0].Start.PodUID).To(Equal(executioncontrol.PodUID("pod-uid")))
	})

	// A step that is run again reads how its execution is closed before it
	// takes the absence of a node for anything.
	Describe("reading a step's closure", func() {
		closure := func() *db.RunExecutionClosure {
			GinkgoHelper()
			var read *db.RunExecutionClosure
			Expect(inTx(func(tx db.Tx) error {
				var err error
				read, err = factory.RunExecutionClosure(ctx, tx, build.ID(), "task-step")
				return err
			})).To(Succeed())
			return read
		}

		It("reads none for a step with no execution, and none for an execution that is open", func() {
			Expect(closure()).To(BeNil())
			admit(true)
			Expect(closure()).To(BeNil())
		})

		It("reads a lost closure as the web's observation, with no outcome", func() {
			admit(true)
			lose(dead)
			Expect(closure()).To(Equal(&db.RunExecutionClosure{Classification: executioncontrol.ClassificationLost, Lost: &dead}))
		})

		It("reads the exit the node acknowledged for an execution closed by its outcome", func() {
			admission := admit(true)
			finished := witness(admission, executioncontrol.AcknowledgementFinish, 2)
			finished.Outcome = &executioncontrol.ExitOutcome{ExitCode: 3}
			Expect(inTx(func(tx db.Tx) error {
				return factory.RecordRunExecutionWitness(ctx, tx, build.ID(), admission.PlanID, finished)
			})).To(Succeed())
			Expect(closure()).To(Equal(&db.RunExecutionClosure{
				Classification: executioncontrol.ClassificationAuthoritativeFinish,
				Outcome:        &executioncontrol.ExitOutcome{ExitCode: 3},
			}))
		})

		It("reads no outcome for an execution closed by a stop", func() {
			admission := admit(true)
			Expect(inTx(func(tx db.Tx) error {
				return factory.RecordRunExecutionWitness(ctx, tx, build.ID(), admission.PlanID, witness(admission, executioncontrol.AcknowledgementStop, 2))
			})).To(Succeed())
			read := closure()
			Expect(read).NotTo(BeNil())
			Expect(read.Classification).To(Equal(executioncontrol.ClassificationAuthoritativeStop))
			Expect(read.Outcome).To(BeNil())
			Expect(read.Lost).To(BeNil())
		})
	})

	It("keeps the build from finishing while the execution is open, and lets it end by the interruption once it is lost", func() {
		admit(true)
		_, err := build.FinishInterrupted(db.InterruptedBuild{Interruption: spot})
		Expect(err).To(MatchError(atc.ErrRunExecutionOpen))

		Expect(lose(dead)).To(Equal(&dead))
		Expect(open()).To(BeEmpty())

		_, err = build.FinishInterrupted(db.InterruptedBuild{Interruption: spot})
		Expect(err).NotTo(HaveOccurred())

		_, err = dbConn.Exec(`UPDATE jobs SET last_scheduled=schedule_requested WHERE pipeline_id=(SELECT id FROM pipelines WHERE pipeline_run_id=$1)`, run.ID())
		Expect(err).NotTo(HaveOccurred())
		completed, err := dbtest.FinalizeRun(ctx, dbConn, factory, run.ID())
		Expect(err).NotTo(HaveOccurred())
		Expect(completed).To(BeTrue())
		published, found, err := factory.GetRunByID(run.ID())
		Expect(err).NotTo(HaveOccurred())
		Expect(found).To(BeTrue())
		Expect(published.Status()).To(Equal(atc.RunStatusErrored))
		Expect(published.Interruption()).To(Equal(&atc.RunInterruption{Reason: "preempted", Pod: "task-abc", Node: "spot-1", Job: "entry"}))
	})

	It("closes an execution whose start was never retained: its node went before anyone could ask", func() {
		admit(false)
		Expect(lose(dead)).To(Equal(&dead))
		Expect(open()).To(BeEmpty())
	})

	It("reads the lost closure back for a web that runs the step again", func() {
		admit(true)
		lose(dead)
		var read *db.LostRunExecution
		Expect(inTx(func(tx db.Tx) error {
			var err error
			read, err = factory.LostRunExecution(ctx, tx, build.ID(), "task-step")
			return err
		})).To(Succeed())
		Expect(read).To(Equal(&dead))
	})

	It("lets the first lost closure stand when the loss is observed again", func() {
		admit(true)
		lose(dead)
		again := db.LostRunExecution{Interruption: spot, PodKnownDead: false, Ledger: "did not answer"}
		Expect(lose(again)).To(Equal(&dead))
	})

	It("refuses an outcome the node delivers after the execution was closed as lost, and the lost closure stands", func() {
		admission := admit(true)
		lose(dead)

		err := inTx(func(tx db.Tx) error {
			return factory.RecordRunExecutionWitness(ctx, tx, build.ID(), admission.PlanID, witness(admission, executioncontrol.AcknowledgementFinish, 2))
		})
		Expect(err).To(MatchError(output.ErrConflict))

		var classification string
		Expect(dbConn.QueryRow(`SELECT classification FROM pipeline_run_execution_closures WHERE execution_id=$1`,
			string(admission.Identity.ExecutionID)).Scan(&classification)).To(Succeed())
		Expect(classification).To(Equal("lost"))
	})

	It("refuses that late outcome after the Run has published as interrupted too, and the Run does not change", func() {
		admission := admit(true)
		lose(dead)
		_, err := build.FinishInterrupted(db.InterruptedBuild{Interruption: spot})
		Expect(err).NotTo(HaveOccurred())
		_, err = dbConn.Exec(`UPDATE jobs SET last_scheduled=schedule_requested WHERE pipeline_id=(SELECT id FROM pipelines WHERE pipeline_run_id=$1)`, run.ID())
		Expect(err).NotTo(HaveOccurred())
		completed, err := dbtest.FinalizeRun(ctx, dbConn, factory, run.ID())
		Expect(err).NotTo(HaveOccurred())
		Expect(completed).To(BeTrue())

		err = inTx(func(tx db.Tx) error {
			return factory.RecordRunExecutionWitness(ctx, tx, build.ID(), admission.PlanID, witness(admission, executioncontrol.AcknowledgementFinish, 2))
		})
		Expect(err).To(HaveOccurred())

		published, _, err := factory.GetRunByID(run.ID())
		Expect(err).NotTo(HaveOccurred())
		Expect(published.Status()).To(Equal(atc.RunStatusErrored))
		Expect(published.Interruption()).NotTo(BeNil())
		var buildStatus string
		Expect(dbConn.QueryRow(`SELECT status FROM builds WHERE id=$1`, build.ID()).Scan(&buildStatus)).To(Succeed())
		Expect(buildStatus).To(Equal("errored"))
	})

	It("does not replace an outcome the Run already retained", func() {
		admission := admit(true)
		Expect(inTx(func(tx db.Tx) error {
			return factory.RecordRunExecutionWitness(ctx, tx, build.ID(), admission.PlanID, witness(admission, executioncontrol.AcknowledgementFinish, 2))
		})).To(Succeed())

		Expect(lose(dead)).To(BeNil())
		var classification string
		Expect(dbConn.QueryRow(`SELECT classification FROM pipeline_run_execution_closures WHERE execution_id=$1`,
			string(admission.Identity.ExecutionID)).Scan(&classification)).To(Succeed())
		Expect(classification).To(Equal("authoritative_finish"))
	})

	// What is asked of a build's pods leaves out the pod of an execution
	// whose command is known to have ended: one with an outcome. A lost one
	// says nothing of its command, and an open one is not closed at all.
	It("names, as ended, the plan of an execution closed with an outcome, and not one that is open or lost", func() {
		Expect(build.EndedRunExecutionPlans()).To(BeEmpty())

		admission := admit(true)
		Expect(build.EndedRunExecutionPlans()).To(BeEmpty(), "an open execution has not ended")

		Expect(inTx(func(tx db.Tx) error {
			return factory.RecordRunExecutionWitness(ctx, tx, build.ID(), admission.PlanID, witness(admission, executioncontrol.AcknowledgementFinish, 2))
		})).To(Succeed())
		Expect(build.EndedRunExecutionPlans()).To(Equal(map[atc.PlanID]bool{"task-step": true}))
	})

	// A build with an open execution does not end yet, and is asked nothing
	// about its pods until it does.
	It("says the build has an open execution until every one is closed", func() {
		Expect(build.HasOpenRunExecution()).To(BeFalse())

		admission := admit(true)
		Expect(build.HasOpenRunExecution()).To(BeTrue())

		Expect(inTx(func(tx db.Tx) error {
			return factory.RecordRunExecutionWitness(ctx, tx, build.ID(), admission.PlanID, witness(admission, executioncontrol.AcknowledgementFinish, 2))
		})).To(Succeed())
		Expect(build.HasOpenRunExecution()).To(BeFalse())
	})

	It("does not name, as ended, the plan of an execution closed as lost with its pod not shown dead", func() {
		admit(true)
		lose(db.LostRunExecution{Interruption: spot, PodKnownDead: false, Ledger: "did not answer"})
		Expect(build.EndedRunExecutionPlans()).To(BeEmpty())
	})

	// The closure was written on the pod its command ran in being dead. A
	// pod of the step that is there afterwards is the pause pod a web made
	// when it ran the step again, and never ran the command: the start was
	// retained, and the execution is never started twice.
	It("names, as ended, the plan of an execution closed as lost with its pod known dead", func() {
		admit(true)
		lose(dead)
		Expect(build.EndedRunExecutionPlans()).To(Equal(map[atc.PlanID]bool{"task-step": true}))
	})

	It("records that the pod was not shown dead, which the build and its Run then say", func() {
		admit(true)
		alive := db.LostRunExecution{Interruption: spot, PodKnownDead: false, Ledger: "did not answer"}
		lose(alive)
		_, err := build.FinishInterrupted(db.InterruptedBuild{Interruption: spot, CommandMayBeAlive: true})
		Expect(err).NotTo(HaveOccurred())
		_, err = dbConn.Exec(`UPDATE jobs SET last_scheduled=schedule_requested WHERE pipeline_id=(SELECT id FROM pipelines WHERE pipeline_run_id=$1)`, run.ID())
		Expect(err).NotTo(HaveOccurred())
		_, err = dbtest.FinalizeRun(ctx, dbConn, factory, run.ID())
		Expect(err).NotTo(HaveOccurred())
		published, _, err := factory.GetRunByID(run.ID())
		Expect(err).NotTo(HaveOccurred())
		Expect(published.Interruption()).NotTo(BeNil())
		Expect(published.Interruption().LostRunMayBeAlive).To(BeTrue())
	})

	It("makes its Run say a lost run may be alive when the build then ended errored like any other", func() {
		admit(true)
		lose(db.LostRunExecution{Interruption: spot, PodKnownDead: false, Ledger: "did not answer"})
		Expect(build.Finish(db.BuildStatusErrored)).To(Succeed())
		_, err := dbConn.Exec(`UPDATE jobs SET last_scheduled=schedule_requested WHERE pipeline_id=(SELECT id FROM pipelines WHERE pipeline_run_id=$1)`, run.ID())
		Expect(err).NotTo(HaveOccurred())
		_, err = dbtest.FinalizeRun(ctx, dbConn, factory, run.ID())
		Expect(err).NotTo(HaveOccurred())
		published, _, err := factory.GetRunByID(run.ID())
		Expect(err).NotTo(HaveOccurred())
		Expect(published.Status()).To(Equal(atc.RunStatusErrored))
		Expect(published.Interruption()).NotTo(BeNil())
		Expect(published.Interruption().LostRunMayBeAlive).To(BeTrue())
		Expect(published.Interruption().Interrupted()).To(BeFalse())
	})

	It("reads back every lost closure of the build, whichever web recorded it", func() {
		admit(true)
		alive := db.LostRunExecution{Interruption: spot, PodKnownDead: false, Ledger: "did not answer"}
		lose(alive)
		var all []db.LostRunExecution
		Expect(inTx(func(tx db.Tx) error {
			var err error
			all, err = factory.LostRunExecutions(ctx, tx, build.ID())
			return err
		})).To(Succeed())
		Expect(all).To(Equal([]db.LostRunExecution{alive}))
	})

	It("refuses a lost closure that does not say what was lost or what the ledger said", func() {
		admit(true)
		err := inTx(func(tx db.Tx) error {
			_, err := factory.RecordLostRunExecution(ctx, tx, build.ID(), "task-step", db.LostRunExecution{PodKnownDead: true})
			return err
		})
		Expect(err).To(MatchError(output.ErrIncomplete))
	})
})
