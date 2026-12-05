package jetbridge

// What the runtime says of a pod of an earlier run that is merely alive, of a
// pod it could not read, and of the question itself: whether it was answered.

import (
	"code.cloudfoundry.org/lager/v3/lagertest"
	"context"
	"errors"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"strings"
	"testing"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	k8sruntime "k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"

	"github.com/concourse/concourse/atc/db"
	"github.com/concourse/concourse/atc/runtime"
)

// podChanges names the creates and deletes of pods the clientset saw.
func podChanges(clientset *fake.Clientset) []string {
	var changes []string
	for _, action := range clientset.Actions() {
		if action.GetResource().Resource != "pods" {
			continue
		}
		if verb := action.GetVerb(); verb == "create" || verb == "delete" {
			changes = append(changes, verb)
		}
	}
	return changes
}

// livePausePod is the step's pause pod, running and healthy, as the identity
// the step resolves to.
func livePausePod(container *Container) *corev1.Pod {
	pod := runningPausePod()
	pod.Name = container.podName
	pod.UID = types.UID("uid-of-the-pod-left")
	pod.Labels = map[string]string{handleLabelKey: container.handle}
	noToken := false
	pod.Spec.AutomountServiceAccountToken = &noToken
	return pod
}

// A read of the pause pod that failed says nothing of the pod. Taken for a
// pod that is gone, a healthy pause pod was listed, found alive and reported
// as deleted, and the step was repeated over it.
func TestAPausePodWhoseReadFailedIsNotTakenForOneThatIsGone(t *testing.T) {
	for name, resumed := range map[string]bool{"a step a web before this one had": true, "a step with a new container": false} {
		t.Run(name, func(t *testing.T) {
			clientset := fake.NewSimpleClientset()
			container := resumedExecContainer(clientset, &destroyingExecutor{}, db.ContainerTypeTask)
			container.reused = resumed
			if err := clientset.Tracker().Add(livePausePod(container)); err != nil {
				t.Fatal(err)
			}
			clientset.PrependReactor("get", "pods", func(k8stesting.Action) (bool, k8sruntime.Object, error) {
				return true, nil, apierrors.NewServiceUnavailable("the API server is busy")
			})

			_, err := container.Run(context.Background(), taskCommand, quietIO())
			if err == nil {
				t.Fatal("Run succeeded over a pod it could not read")
			}
			if lost, interrupted := runtime.InterruptionOf(err); interrupted {
				t.Fatalf("Run = %v: a healthy pause pod whose read failed is reported lost (%+v)", err, lost)
			}
			var transient *TransientError
			if !errors.As(err, &transient) {
				t.Errorf("Run = %T: %v, want a transient error, which is tried again", err, err)
			}
			if changes := podChanges(clientset); len(changes) != 0 {
				t.Errorf("pods were changed (%v) on a read that failed", changes)
			}
		})
	}
}

