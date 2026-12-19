package jetbridge

// A step run again over an exact execution that has no live pause pod,
// against a real artifact daemon output plane.
//
// A web that restarts while a Run's step pod is being taken runs the step
// from the top. Its Attach finds no exit recorded on the pod and falls to Run,
// which meets the pod ended, or gone. Run used to make a pause pod there
// whatever the execution's ledger said. Over a pod still held by its graceful
// deletion the API refused the creation ("object is being deleted: pods ...
// already exists"), and that plain error ended the step in place of the
// unresolved outcome it had: the build finished errored for a reason of its
// own, and its Run published no interruption (ADR-0017; nlsim, 2026-12-18).
//
// The node's ledger decides, and Run asks it before it deletes or makes
// anything: an execution that started is never given a pod, and ends by what
// the ledger and the pod it ran in still say.

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"sync"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	apiruntime "k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"

	"github.com/concourse/concourse/atc/db"
	"github.com/concourse/concourse/atc/runtime"
	"github.com/concourse/concourse/hangar/executioncontrol"
)

// endedPodExecutor is the exec transport into a pod whose containers have
// ended: the kubelet refuses every exec.
type endedPodExecutor struct {
	mu       sync.Mutex
	purposes []string
}

func (executor *endedPodExecutor) ExecInPod(_ context.Context, _, _, _ string, _ []string,
	_ io.Reader, _, _ io.Writer, _ bool, attrs ExecAttrs) error {
	executor.mu.Lock()
	defer executor.mu.Unlock()
	executor.purposes = append(executor.purposes, attrs.Purpose)
	return errors.New(`unable to upgrade connection: container not found ("main")`)
}

func (executor *endedPodExecutor) asked() []string {
	executor.mu.Lock()
	defer executor.mu.Unlock()
	return append([]string(nil), executor.purposes...)
}

type unreachableOutputControls struct{}

func (unreachableOutputControls) ForNode(context.Context, string) (OutputControl, error) {
	return nil, errors.New("dial tcp 10.0.0.1:7780: connect: connection refused")
}

