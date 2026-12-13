package jetbridge

// execProcess under exact control, against a real artifact daemon output plane.
//
// The ordering is the subject and every spec here is a crash half around it:
//
//	admitted -> held -> START RECORDED -> the command runs
//	the command exits -> OUTCOME RECORDED -> acknowledged -> the result returns
//
// brine says none of this. Its steps are sequential by construction, and "the
// web died between these two lines" has no sentence -- which is exactly what
// distinguishes a producer that is never re-executed from one that is.

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"sync"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes/fake"

	"github.com/concourse/concourse/atc/db"
	"github.com/concourse/concourse/atc/runtime"
	"github.com/concourse/concourse/cmd/artifact-daemon/outputplane"
	"github.com/concourse/concourse/hangar"
	"github.com/concourse/concourse/hangar/executioncontrol"
	hangaroutput "github.com/concourse/concourse/hangar/output"
)

// controlExecutor is the exec transport, and it is the thing a spec drives:
// what the command did, and what the daemon was asked WHILE it was doing it.
type controlExecutor struct {
	mu    sync.Mutex
	calls []([]string)
	run   func(attempt int) error
}

func (executor *controlExecutor) ExecInPod(_ context.Context, _, _, _ string, command []string,
	stdin io.Reader, stdout, stderr io.Writer, _ bool, attrs ExecAttrs) error {
	// Never on the host: there PID 1 is not a pause shell (pause_pod_finish_guard_test.go).
	if IsPausePodFinish(command, attrs) {
		return nil
	}
	if attrs.Purpose != "step-command" {
		// This legacy transport has no supervisor filesystem. The real read
		// and restart behavior is exercised by execution-outcome-recovery.feature.
		return fmt.Errorf("test transport has no retained supervisor journal")
	}
	executor.mu.Lock()
	executor.calls = append(executor.calls, command)
	attempt := len(executor.calls)
	executor.mu.Unlock()

	if stdin != nil {
		_, _ = io.ReadAll(stdin)
	}
	_ = stdout
	_ = stderr

	return executor.run(attempt)
}

func (executor *controlExecutor) count() int {
	executor.mu.Lock()
	defer executor.mu.Unlock()

	return len(executor.calls)
}