// A pod of an earlier run that is running, with no deletion asked of it, is
// one this web cannot follow: a Job's pod met by the exec step runtime, a
// pause pod met by the job step runtime, a Job's pod whose Job is gone.
// Nothing is run beside it, and it is not called deleted until it is: the web
// deletes it, says that it did, and does not name its node as one that was
// lost.
func TestALivePodOfAnEarlierRunThatCannotBeFollowedIsDeletedBeforeItIsSaidToBe(t *testing.T) {
	ctx := context.Background()
	deletedByUID := func(t *testing.T, clientset *fake.Clientset, name string) {
		t.Helper()
		for _, action := range clientset.Actions() {
			del, ok := action.(k8stesting.DeleteAction)
			if !ok || action.GetResource().Resource != "pods" || del.GetName() != name {
				continue
			}
			p := del.GetDeleteOptions().Preconditions
			if p == nil || p.UID == nil || *p.UID != "uid-of-the-pod-left" {
				t.Errorf("pod %s was deleted by name alone, want the pod that was looked at (%+v)", name, p)
			}
			return
		}
		t.Errorf("pod %s was not deleted, and the step says it was", name)
	}
	wantTold := func(t *testing.T, err error, pod string) {
		t.Helper()
		wantInterruption(t, runtime.ProcessResult{}, err, runtime.Interruption{
			Reason: runtime.InterruptionPodDeleted, Pod: pod, CommandStarted: true,
		})
		if !strings.Contains(err.Error(), "the web deleted it") {
			t.Errorf("the interruption says %q, want it to say the web deleted the pod", err)
		}
	}

	t.Run("a Job's pod, met by the exec step runtime", func(t *testing.T) {
		clientset := fake.NewSimpleClientset()
		container := resumedExecContainer(clientset, &destroyingExecutor{}, db.ContainerTypeTask)
		left := runningJobPod("the-job-abcde", "node-1")
		left.Namespace = "test-ns"
		left.UID = "uid-of-the-pod-left"
		left.Labels = map[string]string{handleLabelKey: container.handle, jobNameLabelKey: "the-job", runtimeLabelKey: StepRuntimeJob}
		if err := clientset.Tracker().Add(left); err != nil {
			t.Fatal(err)
		}

		_, err := container.Run(ctx, taskCommand, quietIO())
		wantTold(t, err, "the-job-abcde")
		deletedByUID(t, clientset, "the-job-abcde")
		if _, err := clientset.CoreV1().Pods("test-ns").Get(ctx, container.podName, metav1.GetOptions{}); !apierrors.IsNotFound(err) {
			t.Errorf("a pause pod was made beside the pod of the earlier run (%v)", err)
		}
	})

	t.Run("a pause pod, met by the job step runtime", func(t *testing.T) {
		clientset := fake.NewSimpleClientset()
		podsMade := 0
		jobControllerDouble(clientset, func(job *batchv1.Job) *corev1.Pod {
			podsMade++
			return terminatedJobPod(job.Name+"-beside", 0)
		})
		container := resumedJobContainer(t, clientset, db.ContainerTypeTask, runtime.ContainerSpec{Dir: "/tmp/build/task"})
		left := livePausePod(container)
		left.Name = "the-pause-pod"
		if err := clientset.Tracker().Add(left); err != nil {
			t.Fatal(err)
		}

		_, err := container.Run(ctx, taskCommand, quietIO())
		wantTold(t, err, "the-pause-pod")
		deletedByUID(t, clientset, "the-pause-pod")
		if podsMade != 0 {
			t.Errorf("%d pods were made beside the pod of the earlier run", podsMade)
		}
		if jobs := stepJobs(t, clientset); len(jobs) != 0 {
			t.Errorf("Job %q is left, want the suspended Job deleted again", jobs[0].Name)
		}
	})

	t.Run("a pod that could not be deleted", func(t *testing.T) {
		clientset := fake.NewSimpleClientset()
		container := resumedExecContainer(clientset, &destroyingExecutor{}, db.ContainerTypeTask)
		left := runningJobPod("the-job-abcde", "node-1")
		left.Namespace = "test-ns"
		left.Labels = map[string]string{handleLabelKey: container.handle, runtimeLabelKey: StepRuntimeJob}
		if err := clientset.Tracker().Add(left); err != nil {
			t.Fatal(err)
		}
		clientset.PrependReactor("delete", "pods", func(k8stesting.Action) (bool, k8sruntime.Object, error) {
			return true, nil, apierrors.NewServiceUnavailable("the API server is busy")
		})

		_, err := container.Run(ctx, taskCommand, quietIO())
		if err == nil {
			t.Fatal("Run succeeded beside a pod of an earlier run")
		}
		if lost, interrupted := runtime.InterruptionOf(err); interrupted {
			t.Fatalf("Run = %v: a pod that is alive and was not deleted is reported lost (%+v)", err, lost)
		}
		if changes := podChanges(clientset); strings.Join(changes, ",") != "delete" {
			t.Errorf("pod changes = %v, want the one delete that failed and nothing made", changes)
		}
	})
}

