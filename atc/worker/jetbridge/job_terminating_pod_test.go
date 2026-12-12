package jetbridge

// A step Job's pod that Kubernetes has marked for deletion and that does not
// end: its node stopped answering, the taint manager deleted the pod after
// its toleration ran out, and no kubelet is there to end it. The pod reads
// Running, with a deletion timestamp, for as long as its Node object stands.
// The step ends with the interruption then, as on the exec step runtime, and
// what follows is the repeat's rule: the earlier run is waited on until it is
// known dead, and the step is not run again when it is not.

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	k8sruntime "k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/watch"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"

	"github.com/concourse/concourse/atc/db"
	"github.com/concourse/concourse/atc/runtime"
)

// markedForDeletion is pod as the taint manager leaves it on a node that
// stopped answering: a deletion timestamp and the disruption condition, the
// phase and the container statuses as the kubelet last wrote them.
func markedForDeletion(pod *corev1.Pod) *corev1.Pod {
	deleting := metav1.Now()
	pod.DeletionTimestamp = &deleting
	pod.Status.Conditions = append(pod.Status.Conditions, corev1.PodCondition{
		Type: corev1.DisruptionTarget, Status: corev1.ConditionTrue, Reason: "DeletionByTaintManager",
	})
	return pod
}

func TestAStepJobPodMarkedForDeletionThatDoesNotEndIsAnInterruption(t *testing.T) {
	const podName = "p-j-b1-task-stephand-abcde"

	t.Run("marked while its command runs", func(t *testing.T) {
		clientset := fake.NewSimpleClientset()
		watching := make(chan struct{})
		var once sync.Once
		clientset.PrependWatchReactor("pods", func(action k8stesting.Action) (bool, watch.Interface, error) {
			watcher, err := clientset.Tracker().Watch(action.GetResource(), action.GetNamespace(), action.(k8stesting.WatchActionImpl).ListOptions)
			if err != nil {
				return false, nil, err
			}
			once.Do(func() { close(watching) })
			return true, watcher, nil
		})
		started := time.Now()
		result, err := waitOnStepJob(t, clientset, func(name string) *corev1.Pod {
			return runningJobPod(name, "node-1")
		}, func(name string) {
			<-watching
			pod := markedForDeletion(runningJobPod(name, "node-1"))
			pod.Namespace = "test-ns"
			_ = clientset.Tracker().Update(schema.GroupVersionResource{Version: "v1", Resource: "pods"}, pod, "test-ns")
		})
		wantInterruption(t, result, err, runtime.Interruption{
			Reason: runtime.InterruptionEvicted, Pod: podName, Node: "node-1", CommandStarted: true,
		})
		if waited := time.Since(started); waited > 10*time.Second {
			t.Errorf("the step ended %s after its pod was marked for deletion", waited)
		}
		// The pod is not said to have ended: only that it is being deleted.
		if !strings.Contains(err.Error(), "is being deleted") || !strings.Contains(err.Error(), "has not ended") {
			t.Errorf("the interruption says %q, want it to say the pod is being deleted and its command has not ended", err)
		}
	})

	t.Run("already marked when the step comes to follow it, by a plain deletion", func(t *testing.T) {
		result, err := waitOnStepJob(t, fake.NewSimpleClientset(), func(name string) *corev1.Pod {
			pod := runningJobPod(name, "node-1")
			deleting := metav1.Now()
			pod.DeletionTimestamp = &deleting
			return pod
		}, nil)
		wantInterruption(t, result, err, runtime.Interruption{
			Reason: runtime.InterruptionPodDeleted, Pod: podName, Node: "node-1", CommandStarted: true,
		})
	})

	t.Run("marked before its command started", func(t *testing.T) {
		result, err := waitOnStepJob(t, fake.NewSimpleClientset(), func(name string) *corev1.Pod {
			pod := markedForDeletion(runningJobPod(name, "node-1"))
			pod.Status.Phase = corev1.PodPending
			pod.Status.ContainerStatuses = nil
			return pod
		}, nil)
		wantInterruption(t, result, err, runtime.Interruption{
			Reason: runtime.InterruptionEvicted, Pod: podName, Node: "node-1", CommandStarted: false,
		})
	})

	// The exit main recorded is the command's: a pod that is being deleted
	// after its command ended has lost nothing.
	t.Run("a command that had ended keeps its exit", func(t *testing.T) {
		result, err := waitOnStepJob(t, fake.NewSimpleClientset(), func(name string) *corev1.Pod {
			pod := markedForDeletion(terminatedJobPod(name, 0))
			pod.Status.Phase = corev1.PodRunning
			return pod
		}, nil)
		if err != nil || result.ExitStatus != 0 {
			t.Fatalf("Wait = (exit %d, %v), want the command's exit 0", result.ExitStatus, err)
		}
	})
}

