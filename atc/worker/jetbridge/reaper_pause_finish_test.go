package jetbridge

import (
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"sync"
	"testing"
	"time"

	"code.cloudfoundry.org/lager/v3"
	"code.cloudfoundry.org/lager/v3/lagertest"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes/fake"
)

// podExecRecorder records every pause pod finish and runs nothing.
type podExecRecorder struct {
	mu    sync.Mutex
	execs []recordedFinish
	fail  error
}

func (r *podExecRecorder) ExecInPod(_ context.Context, _, podName, containerName string, command []string,
	_ io.Reader, _, _ io.Writer, _ bool, attrs ExecAttrs) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if IsPausePodFinish(command, attrs) {
		r.execs = append(r.execs, recordedFinish{pod: podName, container: containerName, command: command})
	}
	return r.fail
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

var owedAnnotations = map[string]string{exitStatusAnnotationKey: "0", pauseFinishOwedAnnotationKey: "true"}

func owedPod(name string, phase corev1.PodPhase) corev1.Pod {
	return corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "test-ns", UID: types.UID("uid-" + name), Annotations: owedAnnotations},
		Status:     corev1.PodStatus{Phase: phase},
	}
}

// reaperOver is a reaper whose API server holds pods, and the pass's own
// list of them.
func reaperOver(t *testing.T, recorder *podExecRecorder, pods ...corev1.Pod) (*Reaper, *fake.Clientset) {
	t.Helper()
	clientset := fake.NewSimpleClientset()
	for i := range pods {
		if _, err := clientset.CoreV1().Pods("test-ns").Create(t.Context(), &pods[i], metav1.CreateOptions{}); err != nil {
			t.Fatal(err)
		}
	}
	reaper := NewReaper(lagertest.NewTestLogger("reaper"), clientset, Config{Namespace: "test-ns"}, nil, nil)
	if recorder != nil {
		reaper.SetExecutor(recorder)
	}
	return reaper, clientset
}

func metas(pods []corev1.Pod, except ...string) []metav1.ObjectMeta {
	var retained []metav1.ObjectMeta
	for _, pod := range pods {
		if !slices.Contains(except, pod.Name) {
			retained = append(retained, pod.ObjectMeta)
		}
	}
	return retained
}

// The reaper is the retry. A web that died between the patch that marked a
// finished Run task's end owed and the exec that ends it left a Pod running
// with the mark; the reaper's pass ends it. Only a retained Pod that still
// runs is asked: one already terminal, one terminating, one owed nothing,
// and one the pass is not retaining are left alone.
func TestTheReaperEndsARetainedPausePodWhoseEndIsOwed(t *testing.T) {
	terminating := owedPod("owed-terminating", corev1.PodRunning)
	now := metav1.Now()
	terminating.DeletionTimestamp, terminating.Finalizers = &now, []string{"test"}
	ordinary := owedPod("ordinary-running", corev1.PodRunning)
	ordinary.Annotations = map[string]string{exitStatusAnnotationKey: "0"}
	pods := []corev1.Pod{
		owedPod("owed-running", corev1.PodRunning),
		owedPod("owed-succeeded", corev1.PodSucceeded),
		terminating,
		ordinary,
		owedPod("owed-not-retained", corev1.PodRunning),
	}

	recorder := &podExecRecorder{}
	reaper, _ := reaperOver(t, recorder, pods...)
	reaper.finishOwedPausePods(t.Context(), reaper.logger, pods, metas(pods, "owed-not-retained"))

	if got := recorder.pods(); !slices.Equal(got, []string{"owed-running"}) {
		t.Fatalf("the reaper ended %q, want only the retained running Pod whose end is owed", got)
	}
	recorder.mu.Lock()
	defer recorder.mu.Unlock()
	if exec := recorder.execs[0]; exec.container != mainContainerName || !slices.Equal(exec.command, pausePodFinishCommand) {
		t.Errorf("the reaper ended the Pod with %+v", exec)
	}
}

// The pass's list is a snapshot. The Pod is read again before the exec, and a
// Pod that is now another (a new UID under the name) or no longer running is
// not asked.
func TestTheReaperReadsAnOwedPausePodAgainBeforeEndingIt(t *testing.T) {
	listed := []corev1.Pod{owedPod("replaced", corev1.PodRunning), owedPod("ended-since", corev1.PodRunning)}
	current := []corev1.Pod{owedPod("replaced", corev1.PodRunning), owedPod("ended-since", corev1.PodSucceeded)}
	current[0].UID = "uid-the-replacement"

	recorder := &podExecRecorder{}
	reaper, _ := reaperOver(t, recorder, current...)
	reaper.finishOwedPausePods(t.Context(), reaper.logger, listed, metas(listed))

	if got := recorder.pods(); len(got) != 0 {
		t.Fatalf("the reaper ended %q, which are not the Pods it listed in that state", got)
	}
}

