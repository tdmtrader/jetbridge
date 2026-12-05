package jetbridge

// A step Job's pod lost with its node -- shut down, disrupted, or deleted --
// ends the step with a runtime.InterruptionError naming why, the pod and the
// node. It is never the command's own failure, whatever exit code the signal
// that killed it left behind.

import (
	"bytes"
	"context"
	"sync"
	"testing"
	"time"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/watch"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"

	"github.com/concourse/concourse/atc/db"
	"github.com/concourse/concourse/atc/runtime"
)

func waitOnStepJob(t *testing.T, clientset *fake.Clientset, pod func(name string) *corev1.Pod, during func(podName string)) (runtime.ProcessResult, error) {
	t.Helper()
	var podName string
	jobControllerDouble(clientset, func(job *batchv1.Job) *corev1.Pod {
		podName = job.Name + "-abcde"
		return pod(podName)
	})
	container := jobRuntimeContainer(t, clientset, db.ContainerTypeTask, runtime.ContainerSpec{Dir: "/tmp/build/task"})
	process, err := container.Run(context.Background(), runtime.ProcessSpec{Path: "sh", Args: []string{"-c", "sleep 60"}},
		runtime.ProcessIO{Stdout: &bytes.Buffer{}, Stderr: &bytes.Buffer{}})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if during != nil {
		go during(podName)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	return process.Wait(ctx)
}

func wantInterruption(t *testing.T, result runtime.ProcessResult, err error, want runtime.Interruption) {
	t.Helper()
	if err == nil {
		t.Fatalf("Wait = (exit %d, nil), want an interruption: the exit was believed as the command's own", result.ExitStatus)
	}
	got, ok := runtime.InterruptionOf(err)
	if !ok {
		t.Fatalf("Wait error = %T: %v, want a runtime.InterruptionError", err, err)
	}
	if got != want {
		t.Fatalf("interruption = %+v, want %+v (error: %v)", got, want, err)
	}
}

func TestAStepJobPodEndedByNodeShutdownIsAnInterruption(t *testing.T) {
	result, err := waitOnStepJob(t, fake.NewSimpleClientset(), func(name string) *corev1.Pod {
		pod := terminatedJobPod(name, 143)
		pod.Status.Reason = "Terminated"
		pod.Status.Message = "Pod was terminated in response to imminent node shutdown."
		return pod
	}, nil)
	wantInterruption(t, result, err, runtime.Interruption{
		Reason: runtime.InterruptionNodeLost, Pod: "p-j-b1-task-stephand-abcde", Node: "node-1", CommandStarted: true,
	})
}

func TestAStepJobPodKilledUnderADisruptionIsNotTheCommandsOwnFailure(t *testing.T) {
	result, err := waitOnStepJob(t, fake.NewSimpleClientset(), func(name string) *corev1.Pod {
		pod := terminatedJobPod(name, 137)
		// Main's terminated status can be seen before the phase turns Failed.
		pod.Status.Phase = corev1.PodRunning
		pod.Status.Conditions = []corev1.PodCondition{{
			Type: corev1.DisruptionTarget, Status: corev1.ConditionTrue, Reason: "DeletionByPodGC",
		}}
		return pod
	}, nil)
	wantInterruption(t, result, err, runtime.Interruption{
		Reason: runtime.InterruptionNodeLost, Pod: "p-j-b1-task-stephand-abcde", Node: "node-1", CommandStarted: true,
	})
}

func TestAStepJobPodDeletedWhileItsCommandRunsIsAnInterruption(t *testing.T) {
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
	result, err := waitOnStepJob(t, clientset, func(name string) *corev1.Pod {
		pod := terminatedJobPod(name, 0)
		pod.Status = corev1.PodStatus{Phase: corev1.PodRunning, ContainerStatuses: []corev1.ContainerStatus{{
			Name: mainContainerName, State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{}},
		}}}
		return pod
	}, func(podName string) {
		<-watching
		_ = clientset.CoreV1().Pods("test-ns").Delete(context.Background(), podName, metav1.DeleteOptions{})
	})
	wantInterruption(t, result, err, runtime.Interruption{
		Reason: runtime.InterruptionPodDeleted, Pod: "p-j-b1-task-stephand-abcde", Node: "node-1", CommandStarted: true,
	})
}

// A web that restarted finds the step's pod already ended. What ended it is
// still on the pod, and the exit it left is still not the command's own.
func TestAttachingToAStepJobPodLostWithItsNodeReportsTheInterruption(t *testing.T) {
	ctx := context.Background()
	clientset := fake.NewSimpleClientset()
	container := jobRuntimeContainer(t, clientset, db.ContainerTypeTask, runtime.ContainerSpec{Dir: "/tmp/build/task"})
	job := &batchv1.Job{ObjectMeta: metav1.ObjectMeta{Name: container.podName, Namespace: "test-ns", UID: "job-uid"}}
	if _, err := clientset.BatchV1().Jobs("test-ns").Create(ctx, job, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	// No main status at all: the kubelet went before it reported one, and
	// the exit-code fallback would read this as the command's exit 1.
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "job-pod", Namespace: "test-ns",
			Labels: map[string]string{jobNameLabelKey: container.podName, jobUIDLabelKey: "job-uid"}},
		Spec:   corev1.PodSpec{NodeName: "node-1", Containers: []corev1.Container{{Name: mainContainerName}}},
		Status: corev1.PodStatus{Phase: corev1.PodFailed, Reason: "Shutdown"},
	}
	if _, err := clientset.CoreV1().Pods("test-ns").Create(ctx, pod, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	process, err := container.Attach(ctx, "p", runtime.ProcessIO{})
	if err != nil {
		t.Fatalf("Attach = %v, want a process that reports the interruption: an attach error makes Run replace the Job and run the command again", err)
	}
	result, err := process.Wait(ctx)
	wantInterruption(t, result, err, runtime.Interruption{
		Reason: runtime.InterruptionNodeLost, Pod: "job-pod", Node: "node-1", CommandStarted: false,
	})
}

// A node that is deleted takes its pods with it. The Job is left failed by
// its pod failure policy, whose one rule is a disrupted pod, with no pod to
// say more. A web that restarted reports that, and does not make a new Job.
func TestAttachingToAStepJobFailedByItsPodFailurePolicyWithNoPodReportsAnInterruption(t *testing.T) {
	ctx := context.Background()
	clientset := fake.NewSimpleClientset()
	container := jobRuntimeContainer(t, clientset, db.ContainerTypeTask, runtime.ContainerSpec{Dir: "/tmp/build/task"})
	job := &batchv1.Job{
		ObjectMeta: metav1.ObjectMeta{Name: container.podName, Namespace: "test-ns", UID: "job-uid"},
		Status: batchv1.JobStatus{Conditions: []batchv1.JobCondition{{
			Type: batchv1.JobFailed, Status: corev1.ConditionTrue, Reason: "PodFailurePolicy",
		}}},
	}
	if _, err := clientset.BatchV1().Jobs("test-ns").Create(ctx, job, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	process, err := container.Attach(ctx, "p", runtime.ProcessIO{})
	if err != nil {
		t.Fatalf("Attach = %v, want a process that reports the interruption", err)
	}
	result, err := process.Wait(ctx)
	wantInterruption(t, result, err, runtime.Interruption{
		Reason: runtime.InterruptionEvicted, CommandStarted: true,
	})
}
