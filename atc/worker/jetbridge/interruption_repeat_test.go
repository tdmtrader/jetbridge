package jetbridge_test

// A step run again after an interruption, on the exec step runtime, through
// the worker: the pause pod of the lost run is removed although its command
// had started, a new pause pod is made that keeps off the lost node, and the
// step's result is the new run's.

import (
	"bytes"
	"context"
	"errors"
	"io"
	"sync/atomic"
	"time"

	"code.cloudfoundry.org/lager/v3/lagerctx"
	"code.cloudfoundry.org/lager/v3/lagertest"
	"github.com/concourse/concourse/atc/db"
	"github.com/concourse/concourse/atc/runtime"
	"github.com/concourse/concourse/atc/worker/jetbridge"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	apiruntime "k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"
)

var _ = Describe("Running an interrupted step again on the exec runtime", func() {
	const (
		namespace = "test-namespace"
		handle    = "interrupted-handle"
	)

	var (
		ctx           context.Context
		fakeClientset *fake.Clientset
		executor      *fakeExecExecutor
		worker        *jetbridge.Worker
		podsCreated   atomic.Int32
		// fetchFails makes the next pod's fetch init fail: its inputs are
		// not there to fetch.
		fetchFails atomic.Bool
	)

	spec := func(repeat *runtime.Repeat) runtime.ContainerSpec {
		return runtime.ContainerSpec{
			TeamID:    1,
			Dir:       "/workdir",
			ImageSpec: runtime.ImageSpec{ImageURL: "docker:///busybox"},
			Repeat:    repeat,
		}
	}

	run := func(repeat *runtime.Repeat) (runtime.ProcessResult, error) {
		container, _, err := worker.FindOrCreateContainer(ctx, db.NewFixedHandleContainerOwner(handle),
			db.ContainerMetadata{Type: db.ContainerTypeTask}, spec(repeat), &noopDelegate{})
		if err != nil {
			return runtime.ProcessResult{}, err
		}
		process, err := runtime.AttachOrRun(ctx, container,
			runtime.ProcessSpec{ID: "task", Path: "/bin/sh", Args: []string{"-c", "make"}},
			runtime.ProcessIO{Stdout: new(bytes.Buffer), Stderr: new(bytes.Buffer)})
		if err != nil {
			return runtime.ProcessResult{}, err
		}
		return process.Wait(ctx)
	}

	BeforeEach(func() {
		ctx = lagerctx.NewContext(context.Background(), lagertest.NewTestLogger("repeat"))

		database := useJetbridgeDB()
		dbWorker, err := persistNamedWorker(database, "k8s-worker-1")
		Expect(err).NotTo(HaveOccurred())

		fakeClientset = fake.NewSimpleClientset()
		podsCreated.Store(0)
		fetchFails.Store(false)
		// Each pod comes up at once, on a node of its own.
		fakeClientset.PrependReactor("create", "pods", func(action k8stesting.Action) (bool, apiruntime.Object, error) {
			pod, ok := action.(k8stesting.CreateActionImpl).GetObject().(*corev1.Pod)
			if !ok {
				return false, nil, nil
			}
			n := podsCreated.Add(1)
			pod.UID = types.UID("pod-uid-" + []string{"", "first", "second", "third"}[n])
			pod.Spec.NodeName = []string{"", "node-1", "node-2", "node-3"}[n]
			pod.Status.Phase = corev1.PodRunning
			if fetchFails.Swap(false) {
				pod.Status.Phase = corev1.PodFailed
				pod.Status.InitContainerStatuses = []corev1.ContainerStatus{{
					Name: "fetch-inputs",
					State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{
						ExitCode: 1, Reason: "Error",
					}},
				}}
			}
			return false, nil, nil
		})

		cfg := jetbridge.NewConfig(namespace, "")
		cfg.PodStartupTimeout = 5 * time.Second
		cfg.PodSchedulingTimeout = 5 * time.Second

		executor = &fakeExecExecutor{}
		worker = jetbridge.NewWorker(dbWorker, fakeClientset, cfg, jetbridge.WorkerDeps{Executor: executor})

		// The first command is killed by its node's shutdown; every later one
		// exits 0.
		var commands atomic.Int32
		executor.setExecFuncIO(func(_ io.Reader, stdout, _ io.Writer) error {
			_, _ = io.WriteString(stdout, "building\n")
			if commands.Add(1) > 1 {
				return nil
			}
			pods := fakeClientset.CoreV1().Pods(namespace)
			pod, err := pods.Get(ctx, handle, metav1.GetOptions{})
			Expect(err).ToNot(HaveOccurred())
			pod.Status.Reason = "Terminated"
			pod.Status.Conditions = []corev1.PodCondition{{
				Type: corev1.DisruptionTarget, Status: corev1.ConditionTrue, Reason: "TerminationByKubelet",
			}}
			_, err = pods.UpdateStatus(ctx, pod, metav1.UpdateOptions{})
			Expect(err).ToNot(HaveOccurred())
			return &jetbridge.ExecExitError{ExitCode: 143}
		})
	})

	interruptFirstRun := func() {
		GinkgoHelper()
		_, err := run(nil)
		lost, ok := runtime.InterruptionOf(err)
		Expect(ok).To(BeTrue(), "the first run should end with an interruption, got %v", err)
		Expect(lost).To(Equal(runtime.Interruption{
			Reason: runtime.InterruptionNodeLost, Pod: handle, Node: "node-1", CommandStarted: true,
		}))
	}

	It("makes a new pause pod, off the lost node, and returns the second run's result", func() {
		interruptFirstRun()

		result, err := run(&runtime.Repeat{Number: 1, ID: "r1", LostNodes: []string{"node-1"}})
		Expect(err).ToNot(HaveOccurred())
		Expect(result.ExitStatus).To(Equal(0))

		Expect(podsCreated.Load()).To(BeEquivalentTo(2), "the repeat is a new pod")
		Expect(executor.callCount()).To(Equal(2), "the command is run again although it had started")

		pod, err := fakeClientset.CoreV1().Pods(namespace).Get(ctx, handle, metav1.GetOptions{})
		Expect(err).ToNot(HaveOccurred())
		Expect(string(pod.UID)).To(Equal("pod-uid-second"), "the lost run's pod is gone and the step's pod is the new one")
		Expect(pod.Labels).To(HaveKeyWithValue("concourse.ci/interruption-repeat", "1"))
		Expect(pod.Labels).To(HaveKeyWithValue("concourse.ci/interruption-repeat-id", "r1"))
		Expect(pod.Annotations).To(HaveKeyWithValue("concourse.ci/step-directory", handle+".repeat-r1"),
			"the repeat writes a step directory of its own")

		terms := pod.Spec.Affinity.NodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution.NodeSelectorTerms
		Expect(terms).ToNot(BeEmpty())
		for _, term := range terms {
			Expect(term.MatchFields).To(ContainElement(corev1.NodeSelectorRequirement{
				Key: "metadata.name", Operator: corev1.NodeSelectorOpNotIn, Values: []string{"node-1"},
			}))
		}
	})

	// On the exec runtime a pause pod that is only being deleted is already an
	// interruption, and its node may be running the command yet. With the pod
	// neither terminal nor gone, nothing is run, whether or not its Node
	// object is still there: deleting that object stops no machine.
	DescribeTable("is not run again beside a pod that has not ended, and the pod is not forced away",
		func(nodeObjectExists bool) {
			interruptFirstRun()
			if nodeObjectExists {
				_, err := fakeClientset.CoreV1().Nodes().Create(ctx, &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "node-1"}}, metav1.CreateOptions{})
				Expect(err).ToNot(HaveOccurred())
			}
			// The node does not answer: the deletion is recorded and never confirmed.
			var forced atomic.Int32
			fakeClientset.PrependReactor("delete", "pods", func(action k8stesting.Action) (bool, apiruntime.Object, error) {
				if grace := action.(k8stesting.DeleteActionImpl).DeleteOptions.GracePeriodSeconds; grace != nil && *grace == 0 {
					forced.Add(1)
				}
				return true, nil, nil
			})

			_, err := run(&runtime.Repeat{Number: 1, ID: "r1", LostNodes: []string{"node-1"}})
			Expect(errors.Is(err, runtime.ErrRepeatNotStarted)).To(BeTrue(), "got %v", err)
			Expect(errors.Is(err, runtime.ErrEarlierRunMayBeAlive)).To(BeTrue(), "got %v", err)
			Expect(err).To(MatchError(ContainSubstring("on node node-1, has not ended and has not left the API")))
			Expect(err).To(MatchError(ContainSubstring("may still be running the command")))

			Expect(forced.Load()).To(BeZero(), "the pod is never deleted with no grace")
			Expect(podsCreated.Load()).To(BeEquivalentTo(1), "no second pod is made")
			Expect(executor.callCount()).To(Equal(1), "only the first run's command ran")
		},
		Entry("on a node that still exists", true),
		Entry("on a node whose Node object was removed while the pod still reads Running", false),
	)

	// A step that is not run again (its repeats spent, or turned off by its
	// job) has no repeat after it to show the lost run dead, and its build
	// may be rerun. The error the run ended with carries the way to ask.
	Describe("a step that is not run again", func() {
		lose := func(repeat *runtime.Repeat) error {
			GinkgoHelper()
			_, err := run(repeat)
			_, ok := runtime.InterruptionOf(err)
			Expect(ok).To(BeTrue(), "the run should end with an interruption, got %v", err)
			return err
		}
		// The node does not answer: a deletion is recorded and never confirmed.
		neverConfirmed := func() *atomic.Int32 {
			var forced atomic.Int32
			fakeClientset.PrependReactor("delete", "pods", func(action k8stesting.Action) (bool, apiruntime.Object, error) {
				if grace := action.(k8stesting.DeleteActionImpl).DeleteOptions.GracePeriodSeconds; grace != nil && *grace == 0 {
					forced.Add(1)
				}
				return true, nil, nil
			})
			return &forced
		}
		podUID := func() string {
			pod, err := fakeClientset.CoreV1().Pods(namespace).Get(ctx, handle, metav1.GetOptions{})
			if apierrors.IsNotFound(err) {
				return ""
			}
			Expect(err).ToNot(HaveOccurred())
			return string(pod.UID)
		}

		It("has its lost pod deleted, and is dead once the pod has left the API", func() {
			lost := lose(nil)
			Expect(runtime.ConfirmLostRunDead(ctx, lost)).To(Succeed())
			Expect(podUID()).To(BeEmpty(), "the lost run's pod is gone")
			Expect(runtime.ConfirmLostRunDead(ctx, lost)).To(Succeed(), "asked again, there is nothing to wait for")
		})

		It("may be alive when its pod has not ended and does not leave the API, and the pod is not forced away", func() {
			lost := lose(nil)
			forced := neverConfirmed()

			err := runtime.ConfirmLostRunDead(ctx, lost)
			Expect(errors.Is(err, runtime.ErrEarlierRunMayBeAlive)).To(BeTrue(), "got %v", err)
			Expect(err).To(MatchError(ContainSubstring("on node node-1, has not ended and has not left the API")))
			Expect(forced.Load()).To(BeZero(), "the pod is never deleted with no grace")
			Expect(podUID()).To(Equal("pod-uid-first"), "the pod is left as it is")
			Expect(podsCreated.Load()).To(BeEquivalentTo(1), "nothing is made beside it")
		})

		It("is asked the same of a repeat's own lost pod, which a repeat's setup would leave", func() {
			// Every command is killed by its node's shutdown.
			executor.setExecFuncIO(func(_ io.Reader, _, _ io.Writer) error {
				pods := fakeClientset.CoreV1().Pods(namespace)
				pod, err := pods.Get(ctx, handle, metav1.GetOptions{})
				Expect(err).ToNot(HaveOccurred())
				pod.Status.Reason = "Terminated"
				pod.Status.Conditions = []corev1.PodCondition{{
					Type: corev1.DisruptionTarget, Status: corev1.ConditionTrue, Reason: "TerminationByKubelet",
				}}
				_, err = pods.UpdateStatus(ctx, pod, metav1.UpdateOptions{})
				Expect(err).ToNot(HaveOccurred())
				return &jetbridge.ExecExitError{ExitCode: 143}
			})
			lose(nil)
			lost := lose(&runtime.Repeat{Number: 1, ID: "r1", LostNodes: []string{"node-1"}})
			Expect(podUID()).To(Equal("pod-uid-second"))
			forced := neverConfirmed()

			err := runtime.ConfirmLostRunDead(ctx, lost)
			Expect(errors.Is(err, runtime.ErrEarlierRunMayBeAlive)).To(BeTrue(), "got %v", err)
			Expect(err).To(MatchError(ContainSubstring("on node node-2, has not ended and has not left the API")))
			Expect(forced.Load()).To(BeZero())
			Expect(podUID()).To(Equal("pod-uid-second"))
		})

		// The web that lost the step went away. The web that is finds the
		// lost pod, being deleted, with no repeat, and asks the same.
		It("is asked the same by a web that restarted and found the lost pod", func() {
			lose(nil)
			pods := fakeClientset.CoreV1().Pods(namespace)
			pod, err := pods.Get(ctx, handle, metav1.GetOptions{})
			Expect(err).ToNot(HaveOccurred())
			deleting := metav1.Now()
			pod.DeletionTimestamp = &deleting
			_, err = pods.Update(ctx, pod, metav1.UpdateOptions{})
			Expect(err).ToNot(HaveOccurred())
			forced := neverConfirmed()

			lost := lose(nil)
			Expect(podsCreated.Load()).To(BeEquivalentTo(1), "the web that restarted makes no pod")
			err = runtime.ConfirmLostRunDead(ctx, lost)
			Expect(errors.Is(err, runtime.ErrEarlierRunMayBeAlive)).To(BeTrue(), "got %v", err)
			Expect(forced.Load()).To(BeZero())
			Expect(podUID()).To(Equal("pod-uid-first"))
		})

		It("does not wait when the build is aborted", func() {
			lost := lose(nil)
			neverConfirmed()
			aborted, abort := context.WithCancel(ctx)
			abort()

			// It comes back at once, as a run that was not shown dead, and
			// without the cancellation in its chain: what drops a cancelled
			// step's error must keep this one.
			err := runtime.ConfirmLostRunDead(aborted, lost)
			Expect(errors.Is(err, runtime.ErrEarlierRunMayBeAlive)).To(BeTrue(), "got %v", err)
			Expect(errors.Is(err, context.Canceled)).To(BeFalse(), "got %v", err)
			Expect(err.Error()).To(ContainSubstring("context canceled"))
		})
	})

	It("says an input was lost when the new pod cannot fetch the step's inputs, and runs nothing", func() {
		interruptFirstRun()
		fetchFails.Store(true)

		_, err := run(&runtime.Repeat{Number: 1, ID: "r1", LostNodes: []string{"node-1"}})
		Expect(errors.Is(err, runtime.ErrInputLost)).To(BeTrue(), "got %v", err)
		Expect(executor.callCount()).To(Equal(1), "only the first run's command ran")
		Expect(podsCreated.Load()).To(BeEquivalentTo(2), "the pod whose fetch failed is not replaced")
	})

	It("without a repeat, finds the lost run's pod and makes no new one", func() {
		interruptFirstRun()

		// What a step run again without saying so gets: the old pod, whatever
		// state it is in. The repeat is what removes it.
		_, _, err := worker.FindOrCreateContainer(ctx, db.NewFixedHandleContainerOwner(handle),
			db.ContainerMetadata{Type: db.ContainerTypeTask}, spec(nil), &noopDelegate{})
		Expect(err).ToNot(HaveOccurred())
		pod, err := fakeClientset.CoreV1().Pods(namespace).Get(ctx, handle, metav1.GetOptions{})
		Expect(err).ToNot(HaveOccurred())
		Expect(string(pod.UID)).To(Equal("pod-uid-first"))
	})

	It("refuses to repeat an exact execution, and leaves its pod", func() {
		interruptFirstRun()

		exact := spec(&runtime.Repeat{Number: 1, ID: "r1", LostNodes: []string{"node-1"}})
		exact.ExecutionControl = &runtime.ExecutionControl{}
		_, _, err := worker.FindOrCreateContainer(ctx, db.NewFixedHandleContainerOwner(handle),
			db.ContainerMetadata{Type: db.ContainerTypeTask}, exact, &noopDelegate{})
		Expect(errors.Is(err, runtime.ErrNeverRepeated)).To(BeTrue(), "got %v", err)

		pod, err := fakeClientset.CoreV1().Pods(namespace).Get(ctx, handle, metav1.GetOptions{})
		Expect(apierrors.IsNotFound(err)).To(BeFalse())
		Expect(string(pod.UID)).To(Equal("pod-uid-first"))
	})
})