var _ = Describe("An execProcess under exact control", func() {
	var (
		harness   *outputDaemonHarness
		clientset *fake.Clientset
		executor  *controlExecutor
		control   *runtime.ExecutionControl
		container *Container
		ctx       context.Context
		podUID    types.UID
	)

	// Resource journals use host-global paths. Parallel Ginkgo workers must
	// not clear one another's journal while a command is being dispatched.
	executionID := executioncontrol.ExecutionID(fmt.Sprintf("%08x-aaaa-4aaa-8aaa-aaaaaaaaaaaa", os.Getpid()))
	identity := executioncontrol.Identity{ExecutionID: executionID, Fence: 1}
	captureKey := hangaroutput.CaptureKey{ExecutionID: executionID, Output: "result"}

	newProcess := func() *execProcess {
		return newExecProcess("proc-1", "capture-pod", clientset, container.config, container,
			executor, runtime.ProcessSpec{Path: "/bin/sh", Args: []string{"-c", "true"}},
			runtime.ProcessIO{Stdout: &bytes.Buffer{}, Stderr: &bytes.Buffer{}}, nil)
	}

	// holdRequest is the control init's body: the execution, the selected
	// output, and the Pod UID the init container reads off the Downward API.
	holdRequest := func(pod types.UID) hangaroutput.CaptureHoldRequest {
		return hangaroutput.CaptureHoldRequest{
			ProtocolVersion: hangaroutput.ProtocolVersion,
			Execution:       identity,
			Output:          captureKey.Output,
			PodUID:          executioncontrol.PodUID(pod),
		}
	}

	// heldOnNode is the node's own answer about the capture's step directory,
	// read the way every destructive path on the node reads it.
	heldOnNode := func() string {
		return string(outputplane.NewClassifier(harness.StorageRoot).Classify(captureKey.Directory()))
	}

	// hold drives the sequence in the ONLY order a real producer has, which is
	// the order the ledger must therefore accept:
	//
	//	admit (identity, fence, node -- no Pod exists yet)
	//	  -> the API server assigns a Pod UID
	//	    -> the control init holds, presenting THAT UID
	//
	// The Pod UID is bound ONCE, at hold time, from the value the init
	// container reads off the Downward API.
	hold := func() {
		_, err := harness.Client.Admit(ctx, executioncontrol.Envelope{
			ProtocolVersion: executioncontrol.ProtocolVersion,
			Identity:        identity,
			NodeUID:         executioncontrol.NodeUID(harnessNodeUID),
			Capability:      "base-capability",
		})
		Expect(err).ToNot(HaveOccurred())

		warrant, err := harness.Client.MintGrant(hangar.PurposeControlCapture, "hold", identity)
		Expect(err).ToNot(HaveOccurred())
		_, err = postHold(harness.Endpoint, string(warrant), holdRequest(podUID))
		Expect(err).ToNot(HaveOccurred())
	}

	BeforeEach(func() {
		ctx = context.Background()

		// Every spec in this worker shares one identity, so a resource command's
		// journal, which is named after it, is cleared on both sides.
		resourceJournal := exactResourceStateDir(identity)
		Expect(os.RemoveAll(resourceJournal)).To(Succeed())
		DeferCleanup(func() { Expect(os.RemoveAll(resourceJournal)).To(Succeed()) })

		started, err := startOutputDaemon()
		Expect(err).ToNot(HaveOccurred())
		harness = started
		DeferCleanup(harness.Stop)

		podUID = types.UID("dddddddd-dddd-4ddd-8ddd-dddddddddddd")
		clientset = fake.NewSimpleClientset(&corev1.Node{
			ObjectMeta: metav1.ObjectMeta{Name: "node-1", UID: types.UID(harnessNodeUID)},
		}, &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Name: "capture-pod", Namespace: "test-ns", UID: podUID,
			},
			Spec: corev1.PodSpec{
				NodeName:   "node-1",
				Containers: []corev1.Container{{Name: mainContainerName}},
			},
			Status: corev1.PodStatus{
				Phase: corev1.PodRunning,
				ContainerStatuses: []corev1.ContainerStatus{{
					Name: mainContainerName, Ready: true,
					State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{}},
				}},
			},
		})

		executor = &controlExecutor{run: func(int) error { return nil }}

		control = &runtime.ExecutionControl{
			Version:    runtime.ExecutionControlVersion,
			Phase:      runtime.ControlPhaseAdmitted,
			Identity:   identity,
			Endpoint:   harness.Endpoint,
			Capability: "base-capability",
		}
		Expect(control.SelectCapture(runtime.DurableOutputCapture{
			Version:            runtime.DurableOutputCaptureVersion,
			Identity:           identity,
			Output:             "result",
			SourceControlGrant: "source-control-grant",
			CaptureDeadline:    time.Now().Add(time.Hour),
			Node:               "node-1",
			NodeUID:            harnessNodeUID,
		})).To(Succeed())

		config := NewConfig("test-ns", "")
		config.OutputPlaneEnabled = true
		config.ArtifactDaemonPort = 7780
		container = &Container{
			handle:   "capture-handle",
			podName:  "capture-pod",
			metadata: db.ContainerMetadata{Type: db.ContainerTypeTask},
			containerSpec: runtime.ContainerSpec{
				Type:             db.ContainerTypeTask,
				Outputs:          runtime.OutputPaths{"result": "/tmp/build/result"},
				ExecutionControl: control,
			},
			clientset:      clientset,
			config:         config,
			properties:     map[string]string{},
			outputControls: harness,
		}
	})

	It("records the exact start before the command is launched, and the outcome before the result is returned", func() {
		hold()

		var duringExec executioncontrol.Classification
		executor.run = func(int) error {
			// The daemon is asked WHILE the command is running. This is the
			// half a Pod phase cannot answer: the ledger says `executing`
			// because a start was durably recorded before the launch, not
			// because a container happens to be up.
			result, err := harness.Client.Classify(ctx, identity)
			Expect(err).ToNot(HaveOccurred())
			duringExec = result.Classification

			return nil
		}

		process := newProcess()
		result, err := process.Wait(ctx)
		Expect(err).ToNot(HaveOccurred())
		Expect(result.ExitStatus).To(Equal(0))

		Expect(duringExec).To(Equal(executioncontrol.ClassificationExecuting),
			"the command ran before its start was durably recorded")

		after, err := harness.Client.Classify(ctx, identity)
		Expect(err).ToNot(HaveOccurred())
		Expect(after.Classification.Authoritative()).To(BeTrue())
		Expect(after.Acknowledgement).ToNot(BeNil())
		Expect(after.Acknowledgement.Outcome.ExitCode).To(Equal(0))
	})

	It("records a non-success outcome the same way, and the daemon's witness agrees with the step", func() {
		hold()
		executor.run = func(int) error { return &ExecExitError{ExitCode: 3} }

		result, err := newProcess().Wait(ctx)
		Expect(err).ToNot(HaveOccurred())
		Expect(result.ExitStatus).To(Equal(3))

		observed, err := harness.Client.Observe(ctx, identity, 0)
		Expect(err).ToNot(HaveOccurred())
		Expect(observed.Acknowledgement).ToNot(BeNil())
		Expect(observed.Acknowledgement.Outcome.ExitCode).To(Equal(3),
			"the witness says something the step does not")
	})

	DescribeTable("refuses a cancelled start before recording the node start or launching the command",
		func(containerType db.ContainerType) {
			hold()
			container.metadata.Type = containerType
			container.checkStart = func(context.Context) error { return db.ErrPipelineRunCancelling }

			_, err := newProcess().Wait(ctx)
			Expect(err).To(MatchError(db.ErrPipelineRunCancelling))
			Expect(executor.count()).To(BeZero())
			observed, err := harness.Client.Classify(ctx, identity)
			Expect(err).NotTo(HaveOccurred())
			Expect(observed.Classification).To(Equal(executioncontrol.ClassificationNeverStarted))
		},
		Entry("task", db.ContainerTypeTask),
		Entry("check", db.ContainerTypeCheck),
		Entry("get", db.ContainerTypeGet),
		Entry("put", db.ContainerTypePut),
	)

	DescribeTable("delivers an admitted supervisor through cancellation before transport dispatch",
		func(cancelTaskContext bool) {
			hold()
			taskCtx, cancelTask := context.WithCancel(ctx)
			DeferCleanup(cancelTask)
			local := &stoppedSupervisorExecutor{stopDelivered: make(chan struct{})}
			process := newProcess()
			process.id = fmt.Sprintf("cancel-before-dispatch-%d", time.Now().UnixNano())
			process.executor = local
			producerMarker := filepath.Join(GinkgoT().TempDir(), "producer-ran")
			process.processSpec.Args = []string{"-c", `touch "$1"`, "test-command", producerMarker}
			_, state := supervisorCommandParts(process.id, process.processSpec)
			DeferCleanup(func() { Expect(os.RemoveAll(state)).To(Succeed()) })
			cancelled := false
			var outcomes []executioncontrol.Acknowledgement
			container.checkStart = func(context.Context) error {
				if cancelled {
					return db.ErrPipelineRunCancelling
				}
				return nil
			}
			container.recordWitness = func(witnessCtx context.Context, witness executioncontrol.Acknowledgement) error {
				if witness.Kind != executioncontrol.AcknowledgementStart {
					outcomes = append(outcomes, witness)
					return nil
				}
				// The Run cancellation commits immediately after the signed start
				// is retained. Its stop reaches the original Pod before dispatch.
				cancelled = true
				if cancelTaskContext {
					cancelTask()
					return witnessCtx.Err()
				}
				_, err := process.stopPreservingSource(ctx)
				return err
			}

			result, err := process.Wait(taskCtx)
			Expect(err).NotTo(HaveOccurred())
			Expect(result.ExitStatus).To(Equal(143))
			Expect(local.commandCount()).To(Equal(1))
			_, err = os.Stat(producerMarker)
			Expect(os.IsNotExist(err)).To(BeTrue(), "cancelled supervisor launched the producer")
			Expect(outcomes).To(HaveLen(1))
			Expect(outcomes[0].Outcome.ExitCode).To(Equal(143))
			observed, err := harness.Client.Classify(ctx, identity)
			Expect(err).NotTo(HaveOccurred())
			Expect(observed.Classification.Authoritative()).To(BeTrue())
			Expect(observed.Acknowledgement.Outcome.ExitCode).To(Equal(143))

			// A controller reconnect reads the closed execution even though the
			// Run gate is now closed. It must not dispatch another supervisor.
			replay := newProcess()
			replay.id, replay.executor = process.id, local
			replay.processSpec = process.processSpec
			result, err = replay.Wait(ctx)
			Expect(err).NotTo(HaveOccurred())
			Expect(result.ExitStatus).To(Equal(143))
			Expect(local.commandCount()).To(Equal(1))
		},
		Entry("with a live task context", false),
		Entry("with the task context already cancelled", true),
	)

	DescribeTable("delivers an admitted resource command after Run cancellation closes admission",
		func(containerType db.ContainerType) {
			hold()
			container.metadata.Type = containerType
			cancelled := false
			container.checkStart = func(context.Context) error {
				if cancelled {
					return db.ErrPipelineRunCancelling
				}
				return nil
			}
			container.recordWitness = func(_ context.Context, witness executioncontrol.Acknowledgement) error {
				if witness.Kind == executioncontrol.AcknowledgementStart {
					cancelled = true
				}
				return nil
			}

			result, err := newProcess().Wait(ctx)
			Expect(err).NotTo(HaveOccurred())
			Expect(result.ExitStatus).To(BeZero())
			Expect(executor.count()).To(Equal(1))
			observed, err := harness.Client.Classify(ctx, identity)
			Expect(err).NotTo(HaveOccurred())
			Expect(observed.Classification.Authoritative()).To(BeTrue())

			// The replay dispatches nothing. It asks for no answer either: this
			// transport has no journal to read one from, and reading it back is
			// exact_resource_journal_test.go's, against the real wrapper.
			replay := newProcess()
			replay.processIO.Stdout = nil
			_, err = replay.Wait(ctx)
			Expect(err).NotTo(HaveOccurred())
			Expect(executor.count()).To(Equal(1))
		},
		Entry("check", db.ContainerTypeCheck),
		Entry("get", db.ContainerTypeGet),
		Entry("put", db.ContainerTypePut),
	)

	DescribeTable("retains a resource cancellation outcome when its context ends before transport dispatch",
		func(containerType db.ContainerType) {
			hold()
			container.metadata.Type = containerType
			taskCtx, cancelTask := context.WithCancel(ctx)
			DeferCleanup(cancelTask)
			local := &stoppedResourceExecutor{stopDelivered: make(chan struct{})}
			DeferCleanup(func() { Expect(os.RemoveAll(local.state)).To(Succeed()) })
			process := newProcess()
			process.executor = local
			var outcomes []executioncontrol.Acknowledgement
			container.recordWitness = func(witnessCtx context.Context, witness executioncontrol.Acknowledgement) error {
				if witness.Kind == executioncontrol.AcknowledgementStart {
					cancelTask()
					return witnessCtx.Err()
				}
				outcomes = append(outcomes, witness)
				return nil
			}

			_, err := process.Wait(taskCtx)
			Expect(errors.Is(err, context.Canceled)).To(BeTrue(), "%v", err)
			Expect(local.commands).To(Equal(1))
			Expect(local.stops).To(Equal(1))
			Expect(outcomes).To(HaveLen(1))
			Expect(outcomes[0].Outcome.ExitCode).To(Equal(130))
			observed, err := harness.Client.Classify(ctx, identity)
			Expect(err).NotTo(HaveOccurred())
			Expect(observed.Classification.Authoritative()).To(BeTrue())
			Expect(observed.Acknowledgement.Outcome.ExitCode).To(Equal(130))

			replay := newProcess()
			replay.executor = local
			result, err := replay.Wait(ctx)
			Expect(err).NotTo(HaveOccurred())
			Expect(result.ExitStatus).To(Equal(130))
			Expect(local.commands).To(Equal(1))
			Expect(local.stops).To(Equal(1))
		},
		Entry("check", db.ContainerTypeCheck),
		Entry("get", db.ContainerTypeGet),
		Entry("put", db.ContainerTypePut),
	)

	// The node committed the start and the Run could not retain it: its
	// database was unavailable, or the Run's publication lock was held past
	// the witness budget. Returning there would leave an executing ledger with
	// no supervisor to write an outcome and no retained start for cancellation
	// to interrupt. What is delivered is the stopped delivery -- the stop, the
	// claim of the start and the journaled 143 in one exec -- so the producer
	// never runs. The daemon outcome waits for the start witness, because once
	// an outcome exists the node no longer answers for its start and the Run
	// could never close.
	DescribeTable("stops and delivers a supervised command whose start the Run could not retain",
		func(retainOnRetry bool) {
			hold()
			local := &hostPodExecutor{}
			process := newProcess()
			process.id = fmt.Sprintf("unretained-start-%d", time.Now().UnixNano())
			process.executor = local
			producerMarker := filepath.Join(GinkgoT().TempDir(), "producer-ran")
			process.processSpec.Args = []string{"-c", `touch "$1"`, "test-command", producerMarker}
			_, state := supervisorCommandParts(process.id, process.processSpec)
			DeferCleanup(func() { Expect(os.RemoveAll(state)).To(Succeed()) })

			starts := 0
			var outcomes []executioncontrol.Acknowledgement
			container.recordWitness = func(_ context.Context, witness executioncontrol.Acknowledgement) error {
				if witness.Kind == executioncontrol.AcknowledgementStart {
					starts++
					if !retainOnRetry || starts == 1 {
						return errors.New("db unavailable")
					}
					return nil
				}
				outcomes = append(outcomes, witness)
				return nil
			}

			_, err := process.Wait(ctx)
			Expect(err).To(MatchError(ContainSubstring("db unavailable")))
			Expect(local.stepCommandCount()).To(Equal(1), "the admitted command was never delivered")
			_, err = os.Stat(producerMarker)
			Expect(os.IsNotExist(err)).To(BeTrue(), "an unwitnessed start ran the producer")
			journal, err := os.ReadFile(filepath.Join(state, "exit"))
			Expect(err).NotTo(HaveOccurred(), "the supervisor left no outcome writer behind")
			Expect(string(journal)).To(Equal("143\n"))

			observed, err := harness.Client.Classify(ctx, identity)
			Expect(err).NotTo(HaveOccurred())
			if retainOnRetry {
				Expect(observed.Classification.Authoritative()).To(BeTrue())
				Expect(observed.Acknowledgement.Outcome.ExitCode).To(Equal(143))
				Expect(outcomes).To(HaveLen(1))
			} else {
				Expect(observed.Classification).To(Equal(executioncontrol.ClassificationExecuting),
					"an outcome recorded before its start was retained can never close the Run")
				Expect(outcomes).To(BeEmpty())
			}

			// The Run's database is back. Replay retains the node's original
			// start, then records the journaled stop, and dispatches nothing.
			container.recordWitness = func(_ context.Context, witness executioncontrol.Acknowledgement) error {
				if witness.Kind == executioncontrol.AcknowledgementStart {
					starts++
					return nil
				}
				outcomes = append(outcomes, witness)
				return nil
			}
			replay := newProcess()
			replay.id, replay.executor, replay.processSpec = process.id, local, process.processSpec
			result, err := replay.Wait(ctx)
			Expect(err).NotTo(HaveOccurred())
			Expect(result.ExitStatus).To(Equal(143))
			Expect(local.stepCommandCount()).To(Equal(1))
			observed, err = harness.Client.Classify(ctx, identity)
			Expect(err).NotTo(HaveOccurred())
			Expect(observed.Classification.Authoritative()).To(BeTrue())
			Expect(observed.Acknowledgement.Outcome.ExitCode).To(Equal(143))
			Expect(outcomes).NotTo(BeEmpty())
			Expect(outcomes[len(outcomes)-1].Outcome.ExitCode).To(Equal(143))
		},
		Entry("while the Run's database stays unavailable", false),
		Entry("when the Run's database returns before the outcome", true),
	)

	DescribeTable("cancels and delivers a resource command whose start the Run could not retain",
		func(containerType db.ContainerType) {
			hold()
			container.metadata.Type = containerType
			local := &hostPodExecutor{}
			state := exactResourceStateDir(identity)
			process := newProcess()
			process.executor = local
			container.recordWitness = func(_ context.Context, witness executioncontrol.Acknowledgement) error {
				if witness.Kind == executioncontrol.AcknowledgementStart {
					return errors.New("db unavailable")
				}
				Fail("an outcome witness was retained without its start")
				return nil
			}

			_, err := process.Wait(ctx)
			Expect(err).To(MatchError(ContainSubstring("db unavailable")))
			Expect(local.stepCommandCount()).To(Equal(1), "the admitted command was never delivered")
			_, err = os.Stat(filepath.Join(state, "cancel"))
			Expect(err).NotTo(HaveOccurred(), "the unwitnessed command was not cancelled before dispatch")
			journal, err := os.ReadFile(filepath.Join(state, "exit"))
			Expect(err).NotTo(HaveOccurred(), "the stopped delivery left no outcome writer behind")
			Expect(string(journal)).To(Equal("130\n"))
			observed, err := harness.Client.Classify(ctx, identity)
			Expect(err).NotTo(HaveOccurred())
			Expect(observed.Classification).To(Equal(executioncontrol.ClassificationExecuting))
		},
		Entry("check", db.ContainerTypeCheck),
		Entry("get", db.ContainerTypeGet),
		Entry("put", db.ContainerTypePut),
	)

	// The stop grace expired with the answer still in flight. The step's
	// context is gone, and the node's ledger is still owed the question: the
	// in-pod supervisor journals an exit whether or not the transport lived to
	// carry it.
	DescribeTable("reads the ledger after the stop grace expires",
		func(journaled bool) {
			grace := exactStopGrace
			// The grace also bounds the stop request itself, which here is a
			// real `sh`: at 500ms a loaded CI node killed it before it wrote
			// the stop marker, and the supervisor then ran to exit 0.
			exactStopGrace = 2 * time.Second
			DeferCleanup(func() { exactStopGrace = grace })

			hold()
			taskCtx, cancelTask := context.WithCancel(ctx)
			DeferCleanup(cancelTask)
			process := newProcess()
			process.id = fmt.Sprintf("late-answer-%d", time.Now().UnixNano())
			_, state := supervisorCommandParts(process.id, process.processSpec)
			local := &lateAnswerExecutor{journal: journaled, dispatched: cancelTask, state: state}
			process.executor = local
			DeferCleanup(func() { Expect(os.RemoveAll(state)).To(Succeed()) })
			container.recordWitness = func(context.Context, executioncontrol.Acknowledgement) error { return nil }

			result, err := process.Wait(taskCtx)
			Expect(local.commands).To(Equal(1))
			if journaled {
				Expect(err).NotTo(HaveOccurred())
				Expect(result.ExitStatus).To(Equal(143))
				observed, err := harness.Client.Classify(ctx, identity)
				Expect(err).NotTo(HaveOccurred())
				Expect(observed.Classification.Authoritative()).To(BeTrue())
				Expect(observed.Acknowledgement.Outcome.ExitCode).To(Equal(143))
				return
			}
			Expect(err).To(MatchError(ErrExactOutcomeUnresolved))
			Expect(err.Error()).NotTo(ContainSubstring("classifying after a lost answer"),
				"the ledger was asked under the step's own cancelled context")
			Expect(errors.Is(err, context.Canceled)).To(BeTrue(),
				"a cancelled task must be classified as aborted like a cancelled resource: %v", err)
		},
		Entry("and the supervisor journaled its stop", true),
		Entry("and the delivered supervisor has journaled no exit yet", false),
	)

	// A web restarted while its task ran. The task's start is recorded, so the
	// next web reattaches through recovery and never delivers the supervisor
	// again. Its runner is still alive: the step waits for the journaled exit,
	// replays the task's log, and reports the task's own exit.
	It("waits for a task still running when its web restarted, and reports its exit", func() {
		hold()
		container.recordWitness = func(context.Context, executioncontrol.Acknowledgement) error { return nil }
		id := fmt.Sprintf("reattach-%d", time.Now().UnixNano())
		spec := runtime.ProcessSpec{Path: "/bin/sh", Args: []string{"-c", "exit 7"}}
		_, state := supervisorCommandParts(id, spec)
		DeferCleanup(func() { Expect(os.RemoveAll(state)).To(Succeed()) })
		local := &restartedWebExecutor{state: state, gone: make(chan struct{}), delivered: make(chan struct{})}
		processFor := func(stdout io.Writer) *execProcess {
			p := newExecProcess(id, "capture-pod", clientset, container.config, container, local, spec,
				runtime.ProcessIO{Stdout: stdout, Stderr: &bytes.Buffer{}}, nil)
			return p
		}

		firstCtx, stopFirst := context.WithCancel(ctx)
		first := make(chan struct{})
		go func() {
			defer GinkgoRecover()
			defer close(first)
			_, _ = processFor(&bytes.Buffer{}).Wait(firstCtx)
		}()
		DeferCleanup(func() { stopFirst(); close(local.gone); <-first })
		Eventually(local.delivered).Should(BeClosed())

		stdout := &bytes.Buffer{}
		result, err := processFor(stdout).Wait(ctx)
		Expect(err).NotTo(HaveOccurred())
		Expect(result.ExitStatus).To(Equal(7))
		Expect(local.deliveries()).To(Equal(1), "the reattaching web delivered the task again")
		Expect(stdout.String()).To(ContainSubstring("still running"), "the task's log was not replayed")
		observed, err := harness.Client.Classify(ctx, identity)
		Expect(err).NotTo(HaveOccurred())
		Expect(observed.Classification.Authoritative()).To(BeTrue())
		Expect(observed.Acknowledgement.Outcome.ExitCode).To(Equal(7))
	})

	// The ledger and the Run's witness are asked under their own detached
	// budget, whose deadline is not the step's. A step reads
	// context.DeadlineExceeded as its own timeout and fails; a stall here is an
	// outcome nobody can prove yet, so it must reach the step as unresolved and
	// carry no deadline the step did not set.
	DescribeTable("reports a ledger or witness stall as unresolved, never as a timeout",
		func(stall string) {
			budget := exactLedgerBudget
			exactLedgerBudget = 300 * time.Millisecond
			DeferCleanup(func() { exactLedgerBudget = budget })
			hold()
			stalled := &stallingOutputControl{OutputControl: harness.Client, stall: stall}
			container.outputControls = staticOutputControls{control: stalled}
			container.recordWitness = func(witnessCtx context.Context, witness executioncontrol.Acknowledgement) error {
				if (stall == "start witness" && witness.Kind == executioncontrol.AcknowledgementStart) ||
					(stall == "outcome witness" && witness.Kind != executioncontrol.AcknowledgementStart) {
					<-witnessCtx.Done()
					return witnessCtx.Err()
				}
				return nil
			}

			_, err := newProcess().Wait(ctx)
			Expect(err).To(MatchError(ErrExactOutcomeUnresolved))
			Expect(errors.Is(err, context.DeadlineExceeded)).To(BeFalse(),
				"a ledger budget's deadline reached the step as its own timeout: %v", err)
			Expect(ctx.Err()).To(BeNil())
		},
		Entry("recording the outcome", "outcome"),
		Entry("observing the acknowledgement", "observe"),
		Entry("retaining the start in the Run", "start witness"),
		Entry("retaining the outcome in the Run", "outcome witness"),
	)

	// The whole sequence, in the only order a real producer has, asserted as an
	// order rather than as an outcome.
	//
	// This is the Phase 4 round-1 review's probe P2. A fixture that admitted the
	// execution WITH a Pod UID would be doing a thing no ATC can do: the
	// admission precedes the Pod. Driven honestly, the hold binds the Pod UID the
	// init container read off the Downward API, and the producer the ATC
	// admitted is the producer it then runs.
	It("admits and holds in the only order a producer has, and then admits its own producer", func() {
		// 1. Admission. No Pod exists: nothing has been created yet, and the
		//    envelope has no field to name one with.
		_, err := harness.Client.Admit(ctx, executioncontrol.Envelope{
			ProtocolVersion: executioncontrol.ProtocolVersion,
			Identity:        identity,
			NodeUID:         executioncontrol.NodeUID(harnessNodeUID),
			Capability:      "base-capability",
		})
		Expect(err).ToNot(HaveOccurred())

		// The control: nothing holds the step directory yet.
		Expect(heldOnNode()).To(Equal(string(outputplane.Unmanaged)))

		// 2. The Pod. In this spec it is already in the fake API server, which
		//    is the point at which a UID first exists at all.
		pod, err := clientset.CoreV1().Pods("test-ns").Get(ctx, "capture-pod", metav1.GetOptions{})
		Expect(err).ToNot(HaveOccurred())
		Expect(pod.UID).ToNot(BeEmpty())

		// 3. The control init's hold, presenting the Downward API's value.
		warrant, err := harness.Client.MintGrant(hangar.PurposeControlCapture, "hold", identity)
		Expect(err).ToNot(HaveOccurred())
		acknowledged, err := postHold(harness.Endpoint, string(warrant), holdRequest(pod.UID))
		Expect(err).ToNot(HaveOccurred())

		// The hold binds THAT Pod, on this node, for this capture -- and the
		// node says so for the step directory the Pod mounts.
		Expect(acknowledged.Kind).To(Equal(hangaroutput.HoldAcknowledged))
		Expect(acknowledged.Marker.PodUID).To(Equal(executioncontrol.PodUID(pod.UID)))
		Expect(acknowledged.Marker.Node).To(Equal(executioncontrol.NodeUID(harnessNodeUID)))
		Expect(acknowledged.Marker.Key()).To(Equal(captureKey))
		Expect(heldOnNode()).To(Equal(string(outputplane.Held)))
		Expect(filepath.Join(harness.StepsDir, captureKey.Directory())).To(BeADirectory())

		// A recreated Pod does not inherit the hold.
		_, err = postHold(harness.Endpoint, string(warrant),
			holdRequest(types.UID("eeeeeeee-eeee-4eee-8eee-eeeeeeeeeeee")))
		Expect(err).To(HaveOccurred(), "a second Pod took over a hold another Pod holds")

		// 4. And the producer the ATC admitted is the producer it now runs.
		result, err := newProcess().Wait(ctx)
		Expect(err).ToNot(HaveOccurred())
		Expect(result.ExitStatus).To(Equal(0))
		Expect(executor.count()).To(Equal(1))
	})

	It("never runs the command a second time when the transport loses its answer", func() {
		hold()
		executor.run = func(int) error {
			// The transport carried bytes and then broke: the command has
			// started talking, so nothing may run it again.
			return fmt.Errorf("unable to upgrade connection: the apiserver went away")
		}

		process := newProcess()
		process.execTransportLive.Store(true)
		_, err := process.Wait(ctx)
		Expect(err).To(MatchError(ErrExactOutcomeUnresolved))
		Expect(executor.count()).To(Equal(1),
			"the producer was executed again after its exact start was recorded")

		// And the ledger is not left claiming an outcome it does not have.
		classified, err := harness.Client.Classify(ctx, identity)
		Expect(err).ToNot(HaveOccurred())
		Expect(classified.Classification.Authoritative()).To(BeFalse())
	})

	It("reports the recorded outcome after a lost answer rather than re-invoking", func() {
		hold()

		// The first attempt runs and records its outcome.
		Expect(func() error {
			_, err := newProcess().Wait(ctx)

			return err
		}()).To(Succeed())
		Expect(executor.count()).To(Equal(1))

		// The second ATC attaches to the same identity. It asks the ledger
		// BEFORE launching anything, finds the outcome already there, and
		// reports it -- so the command is not run a second time and the
		// transport is never even dialled.
		executor.run = func(int) error {
			Fail("the producer was executed again after a durable outcome existed")

			return nil
		}
		result, err := newProcess().Wait(ctx)
		Expect(err).ToNot(HaveOccurred())
		Expect(result.ExitStatus).To(Equal(0))
		Expect(executor.count()).To(Equal(1),
			"the recovery attempt executed the command instead of reading the ledger")
	})

	It("reports the supervisor's own unresolved exit as unresolved, not as a failure", func() {
		hold()
		executor.run = func(int) error {
			return &ExecExitError{ExitCode: ExactUnresolvedExitCode}
		}

		_, err := newProcess().Wait(ctx)
		Expect(err).To(MatchError(ErrExactOutcomeUnresolved))

		// "We do not know" is not "it failed": nothing recorded an outcome, so
		// nothing downstream may release a hold or authorize cleanup.
		classified, err := harness.Client.Classify(ctx, identity)
		Expect(err).ToNot(HaveOccurred())
		Expect(classified.Classification.Authoritative()).To(BeFalse())
	})

	// A pod taken with its node kills the command, and the stream carries the
	// signal's exit out before the kubelet's word reaches the API server. The
	// node's daemon can still be up to acknowledge that exit: recorded, it
	// would be the command's failure for good, and its Run a failed one that
	// nothing admits again.
	Describe("an exit on a termination signal", func() {
		// changePodSoon changes the pause pod a moment after the command's
		// exit has left the transport.
		changePodSoonAfter := func(exit int, change func(*corev1.Pod)) {
			var late sync.WaitGroup
			DeferCleanup(late.Wait)
			executor.run = func(int) error {
				late.Add(1)
				go func() {
					defer GinkgoRecover()
					defer late.Done()
					time.Sleep(50 * time.Millisecond)
					pod, err := clientset.CoreV1().Pods("test-ns").Get(ctx, "capture-pod", metav1.GetOptions{})
					if apierrors.IsNotFound(err) {
						// The step already ended and released its pod.
						return
					}
					Expect(err).ToNot(HaveOccurred())
					change(pod)
					_, err = clientset.CoreV1().Pods("test-ns").Update(ctx, pod, metav1.UpdateOptions{})
					Expect(err).ToNot(HaveOccurred())
				}()
				return &ExecExitError{ExitCode: exit}
			}
		}
		changePodSoon := func(change func(*corev1.Pod)) { changePodSoonAfter(137, change) }

		// The kubelet accepted the exec: an exit came back on its stream.
		startedProcess := func() *execProcess {
			process := newProcess()
			process.execAccepted.Store(true)
			return process
		}

		recordedExit := func() (int, bool) {
			classified, err := harness.Client.Classify(ctx, identity)
			Expect(err).ToNot(HaveOccurred())
			if !classified.Classification.Authoritative() || classified.Acknowledgement == nil ||
				classified.Acknowledgement.Outcome == nil {
				return 0, false
			}
			return classified.Acknowledgement.Outcome.ExitCode, true
		}

		DescribeTable("is not recorded as the outcome when the pod says a moment later that it was being taken",
			func(taken func(*corev1.Pod)) {
				hold()
				changePodSoon(taken)

				_, err := startedProcess().Wait(ctx)
				Expect(err).To(MatchError(ErrExactOutcomeUnresolved))
				Expect(executor.count()).To(Equal(1), "the command was run again")

				_, recorded := recordedExit()
				Expect(recorded).To(BeFalse(),
					"the signal that took the pod was recorded as the command's own exit")
			},
			Entry("the kubelet's node shutdown, the pod still Running", nodeShutdownInFlight),
			Entry("the kubelet's node shutdown, the pod Failed", func(pod *corev1.Pod) {
				nodeShutdownInFlight(pod)
				pod.Status.Phase = corev1.PodFailed
			}),
			Entry("a deletion", func(pod *corev1.Pod) {
				deleting := metav1.Now()
				pod.DeletionTimestamp = &deleting
			}),
			Entry("an eviction that failed the pod", func(pod *corev1.Pod) {
				pod.Status.Phase = corev1.PodFailed
				pod.Status.Reason = "Evicted"
			}),
			// What a preempted node's pause pod showed on 2026-12-12: the pause
			// shell exits 0 on the kubelet's SIGTERM.
			Entry("the kubelet's termination, the pod Succeeded", func(pod *corev1.Pod) {
				pod.Status.Phase = corev1.PodSucceeded
				pod.Status.Conditions = []corev1.PodCondition{{
					Type: corev1.DisruptionTarget, Status: corev1.ConditionTrue, Reason: "TerminationByKubelet",
				}}
			}),
			Entry("a node shutdown that failed the pod, by its reason alone", func(pod *corev1.Pod) {
				pod.Status.Phase = corev1.PodFailed
				pod.Status.Reason = "NodeShutdown"
				pod.Status.Message = "Pod was terminated in response to imminent node shutdown."
			}),
		)

		It("is not recorded as the outcome when the pod has left the API", func() {
			hold()
			var late sync.WaitGroup
			DeferCleanup(late.Wait)
			executor.run = func(int) error {
				late.Add(1)
				go func() {
					defer GinkgoRecover()
					defer late.Done()
					time.Sleep(50 * time.Millisecond)
					Expect(clientset.CoreV1().Pods("test-ns").Delete(ctx, "capture-pod", metav1.DeleteOptions{})).To(Succeed())
				}()
				return &ExecExitError{ExitCode: 137}
			}

			_, err := startedProcess().Wait(ctx)
			Expect(err).To(MatchError(ErrExactOutcomeUnresolved))
			Expect(executor.count()).To(Equal(1), "the command was run again")
			_, recorded := recordedExit()
			Expect(recorded).To(BeFalse())
		})

		DescribeTable("is the command's own failure when nothing took the pod",
			func(exit int) {
				hold()
				executor.run = func(int) error { return &ExecExitError{ExitCode: exit} }

				result, err := startedProcess().Wait(ctx)
				Expect(err).ToNot(HaveOccurred())
				Expect(result.ExitStatus).To(Equal(exit))
				Expect(executor.count()).To(Equal(1))

				recorded, ok := recordedExit()
				Expect(ok).To(BeTrue(), "the command's own exit was left unrecorded")
				Expect(recorded).To(Equal(exit))
			},
			Entry("137", 137),
			Entry("143", 143),
		)

		// A pod that only ended says nothing took it. A container killed for
		// memory ends its pod Failed, and the runtime does not always say why:
		// on 2026-12-12 one such kill of seven read Error, not OOMKilled.
		DescribeTable("is the command's own failure when its pod ended and nothing says it was taken",
			func(exit int, phase corev1.PodPhase, reason string) {
				hold()
				changePodSoonAfter(exit, func(pod *corev1.Pod) {
					pod.Status.Phase = phase
					pod.Status.ContainerStatuses = []corev1.ContainerStatus{{
						Name: mainContainerName,
						State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{
							ExitCode: int32(exit), Reason: reason,
						}},
					}}
				})

				result, err := startedProcess().Wait(ctx)
				Expect(err).ToNot(HaveOccurred())
				Expect(result.ExitStatus).To(Equal(exit))
				Expect(executor.count()).To(Equal(1))

				recorded, ok := recordedExit()
				Expect(ok).To(BeTrue(), "a command that failed with its container was left with no outcome")
				Expect(recorded).To(Equal(exit))
			},
			Entry("137, Failed, the container's reason Error", 137, corev1.PodFailed, "Error"),
			Entry("137, Failed, the container's reason OOMKilled", 137, corev1.PodFailed, "OOMKilled"),
			Entry("143, Failed, the container's reason Error", 143, corev1.PodFailed, "Error"),
			Entry("137, Failed, no reason at all", 137, corev1.PodFailed, ""),
		)

		It("is not taken for a kill for memory when the pod was also being taken", func() {
			hold()
			changePodSoon(func(pod *corev1.Pod) {
				nodeShutdownInFlight(pod)
				pod.Status.Phase = corev1.PodFailed
				pod.Status.ContainerStatuses = []corev1.ContainerStatus{{
					Name: mainContainerName,
					State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{
						ExitCode: 137, Reason: "OOMKilled",
					}},
				}}
			})

			_, err := startedProcess().Wait(ctx)
			Expect(err).To(MatchError(ErrExactOutcomeUnresolved))
			_, recorded := recordedExit()
			Expect(recorded).To(BeFalse())
		})

		It("leaves an outcome the ledger already holds as it is", func() {
			hold()
			changePodSoon(nodeShutdownInFlight)
			lost := executor.run
			executor.run = func(attempt int) error {
				// Recorded by another reader of the command's journal while
				// this web's transport was still open.
				_, err := harness.Client.RecordOutcome(ctx, identity,
					executioncontrol.AcknowledgementFinish, executioncontrol.ExitOutcome{ExitCode: 0})
				Expect(err).ToNot(HaveOccurred())
				return lost(attempt)
			}

			result, err := startedProcess().Wait(ctx)
			Expect(err).ToNot(HaveOccurred())
			Expect(result.ExitStatus).To(Equal(0), "the transport's exit replaced the recorded outcome")
			Expect(executor.count()).To(Equal(1))

			recorded, ok := recordedExit()
			Expect(ok).To(BeTrue())
			Expect(recorded).To(Equal(0))
		})
	})

	It("runs the exact supervisor script for a controlled task and the ordinary one otherwise", func() {
		hold()
		container.containerSpec.Type = db.ContainerTypeTask
		process := newExecProcess("proc-sup", "capture-pod", clientset, container.config, container,
			executor, runtime.ProcessSpec{Path: "/bin/sh", Args: []string{"-c", "true"}},
			runtime.ProcessIO{Stdout: &bytes.Buffer{}, Stderr: &bytes.Buffer{}}, nil)
		_, err := process.Wait(ctx)
		Expect(err).ToNot(HaveOccurred())

		executor.mu.Lock()
		command := executor.calls[0]
		executor.mu.Unlock()
		Expect(command[2]).To(ContainSubstring("/start"),
			"a controlled execution ran under the ordinary supervisor, which relaunches a "+
				"command whose runner died")
	})

	// The stop/cleanup matrix. Every row is the SAME sequence -- classify,
	// observe, ask about cleanup -- against a
	// different nonexecuting state. Active interruption runs real processes in
	// Brine run-active-interruption.feature; this legacy transport has no journal.
	//
	// `wantStops` is the reviewer's F6: "classifies before it interrupts" was
	// the name of this table and not an assertion in it, so issuing the stop
	// whatever the classification left all nonexecuting rows green. It matters
	// because the daemon ACCEPTS a stop for a never-started execution -- only a
	// terminal one refuses -- and marks StopRequested on its record, so the
	// ATC's ordering is the only thing that keeps a producer from being told to
	// stop before it starts. What is counted is the CALL, at the one collaborator
	// that would receive it.
	DescribeTable("a source-preserving stop classifies before it interrupts, and destroys nothing",
		func(prepare func(), wantEligible bool, wantHeld bool, wantStops int) {
			hold()
			prepare()

			counted := &countingOutputControl{OutputControl: harness.Client}
			container.outputControls = staticOutputControls{control: counted}

			process := newProcess()
			Expect(process.admitWhenScheduled(ctx)()).To(Succeed())

			eligible, err := process.stopPreservingSource(ctx)
			Expect(err).ToNot(HaveOccurred())
			Expect(eligible).To(Equal(wantEligible))
			Expect(counted.stops).To(Equal(wantStops),
				"an execution that is not executing was interrupted anyway; the daemon accepts "+
					"that stop and records it, so the ordering here is the only guard")

			// Nothing was destroyed. The Pod is still there, and so is the
			// hold -- "source-preserving" is the name of the operation, and a
			// stop that removed either would be the other operation.
			_, err = clientset.CoreV1().Pods("test-ns").Get(ctx, "capture-pod", metav1.GetOptions{})
			Expect(err).ToNot(HaveOccurred(), "the stop deleted the producer's Pod")

			if wantHeld {
				Expect(heldOnNode()).To(Equal(string(outputplane.Held)),
					"the stop released the source hold")
			}

			// And it is idempotent: the same call again, same answer, and
			// still nothing destroyed. A stop whose response was lost is
			// repeated, not escalated.
			again, err := process.stopPreservingSource(ctx)
			Expect(err).ToNot(HaveOccurred())
			Expect(again).To(Equal(eligible))
		},
		Entry("never started: there is nothing to interrupt and nothing to destroy",
			func() {}, false, true, 0),
		Entry("naturally finished with its hold still open: cleanup stays withheld",
			func() {
				id := executioncontrol.Identity{ExecutionID: executionID, Fence: 1}
				_, err := harness.Client.RecordStart(context.Background(), id,
					executioncontrol.PodUID("dddddddd-dddd-4ddd-8ddd-dddddddddddd"), "proc-1")
				Expect(err).ToNot(HaveOccurred())
				_, err = harness.Client.RecordOutcome(context.Background(), id,
					executioncontrol.AcknowledgementFinish, executioncontrol.ExitOutcome{})
				Expect(err).ToNot(HaveOccurred())
			}, false, true, 0),
	)

	It("keeps an abandoned producer's Pod while its source is still held", func() {
		hold()

		// The step is abandoned mid-command: the context ends while the exec
		// is in flight, which is an abort or a timeout.
		abortable, abort := context.WithCancel(ctx)
		executor.run = func(int) error {
			abort()

			return fmt.Errorf("context canceled")
		}
		process := newProcess()
		process.container.containerSpec.Type = db.ContainerTypeTask
		_, _ = process.Wait(abortable)

		// The Pod is NOT deleted. Its source is held, so nothing about it is
		// disposable yet -- and today's unconditional delete would have taken
		// the workspace with it.
		_, err := clientset.CoreV1().Pods("test-ns").Get(ctx, "capture-pod", metav1.GetOptions{})
		Expect(err).ToNot(HaveOccurred(),
			"the abandoned Pod was deleted while its source was still held")
		Expect(process.exactCleanupEligible).To(BeFalse())
	})

	It("leaves a step that opted into nothing on its old path entirely", func() {
		// The control for every spec above. With no envelope the daemon is
		// never asked, the supervisor is the ordinary one, and the result is
		// the exit code the command gave.
		container.containerSpec.ExecutionControl = nil
		process := newProcess()
		result, err := process.Wait(ctx)
		Expect(err).ToNot(HaveOccurred())
		Expect(result.ExitStatus).To(Equal(0))
		Expect(process.exact).To(BeNil())

		classified, err := harness.Client.Classify(ctx, identity)
		Expect(err).ToNot(HaveOccurred())
		Expect(classified.Classification).To(Equal(executioncontrol.ClassificationNeverStarted),
			"an ordinary step reached the exact-execution ledger")
	})
})

