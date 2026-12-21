package runs_test

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/url"
	"os"
	"syscall"
	"time"

	"github.com/concourse/concourse/atc"
	"github.com/concourse/concourse/atc/db"
	"github.com/concourse/concourse/atc/exec"
	"github.com/concourse/concourse/atc/runs"
	"github.com/concourse/concourse/atc/runtime"
	"github.com/concourse/concourse/hangar/executioncontrol"
	"github.com/concourse/concourse/hangar/output"
	"github.com/google/uuid"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

// lostPlane is the cluster and the node plane as LostExecutions sees them.
// Each answer is a function so that a spec can change it between asks.
type lostPlane struct {
	pods     func() (runtime.ExecutionPods, error)
	classify func() (executioncontrol.ClassifyResult, error)
	start    func() (executioncontrol.Acknowledgement, error)
	recover  func() (executioncontrol.ClassifyResult, error)
	// podsStall and ledgerStalls make the request hang until the context
	// it was given ends, as one to an API server or a node that accepted a
	// connection and never answers does.
	podsStall    bool
	ledgerStalls bool
	podsAsked    int
	askedPod     executioncontrol.PodUID
	askedLabel   string
	classified   int
}

func (p *lostPlane) ExecutionPods(ctx context.Context, handle, _, _ string, started executioncontrol.PodUID) (runtime.ExecutionPods, error) {
	p.podsAsked++
	p.askedPod, p.askedLabel = started, handle
	if p.podsStall {
		<-ctx.Done()
		return runtime.ExecutionPods{}, ctx.Err()
	}
	return p.pods()
}

