package jetbridge

import (
	"context"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes/fake"
)

// A Run credential's delivery holds its producer's pod to the session
// lifetime as the pod's activeDeadlineSeconds, which is also what a stop
// cuts. A pod carrying a session deadline must still be stopped at once.
func TestStoppingAStepJobPodCutsItsSessionDeadline(t *testing.T) {
	pod := runningJobPod("job-pod", "node-1")
	pod.Namespace = "test-ns"
	pod.Status.StartTime = &metav1.Time{Time: time.Now().Add(-time.Minute)}
	session := int64(32 * 60)
	pod.Spec.ActiveDeadlineSeconds = &session
	clientset := fake.NewSimpleClientset(pod)

	if err := stopStepJobPod(context.Background(), clientset, "test-ns", "job-pod", types.UID("uid-job-pod")); err != nil {
		t.Fatalf("stopStepJobPod: %v", err)
	}
	stopped, err := clientset.CoreV1().Pods("test-ns").Get(context.Background(), "job-pod", metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if got := stopped.Spec.ActiveDeadlineSeconds; got == nil || *got < 61 || *got > 62 {
		t.Fatalf("activeDeadlineSeconds = %v, want what the pod had run (61): the session deadline kept the stop from landing", deref(got))
	}
}

// When the session lifetime runs out the kubelet ends the pod: it is Failed
// with reason DeadlineExceeded and main's terminated status. That is how a
// stopped step Job pod ends too, and it is the command's own end -- its exit,
// as the launcher recorded it -- never an interruption, which would have the
// step run again elsewhere with a credential that is spent.
func TestAPodEndedByItsSessionDeadlineEndsWithItsCommandsExit(t *testing.T) {
	session := int64(32 * 60)
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "job-pod"},
		Spec:       corev1.PodSpec{NodeName: "node-1", ActiveDeadlineSeconds: &session},
		Status: corev1.PodStatus{
			Phase: corev1.PodFailed, Reason: "DeadlineExceeded", Message: "Pod was active on the node longer than the specified deadline",
			ContainerStatuses: []corev1.ContainerStatus{{Name: mainContainerName, State: corev1.ContainerState{
				Terminated: &corev1.ContainerStateTerminated{ExitCode: 143, Reason: "Error", Message: `{"exit":143}`},
			}}},
		},
	}
	for _, commandStarted := range []bool{true, false} {
		state := podStateFor(pod, commandStarted)
		if !state.complete || state.result.ExitStatus != 143 || state.err != nil || state.failureReason != "" {
			t.Errorf("podStateFor(commandStarted=%t) = %+v, want the command's own exit 143", commandStarted, state)
		}
	}
	if interruption := interruptionErrorForPod(pod, false, true, nil); interruption != nil {
		t.Errorf("the deadline was read as the interruption %v", interruption)
	}
	exit, undelivered, err := jobPodExit(pod)
	if err != nil || exit != 143 || undelivered {
		t.Errorf("jobPodExit = %d, %t, %v; want the launcher's recorded exit 143", exit, undelivered, err)
	}
}
