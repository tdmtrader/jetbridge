package jetbridge

import (
	"context"
	"errors"
	"testing"

	"github.com/concourse/concourse/atc/runtime"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func TestInterruptionReasonForPodUsesOnlyTerminalStructuredKubernetesState(t *testing.T) {
	tests := []struct {
		name    string
		pod     *corev1.Pod
		deleted bool
		want    runtime.InterruptionReason
		ok      bool
	}{
		{
			name: "failed eviction",
			pod:  &corev1.Pod{Status: corev1.PodStatus{Phase: corev1.PodFailed, Reason: "Evicted"}},
			want: runtime.InterruptionEvicted,
			ok:   true,
		},
		{
			name: "failed node shutdown",
			pod:  &corev1.Pod{Status: corev1.PodStatus{Phase: corev1.PodFailed, Reason: "Shutdown"}},
			want: runtime.InterruptionNodeLost,
			ok:   true,
		},
		{
			name: "terminal disruption target",
			pod: &corev1.Pod{Status: corev1.PodStatus{
				Phase: corev1.PodFailed,
				Conditions: []corev1.PodCondition{{
					Type: corev1.DisruptionTarget, Status: corev1.ConditionTrue, Reason: "PreemptionByScheduler",
				}},
			}},
			want: runtime.InterruptionPreempted,
			ok:   true,
		},
		{
			name: "explicit preemption annotation on deletion",
			pod: &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Annotations: map[string]string{
				preemptionAnnotation: "true",
			}}},
			deleted: true,
			want:    runtime.InterruptionPreempted,
			ok:      true,
		},
		{
			name:    "ordinary deletion",
			pod:     &corev1.Pod{},
			deleted: true,
			want:    runtime.InterruptionPodDeleted,
			ok:      true,
		},
		{
			name: "free form message is not lifecycle evidence",
			pod: &corev1.Pod{Status: corev1.PodStatus{
				Phase: corev1.PodFailed, Reason: "Error", Message: "node lost then evicted by preemption",
			}},
		},
		// What the kubelet's graceful node shutdown writes, by its source
		// (nodeshutdown manager): phase Failed, reason "Terminated", message
		// "Pod was terminated in response to imminent node shutdown.", and a
		// DisruptionTarget condition TerminationByKubelet. A pod it refuses
		// while shutting down is Failed with reason "NodeShutdown".
		{
			name: "failed by graceful node shutdown",
			pod:  &corev1.Pod{Status: corev1.PodStatus{Phase: corev1.PodFailed, Reason: "Terminated"}},
			want: runtime.InterruptionNodeLost,
			ok:   true,
		},
		{
			name: "graceful node shutdown outranks its own kubelet termination condition",
			pod: &corev1.Pod{Status: corev1.PodStatus{
				Phase: corev1.PodFailed, Reason: "Terminated",
				Conditions: []corev1.PodCondition{{
					Type: corev1.DisruptionTarget, Status: corev1.ConditionTrue, Reason: "TerminationByKubelet",
				}},
			}},
			want: runtime.InterruptionNodeLost,
			ok:   true,
		},
		{
			name: "refused by a node that is shutting down",
			pod:  &corev1.Pod{Status: corev1.PodStatus{Phase: corev1.PodFailed, Reason: "NodeShutdown"}},
			want: runtime.InterruptionNodeLost,
			ok:   true,
		},
		{
			name: "node shutdown after a preemption notice",
			pod: &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{Annotations: map[string]string{preemptionAnnotation: "true"}},
				Status:     corev1.PodStatus{Phase: corev1.PodFailed, Reason: "Terminated"},
			},
			want: runtime.InterruptionPreempted,
			ok:   true,
		},
		{
			name: "kubelet termination without a shutdown is an eviction",
			pod: &corev1.Pod{Status: corev1.PodStatus{
				Phase: corev1.PodFailed, Reason: "Evicted",
				Conditions: []corev1.PodCondition{{
					Type: corev1.DisruptionTarget, Status: corev1.ConditionTrue, Reason: "TerminationByKubelet",
				}},
			}},
			want: runtime.InterruptionEvicted,
			ok:   true,
		},
		// A command killed by the signal of its pod's termination exits 143
		// (SIGTERM) or 137 (SIGKILL). With evidence the pod was being taken,
		// that exit is the signal's and not the command's own, whatever phase
		// the pod reports when it is seen.
		{
			name: "signal exit under a disruption, phase not yet Failed",
			pod: &corev1.Pod{Status: corev1.PodStatus{
				Phase:             corev1.PodRunning,
				ContainerStatuses: mainExited(143),
				Conditions: []corev1.PodCondition{{
					Type: corev1.DisruptionTarget, Status: corev1.ConditionTrue, Reason: "EvictionByEvictionAPI",
				}},
			}},
			want: runtime.InterruptionEvicted,
			ok:   true,
		},
		{
			name: "signal exit under a disruption of a reason this code does not know",
			pod: &corev1.Pod{Status: corev1.PodStatus{
				Phase:             corev1.PodFailed,
				ContainerStatuses: mainExited(137),
				Conditions: []corev1.PodCondition{{
					Type: corev1.DisruptionTarget, Status: corev1.ConditionTrue, Reason: "SomethingNewer",
				}},
			}},
			want: runtime.InterruptionEvicted,
			ok:   true,
		},
		{
			name: "signal exit while the pod is being deleted",
			pod: &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{DeletionTimestamp: &metav1.Time{}},
				Status:     corev1.PodStatus{Phase: corev1.PodFailed, ContainerStatuses: mainExited(143)},
			},
			want: runtime.InterruptionPodDeleted,
			ok:   true,
		},
		{
			name: "signal exit after a preemption notice",
			pod: &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{Annotations: map[string]string{preemptionAnnotation: "true"}},
				Status:     corev1.PodStatus{Phase: corev1.PodFailed, ContainerStatuses: mainExited(137)},
			},
			want: runtime.InterruptionPreempted,
			ok:   true,
		},
		{
			name: "a signal exit with nothing happening to the pod is the command's own",
			pod:  &corev1.Pod{Status: corev1.PodStatus{Phase: corev1.PodFailed, ContainerStatuses: mainExited(143)}},
		},
		{
			name: "the command's own exit stands while its pod is being deleted",
			pod: &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{DeletionTimestamp: &metav1.Time{}},
				Status:     corev1.PodStatus{Phase: corev1.PodFailed, ContainerStatuses: mainExited(1)},
			},
		},
		{
			name: "a finished command stands while its pod is being deleted",
			pod: &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{DeletionTimestamp: &metav1.Time{}},
				Status:     corev1.PodStatus{Phase: corev1.PodSucceeded, ContainerStatuses: mainExited(0)},
			},
		},
		{
			name: "impending annotation is not interruption",
			pod: &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Annotations: map[string]string{
				preemptionAnnotation: "true",
			}}},
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			got, ok := interruptionReasonForPod(test.pod, test.deleted)
			if got != test.want || ok != test.ok {
				t.Fatalf("interruptionReasonForPod() = (%q, %t), want (%q, %t)", got, ok, test.want, test.ok)
			}
		})
	}
}