// A check reuses its container, and a pod it finds there was made for a check
// before it: the repeat that pod carries is not this check's.
func TestACheckIsNotCountedFromTheRepeatOfAPodItFinds(t *testing.T) {
	ctx := context.Background()
	lostRepeat := func(t *testing.T, err error) int {
		t.Helper()
		if _, interrupted := runtime.InterruptionOf(err); !interrupted {
			t.Fatalf("Run = %v, want an interruption", err)
		}
		return runtime.LostRunRepeat(err)
	}

	t.Run("a lost pause pod", func(t *testing.T) {
		clientset := fake.NewSimpleClientset()
		container := resumedExecContainer(clientset, &destroyingExecutor{}, db.ContainerTypeCheck)
		left := livePausePod(container)
		left.Labels[repeatLabelKey] = "2"
		left.Status = corev1.PodStatus{Phase: corev1.PodFailed, Reason: "Shutdown"}
		if err := clientset.Tracker().Add(left); err != nil {
			t.Fatal(err)
		}
		_, err := container.Run(ctx, taskCommand, quietIO())
		if got := lostRepeat(t, err); got != 0 {
			t.Errorf("the check is said to be repeat %d, want 0: it has run nothing", got)
		}
	})

	t.Run("a terminating pod under another name", func(t *testing.T) {
		clientset := fake.NewSimpleClientset()
		jobControllerDouble(clientset, func(job *batchv1.Job) *corev1.Pod { return terminatedJobPod(job.Name+"-beside", 0) })
		container := resumedJobContainer(t, clientset, db.ContainerTypeCheck, runtime.ContainerSpec{Dir: "/d"})
		left := orphanedJobPod(container, "lost-pod")
		left.Labels[repeatLabelKey] = "2"
		if _, err := clientset.CoreV1().Pods("test-ns").Create(ctx, left, metav1.CreateOptions{}); err != nil {
			t.Fatal(err)
		}
		_, err := container.Run(ctx, taskCommand, quietIO())
		if got := lostRepeat(t, err); got != 0 {
			t.Errorf("the check is said to be repeat %d, want 0: it has run nothing", got)
		}
	})
}

// A step that ends before its look for an earlier run's pod is done -- a
// build that is aborted, a sibling that a fail-fast in_parallel cancels --
// ends by its cancellation and has asked about no pod. Nothing here says so:
// the pod is still there, carrying its build's id, and the build's pods are
// asked about before anything is run beside them (BuildPods).
func TestAPodALookCutShortNeverFoundIsNamedWhenTheBuildsPodsAreAskedAbout(t *testing.T) {
	t.Run("a list of the step's pods cut by a cancellation", func(t *testing.T) {
		clientset := fake.NewSimpleClientset()
		jobControllerDouble(clientset, func(job *batchv1.Job) *corev1.Pod { return terminatedJobPod(job.Name+"-abcde", 0) })
		container := resumedJobContainer(t, clientset, db.ContainerTypeTask, runtime.ContainerSpec{Dir: "/tmp/build/task"})
		left := orphanedJobPod(container, "lost-pod")
		left.Labels[buildIDLabelKey] = "42"
		if err := clientset.Tracker().Add(left); err != nil {
			t.Fatal(err)
		}
		cut := true
		clientset.PrependReactor("list", "pods", func(k8stesting.Action) (bool, k8sruntime.Object, error) {
			return cut, nil, context.Canceled
		})
		_, err := container.Run(context.Background(), taskCommand, quietIO())
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("Run = %v, want the cancellation, as a build that is aborted has it", err)
		}
		if jobs := stepJobs(t, clientset); len(jobs) != 0 {
			t.Errorf("Job %q is left, want the suspended Job deleted again", jobs[0].Name)
		}

		cut = false
		found, err := NewBuildPods(clientset, container.config).NotKnownDead(context.Background(), 42, everyHandle)
		if err != nil || found != "pod lost-pod" {
			t.Errorf("the build's pods asked about: %q, %v; want the pod the step never found named", found, err)
		}
	})

	t.Run("a read of the pause pod cut by a cancellation", func(t *testing.T) {
		clientset := fake.NewSimpleClientset()
		container := resumedExecContainer(clientset, &destroyingExecutor{}, db.ContainerTypeTask)
		left := livePausePod(container)
		left.Labels[buildIDLabelKey] = "42"
		if err := clientset.Tracker().Add(left); err != nil {
			t.Fatal(err)
		}
		cut := true
		clientset.PrependReactor("get", "pods", func(k8stesting.Action) (bool, k8sruntime.Object, error) {
			return cut, nil, context.Canceled
		})
		_, err := container.Run(context.Background(), taskCommand, quietIO())
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("Run = %v, want the cancellation", err)
		}
		if changes := podChanges(clientset); len(changes) != 0 {
			t.Errorf("pods were changed (%v) on a read that was cut short", changes)
		}

		cut = false
		found, err := NewBuildPods(clientset, container.config).NotKnownDead(context.Background(), 42, everyHandle)
		if err != nil || found != "pod "+left.Name {
			t.Errorf("the build's pods asked about: %q, %v; want the pause pod the step never read named", found, err)
		}
	})
}