// One pass asks at most finishOwedPerPass Pods; the rest wait for the next.
func TestTheReaperBoundsTheOwedPausePodsOnePassEnds(t *testing.T) {
	var pods []corev1.Pod
	for i := 0; i < finishOwedPerPass+3; i++ {
		pods = append(pods, owedPod(fmt.Sprintf("owed-%02d", i), corev1.PodRunning))
	}
	recorder := &podExecRecorder{}
	reaper, _ := reaperOver(t, recorder, pods...)
	reaper.finishOwedPausePods(t.Context(), reaper.logger, pods, metas(pods))

	if got := len(recorder.pods()); got != finishOwedPerPass {
		t.Fatalf("one pass ended %d Pods, want at most %d", got, finishOwedPerPass)
	}
}

// A Pod whose end keeps failing -- its node does not answer an exec -- is
// logged once, then only at Debug.
func TestTheReaperLogsARepeatedlyFailingOwedEndOnce(t *testing.T) {
	pods := []corev1.Pod{owedPod("unanswered", corev1.PodRunning)}
	recorder := &podExecRecorder{fail: errors.New("the node does not answer")}
	reaper, _ := reaperOver(t, recorder, pods...)
	logger := lagertest.NewTestLogger("reaper")

	for pass := 0; pass < 3; pass++ {
		reaper.finishOwedPausePods(t.Context(), logger, pods, metas(pods))
	}

	var info, debug int
	for _, entry := range logger.Logs() {
		if entry.Message != "reaper.failed-to-finish-owed-pause-pod" {
			continue
		}
		switch entry.LogLevel {
		case lager.INFO:
			info++
		case lager.DEBUG:
			debug++
		}
	}
	if info != 1 || debug != 2 {
		t.Fatalf("three failing passes logged %d at Info and %d at Debug, want 1 and 2", info, debug)
	}
}

// A reaper with no exec transport has nothing to end a Pod with: the Pod is
// collected when its build ends, as before.
func TestAReaperWithoutAnExecutorLeavesAnOwedPausePodAlone(t *testing.T) {
	pods := []corev1.Pod{owedPod("owed-running", corev1.PodRunning)}
	reaper, _ := reaperOver(t, nil, pods...)
	reaper.finishOwedPausePods(t.Context(), reaper.logger, pods, metas(pods))
}

// unreachableExecutor hangs every exec into a Pod on a node that does not
// answer, until its context ends, and records the finishes that land.
type unreachableExecutor struct {
	unreachable map[string]bool
	mu          sync.Mutex
	ended       []string
}

func (e *unreachableExecutor) ExecInPod(ctx context.Context, _, podName, _ string, command []string,
	_ io.Reader, _, _ io.Writer, _ bool, attrs ExecAttrs) error {
	if !IsPausePodFinish(command, attrs) {
		return nil
	}
	if e.unreachable[podName] {
		<-ctx.Done()
		return ctx.Err()
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	e.ended = append(e.ended, podName)
	return nil
}

// Three owed pods on a node that does not answer have failed before; each
// would spend the pass's budget on its timeout. A pod whose end has not
// failed is asked first, so it is ended in the same pass.
func TestTheReaperAsksAnOwedPodThatHasNotFailedBeforeThoseThatHave(t *testing.T) {
	pods := []corev1.Pod{
		owedPod("unreachable-1", corev1.PodRunning),
		owedPod("unreachable-2", corev1.PodRunning),
		owedPod("unreachable-3", corev1.PodRunning),
		owedPod("reachable", corev1.PodRunning),
	}
	executor := &unreachableExecutor{unreachable: map[string]bool{"unreachable-1": true, "unreachable-2": true, "unreachable-3": true}}
	reaper, _ := reaperOver(t, nil, pods...)
	reaper.SetExecutor(executor)
	reaper.finishOwedBudget = 300 * time.Millisecond
	reaper.finishFailuresNoted = map[types.UID]bool{pods[0].UID: true, pods[1].UID: true, pods[2].UID: true}

	reaper.finishOwedPausePods(t.Context(), reaper.logger, pods, metas(pods))

	executor.mu.Lock()
	defer executor.mu.Unlock()
	if !slices.Equal(executor.ended, []string{"reachable"}) {
		t.Fatalf("the pass ended %q; the reachable pod was starved by pods that failed before", executor.ended)
	}
}