// Run the generated supervisor only after its real stop script has completed.
// The stop precedes setsid, so this regression also executes on macOS without
// substituting a different supervisor or pretending that a stop is an outcome.
type stoppedSupervisorExecutor struct {
	mu            sync.Mutex
	commands      int
	stopDelivered chan struct{}
	stopOnce      sync.Once
}

func (executor *stoppedSupervisorExecutor) ExecInPod(ctx context.Context, _, _, _ string, command []string,
	stdin io.Reader, stdout, stderr io.Writer, _ bool, attrs ExecAttrs) error {
	// Never on the host: there PID 1 is not a pause shell (pause_pod_finish_guard_test.go).
	if IsPausePodFinish(command, attrs) {
		return nil
	}
	if attrs.Purpose == "step-command" {
		select {
		case <-executor.stopDelivered:
		case <-ctx.Done():
			return ctx.Err()
		}
		executor.mu.Lock()
		executor.commands++
		executor.mu.Unlock()
	}
	cmd := exec.CommandContext(ctx, command[0], command[1:]...)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = stdin, stdout, stderr
	if err := cmd.Run(); err != nil {
		if exit, ok := err.(*exec.ExitError); ok {
			return &ExecExitError{ExitCode: exit.ExitCode()}
		}
		return err
	}
	if attrs.Purpose == "exact-stop-request" {
		executor.stopOnce.Do(func() { close(executor.stopDelivered) })
	}
	return nil
}