var _ = Describe("A step run again over an exact execution that has no live pause pod", func() {
	const leftUID = types.UID("eeeeeeee-eeee-4eee-8eee-eeeeeeeeeeee")

	var (
		ctx       context.Context
		harness   *outputDaemonHarness
		clientset *fake.Clientset
		executor  *endedPodExecutor
		container *Container
		identity  executioncontrol.Identity
		// kept is whether a deletion leaves the pod in the API, as the API
		// does while the kubelet has not confirmed a graceful deletion.
		kept bool
	)

	podActions := func(verb string) int {
		count := 0
		for _, action := range clientset.Actions() {
			if action.GetVerb() == verb && action.GetResource().Resource == "pods" {
				count++
			}
		}
		return count
	}

	// processIdentity is the one the first web recorded the start under.
	processIdentity := func() executioncontrol.ProcessIdentity {
		return newExecProcess(taskCommand.ID, container.podName, clientset, container.config, container,
			executor, taskCommand, quietIO(), nil).exactProcessIdentity()
	}

	admit := func() {
		_, err := harness.Client.Admit(ctx, executioncontrol.Envelope{
			ProtocolVersion: executioncontrol.ProtocolVersion,
			Identity:        identity,
			NodeUID:         executioncontrol.NodeUID(harnessNodeUID),
			Capability:      "base-capability",
		})
		Expect(err).NotTo(HaveOccurred())
	}

	// start is the web before this one recording the command's start in the
	// pod it left.
	start := func() {
		admit()
		_, err := harness.Client.RecordStart(ctx, identity, executioncontrol.PodUID(leftUID), processIdentity())
		Expect(err).NotTo(HaveOccurred())
	}

	// leave puts the pause pod the web before this one made in the API,
	// ended, with no exit recorded for its command.
	leave := func(status corev1.PodStatus, deleting bool) {
		noToken := false
		pod := &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Name: container.podName, Namespace: "test-ns", UID: leftUID,
				Labels: map[string]string{handleLabelKey: container.handle},
			},
			Spec: corev1.PodSpec{
				NodeName:                     "node-1",
				AutomountServiceAccountToken: &noToken,
				Containers:                   []corev1.Container{{Name: mainContainerName}},
			},
			Status: status,
		}
		if deleting {
			now := metav1.Now()
			grace := int64(30)
			pod.DeletionTimestamp, pod.DeletionGracePeriodSeconds = &now, &grace
		}
		Expect(clientset.Tracker().Add(pod)).To(Succeed())
	}

	leftPod := func() *corev1.Pod {
		pod, err := clientset.CoreV1().Pods("test-ns").Get(ctx, container.podName, metav1.GetOptions{})
		Expect(err).NotTo(HaveOccurred())
		return pod
	}

	BeforeEach(func() {
		ctx = context.Background()
		kept = false

		started, err := startOutputDaemon()
		Expect(err).NotTo(HaveOccurred())
		harness = started
		DeferCleanup(harness.Stop)

		// One identity per spec: the supervisor's journal is named after the
		// process and lives under the host's /tmp.
		identity = executioncontrol.Identity{
			ExecutionID: executioncontrol.ExecutionID(fmt.Sprintf("%08x-bbbb-4bbb-8bbb-%012x", os.Getpid(), GinkgoRandomSeed())),
			Fence:       1,
		}

		clientset = fake.NewSimpleClientset(&corev1.Node{
			ObjectMeta: metav1.ObjectMeta{Name: "node-1", UID: types.UID(harnessNodeUID)},
		})
		clientset.PrependReactor("delete", "pods", func(k8stesting.Action) (bool, apiruntime.Object, error) {
			return kept, nil, nil
		})

		executor = &endedPodExecutor{}
		container = resumedExecContainer(clientset, executor, db.ContainerTypeTask)
		container.containerSpec.ExecutionControl = &runtime.ExecutionControl{
			Version:    runtime.ExecutionControlVersion,
			Phase:      runtime.ControlPhaseAdmitted,
			Identity:   identity,
			Endpoint:   harness.Endpoint,
			Capability: "base-capability",
			Node:       &runtime.ExecutionNode{Name: "node-1", UID: executioncontrol.NodeUID(harnessNodeUID)},
		}
		container.outputControls = harness
		container.recordWitness = func(context.Context, executioncontrol.Acknowledgement) error { return nil }
	})

	DescribeTable("ends with the execution's outcome unresolved, and neither deletes the pod nor makes another",
		func(status corev1.PodStatus, deleting bool) {
			start()
			leave(status, deleting)
			kept = true

			process, err := runtime.AttachOrRun(ctx, container, taskCommand, quietIO())
			Expect(err).NotTo(HaveOccurred())
			_, err = process.Wait(ctx)
			Expect(err).To(MatchError(runtime.ErrExactOutcomeUnresolved))
			_, interrupted := runtime.InterruptionOf(err)
			Expect(interrupted).To(BeFalse(), "the runtime decided the execution was lost: %v", err)

			Expect(podActions("create")).To(BeZero(), "a pause pod was made for an execution that had started")
			Expect(podActions("delete")).To(BeZero(), "the pod the execution ran in was deleted")
			Expect(leftPod().UID).To(Equal(leftUID))
			Expect(executor.asked()).NotTo(ContainElement("step-command"), "the command was sent again")

			classified, err := harness.Client.Classify(ctx, identity)
			Expect(err).NotTo(HaveOccurred())
			Expect(classified.Classification).To(Equal(executioncontrol.ClassificationExecuting))
		},
		// What the nlsim rig met on 2026-12-18: the pause shell's trap exited 0
		// under the deletion's SIGTERM, and the kubelet had not yet confirmed.
		Entry("when it ended under a deletion the kubelet has not confirmed",
			corev1.PodStatus{Phase: corev1.PodSucceeded}, true),
		Entry("when it was evicted and nothing has deleted it",
			corev1.PodStatus{Phase: corev1.PodFailed, Reason: "Evicted"}, false),
	)

	It("ends by the outcome the node's ledger holds, when the command had ended before its pod", func() {
		start()
		_, err := harness.Client.RecordOutcome(ctx, identity, executioncontrol.AcknowledgementFinish,
			executioncontrol.ExitOutcome{ExitCode: 3})
		Expect(err).NotTo(HaveOccurred())
		leave(corev1.PodStatus{Phase: corev1.PodSucceeded}, true)
		kept = true

		process, err := runtime.AttachOrRun(ctx, container, taskCommand, quietIO())
		Expect(err).NotTo(HaveOccurred())
		result, err := process.Wait(ctx)
		Expect(err).NotTo(HaveOccurred())
		Expect(result.ExitStatus).To(Equal(3))
		Expect(podActions("create")).To(BeZero())
		Expect(podActions("delete")).To(BeZero())
	})

	It("is unresolved when the node's ledger cannot be asked, and touches no pod", func() {
		start()
		leave(corev1.PodStatus{Phase: corev1.PodSucceeded}, true)
		kept = true
		container.outputControls = unreachableOutputControls{}

		process, err := runtime.AttachOrRun(ctx, container, taskCommand, quietIO())
		if err == nil {
			_, err = process.Wait(ctx)
		}
		Expect(err).To(MatchError(runtime.ErrExactOutcomeUnresolved))
		Expect(podActions("create")).To(BeZero())
		Expect(podActions("delete")).To(BeZero())
	})

	It("ends unresolved when the pod it started in has gone, and makes no pod in its place", func() {
		start()

		process, err := runtime.AttachOrRun(ctx, container, taskCommand, quietIO())
		Expect(err).NotTo(HaveOccurred())
		_, err = process.Wait(ctx)
		Expect(err).To(MatchError(runtime.ErrExactOutcomeUnresolved))
		Expect(podActions("create")).To(BeZero(), "a pause pod was made for an execution that had started")
		Expect(executor.asked()).To(BeEmpty(), "something was sent to a pod that is not the one the execution started in")
	})

	It("ends by the outcome the node's ledger holds when the pod has gone", func() {
		start()
		_, err := harness.Client.RecordOutcome(ctx, identity, executioncontrol.AcknowledgementFinish,
			executioncontrol.ExitOutcome{ExitCode: 0})
		Expect(err).NotTo(HaveOccurred())

		process, err := runtime.AttachOrRun(ctx, container, taskCommand, quietIO())
		Expect(err).NotTo(HaveOccurred())
		result, err := process.Wait(ctx)
		Expect(err).NotTo(HaveOccurred())
		Expect(result.ExitStatus).To(Equal(0))
		Expect(podActions("create")).To(BeZero())
	})

	// The controls: an execution that never started is still given a pod.
	It("makes the pod of an execution that never started and has none", func() {
		admit()

		_, err := runtime.AttachOrRun(ctx, container, taskCommand, quietIO())
		Expect(err).NotTo(HaveOccurred())
		Expect(podActions("create")).To(Equal(1))
	})

	It("makes the pod of an execution its node was never asked to admit", func() {
		_, err := runtime.AttachOrRun(ctx, container, taskCommand, quietIO())
		Expect(err).NotTo(HaveOccurred())
		Expect(podActions("create")).To(Equal(1))
	})

	// In place of the one that died, once that one has left the API.
	It("replaces the pod of an execution that never started, once the pod being deleted has gone", func() {
		admit()
		leave(corev1.PodStatus{Phase: corev1.PodSucceeded}, true)
		clientset.PrependReactor("delete", "pods", func(action k8stesting.Action) (bool, apiruntime.Object, error) {
			// The kubelet confirms a little later.
			go func() {
				time.Sleep(700 * time.Millisecond)
				_ = clientset.Tracker().Delete(action.GetResource(), action.GetNamespace(), container.podName)
			}()
			return true, nil, nil
		})

		_, err := runtime.AttachOrRun(ctx, container, taskCommand, quietIO())
		Expect(err).NotTo(HaveOccurred())
		Expect(podActions("create")).To(Equal(1))
		Expect(leftPod().UID).NotTo(Equal(leftUID), "the dead pause pod was not replaced")
	})

	// An execution that never started is asked about the hold before its pod
	// is replaced: a held source is given no new pod, and the refusal is the
	// hold's own, not an unresolved outcome.
	It("refuses to replace the pod of an execution that never started while a capture holds its source", func() {
		admit()
		leave(corev1.PodStatus{Phase: corev1.PodFailed, Reason: "Evicted"}, false)
		container.config.OutputPlaneEnabled = true
		container.captureClass = &heldClassifier{class: captureClassHeld}

		_, err := runtime.AttachOrRun(ctx, container, taskCommand, quietIO())
		Expect(err).To(MatchError(ContainSubstring("durable output capture holds the source")))
		Expect(err).NotTo(MatchError(runtime.ErrExactOutcomeUnresolved))
		Expect(podActions("create")).To(BeZero())
		Expect(podActions("delete")).To(BeZero())
		Expect(leftPod().UID).To(Equal(leftUID))
	})
})
