package jetbridge

import (
	"context"
	"io"
	"slices"
	"sync"
	"testing"

	"code.cloudfoundry.org/lager/v3/lagertest"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"
)

// podExecRecorder records every exec and runs nothing.
type podExecRecorder struct {
	mu    sync.Mutex
	execs []recordedFinish
}

func (r *podExecRecorder) ExecInPod(_ context.Context, _, podName, containerName string, command []string,
	_ io.Reader, _, _ io.Writer, _ bool, attrs ExecAttrs) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if attrs.Purpose == pausePodFinishPurpose {
		r.execs = append(r.execs, recordedFinish{pod: podName, container: containerName, command: command})
	}
	return nil
}

func (r *podExecRecorder) pods() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	var pods []string
	for _, exec := range r.execs {
		pods = append(pods, exec.pod)
	}
	return pods
}

// The reaper is the retry. A web that died between the patch that marked a
// finished Run task's end owed and the exec that ends it left a Pod running
// with the mark; the reaper's pass ends it. Only a retained Pod that still
// runs is asked: one already terminal, one terminating, one owed nothing,
// and one the pass is not retaining are left alone.
func TestTheReaperEndsARetainedPausePodWhoseEndIsOwed(t *testing.T) {
	owed := map[string]string{exitStatusAnnotationKey: "0", pauseFinishOwedAnnotationKey: "true"}
	terminating := metav1.Now()
	pods := []corev1.Pod{
		{ObjectMeta: metav1.ObjectMeta{Name: "owed-running", Annotations: owed},
			Status: corev1.PodStatus{Phase: corev1.PodRunning}},
		{ObjectMeta: metav1.ObjectMeta{Name: "owed-succeeded", Annotations: owed},
			Status: corev1.PodStatus{Phase: corev1.PodSucceeded}},
		{ObjectMeta: metav1.ObjectMeta{Name: "owed-terminating", Annotations: owed, DeletionTimestamp: &terminating},
			Status: corev1.PodStatus{Phase: corev1.PodRunning}},
		{ObjectMeta: metav1.ObjectMeta{Name: "ordinary-running", Annotations: map[string]string{exitStatusAnnotationKey: "0"}},
			Status: corev1.PodStatus{Phase: corev1.PodRunning}},
		{ObjectMeta: metav1.ObjectMeta{Name: "owed-not-retained", Annotations: owed},
			Status: corev1.PodStatus{Phase: corev1.PodRunning}},
	}
	var retained []metav1.ObjectMeta
	for _, pod := range pods {
		if pod.Name != "owed-not-retained" {
			retained = append(retained, pod.ObjectMeta)
		}
	}

	recorder := &podExecRecorder{}
	reaper := NewReaper(lagertest.NewTestLogger("reaper"), fake.NewSimpleClientset(), Config{Namespace: "test-ns"}, nil, nil)
	reaper.SetExecutor(recorder)
	reaper.finishOwedPausePods(reaper.logger, pods, retained)

	if got := recorder.pods(); !slices.Equal(got, []string{"owed-running"}) {
		t.Fatalf("the reaper ended %q, want only the retained running Pod whose end is owed", got)
	}
	recorder.mu.Lock()
	defer recorder.mu.Unlock()
	if exec := recorder.execs[0]; exec.container != mainContainerName || !slices.Equal(exec.command, pausePodFinishCommand) {
		t.Errorf("the reaper ended the Pod with %+v", exec)
	}
}

// A reaper with no exec transport has nothing to end a Pod with, and says
// nothing about it: the Pod is collected when its build ends, as before.
func TestAReaperWithoutAnExecutorLeavesAnOwedPausePodAlone(t *testing.T) {
	pods := []corev1.Pod{{
		ObjectMeta: metav1.ObjectMeta{Name: "owed-running", Annotations: map[string]string{
			exitStatusAnnotationKey: "0", pauseFinishOwedAnnotationKey: "true",
		}},
		Status: corev1.PodStatus{Phase: corev1.PodRunning},
	}}
	reaper := NewReaper(lagertest.NewTestLogger("reaper"), fake.NewSimpleClientset(), Config{Namespace: "test-ns"}, nil, nil)
	reaper.finishOwedPausePods(reaper.logger, pods, []metav1.ObjectMeta{pods[0].ObjectMeta})
}