// The Job a step starts is the one it made and looked beside, and the Job it
// replaces is the one it judged finished: both are named by UID, so a Job
// made under the step's name in between is neither started nor deleted.
func TestAStepJobIsStartedAndReplacedByItsUID(t *testing.T) {
	ctx := context.Background()
	clientset := fake.NewSimpleClientset()
	jobControllerDouble(clientset, func(job *batchv1.Job) *corev1.Pod {
		return terminatedJobPod(job.Name+"-"+string(job.UID), 0)
	})
	run := func() {
		t.Helper()
		container := jobRuntimeContainer(t, clientset, db.ContainerTypeCheck, runtime.ContainerSpec{Dir: "/d"})
		if _, err := container.Run(ctx, taskCommand, quietIO()); err != nil {
			t.Fatalf("Run: %v", err)
		}
	}
	// A check runs twice on its container: the second replaces the first's
	// finished Job.
	run()
	first := stepJobs(t, clientset)[0]
	run()
	second := stepJobs(t, clientset)[0]
	if first.UID == second.UID {
		t.Fatalf("the Job was not replaced (UID %s)", first.UID)
	}

	var unsuspended, deleted []string
	for _, action := range clientset.Actions() {
		if action.GetResource().Resource != "jobs" {
			continue
		}
		switch action := action.(type) {
		case k8stesting.PatchAction:
			unsuspended = append(unsuspended, string(action.GetPatch()))
		case k8stesting.DeleteAction:
			uid := ""
			if p := action.GetDeleteOptions().Preconditions; p != nil && p.UID != nil {
				uid = string(*p.UID)
			}
			deleted = append(deleted, uid)
		}
	}
	if len(unsuspended) != 2 || !strings.Contains(unsuspended[0], `"uid":"`+string(first.UID)+`"`) ||
		!strings.Contains(unsuspended[1], `"uid":"`+string(second.UID)+`"`) {
		t.Errorf("the unsuspend patches = %v, want each to name the UID of the Job it starts (%s, %s)", unsuspended, first.UID, second.UID)
	}
	if len(deleted) != 1 || deleted[0] != string(first.UID) {
		t.Errorf("the Job deletes carry the UID preconditions %q, want the one of the finished Job (%s)", deleted, first.UID)
	}
}