func (executor *stoppedSupervisorExecutor) commandCount() int {
	executor.mu.Lock()
	defer executor.mu.Unlock()
	return executor.commands
}

// lateAnswerExecutor delivers the step command and loses its answer: the
// transport stays open until the stop grace has expired. When journal is set
// the delivered supervisor then runs to its exit journal on the "node", after
// the transport that would have carried its status is gone. Otherwise the
// delivery has claimed its start and has not exited: a command still running.
// Every other exec (the stop request, the outcome read) runs the real script
// on the host.
type lateAnswerExecutor struct {
	journal    bool
	dispatched func()
	commands   int
	state      string
}

func (executor *lateAnswerExecutor) ExecInPod(ctx context.Context, _, _, _ string, command []string,
	stdin io.Reader, stdout, stderr io.Writer, _ bool, attrs ExecAttrs) error {
	// Never on the host: there PID 1 is not a pause shell (pause_pod_finish_guard_test.go).
	if IsPausePodFinish(command, attrs) {
		return nil
	}
	if attrs.Purpose == "step-command" {
		executor.commands++
		if !executor.journal {
			if err := os.MkdirAll(executor.state, 0o700); err != nil {
				return err
			}
			if err := os.WriteFile(filepath.Join(executor.state, "start"), []byte("started\n"), 0o600); err != nil {
				return err
			}
		}
		executor.dispatched()
		<-ctx.Done()
		if executor.journal {
			_ = exec.Command(command[0], command[1:]...).Run()
		}
		return ctx.Err()
	}
	cmd := exec.CommandContext(ctx, command[0], command[1:]...)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = stdin, stdout, stderr
	if err := cmd.Run(); err != nil {
		if exit, ok := err.(*exec.ExitError); ok {
			return &ExecExitError{ExitCode: exit.ExitCode()}
		}
		return err
	}
	return nil
}

