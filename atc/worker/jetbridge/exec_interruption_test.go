package jetbridge

// On the exec runtime the web waits on the exec stream. A pause pod lost with
// its node is told apart from the command's own exit by the pod's state.

import (
	"bytes"
	"context"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/watch"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"

	"github.com/concourse/concourse/atc/db"
	"github.com/concourse/concourse/atc/runtime"
)

func execProcessOn(clientset *fake.Clientset, executor PodExecutor) *execProcess {
	config := NewConfig("test-ns", "")
	container := &Container{
		handle:        "destroyed-handle",
		podName:       "destroyed-pod",
		metadata:      db.ContainerMetadata{Type: db.ContainerTypeTask},
		containerSpec: runtime.ContainerSpec{Type: db.ContainerTypeTask},
		clientset:     clientset,
		config:        config,
		properties:    map[string]string{},
	}
	return newExecProcess("proc-1", "destroyed-pod", clientset, config, container,
		executor, runtime.ProcessSpec{Path: "sh", Args: []string{"-c", "sleep 30"}},
		runtime.ProcessIO{Stdout: &bytes.Buffer{}, Stderr: &bytes.Buffer{}}, nil)
}

// signalOnPodWatch sends on the returned channel each time a watch on pods is
// opened, so a test changes the pod only once somebody would see it.
func signalOnPodWatch(clientset *fake.Clientset) <-chan struct{} {
	opened := make(chan struct{}, 16)
	clientset.PrependWatchReactor("pods", func(action k8stesting.Action) (bool, watch.Interface, error) {
		watcher, err := clientset.Tracker().Watch(action.GetResource(), action.GetNamespace(), action.(k8stesting.WatchActionImpl).ListOptions)
		if err != nil {
			return false, nil, err
		}
		opened <- struct{}{}
		return true, watcher, nil
	})
	return opened
}

func updatePausePod(t *testing.T, clientset *fake.Clientset, change func(*corev1.Pod)) {
	t.Helper()
	ctx := context.Background()
	pod, err := clientset.CoreV1().Pods("test-ns").Get(ctx, "destroyed-pod", metav1.GetOptions{})
	if err != nil {
		t.Errorf("getting the pause pod: %v", err)
		return
	}
	change(pod)
	if _, err := clientset.CoreV1().Pods("test-ns").Update(ctx, pod, metav1.UpdateOptions{}); err != nil {
		t.Errorf("updating the pause pod: %v", err)
	}
}

func nodeShutdownInFlight(pod *corev1.Pod) {
	// What the kubelet writes before it kills the containers: the reason and
	// the condition, with the phase still Running.
	pod.Status.Reason = "Terminated"
	pod.Status.Message = "Pod was terminated in response to imminent node shutdown."
	pod.Status.Conditions = []corev1.PodCondition{{
		Type: corev1.DisruptionTarget, Status: corev1.ConditionTrue, Reason: "TerminationByKubelet",
	}}
}

func TestExecPodDeletedBeforeItsCommandStartedIsAnInterruptionThatNeverStarted(t *testing.T) {
	pod := runningPausePod()
	pod.Spec.NodeName = ""
	pod.Status = corev1.PodStatus{Phase: corev1.PodPending}
	clientset := fake.NewSimpleClientset(pod)
	watching := signalOnPodWatch(clientset)
	go func() {
		<-watching
		_ = clientset.CoreV1().Pods("test-ns").Delete(context.Background(), "destroyed-pod", metav1.DeleteOptions{})
	}()

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	result, err := execProcessOn(clientset, &destroyingExecutor{}).Wait(ctx)
	wantInterruption(t, result, err, runtime.Interruption{
		Reason: runtime.InterruptionPodDeleted, Pod: "destroyed-pod", CommandStarted: false,
	})
}

func TestExecCommandKilledWithItsPodIsAnInterruptionThatHadStarted(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	t.Run("exit 143 during a node shutdown is the shutdown's", func(t *testing.T) {
		clientset := fake.NewSimpleClientset(runningPausePod())
		executor := &destroyingExecutor{exitCode: 143, onExec: func() { updatePausePod(t, clientset, nodeShutdownInFlight) }}
		result, err := execProcessOn(clientset, executor).Wait(ctx)
		wantInterruption(t, result, err, runtime.Interruption{
			Reason: runtime.InterruptionNodeLost, Pod: "destroyed-pod", Node: "node-1", CommandStarted: true,
		})
	})

	t.Run("exit 137 while a noticed pod is deleted is a preemption", func(t *testing.T) {
		clientset := fake.NewSimpleClientset(runningPausePod())
		executor := &destroyingExecutor{exitCode: 137, onExec: func() {
			updatePausePod(t, clientset, func(pod *corev1.Pod) {
				pod.Annotations = map[string]string{preemptionAnnotation: "true"}
				deleting := metav1.Now()
				pod.DeletionTimestamp = &deleting
			})
		}}
		result, err := execProcessOn(clientset, executor).Wait(ctx)
		wantInterruption(t, result, err, runtime.Interruption{
			Reason: runtime.InterruptionPreempted, Pod: "destroyed-pod", Node: "node-1", CommandStarted: true,
		})
	})

	// The controls: nothing happened to the pod, so the exit is the command's.
	for _, exit := range []int{143, 137, 1} {
		clientset := fake.NewSimpleClientset(runningPausePod())
		result, err := execProcessOn(clientset, &destroyingExecutor{exitCode: exit}).Wait(ctx)
		if err != nil || result.ExitStatus != exit {
			t.Errorf("Wait = (exit %d, %v), want the command's own exit %d", result.ExitStatus, err, exit)
		}
	}
}