// The error of a lost run carries the way to show that run dead, and it asks
// by the step's name and handle. Once a repeat of the step has been made, its
// Job and pod stand under both. An old error asked then must take nothing of
// the repeat's: with the repeat's pod would go its exit, and a web that
// restarted would run a finished command again.
func TestALostRunAskedAboutAfterItsRepeatTakesNothingOfTheRepeats(t *testing.T) {
	ctx := context.Background()

	t.Run("the job step runtime", func(t *testing.T) {
		clientset := fake.NewSimpleClientset()
		jobControllerDouble(clientset, func(job *batchv1.Job) *corev1.Pod {
			if job.UID == types.UID("uid-"+job.Name) {
				pod := terminatedJobPod(job.Name+"-first", 143)
				pod.Status.Reason = "Shutdown"
				return pod
			}
			return terminatedJobPod(job.Name+"-again", 0)
		})
		first := jobRuntimeContainer(t, clientset, db.ContainerTypeTask, runtime.ContainerSpec{Dir: "/tmp/build/task"})
		process, err := first.Run(ctx, taskCommand, quietIO())
		if err != nil {
			t.Fatalf("the first run: %v", err)
		}
		_, lost := process.Wait(ctx)
		if _, interrupted := runtime.InterruptionOf(lost); !interrupted {
			t.Fatalf("the first run = %v, want an interruption", lost)
		}

		again := jobRuntimeContainer(t, clientset, db.ContainerTypeTask, runtime.ContainerSpec{
			Dir: "/tmp/build/task", Repeat: repeatOf(1, "node-1"),
		})
		if err := again.prepareRepeat(ctx); err != nil {
			t.Fatalf("prepareRepeat: %v", err)
		}
		process, err = again.Run(ctx, taskCommand, quietIO())
		if err != nil {
			t.Fatalf("the repeat: %v", err)
		}
		if result, err := process.Wait(ctx); err != nil || result.ExitStatus != 0 {
			t.Fatalf("the repeat = (exit %d, %v), want exit 0", result.ExitStatus, err)
		}
		repeatsJob := stepJobs(t, clientset)[0]

		if alive := runtime.ConfirmLostRunDead(ctx, lost); alive != nil {
			t.Errorf("the lost run, asked about after its repeat = %v, want it known dead: the repeat's setup disposed of it", alive)
		}
		jobs := stepJobs(t, clientset)
		if len(jobs) != 1 || jobs[0].UID != repeatsJob.UID {
			t.Fatalf("the Jobs left = %d, want the repeat's Job %s untouched", len(jobs), repeatsJob.UID)
		}
		pod, err := clientset.CoreV1().Pods("test-ns").Get(ctx, again.podName+"-again", metav1.GetOptions{})
		if err != nil {
			t.Fatalf("the repeat's pod, which holds its exit: %v", err)
		}
		if exit, done := podExitCode(pod); !done || exit != 0 {
			t.Errorf("the repeat's pod says (exit %d, done %v), want its exit 0 still there", exit, done)
		}
		// A web that restarted now finds the finished repeat, and runs
		// nothing.
		after := resumedJobContainer(t, clientset, db.ContainerTypeTask, runtime.ContainerSpec{Dir: "/tmp/build/task"})
		resumed, err := runtime.AttachOrRun(ctx, after, taskCommand, quietIO())
		if err != nil {
			t.Fatalf("the web that restarted: %v", err)
		}
		if result, err := resumed.Wait(ctx); err != nil || result.ExitStatus != 0 {
			t.Errorf("the web that restarted = (exit %d, %v), want the repeat's exit 0", result.ExitStatus, err)
		}
		if jobs := stepJobs(t, clientset); len(jobs) != 1 || jobs[0].UID != repeatsJob.UID {
			t.Errorf("the web that restarted made a Job of its own: the finished command was run again")
		}
	})

	t.Run("the exec step runtime", func(t *testing.T) {
		clientset := fake.NewSimpleClientset()
		first := resumedExecContainer(clientset, &destroyingExecutor{}, db.ContainerTypeTask)
		first.reused = false
		lost := first.lostRun(runtime.NewInterruptionError(runtime.Interruption{
			Reason: runtime.InterruptionNodeLost, Pod: first.podName, Node: "node-1", CommandStarted: true,
		}, nil))

		// The repeat's pause pod, under the step's name, with its exit.
		repeats := livePausePod(first)
		repeats.Namespace = "test-ns"
		repeats.Labels[repeatLabelKey] = "1"
		repeats.Labels[repeatIDLabelKey] = "run-1"
		repeats.Annotations = map[string]string{exitStatusAnnotationKey: "0"}
		if err := clientset.Tracker().Add(repeats); err != nil {
			t.Fatal(err)
		}

		if alive := runtime.ConfirmLostRunDead(ctx, lost); alive != nil {
			t.Errorf("the lost run, asked about after its repeat = %v, want it known dead", alive)
		}
		pod, err := clientset.CoreV1().Pods("test-ns").Get(ctx, first.podName, metav1.GetOptions{})
		if err != nil || pod.Annotations[exitStatusAnnotationKey] != "0" {
			t.Fatalf("the repeat's pause pod and its exit = (%v, %v), want them untouched", pod, err)
		}
		if changes := podChanges(clientset); len(changes) != 0 {
			t.Errorf("pods were changed (%v), want nothing of the repeat's touched", changes)
		}
	})

	// The binding spares only a later run. What the lost run itself left is
	// still disposed of.
	t.Run("a lost run with no repeat is still disposed of", func(t *testing.T) {
		clientset := fake.NewSimpleClientset()
		jobControllerDouble(clientset, func(job *batchv1.Job) *corev1.Pod {
			pod := terminatedJobPod(job.Name+"-first", 143)
			pod.Status.Reason = "Shutdown"
			return pod
		})
		first := jobRuntimeContainer(t, clientset, db.ContainerTypeTask, runtime.ContainerSpec{Dir: "/tmp/build/task"})
		process, err := first.Run(ctx, taskCommand, quietIO())
		if err != nil {
			t.Fatalf("the first run: %v", err)
		}
		_, lost := process.Wait(ctx)
		if alive := runtime.ConfirmLostRunDead(ctx, lost); alive != nil {
			t.Fatalf("ConfirmLostRunDead = %v", alive)
		}
		if jobs := stepJobs(t, clientset); len(jobs) != 0 {
			t.Errorf("Job %q is left, want the lost run's Job gone", jobs[0].Name)
		}
	})
}