// restartedWebExecutor is a web that died with its task's exec stream open.
// Its one delivery journals what the exact supervisor would -- the claimed
// start, the runner's pid and a log -- and starts a runner on the host that
// journals exit 7 a moment later, then never answers. Every other exec runs
// the real script on the host. It does not run the supervisor itself, whose
// setsid a macOS host lacks.
type restartedWebExecutor struct {
	mu        sync.Mutex
	count     int
	state     string
	gone      chan struct{}
	delivered chan struct{}
}

func (executor *restartedWebExecutor) ExecInPod(ctx context.Context, _, _, _ string, command []string,
	stdin io.Reader, stdout, stderr io.Writer, _ bool, attrs ExecAttrs) error {
	// Never on the host: there PID 1 is not a pause shell (pause_pod_finish_guard_test.go).
	if IsPausePodFinish(command, attrs) {
		return nil
	}
	if attrs.Purpose == "step-command" {
		executor.mu.Lock()
		executor.count++
		first := executor.count == 1
		executor.mu.Unlock()
		if !first {
			return errors.New("the task was delivered again")
		}
		state := executor.state
		if err := os.MkdirAll(state, 0o700); err != nil {
			return err
		}
		if err := os.WriteFile(filepath.Join(state, "start"), []byte("started\n"), 0o600); err != nil {
			return err
		}
		runner := exec.Command("sh", "-c", `S="$1"; echo still running >>"$S/log"; sleep 2; echo 7 >"$S/exit.tmp" && mv "$S/exit.tmp" "$S/exit"`, "runner", state)
		if err := runner.Start(); err != nil {
			return err
		}
		go func() { _ = runner.Wait() }()
		if err := os.WriteFile(filepath.Join(state, "pid"), []byte(strconv.Itoa(runner.Process.Pid)+"\n"), 0o600); err != nil {
			return err
		}
		close(executor.delivered)
		select {
		case <-executor.gone:
		case <-ctx.Done():
		}
		return errors.New("the web went away")
	}
	cmd := exec.CommandContext(ctx, command[0], command[1:]...)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = stdin, stdout, stderr
	if err := cmd.Run(); err != nil {
		if exit, ok := err.(*exec.ExitError); ok {
			return &ExecExitError{ExitCode: exit.ExitCode()}
		}
		return err
	}
	return nil
}