// The interruption is not the proof that the command ended. The run's Job is
// deleted, the pod is left to its node, and the repeat is set up only once
// the pod is terminal or has left the API.
func TestAStepJobPodStuckBeingDeletedIsNotRunBesideAndIsRunAgainOnceItIsGone(t *testing.T) {
	ctx := context.Background()
	command := runtime.ProcessSpec{ID: "task", Path: "sh", Args: []string{"-c", "make"}}
	io := runtime.ProcessIO{Stdout: &bytes.Buffer{}, Stderr: &bytes.Buffer{}}
	pods := schema.GroupVersionResource{Version: "v1", Resource: "pods"}

	// lose runs a step whose pod is marked for deletion on a node that does
	// not answer, and returns the clientset, the forced deletions seen, and
	// how many Jobs were made.
	lose := func(t *testing.T) (*fake.Clientset, *[]string, *int) {
		t.Helper()
		clientset := fake.NewSimpleClientset(readyNode("node-1", nil), readyNode("node-2", nil))
		jobsMade := 0
		jobControllerDouble(clientset, func(job *batchv1.Job) *corev1.Pod {
			jobsMade++
			if jobsMade == 1 {
				return markedForDeletion(runningJobPod("lost-pod", "node-1"))
			}
			pod := terminatedJobPod(job.Name+"-again", 0)
			pod.Spec.NodeName = "node-2"
			return pod
		}, podsLeftTerminating())
		var forced []string
		clientset.PrependReactor("delete", "pods", func(action k8stesting.Action) (bool, k8sruntime.Object, error) {
			deletion := action.(k8stesting.DeleteActionImpl)
			if grace := deletion.DeleteOptions.GracePeriodSeconds; grace != nil && *grace == 0 {
				forced = append(forced, deletion.Name)
			}
			// No kubelet confirms: the deletion is recorded and the pod stays.
			return true, nil, nil
		})
		first := jobRuntimeContainer(t, clientset, db.ContainerTypeTask, runtime.ContainerSpec{Dir: "/d"})
		process, err := runtime.AttachOrRun(ctx, first, command, io)
		if err != nil {
			t.Fatalf("first run: %v", err)
		}
		waitCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
		defer cancel()
		result, err := process.Wait(waitCtx)
		wantInterruption(t, result, err, runtime.Interruption{
			Reason: runtime.InterruptionEvicted, Pod: "lost-pod", Node: "node-1", CommandStarted: true,
		})
		return clientset, &forced, &jobsMade
	}
	podIsThere := func(clientset *fake.Clientset) bool {
		_, err := clientset.CoreV1().Pods("test-ns").Get(ctx, "lost-pod", metav1.GetOptions{})
		return err == nil
	}

	t.Run("while the pod neither ends nor leaves the API the step is not run again", func(t *testing.T) {
		clientset, forced, jobsMade := lose(t)
		again := jobRuntimeContainer(t, clientset, db.ContainerTypeTask, runtime.ContainerSpec{Dir: "/d", Repeat: repeatOf(1, "node-1")})
		started := time.Now()
		err := again.prepareRepeat(ctx)
		if !errors.Is(err, runtime.ErrRepeatNotStarted) || !errors.Is(err, runtime.ErrEarlierRunMayBeAlive) {
			t.Fatalf("prepareRepeat = %v, want a repeat not started because the earlier run may be alive", err)
		}
		if waited := time.Since(started); waited < interruptedRunGrace {
			t.Errorf("the repeat was refused after %s, before the wait of %s", waited, interruptedRunGrace)
		}
		for _, want := range []string{"lost-pod", "node-1", "has not ended and has not left the API", "may still be running"} {
			if !strings.Contains(err.Error(), want) {
				t.Errorf("the refusal %q does not say %q", err, want)
			}
		}
		if len(*forced) != 0 || !podIsThere(clientset) {
			t.Errorf("forced %v, pod still there %v; want the pod left alone", *forced, podIsThere(clientset))
		}
		if *jobsMade != 1 {
			t.Errorf("%d Jobs were made, want 1: nothing is run beside the pod", *jobsMade)
		}
	})

	// The Node is deleted, or tainted out-of-service: Kubernetes removes the
	// pod, and that is its word that nothing of it runs.
	t.Run("once the pod has left the API the step is run again on another node", func(t *testing.T) {
		clientset, forced, jobsMade := lose(t)
		go func() {
			time.Sleep(interruptedRunGrace / 3)
			_ = clientset.Tracker().Delete(pods, "test-ns", "lost-pod")
		}()
		again := jobRuntimeContainer(t, clientset, db.ContainerTypeTask, runtime.ContainerSpec{Dir: "/d", Repeat: repeatOf(1, "node-1")})
		if err := again.prepareRepeat(ctx); err != nil {
			t.Fatalf("prepareRepeat: %v", err)
		}
		process, err := runtime.AttachOrRun(ctx, again, command, io)
		if err != nil {
			t.Fatalf("the repeat: %v", err)
		}
		result, err := process.Wait(ctx)
		if err != nil || result.ExitStatus != 0 {
			t.Fatalf("the repeat = (exit %d, %v), want the second run's exit 0", result.ExitStatus, err)
		}
		if *jobsMade != 2 || len(*forced) != 0 {
			t.Errorf("%d Jobs were made and %v forced, want 2 and none", *jobsMade, *forced)
		}
	})
}
