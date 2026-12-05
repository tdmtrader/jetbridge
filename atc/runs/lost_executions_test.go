package runs_test

import (
	"context"
	"errors"
	"time"

	"github.com/concourse/concourse/atc"
	"github.com/concourse/concourse/atc/db"
	"github.com/concourse/concourse/atc/runs"
	"github.com/concourse/concourse/atc/runtime"
	"github.com/concourse/concourse/hangar/executioncontrol"
	"github.com/concourse/concourse/hangar/output"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

// lostPlane is the cluster and the node plane as LostExecutions sees them.
// Each answer is a function so that a spec can change it between asks.
type lostPlane struct {
	pods       func() (runtime.ExecutionPods, error)
	classify   func() (executioncontrol.ClassifyResult, error)
	start      func() (executioncontrol.Acknowledgement, error)
	recover    func() (executioncontrol.ClassifyResult, error)
	podsAsked  int
	askedPod   executioncontrol.PodUID
	askedLabel string
	classified int
}

func (p *lostPlane) ExecutionPods(_ context.Context, handle, _, _ string, started executioncontrol.PodUID) (runtime.ExecutionPods, error) {
	p.podsAsked++
	p.askedPod, p.askedLabel = started, handle
	return p.pods()
}

func (p *lostPlane) ClassifyExecution(context.Context, string, string, executioncontrol.Identity) (executioncontrol.ClassifyResult, error) {
	p.classified++
	return p.classify()
}

func (p *lostPlane) ExecutionStart(context.Context, string, string, executioncontrol.Identity) (executioncontrol.Acknowledgement, error) {
	return p.start()
}

func (p *lostPlane) RecoverExecutionOutcome(context.Context, string, executioncontrol.Acknowledgement) (executioncontrol.ClassifyResult, error) {
	return p.recover()
}

// A Run build that ended while an exact execution of it had no closure: the
// web decides whether the execution is lost, from nothing it remembers
// (ADR-0017).
var _ = Describe("Closing a lost exact execution", func() {
	var (
		ctx       context.Context
		build     db.Build
		admission db.RunExecutionAdmission
		plane     *lostPlane
		lost      *runs.LostExecutions

		gone    = runtime.Interruption{Reason: runtime.InterruptionNodeLost, Pod: "the-pod", Node: "spot-1"}
		deleted = runtime.Interruption{Reason: runtime.InterruptionPodDeleted, Pod: "the-pod", Node: "spot-1"}
	)

	inTx := func(fn func(db.Tx) error) error {
		tx, err := dbConn.Begin()
		if err != nil {
			return err
		}
		defer db.Rollback(tx)
		if err := fn(tx); err != nil {
			return err
		}
		return tx.Commit()
	}

	ack := func(kind executioncontrol.AcknowledgementKind, sequence int) executioncontrol.Acknowledgement {
		a := executioncontrol.Acknowledgement{
			ProtocolVersion: executioncontrol.ProtocolVersion, Kind: kind, Identity: admission.Identity,
			LedgerSequence: executioncontrol.LedgerSequence(sequence), NodeUID: "node-uid", PodUID: "pod-uid",
			ProcessIdentity: "process", ObservedAt: output.NewTimestamp(time.Now()),
		}
		if kind != executioncontrol.AcknowledgementStart {
			a.Outcome = &executioncontrol.ExitOutcome{ExitCode: 0}
		}
		return a
	}
	answers := func(classification executioncontrol.Classification, acknowledgement *executioncontrol.Acknowledgement) func() (executioncontrol.ClassifyResult, error) {
		return func() (executioncontrol.ClassifyResult, error) {
			return executioncontrol.ClassifyResult{ProtocolVersion: executioncontrol.ProtocolVersion, Identity: admission.Identity,
				Classification: classification, Acknowledgement: acknowledgement}, nil
		}
	}
	shows := func(pods runtime.ExecutionPods) func() (runtime.ExecutionPods, error) {
		return func() (runtime.ExecutionPods, error) { return pods, nil }
	}
	retainStart := func() {
		GinkgoHelper()
		Expect(inTx(func(tx db.Tx) error {
			return runFactory.RecordRunExecutionWitness(ctx, tx, build.ID(), "task", ack(executioncontrol.AcknowledgementStart, 1))
		})).To(Succeed())
	}
	closure := func() string {
		GinkgoHelper()
		var classification string
		err := dbConn.QueryRow(`SELECT coalesce((SELECT classification FROM pipeline_run_execution_closures WHERE execution_id=$1),'')`,
			string(admission.Identity.ExecutionID)).Scan(&classification)
		Expect(err).NotTo(HaveOccurred())
		return classification
	}

	BeforeEach(func() {
		ctx = context.Background()
		template := savePipeline(defaultTeam, "lost-executions", atc.Config{Template: true, Jobs: atc.JobConfigs{
			{Name: "gate", PlanSequence: []atc.Step{{Config: &atc.TaskStep{
				Name: "task", Config: &atc.TaskConfig{Platform: "linux", Run: atc.TaskRunConfig{Path: "true"}},
			}}}},
		}})
		var creation db.RunCreation
		Expect(inTx(func(tx db.Tx) error {
			var err error
			creation, err = runFactory.CreateRunInTx(ctx, tx, template, db.RunParams{}, "creator", db.RunCreationOpts{HangarOutput: true})
			return err
		})).To(Succeed())
		build = creation.EntryBuilds[0]
		Expect(inTx(func(tx db.Tx) error {
			var err error
			admission, _, err = runFactory.AdmitRunExecution(ctx, tx, db.RunExecutionRequest{
				BuildID: build.ID(), PlanID: "task", Kind: db.ContainerTypeTask, NodeName: "spot-1", NodeUID: "node-uid",
			})
			return err
		})).To(Succeed())

		plane = &lostPlane{
			start: func() (executioncontrol.Acknowledgement, error) {
				return ack(executioncontrol.AcknowledgementStart, 1), nil
			},
			recover: func() (executioncontrol.ClassifyResult, error) {
				return executioncontrol.ClassifyResult{}, output.ErrUnresolved
			},
			classify: func() (executioncontrol.ClassifyResult, error) {
				return executioncontrol.ClassifyResult{}, errors.New("the ledger was asked")
			},
		}
		lost = &runs.LostExecutions{Conn: dbConn, Factory: runFactory, Source: plane, Grace: 300 * time.Millisecond, Poll: 10 * time.Millisecond}
	})

	Context("when the pod its start names is known dead", func() {
		BeforeEach(retainStart)

		It("closes it as lost at once when its node is gone, without asking a ledger that went with the node", func() {
			plane.pods = shows(runtime.ExecutionPods{Dead: true, NodeGone: true, Interruption: gone})

			closed, err := lost.CloseLost(ctx, build.ID())
			Expect(err).NotTo(HaveOccurred())
			Expect(closed.Open).To(BeZero())
			Expect(closed.Lost).To(HaveLen(1))
			Expect(closed.Lost[0].PodKnownDead).To(BeTrue())
			Expect(closed.Lost[0].Interruption).To(Equal(atc.BuildInterruption{Reason: "node_lost", Pod: "the-pod", Node: "spot-1", CommandStarted: true}))
			Expect(closed.Lost[0].Ledger).To(ContainSubstring("is gone"))
			Expect(plane.classified).To(BeZero())
			Expect(plane.askedPod).To(Equal(executioncontrol.PodUID("pod-uid")), "the pod the start names decides")
			Expect(closure()).To(Equal("lost"))
		})

		It("retains the outcome its node still holds, and does not call it lost", func() {
			plane.pods = shows(runtime.ExecutionPods{Dead: true, Interruption: deleted})
			finish := ack(executioncontrol.AcknowledgementFinish, 2)
			plane.classify = answers(executioncontrol.ClassificationAuthoritativeFinish, &finish)

			closed, err := lost.CloseLost(ctx, build.ID())
			Expect(err).NotTo(HaveOccurred())
			Expect(closed.Lost).To(BeEmpty())
			Expect(closed.Open).To(BeZero())
			Expect(closed.Retained).To(Equal(1), "the step that ended over it has yet to take the outcome")
			Expect(closure()).To(Equal("authoritative_finish"))
		})

		It("retains the outcome the dead pod left on a node that holds only the start", func() {
			plane.pods = shows(runtime.ExecutionPods{Dead: true, Interruption: deleted})
			plane.classify = answers(executioncontrol.ClassificationExecuting, nil)
			finish := ack(executioncontrol.AcknowledgementFinish, 2)
			plane.recover = answers(executioncontrol.ClassificationAuthoritativeFinish, &finish)

			closed, err := lost.CloseLost(ctx, build.ID())
			Expect(err).NotTo(HaveOccurred())
			Expect(closed.Lost).To(BeEmpty())
			Expect(closure()).To(Equal("authoritative_finish"))
		})

		It("closes it as lost when its node answers and holds no outcome", func() {
			plane.pods = shows(runtime.ExecutionPods{Dead: true, Interruption: deleted})
			plane.classify = answers(executioncontrol.ClassificationExecuting, nil)

			closed, err := lost.CloseLost(ctx, build.ID())
			Expect(err).NotTo(HaveOccurred())
			Expect(closed.Lost).To(HaveLen(1))
			Expect(closed.Lost[0].Ledger).To(Equal("node spot-1 answered executing and holds no outcome"))
			Expect(closure()).To(Equal("lost"))
		})

		It("keeps asking a ledger that does not answer on a node that still exists, and takes the outcome when it comes", func() {
			plane.pods = shows(runtime.ExecutionPods{Dead: true, Interruption: deleted})
			finish := ack(executioncontrol.AcknowledgementFinish, 2)
			asks := 0
			plane.classify = func() (executioncontrol.ClassifyResult, error) {
				asks++
				if asks < 4 {
					return executioncontrol.ClassifyResult{}, errors.New("connection refused")
				}
				return answers(executioncontrol.ClassificationAuthoritativeFinish, &finish)()
			}

			closed, err := lost.CloseLost(ctx, build.ID())
			Expect(err).NotTo(HaveOccurred())
			Expect(closed.Lost).To(BeEmpty())
			Expect(asks).To(Equal(4))
			Expect(closure()).To(Equal("authoritative_finish"))
		})

		It("closes it as lost once that ledger has not answered for the grace", func() {
			plane.pods = shows(runtime.ExecutionPods{Dead: true, Interruption: deleted})
			plane.classify = func() (executioncontrol.ClassifyResult, error) {
				return executioncontrol.ClassifyResult{}, errors.New("connection refused")
			}

			began := time.Now()
			closed, err := lost.CloseLost(ctx, build.ID())
			Expect(err).NotTo(HaveOccurred())
			Expect(time.Since(began)).To(BeNumerically(">=", 300*time.Millisecond))
			Expect(closed.Lost).To(HaveLen(1))
			Expect(closed.Lost[0].PodKnownDead).To(BeTrue())
			Expect(closed.Lost[0].Ledger).To(ContainSubstring("did not answer"))
		})

		// Only Kubernetes shows a node gone. The node plane's not-found and
		// its refusal of an identity are also what a node that is there
		// answers about other things, and a lost closure taken on one would
		// refuse the outcome that node holds.
		DescribeTable("does not take the node plane's refusal for a node that is gone: it keeps asking, and takes the outcome when it comes",
			func(refusal error) {
				plane.pods = shows(runtime.ExecutionPods{Dead: true, Interruption: deleted})
				finish := ack(executioncontrol.AcknowledgementFinish, 2)
				asks := 0
				plane.classify = func() (executioncontrol.ClassifyResult, error) {
					asks++
					if asks < 3 {
						return executioncontrol.ClassifyResult{}, refusal
					}
					return answers(executioncontrol.ClassificationAuthoritativeFinish, &finish)()
				}

				closed, err := lost.CloseLost(ctx, build.ID())
				Expect(err).NotTo(HaveOccurred())
				Expect(closed.Lost).To(BeEmpty())
				Expect(asks).To(Equal(3))
				Expect(closure()).To(Equal("authoritative_finish"))
			},
			Entry("not found", output.ErrNotFound),
			Entry("an identity it does not accept", output.ErrInvalidIdentity),
		)

		It("closes it as lost when Kubernetes shows the node gone while the ledger is being asked", func() {
			asks := 0
			plane.pods = func() (runtime.ExecutionPods, error) {
				asks++
				return runtime.ExecutionPods{Dead: true, NodeGone: asks > 2, Interruption: gone}, nil
			}
			plane.classify = func() (executioncontrol.ClassifyResult, error) {
				return executioncontrol.ClassifyResult{}, output.ErrNotFound
			}
			closed, err := lost.CloseLost(ctx, build.ID())
			Expect(err).NotTo(HaveOccurred())
			Expect(closed.Lost).To(HaveLen(1))
			Expect(closed.Lost[0].Ledger).To(ContainSubstring("is gone"))
			Expect(plane.classified).To(Equal(2))
		})

		It("reaches the same closure when a web that restarted asks again from nothing", func() {
			plane.pods = shows(runtime.ExecutionPods{Dead: true, NodeGone: true, Interruption: gone})
			first, err := lost.CloseLost(ctx, build.ID())
			Expect(err).NotTo(HaveOccurred())

			restarted := &runs.LostExecutions{Conn: dbConn, Factory: runFactory, Source: plane, Grace: 300 * time.Millisecond, Poll: 10 * time.Millisecond}
			asked := plane.podsAsked
			again, err := restarted.CloseLost(ctx, build.ID())
			Expect(err).NotTo(HaveOccurred())
			Expect(again.Open).To(BeZero())
			Expect(plane.podsAsked).To(Equal(asked), "a closed execution is not asked about again")
			Expect(first.Lost).To(HaveLen(1))
			Expect(again.Lost).To(Equal(first.Lost), "the closures a web before this one recorded are read back")
			Expect(closure()).To(Equal("lost"))
		})
	})

	Context("when its pod is not known dead", func() {
		BeforeEach(retainStart)

		It("leaves it open when nothing is taking the pod: an unresolved outcome is not a lost node", func() {
			plane.pods = shows(runtime.ExecutionPods{})

			closed, err := lost.CloseLost(ctx, build.ID())
			Expect(err).NotTo(HaveOccurred())
			Expect(closed.Lost).To(BeEmpty())
			Expect(closed.Open).To(Equal(1))
			Expect(closure()).To(BeEmpty())
			Expect(plane.classified).To(BeZero())
		})

		It("waits for a pod that is being taken, and closes it as lost when it ends within the grace", func() {
			asks := 0
			plane.pods = func() (runtime.ExecutionPods, error) {
				asks++
				if asks < 5 {
					return runtime.ExecutionPods{Taken: true, Interruption: deleted}, nil
				}
				return runtime.ExecutionPods{Dead: true, NodeGone: true, Interruption: gone}, nil
			}

			closed, err := lost.CloseLost(ctx, build.ID())
			Expect(err).NotTo(HaveOccurred())
			Expect(closed.Lost).To(HaveLen(1))
			Expect(closed.Lost[0].PodKnownDead).To(BeTrue())
		})

		It("closes it with the pod not shown dead when the pod has neither ended nor gone after the grace, and never asks the ledger", func() {
			plane.pods = shows(runtime.ExecutionPods{Taken: true, NodeGone: true, Interruption: deleted})

			began := time.Now()
			closed, err := lost.CloseLost(ctx, build.ID())
			Expect(err).NotTo(HaveOccurred())
			Expect(time.Since(began)).To(BeNumerically(">=", 300*time.Millisecond))
			Expect(closed.Lost).To(HaveLen(1))
			Expect(closed.Lost[0].PodKnownDead).To(BeFalse(), "a Node object that is gone is no proof that the command ended")
			Expect(plane.classified).To(BeZero())
			Expect(closure()).To(Equal("lost"))
		})

		It("decides nothing while Kubernetes does not answer", func() {
			plane.pods = func() (runtime.ExecutionPods, error) { return runtime.ExecutionPods{}, errors.New("etcd is sad") }
			closed, err := lost.CloseLost(ctx, build.ID())
			Expect(err).NotTo(HaveOccurred())
			Expect(closed.Open).To(Equal(1))
			Expect(closure()).To(BeEmpty())
		})
	})

	Context("when the Run retained no start", func() {
		It("leaves it open when its node says it never started", func() {
			plane.pods = shows(runtime.ExecutionPods{Dead: true, Interruption: deleted})
			plane.classify = answers(executioncontrol.ClassificationNeverStarted, nil)

			closed, err := lost.CloseLost(ctx, build.ID())
			Expect(err).NotTo(HaveOccurred())
			Expect(closed.Open).To(Equal(1))
			Expect(plane.askedPod).To(BeEmpty(), "with no start every pod of the step decides")
		})

		It("closes it as lost when its node is gone: nobody can say whether it started", func() {
			plane.pods = shows(runtime.ExecutionPods{Dead: true, NodeGone: true, Interruption: gone})

			closed, err := lost.CloseLost(ctx, build.ID())
			Expect(err).NotTo(HaveOccurred())
			Expect(closed.Lost).To(HaveLen(1))
			Expect(closed.Lost[0].Interruption.CommandStarted).To(BeFalse())
		})

		It("retains the start and the outcome of one that started and finished on a node that still answers", func() {
			plane.pods = shows(runtime.ExecutionPods{Dead: true, Interruption: deleted})
			finish := ack(executioncontrol.AcknowledgementFinish, 2)
			plane.classify = answers(executioncontrol.ClassificationAuthoritativeFinish, &finish)

			closed, err := lost.CloseLost(ctx, build.ID())
			Expect(err).NotTo(HaveOccurred())
			Expect(closed.Open).To(BeZero())
			Expect(closure()).To(Equal("authoritative_finish"))
		})
	})
})

// replayPlane is the node plane as a step run again sees it.
type replayPlane struct {
	relocationPlane
	gone bool
}

func (p *replayPlane) BaseRuntimeControl(ctx context.Context, name, uid string, id executioncontrol.Identity) (*runtime.ExecutionControl, error) {
	if p.gone {
		p.admitted = append(p.admitted, name)
		return nil, output.ErrNotFound
	}
	return p.relocationPlane.BaseRuntimeControl(ctx, name, uid, id)
}

// A web that restarted, or the tracker, runs a Run build's plan again from
// the top. A step whose execution was closed as lost ends by the same
// interruption every time, from the closure and nothing else.
var _ = Describe("Running again a step whose exact execution is lost", func() {
	var (
		ctx     context.Context
		build   db.Build
		plane   *replayPlane
		starter *runs.ExecutionStarter
	)

	inTx := func(fn func(db.Tx) error) error {
		tx, err := dbConn.Begin()
		if err != nil {
			return err
		}
		defer db.Rollback(tx)
		if err := fn(tx); err != nil {
			return err
		}
		return tx.Commit()
	}
	prepare := func() error {
		_, err := starter.PrepareContainer(ctx, db.NewBuildStepContainerOwner(build.ID(), "task", defaultTeam.ID()),
			db.ContainerMetadata{Type: db.ContainerTypeTask}, runtime.ContainerSpec{TeamID: defaultTeam.ID(), Type: db.ContainerTypeTask})
		return err
	}
	lose := func(lost db.LostRunExecution) {
		GinkgoHelper()
		Expect(inTx(func(tx db.Tx) error {
			_, err := runFactory.RecordLostRunExecution(ctx, tx, build.ID(), "task", lost)
			return err
		})).To(Succeed())
	}

	BeforeEach(func() {
		ctx = context.Background()
		template := savePipeline(defaultTeam, "lost-replays", atc.Config{Template: true, Jobs: atc.JobConfigs{
			{Name: "gate", PlanSequence: []atc.Step{{Config: &atc.TaskStep{
				Name: "task", Config: &atc.TaskConfig{Platform: "linux", Run: atc.TaskRunConfig{Path: "true"}},
			}}}},
		}})
		var creation db.RunCreation
		Expect(inTx(func(tx db.Tx) error {
			var err error
			creation, err = runFactory.CreateRunInTx(ctx, tx, template, db.RunParams{}, "creator", db.RunCreationOpts{HangarOutput: true})
			return err
		})).To(Succeed())
		build = creation.EntryBuilds[0]
		Expect(inTx(func(tx db.Tx) error {
			_, _, err := runFactory.AdmitRunExecution(ctx, tx, db.RunExecutionRequest{
				BuildID: build.ID(), PlanID: "task", Kind: db.ContainerTypeTask, NodeName: "spot-1", NodeUID: "node-uid",
			})
			return err
		})).To(Succeed())
		plane = &replayPlane{}
		starter = &runs.ExecutionStarter{Conn: dbConn, Factory: runFactory, Source: plane}
	})

	It("ends by the interruption its closure records, before any node is asked", func() {
		lose(db.LostRunExecution{
			Interruption: atc.BuildInterruption{Reason: "preempted", Pod: "task-abc", Node: "spot-1", CommandStarted: true},
			PodKnownDead: true, Ledger: "node spot-1 is gone",
		})

		err := prepare()
		interruption, lost := runtime.InterruptionOf(err)
		Expect(lost).To(BeTrue(), "got %v", err)
		Expect(interruption).To(Equal(runtime.Interruption{Reason: runtime.InterruptionPreempted, Pod: "task-abc", Node: "spot-1", CommandStarted: true}))
		Expect(errors.Is(err, runtime.ErrEarlierRunMayBeAlive)).To(BeFalse())
		Expect(plane.admitted).To(BeEmpty(), "a lost execution was admitted on a node again")

		By("ending the same way however often it is run again")
		Expect(prepare()).To(MatchError(err.Error()))
	})

	It("says the lost run may be alive when the closure says its pod was not shown dead", func() {
		lose(db.LostRunExecution{
			Interruption: atc.BuildInterruption{Reason: "pod_deleted", Pod: "task-abc", Node: "spot-1", CommandStarted: true},
			PodKnownDead: false, Ledger: "not asked",
		})

		err := prepare()
		_, lost := runtime.InterruptionOf(err)
		Expect(lost).To(BeTrue())
		Expect(errors.Is(err, runtime.ErrEarlierRunMayBeAlive)).To(BeTrue())
	})

	It("ends by the loss of its node when the node it was admitted on is gone and nothing is closed yet", func() {
		plane.gone = true

		err := prepare()
		interruption, lost := runtime.InterruptionOf(err)
		Expect(lost).To(BeTrue(), "got %v", err)
		Expect(interruption.Reason).To(Equal(runtime.InterruptionNodeLost))
		Expect(interruption.Node).To(Equal("spot-1"))
	})

	It("runs a step whose execution is open on a node that answers as it always did", func() {
		Expect(prepare()).To(Succeed())
		Expect(plane.admitted).To(Equal([]string{"spot-1"}))
	})
})