// A web switched from the job step runtime to exec meets a Job's pod, deletes
// it and ends the step by its interruption. The repeat then finds that pod
// terminating, and its Job still there: a Job answers a pod that went with
// another, so the Job goes before the pod's end is taken for the end of the
// earlier run.
func TestARepeatOnTheExecRuntimeDeletesTheJobOfATerminatingPodTheJobRuntimeMade(t *testing.T) {
	ctx := context.Background()
	clientset := fake.NewSimpleClientset()
	container := resumedExecContainer(clientset, &destroyingExecutor{}, db.ContainerTypeTask)

	job := &batchv1.Job{ObjectMeta: metav1.ObjectMeta{Name: "the-job", Namespace: "test-ns", UID: "uid-of-the-job"}}
	if err := clientset.Tracker().Add(job); err != nil {
		t.Fatal(err)
	}
	left := terminatedJobPod("the-job-abcde", 143)
	left.Namespace = "test-ns"
	left.Labels = map[string]string{handleLabelKey: container.handle, jobNameLabelKey: "the-job", runtimeLabelKey: StepRuntimeJob}
	left.OwnerReferences = []metav1.OwnerReference{{APIVersion: "batch/v1", Kind: "Job", Name: "the-job", UID: "uid-of-the-job"}}
	deleting := metav1.Now()
	left.DeletionTimestamp = &deleting
	left.Finalizers = []string{"test/kept-terminating"}
	if err := clientset.Tracker().Add(left); err != nil {
		t.Fatal(err)
	}

	if _, err := container.discardInterruptedRun(ctx, lagertest.NewTestLogger("test"), false); err != nil {
		t.Fatalf("discardInterruptedRun: %v", err)
	}
	if jobs := stepJobs(t, clientset); len(jobs) != 0 {
		t.Errorf("Job %q is left with its pod terminating: its controller can make another pod beside the repeat", jobs[0].Name)
	}
}

// The Job may have made a pod between the list of the step's pods and its
// own deletion. That pod is an earlier run's too, and it is disposed of like
// the one that was listed.
func TestARepeatDisposesOfAPodTheJobMadeAfterTheStepsPodsWereListed(t *testing.T) {
	ctx := context.Background()
	clientset := fake.NewSimpleClientset()
	container := resumedExecContainer(clientset, &destroyingExecutor{}, db.ContainerTypeTask)

	owner := []metav1.OwnerReference{{APIVersion: "batch/v1", Kind: "Job", Name: "the-job", UID: "uid-of-the-job"}}
	labels := map[string]string{handleLabelKey: container.handle, jobNameLabelKey: "the-job", runtimeLabelKey: StepRuntimeJob}
	job := &batchv1.Job{ObjectMeta: metav1.ObjectMeta{Name: "the-job", Namespace: "test-ns", UID: "uid-of-the-job"}}
	if err := clientset.Tracker().Add(job); err != nil {
		t.Fatal(err)
	}
	listed := terminatedJobPod("the-job-abcde", 143)
	listed.Namespace, listed.UID, listed.Labels, listed.OwnerReferences = "test-ns", "uid-listed", labels, owner
	if err := clientset.Tracker().Add(listed); err != nil {
		t.Fatal(err)
	}
	// The Job's last act: a pod made as the Job is deleted.
	clientset.PrependReactor("delete", "jobs", func(k8stesting.Action) (bool, k8sruntime.Object, error) {
		late := terminatedJobPod("the-job-fghij", 143)
		late.Namespace, late.UID, late.Labels, late.OwnerReferences = "test-ns", "uid-late", labels, owner
		if err := clientset.Tracker().Add(late); err != nil && !apierrors.IsAlreadyExists(err) {
			t.Error(err)
		}
		return false, nil, nil
	})

	if _, err := container.discardInterruptedRun(ctx, lagertest.NewTestLogger("test"), false); err != nil {
		t.Fatalf("discardInterruptedRun: %v", err)
	}
	pods, err := clientset.CoreV1().Pods("test-ns").List(ctx, metav1.ListOptions{})
	if err != nil {
		t.Fatal(err)
	}
	for _, pod := range pods.Items {
		t.Errorf("pod %s of the earlier run is left: the repeat would be made beside it", pod.Name)
	}
}

