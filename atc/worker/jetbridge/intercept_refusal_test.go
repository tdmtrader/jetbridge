package jetbridge_test

import (
	"context"

	"github.com/concourse/concourse/atc/db"
	"github.com/concourse/concourse/atc/runtime"
	"github.com/concourse/concourse/atc/worker/jetbridge"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes/fake"
)

// `fly intercept` reaches the runtime as a looked-up container's Run. Under
// the exec step runtime that execs the command into the step's pause pod.
// Under the job step runtime the web takes no intercept: the refusal is the
// worker's configuration speaking, so it is the same for every pod, with or
// without an exec transport, and nothing is exec'd.
var _ = Describe("Intercept refusal", func() {
	const namespace = "test-namespace"

	var (
		ctx       context.Context
		dbWorker  db.Worker
		clientset *fake.Clientset
		executor  *fakeExecExecutor
	)

	BeforeEach(func() {
		ctx = context.Background()
		var err error
		dbWorker, err = persistNamedWorker(useJetbridgeDB(), "k8s-worker-1")
		Expect(err).NotTo(HaveOccurred())
		clientset = fake.NewSimpleClientset()
		executor = &fakeExecExecutor{}
	})

	// lookedUp is the container the API's hijack handler is handed for a
	// handle the database records.
	lookedUp := func(stepRuntime string, deps jetbridge.WorkerDeps, handle string) runtime.Container {
		GinkgoHelper()
		creating, err := dbWorker.CreateContainer(
			db.NewFixedHandleContainerOwner(handle),
			db.ContainerMetadata{Type: db.ContainerTypeTask},
		)
		Expect(err).NotTo(HaveOccurred())
		_, err = creating.Created()
		Expect(err).NotTo(HaveOccurred())

		cfg := jetbridge.NewConfig(namespace, "")
		cfg.StepRuntime = stepRuntime
		container, found, err := jetbridge.NewWorker(dbWorker, clientset, cfg, deps).LookupContainer(ctx, handle)
		Expect(err).NotTo(HaveOccurred())
		Expect(found).To(BeTrue())
		return container
	}

	// runningPod is a live pod of the default step pod identity: one the exec
	// runtime's intercept execs into.
	runningPod := func(name string, labels map[string]string) {
		GinkgoHelper()
		noToken := false
		_, err := clientset.CoreV1().Pods(namespace).Create(ctx, &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace, Labels: labels},
			Spec:       corev1.PodSpec{AutomountServiceAccountToken: &noToken},
			Status:     corev1.PodStatus{Phase: corev1.PodRunning},
		}, metav1.CreateOptions{})
		Expect(err).NotTo(HaveOccurred())
	}

	// A pause pod is named for its container; with metadata this sparse that
	// is the handle.
	pausePod := func(handle string) {
		GinkgoHelper()
		runningPod(handle, map[string]string{"concourse.ci/handle": handle})
	}

	// A step Job is named for its container and its pod carries the Job's UID.
	stepJobPod := func(handle string) {
		GinkgoHelper()
		uid := "uid-of-" + handle
		_, err := clientset.BatchV1().Jobs(namespace).Create(ctx, &batchv1.Job{
			ObjectMeta: metav1.ObjectMeta{Name: handle, Namespace: namespace, UID: types.UID(uid)},
		}, metav1.CreateOptions{})
		Expect(err).NotTo(HaveOccurred())
		runningPod(handle+"-x7k2p", map[string]string{
			"concourse.ci/handle":                handle,
			"concourse.ci/runtime":               jetbridge.StepRuntimeJob,
			"batch.kubernetes.io/job-name":       handle,
			"batch.kubernetes.io/controller-uid": uid,
		})
	}

	expectJobRuntimeRefusal := func(err error, handle string) {
		GinkgoHelper()
		var refused runtime.InterceptRefusedError
		Expect(err).To(BeAssignableToTypeOf(refused))
		Expect(err).To(MatchError(Equal(
			`intercept refused for container "` + handle + `": this web runs steps under the job step runtime ` +
				"(--kubernetes-step-runtime=job), which starts no process in a step's pod for an intercept.\n" +
				"To debug the step, exec into its pod under your own Kubernetes permissions while the pod is still there:\n" +
				"  kubectl -n test-namespace get pods -l concourse.ci/handle=" + handle + "\n" +
				"  kubectl -n test-namespace exec -it <pod> -c main -- sh")))
	}

	run := func(container runtime.Container) error {
		_, err := container.Run(ctx, runtime.ProcessSpec{Path: "/bin/sh"}, runtime.ProcessIO{})
		return err
	}

	Context("under the job step runtime", func() {
		DescribeTable("refuses the intercept before Run is asked, refuses Run the same way, and execs nothing though an exec transport is wired",
			func(handle string, pod func(string)) {
				pod(handle)
				container := lookedUp(jetbridge.StepRuntimeJob, jetbridge.WorkerDeps{Executor: executor}, handle)

				expectJobRuntimeRefusal(container.InterceptRefusal(), handle)
				expectJobRuntimeRefusal(run(container), handle)
				Expect(executor.callCount()).To(BeZero())
			},
			Entry("into a running step Job's pod", "job-step", stepJobPod),
			Entry("into a pause pod left from before the switch to job", "left-over-pause", pausePod),
			Entry("into a container that has no pod", "no-pod", func(string) {}),
		)

		It("needs no exec transport to refuse: a web that holds none refuses the same way, and attaches to nothing", func() {
			pausePod("no-transport")
			container := lookedUp(jetbridge.StepRuntimeJob, jetbridge.WorkerDeps{}, "no-transport")

			expectJobRuntimeRefusal(container.InterceptRefusal(), "no-transport")
			expectJobRuntimeRefusal(run(container), "no-transport")
			// Nor is the pod attached to: with no transport that would watch
			// the pause pod as if this web had run a command in it.
			_, err := container.Attach(ctx, "no-transport", runtime.ProcessIO{})
			expectJobRuntimeRefusal(err, "no-transport")
		})

		It("stays within what the websocket dialer keeps of a refused handshake's body", func() {
			// fly reads the refusal from the handshake response, of which the
			// dialer keeps 1024 bytes. A handle is a UUID.
			container := lookedUp(jetbridge.StepRuntimeJob, jetbridge.WorkerDeps{}, "0f0b3e5c-6c1d-4c53-9a0e-1f1b7f6d2a11")

			Expect(len(container.InterceptRefusal().Error())).To(BeNumerically("<", 1024))
		})
	})

	Context("under the exec step runtime", func() {
		It("takes the intercept and execs it into the pause pod", func() {
			pausePod("exec-step")
			container := lookedUp(jetbridge.StepRuntimeExec, jetbridge.WorkerDeps{Executor: executor}, "exec-step")

			Expect(container.InterceptRefusal()).To(Succeed())
			process, err := container.Run(ctx, runtime.ProcessSpec{Path: "/bin/sh"}, runtime.ProcessIO{})
			Expect(err).NotTo(HaveOccurred())
			_, err = process.Wait(ctx)
			Expect(err).NotTo(HaveOccurred())
			Expect(executor.callCount()).To(Equal(1))
		})

		It("refuses on a worker with no exec transport, before Run is asked and in Run", func() {
			pausePod("exec-no-transport")
			container := lookedUp(jetbridge.StepRuntimeExec, jetbridge.WorkerDeps{}, "exec-no-transport")

			const refusal = `container "exec-no-transport" cannot be intercepted: worker "k8s-worker-1" has no exec transport configured`
			Expect(container.InterceptRefusal()).To(MatchError(refusal))
			Expect(run(container)).To(MatchError(refusal))
		})
	})
})
