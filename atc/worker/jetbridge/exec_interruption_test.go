package jetbridge

// On the exec runtime the web waits on the exec stream. A pause pod lost with
// its node is told apart from the command's own exit by the pod's state, and
// a watch beside the command ends the wait when the pod goes, so the step
// reports the classified interruption instead of hanging on the stream.

import (
	"bytes"
	"context"
	"io"
	"strings"
	"sync"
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

// A test does not wait out the production settle, or the production drain.
func init() {
	execLossSettle = 300 * time.Millisecond
	execLossDrain = 300 * time.Millisecond
}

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

	// The stream carries the signal's exit out before the kubelet's status
	// reaches the API server. The exit is not believed until the pod has had
	// a moment to say what happened to it.
	t.Run("exit 143 whose cause reaches the API a moment later", func(t *testing.T) {
		clientset := fake.NewSimpleClientset(runningPausePod())
		var late sync.WaitGroup
		executor := &destroyingExecutor{exitCode: 143, onExec: func() {
			late.Add(1)
			go func() {
				defer late.Done()
				time.Sleep(50 * time.Millisecond)
				updatePausePod(t, clientset, nodeShutdownInFlight)
			}()
		}}
		result, err := execProcessOn(clientset, executor).Wait(ctx)
		late.Wait()
		wantInterruption(t, result, err, runtime.Interruption{
			Reason: runtime.InterruptionNodeLost, Pod: "destroyed-pod", Node: "node-1", CommandStarted: true,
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

func TestExecWaitEndsWhenThePodIsLostWhileTheCommandRuns(t *testing.T) {
	for name, tc := range map[string]struct {
		lose func(t *testing.T, clientset *fake.Clientset)
		want runtime.InterruptionReason
	}{
		"deleted": {
			lose: func(t *testing.T, clientset *fake.Clientset) {
				if err := clientset.CoreV1().Pods("test-ns").Delete(context.Background(), "destroyed-pod", metav1.DeleteOptions{}); err != nil {
					t.Errorf("deleting the pause pod: %v", err)
				}
			},
			want: runtime.InterruptionPodDeleted,
		},
		"failed by a node shutdown": {
			lose: func(t *testing.T, clientset *fake.Clientset) {
				updatePausePod(t, clientset, func(pod *corev1.Pod) {
					pod.Status.Phase = corev1.PodFailed
					pod.Status.Reason = "Shutdown"
				})
			},
			want: runtime.InterruptionNodeLost,
		},
		"being deleted after a preemption notice": {
			lose: func(t *testing.T, clientset *fake.Clientset) {
				updatePausePod(t, clientset, func(pod *corev1.Pod) {
					pod.Annotations = map[string]string{preemptionAnnotation: "true"}
					deleting := metav1.Now()
					pod.DeletionTimestamp = &deleting
				})
			},
			want: runtime.InterruptionPreempted,
		},
	} {
		t.Run(name, func(t *testing.T) {
			clientset := fake.NewSimpleClientset(runningPausePod())
			watching := signalOnPodWatch(clientset)
			started := make(chan struct{}, 1)
			go func() {
				<-started
				// Readiness saw the pod Running on its first read and opened
				// no watch, so the first one opened is beside the command.
				select {
				case <-watching:
				case <-time.After(10 * time.Second):
					t.Error("no pod watch was opened beside the running command")
					return
				}
				tc.lose(t, clientset)
			}()

			// The stream never ends on its own: only the watch can end the wait.
			ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
			defer cancel()
			result, err := execProcessOn(clientset, cancelledOutputExecutor{started: started}).Wait(ctx)
			if ctx.Err() != nil {
				t.Fatalf("Wait hung on the exec stream until the test's deadline: %v", err)
			}
			wantInterruption(t, result, err, runtime.Interruption{
				Reason: tc.want, Pod: "destroyed-pod", Node: "node-1", CommandStarted: true,
			})
		})
	}
}

// The control: a pod that is fine is left to its command.
func TestExecPodWatchLeavesARunningCommandAlone(t *testing.T) {
	clientset := fake.NewSimpleClientset(runningPausePod())
	watching := signalOnPodWatch(clientset)
	started := make(chan struct{}, 1)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() {
		<-started
		<-watching
		// An update that takes nothing away.
		updatePausePod(t, clientset, func(pod *corev1.Pod) { pod.Labels = map[string]string{"touched": "true"} })
		time.Sleep(200 * time.Millisecond)
		cancel()
	}()
	_, err := execProcessOn(clientset, cancelledOutputExecutor{started: started}).Wait(ctx)
	if _, lost := runtime.InterruptionOf(err); lost {
		t.Fatalf("Wait = %v: a surviving pod was reported lost", err)
	}
}

// Kubernetes can mark a pod a disruption target and then abandon the
// disruption, clearing the condition later. A pod that is neither being
// deleted nor ended has lost nothing, so its command is left to finish.
func TestExecCommandOnAPodOnlyMarkedADisruptionTargetIsLeftToFinish(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	clientset := fake.NewSimpleClientset(runningPausePod())
	executor := &destroyingExecutor{onExec: func() {
		updatePausePod(t, clientset, func(pod *corev1.Pod) {
			pod.Status.Conditions = []corev1.PodCondition{{
				Type: corev1.DisruptionTarget, Status: corev1.ConditionTrue, Reason: "EvictionByEvictionAPI",
			}}
		})
		// Long enough for the watch beside the exec to see the condition.
		time.Sleep(500 * time.Millisecond)
	}}
	result, err := execProcessOn(clientset, executor).Wait(ctx)
	if err != nil {
		t.Fatalf("a command on a pod that was only marked a disruption target was ended: %v", err)
	}
	if result.ExitStatus != 0 {
		t.Fatalf("exit status %d, want the command's own 0", result.ExitStatus)
	}
}

// lastWordsExecutor is a command whose stream outlives the first sign that
// its pod is going: it says the command started, waits for lost, then writes
// a last line and ends with the exit a killed command leaves. It records
// whether its context had been ended under it by then.
type lastWordsExecutor struct {
	started chan struct{}
	lost    chan struct{}
	cut     chan bool
}

func (e lastWordsExecutor) ExecInPod(ctx context.Context, _, _, _ string, _ []string, _ io.Reader, stdout, _ io.Writer, _ bool, attrs ExecAttrs) error {
	if attrs.Accepted != nil {
		attrs.Accepted()
	}
	signalStarted(e.started)
	<-e.lost
	e.cut <- ctx.Err() != nil
	_, _ = io.WriteString(stdout, "last words\n")
	return &ExecExitError{ExitCode: 137}
}

// A pod that is being deleted ends its own exec stream within moments, and
// what the stream still carries -- the command's last output, its exit -- is
// the step's. The watch only cuts a stream that stays open.
func TestExecOnAPodBeingDeletedIsLeftToDeliverWhatItsStreamStillCarries(t *testing.T) {
	clientset := fake.NewSimpleClientset(runningPausePod())
	watching := signalOnPodWatch(clientset)
	executor := lastWordsExecutor{started: make(chan struct{}, 1), lost: make(chan struct{}), cut: make(chan bool, 1)}
	go func() {
		<-executor.started
		select {
		case <-watching:
		case <-time.After(10 * time.Second):
			t.Error("no pod watch was opened beside the running command")
		}
		updatePausePod(t, clientset, func(pod *corev1.Pod) {
			deleting := metav1.Now()
			pod.DeletionTimestamp = &deleting
		})
		// Long enough for the watch to have seen the deletion, and well
		// inside the drain.
		time.Sleep(100 * time.Millisecond)
		close(executor.lost)
	}()

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	process := execProcessOn(clientset, executor)
	result, err := process.Wait(ctx)
	if <-executor.cut {
		t.Error("the exec was ended as soon as its pod was being deleted, with its stream still delivering")
	}
	if out := process.processIO.Stdout.(*bytes.Buffer).String(); !strings.Contains(out, "last words") {
		t.Errorf("stdout = %q: the output the stream carried after the deletion began was lost", out)
	}
	wantInterruption(t, result, err, runtime.Interruption{
		Reason: runtime.InterruptionPodDeleted, Pod: "destroyed-pod", Node: "node-1", CommandStarted: true,
	})
	if !strings.Contains(err.Error(), "exit code 137") {
		t.Errorf("error = %v: the exit the stream reported is not in it", err)
	}
}
