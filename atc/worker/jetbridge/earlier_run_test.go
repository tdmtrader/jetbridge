package jetbridge

// What an earlier run of a step left, met where the runtime is about to make
// a pod or a Job for that step with no repeat in hand: a web that restarted,
// a check that reuses its container. Nothing is made beside a pod of an
// earlier run; the step ends with an interruption, and the repeat that
// follows disposes of the pod by the rule every repeat obeys. A run that may
// not be the step's first writes a step directory of its own.

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"

	"github.com/concourse/concourse/atc/db"
	"github.com/concourse/concourse/atc/runtime"
)

// resumedJobContainer is the container of a step a web before this one had:
// its row was found already created.
func resumedJobContainer(t *testing.T, clientset *fake.Clientset, kind db.ContainerType, spec runtime.ContainerSpec) *Container {
	t.Helper()
	container := jobRuntimeContainer(t, clientset, kind, spec)
	container.reused = true
	return container
}

// resumedExecContainer is the same on the exec step runtime.
func resumedExecContainer(clientset *fake.Clientset, executor PodExecutor, kind db.ContainerType) *Container {
	spec := runtime.ContainerSpec{Type: kind, Dir: "/d", ImageSpec: runtime.ImageSpec{ImageURL: "docker:///busybox"}}
	metadata := db.ContainerMetadata{Type: kind, PipelineName: "p", JobName: "j", BuildName: "1", StepName: "s"}
	return newContainer("step-handle", metadata, spec, nil, clientset, NewConfig("test-ns", ""), "worker",
		executor, nil, nil, stepPodIdentities{}, true, false)
}

// orphanedJobPod is the pod of a step Job that is gone: the Job was deleted
// on the way out of an interrupted Wait and its pod is still terminating.
func orphanedJobPod(container *Container, name string) *corev1.Pod {
	pod := runningJobPod(name, "node-1")
	pod.Namespace = "test-ns"
	pod.Labels = map[string]string{
		handleLabelKey: container.handle, jobNameLabelKey: container.podName,
		jobUIDLabelKey: "uid-of-the-job-that-went", runtimeLabelKey: StepRuntimeJob,
	}
	pod.Status.Conditions = []corev1.PodCondition{{Type: corev1.PodInitialized, Status: corev1.ConditionTrue}}
	deleting := metav1.Now()
	pod.DeletionTimestamp = &deleting
	return pod
}

func stepJobs(t *testing.T, clientset *fake.Clientset) []batchv1.Job {
	t.Helper()
	jobs, err := clientset.BatchV1().Jobs("test-ns").List(context.Background(), metav1.ListOptions{})
	if err != nil {
		t.Fatal(err)
	}
	return jobs.Items
}

// listsOfStepPods counts the lists of pods by the step's handle label.
func listsOfStepPods(clientset *fake.Clientset) int {
	lists := 0
	for _, action := range clientset.Actions() {
		list, ok := action.(k8stesting.ListAction)
		if ok && action.GetResource().Resource == "pods" && strings.Contains(list.GetListRestrictions().Labels.String(), handleLabelKey) {
			lists++
		}
	}
	return lists
}

var taskCommand = runtime.ProcessSpec{ID: "task", Path: "sh", Args: []string{"-c", "make"}}

func quietIO() runtime.ProcessIO {
	return runtime.ProcessIO{Stdout: &bytes.Buffer{}, Stderr: &bytes.Buffer{}}
}

