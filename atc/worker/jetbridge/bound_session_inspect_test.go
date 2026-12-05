package jetbridge

import (
	"bytes"
	"context"
	"io"
	"sync/atomic"
	"time"

	"github.com/concourse/concourse/hangar/executioncontrol"
	"github.com/concourse/concourse/hangar/output"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	k8sruntime "k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"
)

// readyHelperExecutor is a pod executor that answers as the handoff helper
// does, runs nothing, and counts how often it was asked to.
type readyHelperExecutor struct{ execs atomic.Int32 }

func (e *readyHelperExecutor) ExecInPod(_ context.Context, _, _, _ string, _ []string, stdin io.Reader, stdout, _ io.Writer, _ bool, _ ExecAttrs) error {
	e.execs.Add(1)
	_, _ = io.Copy(io.Discard, stdin)
	_, err := io.WriteString(stdout, "{\"run_id\":7,\"status\":\"ready\"}\n")
	return err
}

// The exec transport's look before a Run's claim is spent, against a real
// node daemon's ledger. It refuses what the exec'd delivery refuses before it
// writes, and itself writes nothing: no pod is patched and nothing is exec'd.
// The delivery's own contract is brine/features/bound-session.feature.
var _ = Describe("a pause pod's credential session, inspected before its claim is spent", func() {
	const (
		sessionPod = "session"
		runID      = 7
		lifetime   = 90 * time.Second
	)
	identity := executioncontrol.Identity{ExecutionID: "dddddddd-dddd-4ddd-8ddd-dddddddddddd", Fence: 1}

	var (
		ctx       context.Context
		harness   *outputDaemonHarness
		clientset *fake.Clientset
		executor  *readyHelperExecutor
		source    *OutputSource
		transport *ExecCredentialTransport
		start     executioncontrol.Acknowledgement
		patches   atomic.Int32
	)

	writePod := func(change func(*corev1.Pod)) {
		pod, err := clientset.CoreV1().Pods("test-ns").Get(ctx, sessionPod, metav1.GetOptions{})
		Expect(err).ToNot(HaveOccurred())
		change(pod)
		_, err = clientset.CoreV1().Pods("test-ns").Update(ctx, pod, metav1.UpdateOptions{})
		Expect(err).ToNot(HaveOccurred())
	}
	preflight := func() error {
		return transport.PreflightCredential(ctx, "node-1", start, runID, lifetime)
	}
	deliver := func() error {
		return transport.DeliverCredential(ctx, "node-1", start, runID, lifetime, bytes.Clone(canaryCredential))
	}

	BeforeEach(func() {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(context.Background(), 30*time.Second)
		DeferCleanup(cancel)

		daemon, err := startOutputDaemon()
		Expect(err).ToNot(HaveOccurred())
		harness = daemon
		DeferCleanup(harness.Stop)

		pod := runningJobPod(sessionPod, "node-1")
		pod.Namespace = "test-ns"
		pod.ResourceVersion = "1"
		pod.Spec.RestartPolicy = corev1.RestartPolicyNever
		pod.Status.ContainerStatuses[0].ContainerID = "containerd://first"
		clientset = fake.NewSimpleClientset(&corev1.Node{
			ObjectMeta: metav1.ObjectMeta{Name: "node-1", UID: types.UID(harnessNodeUID)},
			Status:     corev1.NodeStatus{Addresses: []corev1.NodeAddress{{Type: corev1.NodeInternalIP, Address: "127.0.0.1"}}},
		}, pod)
		patches.Store(0)
		clientset.PrependReactor("patch", "pods", func(k8stesting.Action) (bool, k8sruntime.Object, error) {
			patches.Add(1)
			return false, nil, nil
		})

		executor = &readyHelperExecutor{}
		source = harnessOutputSource(harness, clientset)
		source.SetExecutor(executor)
		transport, err = NewExecCredentialTransport(source, "/usr/local/bin/worker", "/dev/shm/auth.sock")
		Expect(err).ToNot(HaveOccurred())

		_, err = harness.Client.Admit(ctx, executioncontrol.Envelope{
			ProtocolVersion: executioncontrol.ProtocolVersion, Identity: identity,
			NodeUID: executioncontrol.NodeUID(harnessNodeUID), Capability: "base-capability",
		})
		Expect(err).ToNot(HaveOccurred())
		start, err = harness.Client.RecordStart(ctx, identity, executioncontrol.PodUID("uid-"+sessionPod), "supervisor-v1:/tmp/jb-exact-session")
		Expect(err).ToNot(HaveOccurred())
	})

	It("passes for the start's live pod, having patched nothing and exec'd nothing", func() {
		Expect(preflight()).To(Succeed())
		Expect(patches.Load()).To(BeZero())
		Expect(executor.execs.Load()).To(BeZero())

		By("the delivery that follows still succeeding")
		Expect(deliver()).To(Succeed())
		Expect(executor.execs.Load()).To(Equal(int32(1)))
	})

	It("leaves the delivery to refuse a pod that changed after it passed", func() {
		Expect(preflight()).To(Succeed())
		writePod(func(pod *corev1.Pod) { pod.DeletionTimestamp = &metav1.Time{Time: time.Now()} })

		Expect(deliver()).To(MatchError(output.ErrUnresolved))
		Expect(patches.Load()).To(BeZero())
		Expect(executor.execs.Load()).To(BeZero())
	})

	DescribeTable("refuses what the delivery refuses, and neither patches nor execs",
		func(prepare func(), want error, replayed string) {
			prepare()

			By("the preflight refusing it, with the claim unspent")
			Expect(preflight()).To(MatchError(want))

			By("the delivery refusing it all the same")
			if replayed == "" {
				Expect(deliver()).To(MatchError(want))
			} else {
				// The delivery replays the start where the preflight reads
				// it, so here the refusal is the node's own.
				Expect(deliver()).To(MatchError(ContainSubstring(replayed)))
			}
			Expect(patches.Load()).To(BeZero())
			Expect(executor.execs.Load()).To(BeZero())
		},
		Entry("a web with no executor", func() { source.SetExecutor(nil) }, output.ErrIncomplete, ""),
		Entry("a replacement pod", func() {
			writePod(func(pod *corev1.Pod) { pod.UID = "uid-a-later-session" })
		}, output.ErrUnresolved, ""),
		Entry("a foreign pod witness", func() { start.PodUID = "uid-another-pod" }, output.ErrInvalidIdentity, "already started as uid-session"),
		Entry("a foreign node witness", func() { start.NodeUID = "another-node" }, output.ErrInvalidIdentity, ""),
		Entry("a completed execution", func() {
			_, err := harness.Client.RecordOutcome(ctx, identity, executioncontrol.AcknowledgementFinish, executioncontrol.ExitOutcome{ExitCode: 0})
			Expect(err).ToNot(HaveOccurred())
		}, output.ErrConflict, ""),
		Entry("a terminating pod", func() {
			writePod(func(pod *corev1.Pod) { pod.DeletionTimestamp = &metav1.Time{Time: time.Now()} })
		}, output.ErrUnresolved, ""),
		Entry("a restarted container", func() {
			writePod(func(pod *corev1.Pod) { pod.Status.ContainerStatuses[0].RestartCount = 1 })
		}, output.ErrUnresolved, ""),
		Entry("an expired lifetime", func() {
			writePod(func(pod *corev1.Pod) { pod.Status.StartTime = &metav1.Time{Time: time.Now().Add(-time.Hour)} })
		}, output.ErrConflict, ""),
	)
})
