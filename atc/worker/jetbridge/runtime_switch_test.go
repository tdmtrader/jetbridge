package jetbridge

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"sync"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	k8sruntime "k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"

	"github.com/concourse/concourse/atc/db"
	"github.com/concourse/concourse/atc/runtime"
	"github.com/concourse/concourse/hangar/executioncontrol"
)

// A step the other step runtime started is refused, and nothing is made,
// exec'd or deleted for it (runtime_switch.go). Each direction is one web on
// one runtime meeting what a web on the other left: a pause pod of the
// step's name, or a step Job of it with its pod.
var _ = Describe("a step in flight when the step runtime changes", func() {
	const (
		handle = "switched-handle"
		jobUID = types.UID("left-job-uid")
	)
	var (
		ctx       context.Context
		clientset *fake.Clientset
		executor  *countingExecutor
		harness   *outputDaemonHarness

		witnessMu sync.Mutex
		witnesses []executioncontrol.Acknowledgement
	)
	executionID := executioncontrol.ExecutionID(fmt.Sprintf("%08x-cccc-4ccc-8ccc-cccccccccccc", os.Getpid()))
	identity := executioncontrol.Identity{ExecutionID: executionID, Fence: 1}

	BeforeEach(func() {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(context.Background(), time.Minute)
		DeferCleanup(cancel)
		clientset = fake.NewSimpleClientset(&corev1.Node{
			ObjectMeta: metav1.ObjectMeta{Name: "node-1", UID: types.UID(harnessNodeUID)},
			Status:     corev1.NodeStatus{Addresses: []corev1.NodeAddress{{Type: corev1.NodeInternalIP, Address: "127.0.0.1"}}},
		})
		executor = &countingExecutor{}
		witnesses = nil
	})

	// web is a web on one step runtime with a step of one kind, exact or not.
	// The job web has no exec transport at all; the exec web's is counted.
	web := func(stepRuntime string, kind db.ContainerType, exact bool) *Container {
		config := jobRuntimeConfig()
		config.StepRuntime = stepRuntime
		spec := runtime.ContainerSpec{Type: kind, Dir: "/tmp/build/task", ImageSpec: runtime.ImageSpec{ImageURL: "docker:///busybox"}}
		if exact {
			spec.ExecutionControl = &runtime.ExecutionControl{
				Version: runtime.ExecutionControlVersion, Phase: runtime.ControlPhaseAdmitted,
				Identity: identity, Endpoint: harness.Endpoint, Capability: "base-capability",
			}
		}
		var transport PodExecutor
		if stepRuntime == StepRuntimeExec {
			transport = executor
		}
		metadata := db.ContainerMetadata{Type: kind, PipelineName: "p", JobName: "j", BuildName: "1", StepName: "s"}
		container := newContainer(handle, metadata, spec, nil, clientset, config, "worker", transport, nil, nil, stepPodIdentities{}, false, false)
		container.envelopes = NewStepEnvelopes()
		if exact {
			container.outputControls = staticOutputControls{control: harness.Client}
			container.recordWitness = func(_ context.Context, witness executioncontrol.Acknowledgement) error {
				witnessMu.Lock()
				defer witnessMu.Unlock()
				witnesses = append(witnesses, witness)
				return nil
			}
		}
		return container
	}

	// leavePausePod is what a web on the exec runtime left: the step's pause
	// pod, running on the node.
	leavePausePod := func(name string) executioncontrol.PodUID {
		pod := &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "test-ns", UID: "left-pause-pod-uid"},
			Spec:       corev1.PodSpec{NodeName: "node-1", Containers: []corev1.Container{{Name: mainContainerName}}},
			Status:     corev1.PodStatus{Phase: corev1.PodRunning},
		}
		_, err := clientset.CoreV1().Pods("test-ns").Create(ctx, pod, metav1.CreateOptions{})
		Expect(err).ToNot(HaveOccurred())
		return executioncontrol.PodUID(pod.UID)
	}
	// leaveStepJob is what a web on the job runtime left: the step's Job and
	// its running pod.
	leaveStepJob := func(name string) executioncontrol.PodUID {
		running := false
		job := &batchv1.Job{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "test-ns", UID: jobUID},
			Spec:       batchv1.JobSpec{Suspend: &running},
		}
		_, err := clientset.BatchV1().Jobs("test-ns").Create(ctx, job, metav1.CreateOptions{})
		Expect(err).ToNot(HaveOccurred())
		pod := &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{Name: name + "-abcde", Namespace: "test-ns", UID: "left-job-pod-uid",
				Labels: map[string]string{jobUIDLabelKey: string(jobUID)}},
			Spec:   corev1.PodSpec{NodeName: "node-1", Containers: []corev1.Container{{Name: mainContainerName}}},
			Status: corev1.PodStatus{Phase: corev1.PodRunning},
		}
		_, err = clientset.CoreV1().Pods("test-ns").Create(ctx, pod, metav1.CreateOptions{})
		Expect(err).ToNot(HaveOccurred())
		return executioncontrol.PodUID(pod.UID)
	}

	// attachOrRun is what the engine does with a step it finds in a build it
	// resumes: attach, and run when there is nothing to attach to.
	attachOrRun := func(container *Container) error {
		if _, err := container.Attach(ctx, handle, runtime.ProcessIO{}); err == nil {
			return errors.New("Attach answered for a step the other runtime started")
		}
		_, err := container.Run(ctx, runtime.ProcessSpec{ID: handle, Path: "/bin/sh", Args: []string{"-c", "true"}},
			runtime.ProcessIO{Stdout: &bytes.Buffer{}, Stderr: &bytes.Buffer{}})
		return err
	}
	// untouched is the cluster after the refusal: nothing written since the
	// leftover was made, and nothing exec'd.
	writesSince := func(mark int) []string {
		var writes []string
		for _, action := range clientset.Actions()[mark:] {
			switch action.GetVerb() {
			case "get", "list", "watch":
			default:
				writes = append(writes, action.GetVerb()+" "+action.GetResource().Resource)
			}
		}
		return writes
	}

	type direction struct {
		name            string
		thisWeb, madeBy string
		leave           func(name string) executioncontrol.PodUID
		// process is the process identity the other runtime's start names.
		process executioncontrol.ProcessIdentity
	}
	directions := []direction{
		{name: "exec to job", thisWeb: StepRuntimeJob, madeBy: StepRuntimeExec, leave: leavePausePod,
			process: executioncontrol.ProcessIdentity(supervisorIdentityPrefix + "/tmp/jb-exact-left")},
		{name: "job to exec", thisWeb: StepRuntimeExec, madeBy: StepRuntimeJob, leave: leaveStepJob,
			process: jobProcessIdentity(jobUID)},
	}

	for _, d := range directions {
		Describe(d.name, func() {
			for _, kind := range []db.ContainerType{db.ContainerTypeTask, db.ContainerTypeCheck, db.ContainerTypeGet, db.ContainerTypePut} {
				It(fmt.Sprintf("refuses an ordinary %s the %s runtime started, and makes nothing beside it", kind, d.madeBy), func() {
					container := web(d.thisWeb, kind, false)
					d.leave(container.podName)
					mark := len(clientset.Actions())

					err := attachOrRun(container)
					var refusal *otherRuntimeStepError
					Expect(errors.As(err, &refusal)).To(BeTrue(), "Run: %v", err)
					Expect(refusal.madeBy).To(Equal(d.madeBy))
					Expect(err).To(MatchError(ContainSubstring("rerun the build")))
					Expect(err).ToNot(MatchError(ErrExactOutcomeUnresolved))
					Expect(writesSince(mark)).To(BeEmpty())
					Expect(executor.calls.Load()).To(BeZero())
				})
			}

			Describe("an exact execution", func() {
				var (
					container *Container
					leftPod   executioncontrol.PodUID
					mark      int
				)
				setUp := func(kind db.ContainerType) {
					started, err := startOutputDaemon()
					Expect(err).ToNot(HaveOccurred())
					harness = started
					DeferCleanup(harness.Stop)
					container = web(d.thisWeb, kind, true)
					leftPod = d.leave(container.podName)
					_, err = harness.Client.Admit(ctx, executioncontrol.Envelope{
						ProtocolVersion: executioncontrol.ProtocolVersion, Identity: identity,
						NodeUID: executioncontrol.NodeUID(harnessNodeUID), Capability: "base-capability",
					})
					Expect(err).ToNot(HaveOccurred())
					mark = len(clientset.Actions())
				}
				refused := func() error {
					err := attachOrRun(container)
					var refusal *otherRuntimeStepError
					ExpectWithOffset(1, errors.As(err, &refusal)).To(BeTrue(), "Run: %v", err)
					ExpectWithOffset(1, refusal.madeBy).To(Equal(d.madeBy))
					ExpectWithOffset(1, writesSince(mark)).To(BeEmpty())
					ExpectWithOffset(1, executor.calls.Load()).To(BeZero())
					return err
				}
				classification := func() executioncontrol.Classification {
					classified, err := harness.Client.Classify(ctx, identity)
					ExpectWithOffset(1, err).ToNot(HaveOccurred())
					return classified.Classification
				}

				for _, kind := range []db.ContainerType{db.ContainerTypeTask, db.ContainerTypeCheck, db.ContainerTypeGet, db.ContainerTypePut} {
					It(fmt.Sprintf("leaves unresolved an exact %s whose command the %s runtime started", kind, d.madeBy), func() {
						setUp(kind)
						_, err := harness.Client.RecordStart(ctx, identity, leftPod, d.process)
						Expect(err).ToNot(HaveOccurred())

						Expect(refused()).To(MatchError(ErrExactOutcomeUnresolved))
						Expect(classification()).To(Equal(executioncontrol.ClassificationExecuting), "the refusal wrote to the ledger")
						Expect(witnesses).To(BeEmpty())
					})
				}

				It("says a never-started execution never started, and starts nothing", func() {
					setUp(db.ContainerTypeTask)

					err := refused()
					Expect(err).ToNot(MatchError(ErrExactOutcomeUnresolved))
					Expect(err).To(MatchError(ContainSubstring("never started")))
					Expect(classification()).To(Equal(executioncontrol.ClassificationNeverStarted))
				})

				It("retains in the Run an outcome the node already holds, so the execution is closed", func() {
					setUp(db.ContainerTypeTask)
					_, err := harness.Client.RecordStart(ctx, identity, leftPod, d.process)
					Expect(err).ToNot(HaveOccurred())
					outcome, err := harness.Client.RecordOutcome(ctx, identity, executioncontrol.AcknowledgementFinish, executioncontrol.ExitOutcome{ExitCode: 3})
					Expect(err).ToNot(HaveOccurred())

					err = refused()
					Expect(err).ToNot(MatchError(ErrExactOutcomeUnresolved))
					Expect(err).To(MatchError(ContainSubstring("exit 3")))
					Expect(witnesses).To(ConsistOf(outcome))
				})

				It("leaves unresolved an execution whose outcome the Run could not retain", func() {
					setUp(db.ContainerTypeTask)
					_, err := harness.Client.RecordStart(ctx, identity, leftPod, d.process)
					Expect(err).ToNot(HaveOccurred())
					_, err = harness.Client.RecordOutcome(ctx, identity, executioncontrol.AcknowledgementFinish, executioncontrol.ExitOutcome{ExitCode: 0})
					Expect(err).ToNot(HaveOccurred())
					container.recordWitness = func(context.Context, executioncontrol.Acknowledgement) error {
						return errors.New("the Run's database is unreachable")
					}

					Expect(refused()).To(MatchError(ErrExactOutcomeUnresolved))
				})

				It("leaves unresolved an execution whose node does not answer", func() {
					setUp(db.ContainerTypeTask)
					harness.Stop()

					Expect(refused()).To(MatchError(ErrExactOutcomeUnresolved))
				})
			})
		})
	}

	It("under job, refuses a pause pod in any phase, one being deleted included", func() {
		for _, phase := range []corev1.PodPhase{corev1.PodPending, corev1.PodSucceeded, corev1.PodFailed} {
			container := web(StepRuntimeJob, db.ContainerTypeTask, false)
			now := metav1.Now()
			pod := &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{Name: container.podName, Namespace: "test-ns", DeletionTimestamp: &now, Finalizers: []string{"test/held"}},
				Status:     corev1.PodStatus{Phase: phase},
			}
			_, err := clientset.CoreV1().Pods("test-ns").Create(ctx, pod, metav1.CreateOptions{})
			Expect(err).ToNot(HaveOccurred())

			var refusal *otherRuntimeStepError
			Expect(errors.As(attachOrRun(container), &refusal)).To(BeTrue(), "phase %s", phase)
			jobs, err := clientset.BatchV1().Jobs("test-ns").List(ctx, metav1.ListOptions{})
			Expect(err).ToNot(HaveOccurred())
			Expect(jobs.Items).To(BeEmpty())
			Expect(clientset.CoreV1().Pods("test-ns").Delete(ctx, container.podName, metav1.DeleteOptions{})).To(Succeed())
		}
	})

	It("under job, does not start a step while it cannot read whether a pause pod exists", func() {
		container := web(StepRuntimeJob, db.ContainerTypeTask, false)
		clientset.PrependReactor("get", "pods", func(k8stesting.Action) (bool, k8sruntime.Object, error) {
			return true, nil, apierrors.NewServiceUnavailable("the API server is away")
		})

		_, err := container.Run(ctx, runtime.ProcessSpec{Path: "/bin/sh"}, runtime.ProcessIO{})
		Expect(err).To(HaveOccurred())
		jobs, listErr := clientset.BatchV1().Jobs("test-ns").List(ctx, metav1.ListOptions{})
		Expect(listErr).ToNot(HaveOccurred())
		Expect(jobs.Items).To(BeEmpty())
	})

	It("under exec, refuses a step Job that has no pod yet", func() {
		container := web(StepRuntimeExec, db.ContainerTypeTask, false)
		suspended := true
		_, err := clientset.BatchV1().Jobs("test-ns").Create(ctx, &batchv1.Job{
			ObjectMeta: metav1.ObjectMeta{Name: container.podName, Namespace: "test-ns", UID: jobUID},
			Spec:       batchv1.JobSpec{Suspend: &suspended},
		}, metav1.CreateOptions{})
		Expect(err).ToNot(HaveOccurred())

		var refusal *otherRuntimeStepError
		Expect(errors.As(attachOrRun(container), &refusal)).To(BeTrue())
		pods, err := clientset.CoreV1().Pods("test-ns").List(ctx, metav1.ListOptions{})
		Expect(err).ToNot(HaveOccurred())
		Expect(pods.Items).To(BeEmpty())
	})

	It("under exec, is not refused by another step's Job", func() {
		container := web(StepRuntimeExec, db.ContainerTypeTask, false)
		leaveStepJob("another-step")

		_, err := container.Run(ctx, runtime.ProcessSpec{Path: "/bin/sh"}, runtime.ProcessIO{Stdout: &bytes.Buffer{}, Stderr: &bytes.Buffer{}})
		Expect(err).ToNot(HaveOccurred())
		_, err = clientset.CoreV1().Pods("test-ns").Get(ctx, container.podName, metav1.GetOptions{})
		Expect(err).ToNot(HaveOccurred(), "the step's pause pod was not made")
	})

	It("under exec, does not start a step while it cannot read whether a step Job exists", func() {
		container := web(StepRuntimeExec, db.ContainerTypeTask, false)
		clientset.PrependReactor("list", "jobs", func(k8stesting.Action) (bool, k8sruntime.Object, error) {
			return true, nil, apierrors.NewServiceUnavailable("the API server is away")
		})

		_, err := container.Run(ctx, runtime.ProcessSpec{Path: "/bin/sh"}, runtime.ProcessIO{})
		Expect(err).To(HaveOccurred())
		pods, listErr := clientset.CoreV1().Pods("test-ns").List(ctx, metav1.ListOptions{})
		Expect(listErr).ToNot(HaveOccurred())
		Expect(pods.Items).To(BeEmpty())
	})

	It("under exec, runs the step when its Role cannot list step Jobs: such a deployment made none", func() {
		container := web(StepRuntimeExec, db.ContainerTypeTask, false)
		clientset.PrependReactor("list", "jobs", func(k8stesting.Action) (bool, k8sruntime.Object, error) {
			return true, nil, apierrors.NewForbidden(schema.GroupResource{Group: "batch", Resource: "jobs"}, "", errors.New("no list"))
		})

		_, err := container.Run(ctx, runtime.ProcessSpec{Path: "/bin/sh"}, runtime.ProcessIO{Stdout: &bytes.Buffer{}, Stderr: &bytes.Buffer{}})
		Expect(err).ToNot(HaveOccurred())
		_, err = clientset.CoreV1().Pods("test-ns").Get(ctx, container.podName, metav1.GetOptions{})
		Expect(err).ToNot(HaveOccurred(), "the step's pause pod was not made")
	})
})
