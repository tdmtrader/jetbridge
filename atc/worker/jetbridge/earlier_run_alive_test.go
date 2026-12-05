package jetbridge

// What the runtime says of a pod of an earlier run that is merely alive, of a
// pod it could not read, and of the question itself: whether it was answered.

import (
	"context"
	"errors"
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

// The engine reruns a build only when every step that could have a pod from
// before was asked about it and answered (runtime.WithEarlierRunsAnswer). A
// look that was cut short is no answer.
func TestTheRuntimeSaysWhenItHasAnsweredWhatTheEarlierRunsLeft(t *testing.T) {
	jobContainer := func(t *testing.T, resumed bool) (*fake.Clientset, *Container) {
		clientset := fake.NewSimpleClientset()
		jobControllerDouble(clientset, func(job *batchv1.Job) *corev1.Pod { return terminatedJobPod(job.Name+"-abcde", 0) })
		container := jobRuntimeContainer(t, clientset, db.ContainerTypeTask, runtime.ContainerSpec{Dir: "/tmp/build/task"})
		container.reused = resumed
		return clientset, container
	}

	t.Run("a first run, which has no earlier run", func(t *testing.T) {
		_, container := jobContainer(t, false)
		ctx, answered := runtime.WithEarlierRunsAnswer(context.Background())
		if _, err := container.Run(ctx, taskCommand, quietIO()); err != nil {
			t.Fatalf("Run: %v", err)
		}
		if !answered() {
			t.Error("a first run did not answer")
		}
	})

	t.Run("a run that looked and found nothing", func(t *testing.T) {
		_, container := jobContainer(t, true)
		ctx, answered := runtime.WithEarlierRunsAnswer(context.Background())
		if _, err := container.Run(ctx, taskCommand, quietIO()); err != nil {
			t.Fatalf("Run: %v", err)
		}
		if !answered() {
			t.Error("a run that found no pod of an earlier run did not answer")
		}
	})

	t.Run("a run that found a pod of an earlier run", func(t *testing.T) {
		clientset, container := jobContainer(t, true)
		if err := clientset.Tracker().Add(orphanedJobPod(container, "lost-pod")); err != nil {
			t.Fatal(err)
		}
		ctx, answered := runtime.WithEarlierRunsAnswer(context.Background())
		_, err := container.Run(ctx, taskCommand, quietIO())
		if _, interrupted := runtime.InterruptionOf(err); !interrupted {
			t.Fatalf("Run = %v, want the pod's interruption", err)
		}
		if !answered() {
			t.Error("a run that ended with the earlier pod's interruption did not answer")
		}
	})

	t.Run("a list of the step's pods cut by a cancellation", func(t *testing.T) {
		clientset, container := jobContainer(t, true)
		if err := clientset.Tracker().Add(orphanedJobPod(container, "lost-pod")); err != nil {
			t.Fatal(err)
		}
		clientset.PrependReactor("list", "pods", func(k8stesting.Action) (bool, k8sruntime.Object, error) {
			return true, nil, context.Canceled
		})
		ctx, answered := runtime.WithEarlierRunsAnswer(context.Background())
		_, err := container.Run(ctx, taskCommand, quietIO())
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("Run = %v, want the cancellation, as a build that is aborted has it", err)
		}
		if answered() {
			t.Error("a list that was cut short is taken for an answer: the pod it would have found is never asked about")
		}
		if jobs := stepJobs(t, clientset); len(jobs) != 0 {
			t.Errorf("Job %q is left, want the suspended Job deleted again", jobs[0].Name)
		}
	})

	t.Run("a read of the pause pod cut by a cancellation", func(t *testing.T) {
		clientset := fake.NewSimpleClientset()
		container := resumedExecContainer(clientset, &destroyingExecutor{}, db.ContainerTypeTask)
		clientset.PrependReactor("get", "pods", func(k8stesting.Action) (bool, k8sruntime.Object, error) {
			return true, nil, context.Canceled
		})
		ctx, answered := runtime.WithEarlierRunsAnswer(context.Background())
		_, err := container.Run(ctx, taskCommand, quietIO())
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("Run = %v, want the cancellation", err)
		}
		if answered() {
			t.Error("a read that was cut short is taken for an answer")
		}
		if changes := podChanges(clientset); len(changes) != 0 {
			t.Errorf("pods were changed (%v) on a read that was cut short", changes)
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