func (executor *restartedWebExecutor) deliveries() int {
	executor.mu.Lock()
	defer executor.mu.Unlock()
	return executor.count
}

// The resource cancel script can run without procfs when it precedes dispatch:
// it creates the real cancellation marker and finds no PID to signal. The
// wrapper's matching exit is exercised by resource_process_test.go on Linux;
// here the transport reports that exit after checking the marker and context.
type stoppedResourceExecutor struct {
	commands      int
	stops         int
	state         string
	stopDelivered chan struct{}
}

func (executor *stoppedResourceExecutor) ExecInPod(ctx context.Context, _, _, _ string, command []string,
	_ io.Reader, _ io.Writer, _ io.Writer, _ bool, attrs ExecAttrs) error {
	switch attrs.Purpose {
	case "step-command":
		select {
		case <-executor.stopDelivered:
		case <-ctx.Done():
			return ctx.Err()
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		state := resourceStateDir(command)
		if state == "" || state != executor.state {
			return fmt.Errorf("cancel targeted a different resource invocation")
		}
		if _, err := os.Stat(state + "/cancel"); err != nil {
			return fmt.Errorf("resource dispatched without its cancellation marker: %w", err)
		}
		executor.commands++
		return &ExecExitError{ExitCode: 130}
	case "cancel-resource":
		executor.state = resourceStateDir(command)
		if output, err := exec.CommandContext(ctx, command[0], command[1:]...).CombinedOutput(); err != nil {
			return fmt.Errorf("writing resource cancellation marker: %w: %s", err, output)
		}
		executor.stops++
		close(executor.stopDelivered)
		return nil
	default:
		return fmt.Errorf("unexpected exec purpose %q", attrs.Purpose)
	}
}

// countingOutputControl is the real client with one call counted.
//
// It counts rather than answers: every operation still reaches the real daemon
// and the daemon's own refusals still apply, so a row that stops asserts an
// interruption that really happened. A double here would let the ordering be
// asserted against nothing.
type countingOutputControl struct {
	OutputControl
	stops int
}

func (counted *countingOutputControl) RequestStop(ctx context.Context,
	id executioncontrol.Identity) (executioncontrol.RequestSourcePreservingStopResult, error) {
	counted.stops++

	return counted.OutputControl.RequestStop(ctx, id)
}

// stallingOutputControl is the real client with one call that never answers
// until its caller gives up, as a daemon behind a partition does.
type stallingOutputControl struct {
	OutputControl
	stall string
}

func (stalled *stallingOutputControl) RecordOutcome(ctx context.Context, id executioncontrol.Identity,
	kind executioncontrol.AcknowledgementKind, outcome executioncontrol.ExitOutcome) (executioncontrol.Acknowledgement, error) {
	if stalled.stall == "outcome" {
		<-ctx.Done()
		return executioncontrol.Acknowledgement{}, ctx.Err()
	}
	return stalled.OutputControl.RecordOutcome(ctx, id, kind, outcome)
}

func (stalled *stallingOutputControl) Observe(ctx context.Context, id executioncontrol.Identity,
	wait time.Duration) (executioncontrol.ObserveFinishOrStopResult, error) {
	if stalled.stall == "observe" {
		<-ctx.Done()
		return executioncontrol.ObserveFinishOrStopResult{}, ctx.Err()
	}
	return stalled.OutputControl.Observe(ctx, id, wait)
}

// staticOutputControls is one node, one control, which is what a spec with one
// Pod has.
type staticOutputControls struct{ control OutputControl }

func (controls staticOutputControls) ForNode(context.Context, string) (OutputControl, error) {
	return controls.control, nil
}

// heldClassifier is a read of the output ledger with a fixed answer.
//
// The real one goes to the artifact daemon's classification route, and what it
// answers is pinned by cmd/artifact-daemon's own suite against a real ledger.
// What these specs are about is the two operations that ASK it: hijack and pause
// pod replacement have no execution identity of their own, so
// asking and refusing is all they can do, and whether they ask is the assertion.
type heldClassifier struct {
	class string
	err   error
	asked []string
}

func (classifier *heldClassifier) CaptureClass(_ context.Context, handle, _ string) (string, error) {
	classifier.asked = append(classifier.asked, handle)

	return classifier.class, classifier.err
}

var _ = Describe("Destructive operations over a capture-held source", func() {
	var (
		clientset  *fake.Clientset
		container  *Container
		classifier *heldClassifier
		ctx        context.Context
	)

	BeforeEach(func() {
		ctx = context.Background()
		clientset = fake.NewSimpleClientset(&corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{Name: "held-pod", Namespace: "test-ns"},
			Spec:       corev1.PodSpec{NodeName: "node-1"},
			Status:     corev1.PodStatus{Phase: corev1.PodFailed},
		})
		classifier = &heldClassifier{class: captureClassUnmanaged}

		config := NewConfig("test-ns", "")
		config.OutputPlaneEnabled = true
		container = &Container{
			handle:       "held-handle",
			podName:      "held-pod",
			metadata:     db.ContainerMetadata{Type: db.ContainerTypeTask},
			clientset:    clientset,
			config:       config,
			properties:   map[string]string{},
			captureClass: classifier,
		}
	})

	// The control first, and it is the regression the whole refusal must not
	// become: an ordinary terminal pause pod is still replaced. Without this
	// line, "a capture-held one is refused" would pass on a runtime that had
	// stopped replacing pause pods at all.
	It("replaces an ordinary terminal pause pod, and refuses to replace a capture-held one", func() {
		process := newExecProcess("proc", "held-pod", clientset, container.config, container,
			nil, runtime.ProcessSpec{Path: "/bin/sh"},
			runtime.ProcessIO{Stderr: &bytes.Buffer{}}, nil)

		Expect(container.refuseIfCaptureHeld(ctx, "recreating the pause pod")).To(Succeed())
		Expect(classifier.asked).To(ContainElement("held-handle"))

		classifier.class = captureClassHeld
		err := process.recreatePausePod(ctx, nil)
		Expect(err).To(HaveOccurred())
		Expect(err.Error()).To(ContainSubstring("durable output capture holds the source"))
		Expect(process.pausePodRecreated).To(BeFalse(),
			"a refused replacement still spent the one replacement this step gets")
	})

	// WHICH path the guard asks about, which is the completion pass's whole
	// point on this side.
	//
	// The step handle is the wrong question for a capture-selected step: the
	// producer's declared output is the capture's step directory, a SIBLING of
	// `steps/<handle>`, so a classifier asked about the handle correctly
	// answers `unmanaged` and the refusal never fires. It has to ask about the
	// directory the hold protects.
	//
	// The control is asserted first and it is the ordinary step: with no
	// capture on the spec there is no step directory, and the handle is still
	// the right question.
	It("asks the ledger about the capture step directory, and about the handle otherwise", func() {
		Expect(container.refuseIfCaptureHeld(ctx, "recreating the pause pod")).To(Succeed())
		Expect(classifier.asked).To(Equal([]string{"held-handle"}),
			"an ordinary step's guard stopped asking about its own step directory")

		container.containerSpec.ExecutionControl = admittedCapture()
		reserved := container.containerSpec.ExecutionControl.Capture.Directory()
		Expect(reserved).To(Equal(testCaptureKey().Directory()))

		classifier.class = captureClassHeld
		classifier.asked = nil
		err := container.refuseIfCaptureHeld(ctx, "recreating the pause pod")
		Expect(err).To(HaveOccurred())
		Expect(classifier.asked).To(ContainElement(reserved),
			"the guard asked about the step handle, which is a sibling of the directory the "+
				"hold protects; a classifier answering about it can only ever say unmanaged")
		Expect(classifier.asked).ToNot(ContainElement("held-handle"),
			"the guard asked BOTH, so a fix that added the step directory without dropping the "+
				"handle would still refuse an ordinary reused handle for the wrong reason")
	})

	// The hijack path, which is the ONE path that is hijack, and the one the
	// completion pass left with a vacuous guard.
	//
	// `LookupContainer` builds its Container with `runtime.ContainerSpec{}` --
	// there is no spec behind a lookup -- so the guard above fell through to
	// the handle, which is a sibling of the step directory, and the classifier
	// correctly answered `unmanaged`. A capture-enabled task loses post-completion
	// hijack, and it was being taken away from nobody.
	//
	// The Pod is where a looked-up container's facts live, so the step
	// directory is stamped on it as an annotation at build time and read back here. The
	// control is first: a looked-up container over an ORDINARY pod still asks
	// about its handle.
	It("asks the ledger about the step directory on the Pod when there is no spec", func() {
		looked := &Container{
			handle:       "held-handle",
			podName:      "held-pod",
			metadata:     db.ContainerMetadata{Type: db.ContainerTypeTask},
			clientset:    clientset,
			config:       container.config,
			properties:   map[string]string{},
			captureClass: classifier,
			lookedUp:     true,
		}

		// The control: an ordinary pod carries no step-directory annotation, so
		// the handle is still the right question.
		Expect(looked.refuseIfCaptureHeld(ctx, "hijacking the container")).To(Succeed())
		Expect(classifier.asked).To(Equal([]string{"held-handle"}))

		// The capture-selected pod says what it mounted -- and it says so
		// because PRODUCTION stamped it. The annotation is not written here:
		// a spec that writes the key it then reads pins the reader and leaves
		// the writer to nothing, which is what the Phase 4 round-2 review
		// found (M5: `buildPod` stamping nothing reddened no committed test).
		// The Pod below comes out of `Container.buildPod` and is created as
		// it stands.
		reserved := admittedCapture().Capture.Directory()
		Expect(reserved).To(Equal(testCaptureKey().Directory()))

		builder := &Container{
			handle:         "held-handle",
			podName:        "held-pod",
			workerName:     "worker-1",
			metadata:       db.ContainerMetadata{Type: db.ContainerTypeTask},
			containerSpec:  capturingSpec(admittedCapture()),
			config:         container.config,
			properties:     map[string]string{},
			storageBackend: NewDaemonSetBackend(container.config, nil, nil, nil),
		}
		built, err := builder.buildPod(runtime.ProcessSpec{Path: "/bin/sh"}, []string{"sh"}, nil)
		Expect(err).ToNot(HaveOccurred())
		Expect(built.Annotations).To(HaveKeyWithValue(captureStepAnnotation, reserved),
			"buildPod stamped no step directory, so a looked-up container has nothing to read "+
				"and the hijack refusal never fires")

		Expect(clientset.CoreV1().Pods("test-ns").Delete(ctx, "held-pod",
			metav1.DeleteOptions{})).To(Succeed())
		_, err = clientset.CoreV1().Pods("test-ns").Create(ctx, built, metav1.CreateOptions{})
		Expect(err).ToNot(HaveOccurred())

		classifier.class = captureClassHeld
		classifier.asked = nil
		err = looked.refuseIfCaptureHeld(ctx, "hijacking the container")
		Expect(err).To(HaveOccurred())
		Expect(err.Error()).To(ContainSubstring("loses post-completion hijack"))
		Expect(classifier.asked).To(ContainElement(reserved),
			"the hijack door asked about the handle, which a looked-up container is all it has; "+
				"a classifier answering about a sibling of the held directory can only say "+
				"unmanaged, so the hijack refusal never fires")
		Expect(classifier.asked).ToNot(ContainElement("held-handle"))
	})

	It("fails closed when the ledger cannot be read", func() {
		classifier.err = fmt.Errorf("the daemon is unreachable")
		err := container.refuseIfCaptureHeld(ctx, "recreating the pause pod")
		Expect(err).To(HaveOccurred())
		Expect(err.Error()).To(ContainSubstring("could not be read"))
	})

	// The ledger's rule is that only `unmanaged` permits a destructive or
	// write-capable operation. A sealed source is past its seal and still owed
	// its publication; an unavailable answer is the ledger saying it cannot
	// say. Refusing only `held` read both as "go ahead".
	DescribeTable("refuses every answer but unmanaged",
		func(class string) {
			classifier.class = class
			err := container.refuseIfCaptureHeld(ctx, "hijacking the container")
			Expect(err).To(HaveOccurred(), "a %q source was treated as destroyable", class)
			Expect(err.Error()).To(ContainSubstring(class))
		},
		Entry("held", captureClassHeld),
		Entry("sealed", "sealed"),
		Entry("unavailable", "unavailable"),
		Entry("an answer this runtime does not know", "reserved-for-later"),
		Entry("no answer at all", ""),
	)

	It("asks nothing at all when the output plane is off", func() {
		container.config.OutputPlaneEnabled = false
		Expect(container.refuseIfCaptureHeld(ctx, "recreating the pause pod")).To(Succeed())
		Expect(classifier.asked).To(BeEmpty(),
			"a deployment with no output plane asked a ledger that does not exist")
	})
})