// The hole this closes: an interrupted Wait deletes its Job on the way out.
// A web that restarts while the Job's pod is still terminating finds no Job,
// and made a new one beside a command that may still be running.
func TestARestartedWebMakesNoStepJobBesideAPodOfAnEarlierRunThatIsStillTerminating(t *testing.T) {
	ctx := context.Background()
	clientset := fake.NewSimpleClientset()
	podsMade := 0
	// The first Job's pod runs on a node that stops answering: deleted with
	// its Job, it stays there, terminating.
	jobControllerDouble(clientset, func(job *batchv1.Job) *corev1.Pod {
		podsMade++
		if job.UID == types.UID("uid-"+job.Name) {
			pod := runningJobPod("lost-pod", "node-1")
			pod.Status.Conditions = []corev1.PodCondition{{Type: corev1.PodInitialized, Status: corev1.ConditionTrue}}
			return pod
		}
		return terminatedJobPod(job.Name+"-beside", 0)
	}, podsLeftTerminating())

	// The web before this one runs the step, and its Wait is interrupted as
	// the web goes down: the Job is deleted on the way out.
	before := jobRuntimeContainer(t, clientset, db.ContainerTypeTask, runtime.ContainerSpec{Dir: "/tmp/build/task"})
	first, err := before.Run(ctx, taskCommand, quietIO())
	if err != nil {
		t.Fatalf("the first run: %v", err)
	}
	goingDown, stop := context.WithCancel(ctx)
	waited := make(chan error, 1)
	go func() {
		_, err := first.Wait(goingDown)
		waited <- err
	}()
	time.Sleep(50 * time.Millisecond)
	stop()
	select {
	case err := <-waited:
		if err == nil {
			t.Fatal("the interrupted Wait returned no error")
		}
	case <-time.After(30 * time.Second):
		t.Fatal("the interrupted Wait did not return")
	}
	if jobs := stepJobs(t, clientset); len(jobs) != 0 {
		t.Fatalf("the interrupted Wait left Job %q, want it deleted", jobs[0].Name)
	}
	left, err := clientset.CoreV1().Pods("test-ns").Get(ctx, "lost-pod", metav1.GetOptions{})
	if err != nil || left.DeletionTimestamp == nil {
		t.Fatalf("the first run's pod = (%v, %v), want it there and being deleted", left, err)
	}
	podsMade = 0

	// The web that restarted finds the step's container already made.
	container := resumedJobContainer(t, clientset, db.ContainerTypeTask, runtime.ContainerSpec{Dir: "/tmp/build/task"})

	started := time.Now()
	process, err := runtime.AttachOrRun(ctx, container, taskCommand, quietIO())
	if err == nil {
		_, err = process.Wait(ctx)
	}
	wantInterruption(t, runtime.ProcessResult{}, err, runtime.Interruption{
		Reason: runtime.InterruptionPodDeleted, Pod: "lost-pod", Node: "node-1", CommandStarted: true,
	})
	if waited := time.Since(started); waited >= interruptedRunGrace {
		t.Errorf("the step waited %s to say so; the wait is the repeat's", waited)
	}
	if podsMade != 0 {
		t.Errorf("%d pods were made beside the earlier run's", podsMade)
	}
	if jobs := stepJobs(t, clientset); len(jobs) != 0 {
		t.Errorf("a Job %q is left, want none: the suspended Job is deleted again", jobs[0].Name)
	}
	if _, err := clientset.CoreV1().Pods("test-ns").Get(ctx, "lost-pod", metav1.GetOptions{}); err != nil {
		t.Errorf("the earlier run's pod: %v, want it left as it is", err)
	}
	// The interruption carries the way to show that run dead.
	var confirmer runtime.LostRunConfirmer
	if !errors.As(err, &confirmer) {
		t.Errorf("the interruption %T carries no way to show the earlier run dead", err)
	}

	// The repeat that follows waits for the pod as every repeat does, and
	// runs once Kubernetes has removed it.
	go func() {
		time.Sleep(interruptedRunGrace / 3)
		_ = clientset.Tracker().Delete(schema.GroupVersionResource{Version: "v1", Resource: "pods"}, "test-ns", "lost-pod")
	}()
	again := resumedJobContainer(t, clientset, db.ContainerTypeTask, runtime.ContainerSpec{
		Dir: "/tmp/build/task", Repeat: repeatOf(1, "node-1"),
	})
	if err := again.prepareRepeat(ctx); err != nil {
		t.Fatalf("prepareRepeat: %v", err)
	}
	process, err = runtime.AttachOrRun(ctx, again, taskCommand, quietIO())
	if err != nil {
		t.Fatalf("the repeat: %v", err)
	}
	if result, err := process.Wait(ctx); err != nil || result.ExitStatus != 0 {
		t.Fatalf("the repeat = (exit %d, %v), want exit 0", result.ExitStatus, err)
	}
	if podsMade != 1 {
		t.Errorf("%d pods were made, want the repeat's one", podsMade)
	}
}