func mainExited(code int32) []corev1.ContainerStatus {
	return []corev1.ContainerStatus{{Name: mainContainerName, State: corev1.ContainerState{
		Terminated: &corev1.ContainerStateTerminated{ExitCode: code},
	}}}
}

// The interruption names what was lost: the pod, the node it was bound to,
// and whether the command had started, which only the caller knows.
func TestInterruptionErrorForPodNamesThePodItsNodeAndWhetherTheCommandStarted(t *testing.T) {
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "task-abc"},
		Spec:       corev1.PodSpec{NodeName: "spot-1"},
		Status:     corev1.PodStatus{Phase: corev1.PodFailed, Reason: "Terminated"},
	}
	for _, started := range []bool{false, true} {
		err := interruptionErrorForPod(pod, false, started, nil)
		if err == nil {
			t.Fatal("a pod ended by node shutdown is not an interruption")
		}
		want := runtime.Interruption{Reason: runtime.InterruptionNodeLost, Pod: "task-abc", Node: "spot-1", CommandStarted: started}
		if err.Interruption() != want {
			t.Fatalf("interruption = %+v, want %+v", err.Interruption(), want)
		}
	}
}

// The job runtime believes main's exit code. A 143 that came with the pod's
// disruption is not the command's own failure.
func TestPodStatePolicyDoesNotBelieveASignalExitUnderADisruption(t *testing.T) {
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "task-abc"},
		Spec:       corev1.PodSpec{NodeName: "spot-1"},
		Status: corev1.PodStatus{
			Phase:             corev1.PodRunning,
			ContainerStatuses: mainExited(143),
			Conditions: []corev1.PodCondition{{
				Type: corev1.DisruptionTarget, Status: corev1.ConditionTrue, Reason: "DeletionByPodGC",
			}},
		},
	}
	state := podStateFor(pod, true)
	if state.complete {
		t.Fatalf("exit %d was believed as the command's own", state.result.ExitStatus)
	}
	lost, ok := runtime.InterruptionOf(state.err)
	want := runtime.Interruption{Reason: runtime.InterruptionNodeLost, Pod: "task-abc", Node: "spot-1", CommandStarted: true}
	if !ok || lost != want {
		t.Fatalf("state.err = %v (%+v), want the interruption %+v", state.err, lost, want)
	}

	// The control: the same exit with nothing happening to the pod stands.
	pod.Status.Conditions = nil
	pod.Status.Phase = corev1.PodFailed
	state = podStateFor(pod, true)
	if !state.complete || state.result.ExitStatus != 143 || state.err != nil {
		t.Fatalf("state = %+v, want the command's own exit 143", state)
	}
}

func TestPreferContextCancellationOverInterruption(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	err := preferContextCancellation(ctx, runtime.NewInterruptionError(
		runtime.Interruption{Reason: runtime.InterruptionPodDeleted}, ErrPodDeleted))
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("error = %v, want context cancellation", err)
	}
	var interruption runtime.InterruptionError
	if errors.As(err, &interruption) {
		t.Fatalf("cancellation was classified as interruption %q", interruption.InterruptionReason())
	}
}