// A web switched from the job step runtime to exec makes no step Job, and a
// Job the web before it left may have no pod yet and still make one. The
// step's pods say nothing of that Job, so it is looked for by the step's
// handle and removed before anything is made; and a web that may not look is
// told nothing, which is not the word that there is none.
func TestAStepJobTheJobRuntimeLeftWithNoPodIsRemovedOnTheExecRuntime(t *testing.T) {
	ctx := context.Background()
	leftJob := func(container *Container) *batchv1.Job {
		return &batchv1.Job{ObjectMeta: metav1.ObjectMeta{
			Name: "the-job", Namespace: "test-ns", UID: "uid-of-the-job",
			Labels: map[string]string{handleLabelKey: container.handle, runtimeLabelKey: StepRuntimeJob},
		}}
	}

	t.Run("before a first run of the resumed step", func(t *testing.T) {
		clientset := fake.NewSimpleClientset()
		container := resumedExecContainer(clientset, &destroyingExecutor{}, db.ContainerTypeTask)
		if err := clientset.Tracker().Add(leftJob(container)); err != nil {
			t.Fatal(err)
		}
		if err := container.earlierRunLeft(ctx, ""); err != nil {
			t.Fatalf("earlierRunLeft: %v", err)
		}
		if jobs := stepJobs(t, clientset); len(jobs) != 0 {
			t.Errorf("Job %q is left: it can make a pod beside the step's pause pod", jobs[0].Name)
		}
	})

	t.Run("in a repeat's setup", func(t *testing.T) {
		clientset := fake.NewSimpleClientset()
		container := resumedExecContainer(clientset, &destroyingExecutor{}, db.ContainerTypeTask)
		if err := clientset.Tracker().Add(leftJob(container)); err != nil {
			t.Fatal(err)
		}
		if _, err := container.discardInterruptedRun(ctx, lagertest.NewTestLogger("test"), false); err != nil {
			t.Fatalf("discardInterruptedRun: %v", err)
		}
		if jobs := stepJobs(t, clientset); len(jobs) != 0 {
			t.Errorf("Job %q is left: it can make a pod beside the repeat", jobs[0].Name)
		}
	})

	t.Run("a Role that does not grant the list of Jobs is no answer", func(t *testing.T) {
		clientset := fake.NewSimpleClientset()
		container := resumedExecContainer(clientset, &destroyingExecutor{}, db.ContainerTypeTask)
		clientset.PrependReactor("list", "jobs", func(k8stesting.Action) (bool, k8sruntime.Object, error) {
			return true, nil, apierrors.NewForbidden(schema.GroupResource{Resource: "jobs"}, "", errors.New("RBAC: access denied"))
		})
		if err := container.earlierRunLeft(ctx, ""); !apierrors.IsForbidden(err) {
			t.Errorf("earlierRunLeft = %v, want the refusal", err)
		}
		if _, err := container.discardInterruptedRun(ctx, lagertest.NewTestLogger("test"), false); !apierrors.IsForbidden(err) {
			t.Errorf("discardInterruptedRun = %v, want the refusal", err)
		}
		if _, err := container.Run(ctx, taskCommand, quietIO()); err == nil {
			t.Error("Run made a pause pod with the step's earlier Jobs unasked")
		}
		if changes := podChanges(clientset); len(changes) != 0 {
			t.Errorf("pod changes = %v, want nothing made", changes)
		}
	})
}