// The repeat that follows is refused while the pod neither ends nor leaves
// the API, as any repeat is.
func TestTheRepeatAfterARestartIsRefusedWhileTheEarlierPodMayBeAlive(t *testing.T) {
	ctx := context.Background()
	clientset := fake.NewSimpleClientset(readyNode("node-1", nil), readyNode("node-2", nil))
	jobControllerDouble(clientset, func(job *batchv1.Job) *corev1.Pod { return terminatedJobPod(job.Name+"-beside", 0) })
	first := resumedJobContainer(t, clientset, db.ContainerTypeTask, runtime.ContainerSpec{Dir: "/d"})
	if _, err := clientset.CoreV1().Pods("test-ns").Create(ctx, orphanedJobPod(first, "lost-pod"), metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	again := resumedJobContainer(t, clientset, db.ContainerTypeTask, runtime.ContainerSpec{Dir: "/d", Repeat: repeatOf(1, "node-1")})
	err := again.prepareRepeat(ctx)
	if !errors.Is(err, runtime.ErrRepeatNotStarted) || !errors.Is(err, runtime.ErrEarlierRunMayBeAlive) {
		t.Fatalf("prepareRepeat = %v, want a repeat not started beside a run that may be alive", err)
	}
}

// A pod of the step that carries only the step's handle is one the web finds
// too: the pause pod an exec step runtime left, met by a web that now runs
// steps as Jobs. A repeat disposes of it like any other earlier run.
func TestARepeatDisposesOfEveryPodThatCarriesTheStepsHandle(t *testing.T) {
	ctx := context.Background()
	clientset := fake.NewSimpleClientset(readyNode("node-1", nil), readyNode("node-2", nil))
	container := resumedJobContainer(t, clientset, db.ContainerTypeTask, runtime.ContainerSpec{Dir: "/d", Repeat: repeatOf(1, "node-1")})
	pause := runningPausePod()
	pause.Name = "a-pod-of-another-name"
	pause.Labels = map[string]string{handleLabelKey: container.handle}
	if _, err := clientset.CoreV1().Pods("test-ns").Create(ctx, pause, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	// Its kubelet confirms the deletion at once.
	if err := container.prepareRepeat(ctx); err != nil {
		t.Fatalf("prepareRepeat: %v", err)
	}
	if _, err := clientset.CoreV1().Pods("test-ns").Get(ctx, pause.Name, metav1.GetOptions{}); !apierrors.IsNotFound(err) {
		t.Errorf("the pod that carries the step's handle is still there (%v): the repeat would run beside it", err)
	}
}

// A first run asks nothing: its handle is new, so no pod can carry it.
func TestAFirstRunListsNoPodsAndWritesTheFirstRunsDirectory(t *testing.T) {
	ctx := context.Background()
	for _, test := range []struct {
		name      string
		container func(*fake.Clientset) *Container
	}{
		{"job step runtime", func(clientset *fake.Clientset) *Container {
			jobControllerDouble(clientset, func(job *batchv1.Job) *corev1.Pod { return terminatedJobPod(job.Name+"-abcde", 0) })
			return jobRuntimeContainer(t, clientset, db.ContainerTypeTask, runtime.ContainerSpec{Dir: "/d"})
		}},
		{"exec step runtime", func(clientset *fake.Clientset) *Container {
			container := resumedExecContainer(clientset, &destroyingExecutor{}, db.ContainerTypeTask)
			container.reused = false
			return container
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			clientset := fake.NewSimpleClientset()
			container := test.container(clientset)
			if _, err := runtime.AttachOrRun(ctx, container, taskCommand, quietIO()); err != nil {
				t.Fatalf("the first run: %v", err)
			}
			if lists := listsOfStepPods(clientset); lists != 0 {
				t.Errorf("a first run listed the step's pods %d times, want none", lists)
			}
			if got := container.stepDirectory(); got != "step-handle" {
				t.Errorf("a first run writes steps/%s, want steps/step-handle", got)
			}
			if annotations := madeAnnotations(t, clientset, container); annotations[stepDirectoryAnnotation] != "" {
				t.Errorf("a first run's pod names a step directory, %q", annotations[stepDirectoryAnnotation])
			}
		})
	}
}

// madeAnnotations are the annotations of the Job or pause pod the container made.
func madeAnnotations(t *testing.T, clientset *fake.Clientset, container *Container) map[string]string {
	t.Helper()
	ctx := context.Background()
	if container.jobRuntime() {
		job, err := clientset.BatchV1().Jobs("test-ns").Get(ctx, container.podName, metav1.GetOptions{})
		if err != nil {
			t.Fatalf("reading the step Job: %v", err)
		}
		return job.Spec.Template.Annotations
	}
	pod, err := clientset.CoreV1().Pods("test-ns").Get(ctx, container.podName, metav1.GetOptions{})
	if err != nil {
		t.Fatalf("reading the pause pod: %v", err)
	}
	return pod.Annotations
}

// The second hole: a web that restarts and finds nothing of the step makes a
// pod that wrote steps/<handle> again. Where the run before it left a partial
// steps/<handle> on another node, a later step on that node read it. Such a
// run now writes a directory of its own; a check, whose directory no later
// step reads and whose container every check of the resource reuses, does not.
func TestARunThatMayNotBeTheFirstWritesAStepDirectoryOfItsOwn(t *testing.T) {
	ctx := context.Background()
	ownDirectory := func(t *testing.T, container *Container, directory string) {
		t.Helper()
		if !isRepeatStepDirectory(container.handle, directory) {
			t.Fatalf("the run writes steps/%s, want a directory of its own beside steps/%s", directory, container.handle)
		}
	}
	t.Run("job step runtime", func(t *testing.T) {
		clientset := fake.NewSimpleClientset()
		jobControllerDouble(clientset, func(job *batchv1.Job) *corev1.Pod { return terminatedJobPod(job.Name+"-abcde", 0) })
		container := resumedJobContainer(t, clientset, db.ContainerTypeGet, runtime.ContainerSpec{Dir: "/d"})
		if _, err := runtime.AttachOrRun(ctx, container, taskCommand, quietIO()); err != nil {
			t.Fatalf("run: %v", err)
		}
		directory := madeAnnotations(t, clientset, container)[stepDirectoryAnnotation]
		ownDirectory(t, container, directory)
		if got := container.stepDirectory(); got != directory {
			t.Errorf("the step's outputs are filed under steps/%s, its pod writes steps/%s", got, directory)
		}
		job, _ := clientset.BatchV1().Jobs("test-ns").Get(ctx, container.podName, metav1.GetOptions{})
		answer := ""
		for _, volume := range job.Spec.Template.Spec.Volumes {
			if volume.Name == answerVolumeName {
				answer = volume.HostPath.Path
			}
		}
		if want := "/var/concourse/artifacts/steps/" + directory + "/answer"; answer != want {
			t.Errorf("the answer directory is %q, want %q", answer, want)
		}
		if lists := listsOfStepPods(clientset); lists != 1 {
			t.Errorf("the step's pods were listed %d times, want once", lists)
		}
	})
	t.Run("exec step runtime", func(t *testing.T) {
		clientset := fake.NewSimpleClientset()
		container := resumedExecContainer(clientset, &destroyingExecutor{}, db.ContainerTypeTask)
		if _, err := runtime.AttachOrRun(ctx, container, taskCommand, quietIO()); err != nil {
			t.Fatalf("run: %v", err)
		}
		ownDirectory(t, container, madeAnnotations(t, clientset, container)[stepDirectoryAnnotation])
	})
	t.Run("two such runs write two directories", func(t *testing.T) {
		directories := map[string]bool{}
		for range 2 {
			clientset := fake.NewSimpleClientset()
			container := resumedExecContainer(clientset, &destroyingExecutor{}, db.ContainerTypeTask)
			if _, err := runtime.AttachOrRun(ctx, container, taskCommand, quietIO()); err != nil {
				t.Fatalf("run: %v", err)
			}
			directories[container.stepDirectory()] = true
		}
		if len(directories) != 2 {
			t.Errorf("two runs wrote %v", directories)
		}
	})
	t.Run("a check keeps the directory its container has", func(t *testing.T) {
		clientset := fake.NewSimpleClientset()
		jobControllerDouble(clientset, func(job *batchv1.Job) *corev1.Pod { return terminatedJobPod(job.Name+"-abcde", 0) })
		container := resumedJobContainer(t, clientset, db.ContainerTypeCheck, runtime.ContainerSpec{Dir: "/d"})
		if _, err := container.Run(ctx, taskCommand, quietIO()); err != nil {
			t.Fatalf("run: %v", err)
		}
		if got := madeAnnotations(t, clientset, container)[stepDirectoryAnnotation]; got != "" {
			t.Errorf("a check's pod names the step directory %q", got)
		}
	})
	t.Run("a Job found running is followed, and its directory with it", func(t *testing.T) {
		clientset := fake.NewSimpleClientset()
		jobControllerDouble(clientset, func(job *batchv1.Job) *corev1.Pod { return runningJobPod(job.Name+"-abcde", "node-1") })
		before := jobRuntimeContainer(t, clientset, db.ContainerTypeTask, runtime.ContainerSpec{Dir: "/d"})
		if _, err := runtime.AttachOrRun(ctx, before, taskCommand, quietIO()); err != nil {
			t.Fatalf("the web before: %v", err)
		}
		after := resumedJobContainer(t, clientset, db.ContainerTypeTask, runtime.ContainerSpec{Dir: "/d"})
		if _, err := runtime.AttachOrRun(ctx, after, taskCommand, quietIO()); err != nil {
			t.Fatalf("the web after: %v", err)
		}
		if got := after.stepDirectory(); got != "step-handle" {
			t.Errorf("the web that follows a first run's Job files its outputs under steps/%s, want steps/step-handle", got)
		}
	})
}

// A check reuses its container: the Job of the check before it is there,
// finished, and is replaced. A pod of an earlier check that is still
// terminating (a check that timed out on a node that stopped answering) is
// not run beside.
func TestACheckIsNotRunBesideATerminatingPodOfAnEarlierCheck(t *testing.T) {
	ctx := context.Background()
	clientset := fake.NewSimpleClientset()
	podsMade := 0
	jobControllerDouble(clientset, func(job *batchv1.Job) *corev1.Pod {
		podsMade++
		return terminatedJobPod(job.Name+"-beside", 0)
	})
	container := resumedJobContainer(t, clientset, db.ContainerTypeCheck, runtime.ContainerSpec{Dir: "/d"})
	if _, err := clientset.CoreV1().Pods("test-ns").Create(ctx, orphanedJobPod(container, "lost-pod"), metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	_, err := container.Run(ctx, taskCommand, quietIO())
	if _, ok := runtime.InterruptionOf(err); !ok {
		t.Fatalf("Run = %v, want an interruption", err)
	}
	if podsMade != 0 {
		t.Errorf("%d pods were made beside the earlier check's", podsMade)
	}
}

// A pod of an earlier run that is terminal and was not lost is no run that
// may be alive and no lost run: the Job is made, as before.
func TestAFinishedPodOfAnEarlierRunStopsNothing(t *testing.T) {
	ctx := context.Background()
	clientset := fake.NewSimpleClientset()
	jobControllerDouble(clientset, func(job *batchv1.Job) *corev1.Pod { return terminatedJobPod(job.Name+"-abcde", 0) })
	container := resumedJobContainer(t, clientset, db.ContainerTypeCheck, runtime.ContainerSpec{Dir: "/d"})
	finished := terminatedJobPod("finished-pod", 0)
	finished.Namespace = "test-ns"
	finished.Labels = map[string]string{handleLabelKey: container.handle, jobUIDLabelKey: "uid-of-the-job-that-went"}
	if _, err := clientset.CoreV1().Pods("test-ns").Create(ctx, finished, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	if _, err := container.Run(ctx, taskCommand, quietIO()); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if jobs := stepJobs(t, clientset); len(jobs) != 1 {
		t.Fatalf("%d Jobs are there, want the check's one", len(jobs))
	}
}

// A lost run's pod that is terminal is known dead, and is still a lost run:
// the step ends with its interruption, so the run that follows is a repeat,
// counted and kept off that node.
func TestATerminalPodOfALostRunIsAnInterruptionNotANewRun(t *testing.T) {
	ctx := context.Background()
	clientset := fake.NewSimpleClientset()
	jobControllerDouble(clientset, func(job *batchv1.Job) *corev1.Pod { return terminatedJobPod(job.Name+"-beside", 0) })
	container := resumedJobContainer(t, clientset, db.ContainerTypeTask, runtime.ContainerSpec{Dir: "/d"})
	lost := orphanedJobPod(container, "lost-pod")
	lost.DeletionTimestamp = nil
	lost.Status = corev1.PodStatus{Phase: corev1.PodFailed, Reason: "Shutdown"}
	if _, err := clientset.CoreV1().Pods("test-ns").Create(ctx, lost, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	_, err := runtime.AttachOrRun(ctx, container, taskCommand, quietIO())
	interruption, ok := runtime.InterruptionOf(err)
	if !ok || interruption.Reason != runtime.InterruptionNodeLost || interruption.Node != "node-1" {
		t.Fatalf("Run = %v, want the interruption of the pod lost with node-1", err)
	}
}

// An exact execution is not looked at: what its lost run left stays as it
// is, and its outcome unresolved.
func TestAnExactExecutionIsNotAskedWhatItsEarlierRunLeft(t *testing.T) {
	ctx := context.Background()
	clientset := fake.NewSimpleClientset()
	container := resumedExecContainer(clientset, &destroyingExecutor{}, db.ContainerTypeTask)
	container.containerSpec.ExecutionControl = &runtime.ExecutionControl{}
	left := runningPausePod()
	left.Name = "a-pod-of-another-name"
	left.Labels = map[string]string{handleLabelKey: container.handle}
	clientset.Tracker().Add(left)
	// The control envelope is empty, so the pod is refused where it is
	// composed; what matters is that nothing was listed or named first.
	_, _ = container.Run(ctx, taskCommand, quietIO())
	if lists := listsOfStepPods(clientset); lists != 0 {
		t.Errorf("an exact execution listed its step's pods %d times", lists)
	}
	if got := container.stepDirectory(); got != container.handle {
		t.Errorf("an exact execution writes steps/%s, want steps/%s", got, container.handle)
	}
}

// On the exec step runtime a pause pod has one name, so the API itself keeps
// a second pod from standing beside the first. What a restarted web could do
// was run the command in a pod that is being deleted, replace a pod lost with
// its node without a word, and make a pause pod beside a Job's pod.
func TestARestartedWebOnTheExecRuntimeRunsNothingInOrBesideALostPod(t *testing.T) {
	ctx := context.Background()
	run := func(t *testing.T, left *corev1.Pod) (*fake.Clientset, *Container, *int, error) {
		t.Helper()
		clientset := fake.NewSimpleClientset()
		execs := 0
		container := resumedExecContainer(clientset, &destroyingExecutor{onExec: func() { execs++ }}, db.ContainerTypeTask)
		if left.Name == "" {
			left.Name = container.podName
		}
		left.Namespace = "test-ns"
		left.UID = types.UID("uid-of-the-pod-left")
		left.Labels = map[string]string{handleLabelKey: container.handle}
		// The pod runs as the identity the step resolves to, so nothing but
		// its loss stops the web from using it.
		noToken := false
		left.Spec.AutomountServiceAccountToken = &noToken
		if err := clientset.Tracker().Add(left); err != nil {
			t.Fatal(err)
		}
		// Run decides; nothing here waits on a pod the fake never starts.
		_, err := runtime.AttachOrRun(ctx, container, taskCommand, quietIO())
		return clientset, container, &execs, err
	}
	sameUID := func(t *testing.T, clientset *fake.Clientset, name string) {
		t.Helper()
		pod, err := clientset.CoreV1().Pods("test-ns").Get(ctx, name, metav1.GetOptions{})
		if err != nil || pod.UID != "uid-of-the-pod-left" {
			t.Errorf("the pod left is no longer there as it was (%v): it was replaced", err)
		}
	}

	t.Run("a pause pod that is being deleted", func(t *testing.T) {
		left := runningPausePod()
		left.Name = ""
		deleting := metav1.Now()
		left.DeletionTimestamp = &deleting
		clientset, container, execs, err := run(t, left)
		wantInterruption(t, runtime.ProcessResult{}, err, runtime.Interruption{
			Reason: runtime.InterruptionPodDeleted, Pod: container.podName, Node: "node-1", CommandStarted: true,
		})
		if *execs != 0 {
			t.Errorf("the command was run %d times in a pod that is being deleted", *execs)
		}
		sameUID(t, clientset, container.podName)
	})

	t.Run("a pause pod that ended with its node, with no exit recorded", func(t *testing.T) {
		left := runningPausePod()
		left.Name = ""
		left.Status = corev1.PodStatus{Phase: corev1.PodFailed, Reason: "Shutdown"}
		clientset, container, execs, err := run(t, left)
		wantInterruption(t, runtime.ProcessResult{}, err, runtime.Interruption{
			Reason: runtime.InterruptionNodeLost, Pod: container.podName, Node: "node-1", CommandStarted: true,
		})
		if *execs != 0 {
			t.Errorf("the command was run %d times", *execs)
		}
		sameUID(t, clientset, container.podName)
	})

	t.Run("no pause pod, and a pod of the step under another name", func(t *testing.T) {
		left := orphanedJobPod(&Container{handle: "step-handle", podName: "the-job"}, "the-job-abcde")
		clientset, container, execs, err := run(t, left)
		wantInterruption(t, runtime.ProcessResult{}, err, runtime.Interruption{
			Reason: runtime.InterruptionPodDeleted, Pod: "the-job-abcde", Node: "node-1", CommandStarted: true,
		})
		if *execs != 0 {
			t.Errorf("the command was run %d times beside the pod", *execs)
		}
		if _, err := clientset.CoreV1().Pods("test-ns").Get(ctx, container.podName, metav1.GetOptions{}); !apierrors.IsNotFound(err) {
			t.Errorf("a pause pod was made beside the pod of the earlier run (%v)", err)
		}
	})

	t.Run("a terminal pause pod that was not lost is replaced, by a pod with a directory of its own", func(t *testing.T) {
		left := runningPausePod()
		left.Name = ""
		left.Status = corev1.PodStatus{Phase: corev1.PodSucceeded}
		clientset, container, _, err := run(t, left)
		if _, lost := runtime.InterruptionOf(err); lost {
			t.Fatalf("Run = %v, want the pod replaced", err)
		}
		pod, getErr := clientset.CoreV1().Pods("test-ns").Get(ctx, container.podName, metav1.GetOptions{})
		if getErr != nil || pod.UID == "uid-of-the-pod-left" {
			t.Fatalf("the terminal pause pod was not replaced (%v)", getErr)
		}
		if !isRepeatStepDirectory(container.handle, pod.Annotations[stepDirectoryAnnotation]) {
			t.Errorf("the replacement writes steps/%s, want a directory of its own", container.stepDirectory())
		}
	})
}

// The repeat count a restarted web starts from is the one the lost run's Job
// or pod carries, so a restart gives the step no new budget while that Job or
// pod is there to read.
func TestAnInterruptionSaysWhichRepeatTheLostRunWas(t *testing.T) {
	ctx := context.Background()
	lostRepeat := func(t *testing.T, err error) int {
		t.Helper()
		var numbered interface{ LostRunRepeat() int }
		if !errors.As(err, &numbered) {
			t.Fatalf("the interruption %T: %v does not say which repeat was lost", err, err)
		}
		return numbered.LostRunRepeat()
	}

	t.Run("a Job a restarted web finds failed, made as repeat 2", func(t *testing.T) {
		clientset := fake.NewSimpleClientset()
		jobControllerDouble(clientset, func(job *batchv1.Job) *corev1.Pod {
			pod := terminatedJobPod(job.Name+"-lost", 143)
			pod.Status.Reason = "Shutdown"
			return pod
		})
		before := jobRuntimeContainer(t, clientset, db.ContainerTypeTask, runtime.ContainerSpec{Dir: "/d", Repeat: repeatOf(2, "node-0")})
		if _, err := before.runAsJob(ctx, taskCommand, quietIO()); err != nil {
			t.Fatalf("the web before: %v", err)
		}
		after := resumedJobContainer(t, clientset, db.ContainerTypeTask, runtime.ContainerSpec{Dir: "/d"})
		process, err := runtime.AttachOrRun(ctx, after, taskCommand, quietIO())
		if err != nil {
			t.Fatalf("the web after: %v", err)
		}
		_, err = process.Wait(ctx)
		if _, ok := runtime.InterruptionOf(err); !ok {
			t.Fatalf("Wait = %v, want an interruption", err)
		}
		if got := lostRepeat(t, err); got != 2 {
			t.Errorf("the lost run is said to be repeat %d, want 2", got)
		}
	})

	t.Run("a terminating pod with no Job, made as repeat 1", func(t *testing.T) {
		clientset := fake.NewSimpleClientset()
		jobControllerDouble(clientset, func(job *batchv1.Job) *corev1.Pod { return terminatedJobPod(job.Name+"-beside", 0) })
		container := resumedJobContainer(t, clientset, db.ContainerTypeTask, runtime.ContainerSpec{Dir: "/d"})
		left := orphanedJobPod(container, "lost-pod")
		left.Labels[repeatLabelKey] = "1"
		if _, err := clientset.CoreV1().Pods("test-ns").Create(ctx, left, metav1.CreateOptions{}); err != nil {
			t.Fatal(err)
		}
		_, err := runtime.AttachOrRun(ctx, container, taskCommand, quietIO())
		if got := lostRepeat(t, err); got != 1 {
			t.Errorf("the lost run is said to be repeat %d, want 1", got)
		}
	})

	t.Run("a first run", func(t *testing.T) {
		container := jobRuntimeContainer(t, fake.NewSimpleClientset(), db.ContainerTypeTask, runtime.ContainerSpec{Dir: "/d"})
		err := container.lostRun(runtime.NewInterruptionError(runtime.Interruption{Reason: runtime.InterruptionNodeLost}, nil))
		if got := lostRepeat(t, err); got != 0 {
			t.Errorf("a first run's loss is said to be repeat %d, want 0", got)
		}
	})

	t.Run("a repeat's own", func(t *testing.T) {
		container := jobRuntimeContainer(t, fake.NewSimpleClientset(), db.ContainerTypeTask, runtime.ContainerSpec{Dir: "/d", Repeat: repeatOf(2)})
		err := container.lostRun(runtime.NewInterruptionError(runtime.Interruption{Reason: runtime.InterruptionNodeLost}, nil))
		if got := lostRepeat(t, err); got != 2 {
			t.Errorf("repeat 2's loss is said to be repeat %d, want 2", got)
		}
	})
}

// A pause pod that died before the step's command started is replaced once,
// by the process that made it. The dead pod may have staged the step's
// directory on its node and the replacement may land on another, so the
// replacement writes a directory of its own.
func TestAReplacedPausePodWritesAStepDirectoryOfItsOwn(t *testing.T) {
	ctx := context.Background()
	clientset := fake.NewSimpleClientset()
	container := resumedExecContainer(clientset, &destroyingExecutor{}, db.ContainerTypeTask)
	container.reused = false
	process, err := container.Run(ctx, taskCommand, quietIO())
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	first, err := clientset.CoreV1().Pods("test-ns").Get(ctx, container.podName, metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if first.Annotations[stepDirectoryAnnotation] != "" {
		t.Fatalf("the first pod names the step directory %q", first.Annotations[stepDirectoryAnnotation])
	}
	first.Status = corev1.PodStatus{Phase: corev1.PodFailed, Reason: "Evicted"}
	if err := process.(*execProcess).recreatePausePod(ctx, first); err != nil {
		t.Fatalf("recreatePausePod: %v", err)
	}
	replacement, err := clientset.CoreV1().Pods("test-ns").Get(ctx, container.podName, metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	directory := replacement.Annotations[stepDirectoryAnnotation]
	if !isRepeatStepDirectory(container.handle, directory) {
		t.Fatalf("the replacement writes steps/%s, want a directory of its own", directory)
	}
	if got := container.stepDirectory(); got != directory {
		t.Errorf("the step's outputs are filed under steps/%s, the replacement writes steps/%s", got, directory)
	}
}