func (p *lostPlane) ClassifyExecution(ctx context.Context, _, _ string, _ executioncontrol.Identity) (executioncontrol.ClassifyResult, error) {
	p.classified++
	if p.ledgerStalls {
		<-ctx.Done()
		return executioncontrol.ClassifyResult{}, ctx.Err()
	}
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

		// The command can have ended and its outcome be on the node while
		// the pod is still terminating and the web never heard: the
		// acknowledgement was lost. A lost closure is immutable and would
		// refuse that outcome for good.
		Context("when the pod has neither ended nor gone after the grace, on a node that is still there", func() {
			BeforeEach(func() {
				plane.pods = shows(runtime.ExecutionPods{Taken: true, Interruption: deleted})
			})

			It("retains the outcome the node's ledger already holds, and does not call it lost", func() {
				finish := ack(executioncontrol.AcknowledgementFinish, 2)
				plane.classify = answers(executioncontrol.ClassificationAuthoritativeFinish, &finish)

				closed, err := lost.CloseLost(ctx, build.ID())
				Expect(err).NotTo(HaveOccurred())
				Expect(closed.Lost).To(BeEmpty(), "an execution whose outcome is on its node was closed as lost")
				Expect(closed.Open).To(BeZero())
				Expect(closed.Retained).To(Equal(1))
				Expect(closure()).To(Equal("authoritative_finish"))
			})

			It("closes it with the pod not shown dead when the ledger answers and holds no outcome, saying what it answered", func() {
				plane.classify = answers(executioncontrol.ClassificationExecuting, nil)

				closed, err := lost.CloseLost(ctx, build.ID())
				Expect(err).NotTo(HaveOccurred())
				Expect(closed.Lost).To(HaveLen(1))
				Expect(closed.Lost[0].PodKnownDead).To(BeFalse())
				Expect(closed.Lost[0].Ledger).To(ContainSubstring("the pod had neither ended nor left the API after"))
				Expect(closed.Lost[0].Ledger).To(ContainSubstring("node spot-1 answered executing and holds no outcome"))
				Expect(plane.classified).To(Equal(1), "the ledger is asked once, as the closure is decided")
			})

			It("closes it with the pod not shown dead when the ledger does not answer", func() {
				plane.classify = func() (executioncontrol.ClassifyResult, error) {
					return executioncontrol.ClassifyResult{}, errors.New("connection refused")
				}

				closed, err := lost.CloseLost(ctx, build.ID())
				Expect(err).NotTo(HaveOccurred())
				Expect(closed.Lost).To(HaveLen(1))
				Expect(closed.Lost[0].PodKnownDead).To(BeFalse())
				Expect(closed.Lost[0].Ledger).To(ContainSubstring("did not answer: connection refused"))
			})
		})

		It("decides nothing while Kubernetes does not answer", func() {
			plane.pods = func() (runtime.ExecutionPods, error) { return runtime.ExecutionPods{}, errors.New("etcd is sad") }
			closed, err := lost.CloseLost(ctx, build.ID())
			Expect(err).NotTo(HaveOccurred())
			Expect(closed.Open).To(Equal(1))
			Expect(closure()).To(BeEmpty())
		})
	})

	// The grace bounds the asking, not only the time between asks: a
	// request that never returns is given what is left of it.
	Context("when a request it makes never answers", func() {
		BeforeEach(retainStart)

		closeWithin := func(limit time.Duration) runs.ClosedLostExecutions {
			GinkgoHelper()
			done := make(chan runs.ClosedLostExecutions, 1)
			go func() {
				defer GinkgoRecover()
				closed, err := lost.CloseLost(ctx, build.ID())
				Expect(err).NotTo(HaveOccurred())
				done <- closed
			}()
			var closed runs.ClosedLostExecutions
			Eventually(done, limit).Should(Receive(&closed), "the asking outlived its grace on a request that never answered")
			return closed
		}

		It("stops asking Kubernetes about the pod when the grace has passed, and decides nothing", func() {
			plane.podsStall = true

			closed := closeWithin(5 * time.Second)
			Expect(closed.Open).To(Equal(1))
			Expect(closure()).To(BeEmpty())
		})

		It("stops asking the ledger of a dead pod's node when the grace has passed, and closes the execution as lost", func() {
			plane.pods = shows(runtime.ExecutionPods{Dead: true, Interruption: deleted})
			plane.ledgerStalls = true

			closed := closeWithin(5 * time.Second)
			Expect(closed.Lost).To(HaveLen(1))
			Expect(closed.Lost[0].PodKnownDead).To(BeTrue())
			Expect(closed.Lost[0].Ledger).To(ContainSubstring("did not answer"))
			Expect(closure()).To(Equal("lost"), "the closure is recorded under a context of its own")
		})

		It("stops asking the ledger of a node whose pod is still being taken, and closes the execution with its pod not shown dead", func() {
			plane.pods = shows(runtime.ExecutionPods{Taken: true, Interruption: deleted})
			plane.ledgerStalls = true

			closed := closeWithin(5 * time.Second)
			Expect(closed.Lost).To(HaveLen(1))
			Expect(closed.Lost[0].PodKnownDead).To(BeFalse())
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

// connectionRefused is the node plane's answer while a node's artifact daemon
// is not listening: the request reached no answer.
var connectionRefused = fmt.Errorf("admit: %w", &url.Error{Op: "Post", URL: "https://192.168.104.3:7780/execution/v1/admit", Err: &net.OpError{
	Op: "dial", Net: "tcp", Err: os.NewSyscallError("connect", syscall.ECONNREFUSED),
}})

// cancelledAsItIsAsked is a context that a step's abort ends as its node is
// first asked, so that the abort is met in the wait before the second ask and
// nowhere else. hook is the plane's hook that runs as the node is asked.
func cancelledAsItIsAsked(parent context.Context, hook *func()) context.Context {
	ctx, cancel := context.WithCancel(parent)
	*hook = cancel
	DeferCleanup(cancel)
	return ctx
}

// replayPlane is the node plane as a step run again sees it.
type replayPlane struct {
	relocationPlane
	gone bool
	// fails is what the node plane answers instead of a control: to every
	// ask, or to the first failing asks when failing is set.
	fails   error
	failing int
	// before runs as the node is asked.
	before func()
}

func (p *replayPlane) BaseRuntimeControl(ctx context.Context, name, uid string, id executioncontrol.Identity) (*runtime.ExecutionControl, error) {
	if p.before != nil {
		p.before()
	}
	if p.gone {
		p.admitted = append(p.admitted, name)
		return nil, output.ErrNotFound
	}
	if p.fails != nil && (p.failing == 0 || len(p.admitted) < p.failing) {
		p.admitted = append(p.admitted, name)
		return nil, p.fails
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
		starter = &runs.ExecutionStarter{Conn: dbConn, Factory: runFactory, Source: plane, Grace: 50 * time.Millisecond, Poll: time.Millisecond}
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

	// A node under a preemption notice stops answering while its Node object
	// is still there. The step run again cannot ask it about the execution
	// it admitted there, and that is all it knows: the outcome is unresolved,
	// and whether the execution is lost is the build's finish to ask.
	Context("when the node it was admitted on is still there and cannot be asked", func() {
		silent := fmt.Errorf("admit: %w", &url.Error{
			Op: "Post", URL: "https://192.168.104.3:7780/execution/v1/admit", Err: context.DeadlineExceeded,
		})

		BeforeEach(func() {
			plane.fails = silent
		})

		It("ends on the unresolved outcome of its execution, as a build that nothing but lost executions ended", func() {
			err := prepare()
			Expect(errors.Is(err, runtime.ErrExactOutcomeUnresolved)).To(BeTrue(), "got %v", err)
			Expect(exec.EndedOnLostExecutions(err)).To(BeTrue(), "got %v", err)
			Expect(err).To(MatchError(ContainSubstring("node spot-1")))
			Expect(err).To(MatchError(ContainSubstring("admit: Post")))
		})

		It("is no interruption by itself, and says nothing of a lost run that may be alive", func() {
			err := prepare()
			_, lost := runtime.InterruptionOf(err)
			Expect(lost).To(BeFalse(), "an unanswered node was taken for a lost one")
			Expect(errors.Is(err, runtime.ErrEarlierRunMayBeAlive)).To(BeFalse())
		})

		It("asks again until the grace has passed before it ends on the unresolved outcome", func() {
			begun := time.Now()
			err := prepare()
			Expect(errors.Is(err, runtime.ErrExactOutcomeUnresolved)).To(BeTrue(), "got %v", err)
			Expect(len(plane.admitted)).To(BeNumerically(">", 1), "a node that did not answer was asked once")
			Expect(time.Since(begun)).To(BeNumerically(">=", starter.Grace), "it gave up before the grace had passed")
		})

		It("does not read as the step's timeout", func() {
			Expect(errors.Is(prepare(), context.DeadlineExceeded)).To(BeFalse())
		})

		It("closes nothing: the execution stays open for the build's finish to ask about", func() {
			Expect(prepare()).NotTo(Succeed())
			var open []db.OpenRunExecution
			Expect(inTx(func(tx db.Tx) error {
				var err error
				open, err = runFactory.OpenRunExecutions(ctx, tx, build.ID())
				return err
			})).To(Succeed())
			Expect(open).To(HaveLen(1))
		})

		It("ends aborted, not unresolved, when the step was cancelled as it asked", func() {
			cancelled, cancel := context.WithCancel(ctx)
			cancel()
			ctx = cancelled
			plane.fails = fmt.Errorf("admit: %w", &url.Error{Op: "Post", URL: "https://192.168.104.3:7780", Err: context.Canceled})

			err := prepare()
			Expect(errors.Is(err, context.Canceled)).To(BeTrue(), "got %v", err)
			Expect(errors.Is(err, runtime.ErrExactOutcomeUnresolved)).To(BeFalse())
		})
	})

	// An upgrade restarts the web and every artifact daemon at once, so a
	// plan run again can ask a node whose daemon is not listening yet. One
	// refused connection is not the loss of the node.
	refused := connectionRefused

	It("ends aborted when the step is cancelled while it waits to ask its node again", func() {
		plane.fails = refused
		starter.Grace, starter.Poll = 10*time.Second, 2*time.Second
		ctx = cancelledAsItIsAsked(ctx, &plane.before)

		begun := time.Now()
		err := prepare()
		Expect(errors.Is(err, context.Canceled)).To(BeTrue(), "got %v", err)
		Expect(err).To(MatchError(ContainSubstring("connection refused")))
		Expect(errors.Is(err, runtime.ErrExactOutcomeUnresolved)).To(BeFalse())
		Expect(time.Since(begun)).To(BeNumerically("<", 2*time.Second), "it waited out the poll")
	})

	// Production builds the starter with neither set.
	It("asks again every second for two minutes when neither its grace nor its poll is set", func() {
		plane.fails = refused
		starter.Grace, starter.Poll = 0, 0
		var cancel context.CancelFunc
		ctx, cancel = context.WithCancel(ctx)
		time.AfterFunc(2500*time.Millisecond, cancel)
		defer cancel()

		err := prepare()
		Expect(errors.Is(err, context.Canceled)).To(BeTrue(), "it gave up before two minutes had passed: %v", err)
		// Two or three: what precedes the first ask may take half a second.
		Expect(len(plane.admitted)).To(BeElementOf(2, 3), "it did not ask once a second")
		Expect(runs.LostExecutionGrace).To(Equal(2 * time.Minute))
	})

	It("runs a step whose node refused connections while its daemon restarted, once the node answers", func() {
		plane.fails, plane.failing = refused, 2

		Expect(prepare()).To(Succeed())
		Expect(plane.admitted).To(Equal([]string{"spot-1", "spot-1", "spot-1"}))
	})

	It("asks a node that is gone once", func() {
		plane.gone = true

		Expect(prepare()).NotTo(Succeed())
		Expect(plane.admitted).To(HaveLen(1))
	})

	It("errors for a reason of its own when the node answers and refuses", func() {
		plane.fails = fmt.Errorf("the output plane refused admit with 409: %w", output.ErrConflict)

		err := prepare()
		Expect(err).To(MatchError(plane.fails))
		Expect(exec.EndedOnLostExecutions(err)).To(BeFalse(), "a refusal was taken for a lost execution")
		Expect(plane.admitted).To(HaveLen(1), "a refusal was asked again")
	})

	// runFirst makes build a step of a new Run, which has admitted nothing.
	runFirst := func() {
		GinkgoHelper()
		template := savePipeline(defaultTeam, "first-runs", atc.Config{Template: true, Jobs: atc.JobConfigs{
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
	}

	It("errors for a reason of its own when the node of a step that is run for the first time cannot be asked", func() {
		runFirst()
		plane.fails = fmt.Errorf("admit: %w", &url.Error{Op: "Post", URL: "https://node", Err: context.DeadlineExceeded})

		err := prepare()
		Expect(err).To(MatchError(plane.fails))
		Expect(exec.EndedOnLostExecutions(err)).To(BeFalse(), "got %v", err)
	})

	It("admits a step run for the first time on a node that refused connections while its daemon restarted, once the node answers", func() {
		runFirst()
		plane.fails, plane.failing = refused, 1

		Expect(prepare()).To(Succeed())
		Expect(plane.admitted).To(Equal([]string{"node", "node"}))
	})

	It("runs a step whose execution is open on a node that answers as it always did", func() {
		Expect(prepare()).To(Succeed())
		Expect(plane.admitted).To(Equal([]string{"spot-1"}))
	})

	// The web retained the command's outcome and restarted before it
	// finished the build, or the build's finish retained an outcome its step
	// never took and left the plan to be run again. The node went meanwhile.
	// The outcome stands: the loss of the node does not replace it.
	Context("when the Run has recorded its execution's outcome", func() {
		finish := func(exit int) {
			GinkgoHelper()
			Expect(inTx(func(tx db.Tx) error {
				admission, _, err := runFactory.RunExecution(ctx, tx, build.ID(), "task")
				if err != nil {
					return err
				}
				ack := executioncontrol.Acknowledgement{
					ProtocolVersion: executioncontrol.ProtocolVersion, Kind: executioncontrol.AcknowledgementStart, Identity: admission.Identity,
					LedgerSequence: 1, NodeUID: "node-uid", PodUID: "pod-uid", ProcessIdentity: "process", ObservedAt: output.NewTimestamp(time.Now()),
				}
				if err := runFactory.RecordRunExecutionWitness(ctx, tx, build.ID(), "task", ack); err != nil {
					return err
				}
				ack.Kind, ack.LedgerSequence, ack.Outcome = executioncontrol.AcknowledgementFinish, 2, &executioncontrol.ExitOutcome{ExitCode: exit}
				return runFactory.RecordRunExecutionWitness(ctx, tx, build.ID(), "task", ack)
			})).To(Succeed())
		}
		silent := fmt.Errorf("admit: %w", &url.Error{Op: "Post", URL: "https://192.168.104.3:7780/execution/v1/admit", Err: context.DeadlineExceeded})

		for _, node := range []struct {
			says string
			lose func()
		}{
			{"is gone", func() { plane.gone = true }},
			{"is still there and cannot be asked", func() { plane.fails = silent }},
		} {
			Context("and the node it was admitted on "+node.says, func() {
				BeforeEach(node.lose)

				It("ends by the recorded outcome when the command failed, which is no interruption and no unresolved outcome", func() {
					finish(3)

					err := prepare()
					recorded, ok := runtime.RecordedOutcomeOf(err)
					Expect(ok).To(BeTrue(), "got %v", err)
					Expect(recorded.ExitStatus).To(Equal(3))
					Expect(recorded.Node).To(Equal("spot-1"))
					_, interrupted := runtime.InterruptionOf(err)
					Expect(interrupted).To(BeFalse(), "a recorded failure was reported as an interruption")
					Expect(errors.Is(err, runtime.ErrExactOutcomeUnresolved)).To(BeFalse())
					Expect(exec.EndedOnLostExecutions(err)).To(BeFalse())
					Expect(errors.Is(err, context.DeadlineExceeded)).To(BeFalse(), "the node plane's deadline read as the step's timeout")
				})

				It("ends by the loss of the node when the command succeeded, saying that its outcome is recorded", func() {
					finish(0)

					err := prepare()
					interruption, interrupted := runtime.InterruptionOf(err)
					Expect(interrupted).To(BeTrue(), "got %v", err)
					Expect(interruption.Reason).To(Equal(runtime.InterruptionNodeLost))
					Expect(interruption.Node).To(Equal("spot-1"))
					recorded, ok := runtime.RecordedOutcomeOf(err)
					Expect(ok).To(BeTrue(), "the interruption does not say the execution's outcome is recorded: %v", err)
					Expect(recorded.ExitStatus).To(BeZero())
					Expect(exec.EndedOverRecordedOutcome(err)).To(BeTrue())
					Expect(errors.Is(err, runtime.ErrEarlierRunMayBeAlive)).To(BeFalse())
				})
			})
		}

		It("attaches to its execution as it always did when the node answers", func() {
			finish(0)
			Expect(prepare()).To(Succeed())
			Expect(plane.admitted).To(Equal([]string{"spot-1"}))
		})
	})

	It("says nothing of a recorded outcome when the node is gone under an execution that is open", func() {
		plane.gone = true
		Expect(exec.EndedOverRecordedOutcome(prepare())).To(BeFalse())
	})
})

// capturePlane is the node plane as a task with a Run result sees it when
// its capture is prepared.
type capturePlane struct {
	relocationPlane
	// fails is answered to every ask, or to the first failing asks when
	// failing is set.
	fails   error
	failing int
	asked   int
	// before runs as the node is asked.
	before func()
}

func (p *capturePlane) RuntimeControl(ctx context.Context, c output.Capture) (*runtime.ExecutionControl, error) {
	p.asked++
	if p.before != nil {
		p.before()
	}
	if p.fails != nil && (p.failing == 0 || p.asked <= p.failing) {
		return nil, p.fails
	}
	return p.relocationPlane.RuntimeControl(ctx, c)
}

// A task with a Run result is admitted on its capture's node before its
// container is prepared. Run again after that node was lost, it meets the
// node there first, and it ends as any step run again over an admitted
// execution does.
var _ = Describe("Running again a task with a Run result whose capture's node was lost", func() {
	var (
		ctx     context.Context
		build   db.Build
		author  atc.TaskPlan
		plane   *capturePlane
		starter *runs.ExecutionStarter
		outputs *runs.OutputStarter
		spec    runtime.ContainerSpec

		gone   = fmt.Errorf("%w: output node spot-1 is gone", output.ErrNotFound)
		silent = fmt.Errorf("admit: %w", &url.Error{Op: "Post", URL: "https://192.168.104.3:7780/execution/v1/admit", Err: context.DeadlineExceeded})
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
		_, err := starter.PrepareTask(ctx, build.ID(), author, spec)
		return err
	}
	// capture starts the task's capture on spot-1, as its first preparation
	// does; admit then admits its execution, as PrepareContainer does.
	capture := func() db.RunCapture {
		GinkgoHelper()
		var started db.RunCapture
		Expect(inTx(func(tx db.Tx) error {
			var err error
			started, err = runFactory.StartRunCapture(ctx, tx, build.ID(), author, time.Hour, "spot-1", "node-uid")
			return err
		})).To(Succeed())
		return started
	}
	admit := func() db.RunExecutionAdmission {
		GinkgoHelper()
		started := capture()
		var admission db.RunExecutionAdmission
		Expect(inTx(func(tx db.Tx) error {
			var err error
			admission, _, err = runFactory.AdmitRunExecution(ctx, tx, db.RunExecutionRequest{
				BuildID: build.ID(), PlanID: "author", Kind: db.ContainerTypeTask,
				NodeName: "spot-1", NodeUID: "node-uid", Capture: started.Key(),
			})
			return err
		})).To(Succeed())
		return admission
	}
	finish := func(admission db.RunExecutionAdmission, exit int) {
		GinkgoHelper()
		Expect(inTx(func(tx db.Tx) error {
			ack := executioncontrol.Acknowledgement{
				ProtocolVersion: executioncontrol.ProtocolVersion, Kind: executioncontrol.AcknowledgementStart, Identity: admission.Identity,
				LedgerSequence: 1, NodeUID: "node-uid", PodUID: "pod-uid", ProcessIdentity: "process", ObservedAt: output.NewTimestamp(time.Now()),
			}
			if err := runFactory.RecordRunExecutionWitness(ctx, tx, build.ID(), "author", ack); err != nil {
				return err
			}
			ack.Kind, ack.LedgerSequence, ack.Outcome = executioncontrol.AcknowledgementFinish, 2, &executioncontrol.ExitOutcome{ExitCode: exit}
			return runFactory.RecordRunExecutionWitness(ctx, tx, build.ID(), "author", ack)
		})).To(Succeed())
	}

	BeforeEach(func() {
		ctx = context.Background()
		authorStep := &atc.TaskStep{
			Name: "author", TaskID: uuid.NewString(), RunResult: &atc.RunResult{Name: "change", Output: "change"},
			Config: &atc.TaskConfig{Platform: "linux", Run: atc.TaskRunConfig{Path: "true"}, Outputs: []atc.TaskOutputConfig{{Name: "change"}}},
		}
		template := savePipeline(defaultTeam, "lost-captures", atc.Config{Template: true, Jobs: atc.JobConfigs{
			{Name: "implement", PlanSequence: []atc.Step{{Config: authorStep}}},
		}})
		var creation db.RunCreation
		Expect(inTx(func(tx db.Tx) error {
			var err error
			creation, err = runFactory.CreateRunInTx(ctx, tx, template, db.RunParams{}, "creator", db.RunCreationOpts{HangarOutput: true})
			return err
		})).To(Succeed())
		build = creation.EntryBuilds[0]
		task := creation.Config.Jobs[0].PlanSequence[0].Config.(*atc.TaskStep)
		author = atc.TaskPlan{Name: task.Name, TaskID: task.TaskID, RunResult: task.RunResult, Config: task.Config}
		plane = &capturePlane{}
		outputs = runs.NewOutputStarter(dbConn, runFactory, plane, time.Hour)
		outputs.Grace, outputs.Poll = 50*time.Millisecond, time.Millisecond
		starter = &runs.ExecutionStarter{Conn: dbConn, Factory: runFactory, Source: plane, Output: outputs}
		spec = runtime.ContainerSpec{
			TeamID: defaultTeam.ID(), Type: db.ContainerTypeTask, Dir: "/tmp/build/author",
			Outputs: runtime.OutputPaths{"change": "/tmp/build/author/change/"},
		}
	})

	It("ends by the loss of its node when the node is gone and its execution is open", func() {
		admit()
		plane.fails = gone

		err := prepare()
		interruption, lost := runtime.InterruptionOf(err)
		Expect(lost).To(BeTrue(), "got %v", err)
		Expect(interruption).To(Equal(runtime.Interruption{Reason: runtime.InterruptionNodeLost, Node: "spot-1", CommandStarted: true}))
		Expect(exec.EndedOnLostExecutions(err)).To(BeTrue())
		Expect(exec.EndedOverRecordedOutcome(err)).To(BeFalse())
	})

	It("ends on the unresolved outcome of its execution when the node is still there and cannot be asked", func() {
		admit()
		plane.fails = silent

		err := prepare()
		Expect(errors.Is(err, runtime.ErrExactOutcomeUnresolved)).To(BeTrue(), "got %v", err)
		Expect(exec.EndedOnLostExecutions(err)).To(BeTrue(), "got %v", err)
		_, lost := runtime.InterruptionOf(err)
		Expect(lost).To(BeFalse(), "an unanswered node was taken for a lost one")
		Expect(errors.Is(err, context.DeadlineExceeded)).To(BeFalse())
	})

	It("ends aborted, not unresolved, when the step was cancelled as it asked", func() {
		admit()
		cancelled, cancel := context.WithCancel(ctx)
		defer cancel()
		ctx = cancelled
		plane.fails = fmt.Errorf("admit: %w", &url.Error{Op: "Post", URL: "https://192.168.104.3:7780", Err: context.Canceled})
		// Cancelled once the Run's rows are read, as the node is asked.
		plane.before = cancel

		err := prepare()
		Expect(errors.Is(err, context.Canceled)).To(BeTrue(), "got %v", err)
		Expect(errors.Is(err, runtime.ErrExactOutcomeUnresolved)).To(BeFalse(), "got %v", err)
		_, lost := runtime.InterruptionOf(err)
		Expect(lost).To(BeFalse())
	})

	It("ends by the interruption its lost closure records, before the node is asked or its capture is read", func() {
		admission := admit()
		Expect(inTx(func(tx db.Tx) error {
			_, err := runFactory.RecordLostRunExecution(ctx, tx, build.ID(), "author", db.LostRunExecution{
				Interruption: atc.BuildInterruption{Reason: "preempted", Pod: "author-abc", Node: "spot-1", CommandStarted: true},
				PodKnownDead: true, Ledger: "node spot-1 is gone",
			})
			return err
		})).To(Succeed())
		plane.fails = errors.New("the node plane was asked about a lost execution")

		err := prepare()
		interruption, lost := runtime.InterruptionOf(err)
		Expect(lost).To(BeTrue(), "got %v", err)
		Expect(interruption).To(Equal(runtime.Interruption{Reason: runtime.InterruptionPreempted, Pod: "author-abc", Node: "spot-1", CommandStarted: true}))
		Expect(plane.asked).To(BeZero())

		By("ending the same way once the capture's deadline has failed the capture")
		captures := db.NewHangarOutputRepository(db.HangarConsumerPrefixForComponent())
		Expect(inTx(func(tx db.Tx) error {
			_, err := captures.MarkFailed(ctx, tx, admission.Capture, "capture deadline passed")
			return err
		})).To(Succeed())
		Expect(prepare()).To(MatchError(err.Error()))
	})

	It("ends by the recorded outcome when the Run recorded that its command failed", func() {
		finish(admit(), 2)
		plane.fails = gone

		err := prepare()
		recorded, ok := runtime.RecordedOutcomeOf(err)
		Expect(ok).To(BeTrue(), "got %v", err)
		Expect(recorded.ExitStatus).To(Equal(2))
		_, lost := runtime.InterruptionOf(err)
		Expect(lost).To(BeFalse())
	})

	// An upgrade restarts the web and every artifact daemon at once. The web
	// runs the plan again, and the task's node, which is there, refuses
	// connections until its daemon listens. Its command had exited 0.
	Context("when the Run recorded that its command succeeded and its node's daemon is restarting", func() {
		BeforeEach(func() {
			finish(admit(), 0)
			plane.fails = connectionRefused
		})

		It("prepares the task once the node answers", func() {
			plane.failing = 2

			Expect(prepare()).To(Succeed())
			Expect(plane.asked).To(Equal(3))
		})

		It("ends by the loss of the node, saying that its outcome is recorded, when the node does not answer within the grace", func() {
			begun := time.Now()
			err := prepare()
			Expect(time.Since(begun)).To(BeNumerically(">=", outputs.Grace), "it gave up before the grace had passed")
			interruption, lost := runtime.InterruptionOf(err)
			Expect(lost).To(BeTrue(), "got %v", err)
			Expect(interruption.Reason).To(Equal(runtime.InterruptionNodeLost))
			recorded, ok := runtime.RecordedOutcomeOf(err)
			Expect(ok).To(BeTrue(), "got %v", err)
			Expect(recorded.ExitStatus).To(BeZero())
			Expect(plane.asked).To(BeNumerically(">", 1), "a node that did not answer was asked once")
		})

		It("ends aborted when the step is cancelled while it waits to ask its node again", func() {
			outputs.Grace, outputs.Poll = 10*time.Second, 2*time.Second
			ctx = cancelledAsItIsAsked(ctx, &plane.before)

			begun := time.Now()
			err := prepare()
			Expect(errors.Is(err, context.Canceled)).To(BeTrue(), "got %v", err)
			Expect(err).To(MatchError(ContainSubstring("connection refused")))
			_, lost := runtime.InterruptionOf(err)
			Expect(lost).To(BeFalse(), "an aborted step was taken for a lost one")
			Expect(time.Since(begun)).To(BeNumerically("<", 2*time.Second), "it waited out the poll")
		})

		// Production builds the output starter with neither set.
		It("asks again every second for two minutes when neither its grace nor its poll is set", func() {
			outputs.Grace, outputs.Poll = 0, 0
			var cancel context.CancelFunc
			ctx, cancel = context.WithCancel(ctx)
			time.AfterFunc(2500*time.Millisecond, cancel)
			defer cancel()

			err := prepare()
			Expect(errors.Is(err, context.Canceled)).To(BeTrue(), "it gave up before two minutes had passed: %v", err)
			Expect(plane.asked).To(BeElementOf(2, 3), "it did not ask once a second")
		})
	})

	It("prepares a task for the first time once its node answers after refusing connections", func() {
		plane.fails, plane.failing = connectionRefused, 1

		Expect(prepare()).To(Succeed())
		Expect(plane.asked).To(Equal(2))
	})

	It("errors for a reason of its own when the node answers and refuses", func() {
		admit()
		plane.fails = fmt.Errorf("the output plane refused admit with 409: %w", output.ErrConflict)

		err := prepare()
		Expect(err).To(MatchError(plane.fails))
		Expect(exec.EndedOnLostExecutions(err)).To(BeFalse())
		Expect(plane.asked).To(Equal(1), "a refusal was asked again")
	})

	// The capture is started and its node chosen before the Run admits the
	// execution. A node lost in between took nothing of the Run's with it.
	for _, node := range []struct {
		says  string
		fails *error
	}{{"is gone", &gone}, {"cannot be asked", &silent}} {
		It("errors for a reason of its own when its execution was never admitted and the node "+node.says, func() {
			capture()
			plane.fails = *node.fails

			err := prepare()
			Expect(err).To(MatchError(plane.fails))
			_, lost := runtime.InterruptionOf(err)
			Expect(lost).To(BeFalse(), "a first preparation's failure was taken for an interruption")
			Expect(exec.EndedOnLostExecutions(err)).To(BeFalse())
		})
	}

	It("errors for a reason of its own when it is prepared for the first time and its node cannot be asked", func() {
		plane.fails = silent

		err := prepare()
		Expect(err).To(MatchError(plane.fails))
		Expect(exec.EndedOnLostExecutions(err)).To(BeFalse())
	})

	It("prepares a task whose execution is open on a node that answers as it always did", func() {
		admit()
		Expect(prepare()).To(Succeed())
		Expect(plane.asked).To(Equal(1))
	})
})
