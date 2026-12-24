package jetbridge

// A pause pod whose step command may already have run is never replaced behind
// the back of the step's Repeat: not a pod a web before this one left, and not
// one whose kubelet accepted this web's exec.

import (
	"context"
	"errors"
	"io"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	apiruntime "k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"

	"github.com/concourse/concourse/atc/db"
	"github.com/concourse/concourse/atc/runtime"
)

var podsResource = schema.GroupVersionResource{Version: "v1", Resource: "pods"}

var errDialRefused = errors.New(`unable to upgrade connection: container not found ("main")`)

type scriptedExecutor struct {
	execs  int
	onExec func(exec int, attrs ExecAttrs) error
}

func (e *scriptedExecutor) ExecInPod(_ context.Context, _, _, _ string, _ []string,
	_ io.Reader, _, _ io.Writer, _ bool, attrs ExecAttrs) error {
	e.execs++
	if e.onExec == nil {
		return nil
	}
	return e.onExec(e.execs, attrs)
}

// foundPodStep is a step whose web restarted: Run finds the pause pod the web
// before it left running.
type foundPodStep struct {
	t         *testing.T
	clientset *fake.Clientset
	container *Container
	executor  *scriptedExecutor
	process   runtime.Process
}

func followFoundPod(t *testing.T, kind db.ContainerType) *foundPodStep {
	t.Helper()
	step := &foundPodStep{t: t, clientset: fake.NewSimpleClientset(), executor: &scriptedExecutor{}}
	step.clientset.PrependReactor("create", "pods", func(action k8stesting.Action) (bool, apiruntime.Object, error) {
		action.(k8stesting.CreateAction).GetObject().(*corev1.Pod).Status.Phase = corev1.PodRunning
		return false, nil, nil
	})
	step.container = resumedExecContainer(step.clientset, step.executor, kind)
	step.container.config.PodStartupTimeout = 5 * time.Second

	left := runningPausePod()
	left.Name = step.container.podName
	left.Labels = map[string]string{handleLabelKey: step.container.handle}
	noToken := false
	left.Spec.AutomountServiceAccountToken = &noToken
	if err := step.clientset.Tracker().Add(left); err != nil {
		t.Fatal(err)
	}
	process, err := runtime.AttachOrRun(context.Background(), step.container, taskCommand, quietIO())
	if err != nil {
		t.Fatalf("AttachOrRun: %v", err)
	}
	step.process = process
	return step
}

// lose changes the pod through the tracker, so what the cluster did is not
// counted among what the web asked for.
func (s *foundPodStep) lose(how func(*corev1.Pod)) {
	s.t.Helper()
	if how == nil {
		if err := s.clientset.Tracker().Delete(podsResource, "test-ns", s.container.podName); err != nil {
			s.t.Error(err)
		}
		return
	}
	object, err := s.clientset.Tracker().Get(podsResource, "test-ns", s.container.podName)
	if err != nil {
		s.t.Error(err)
		return
	}
	pod := object.(*corev1.Pod).DeepCopy()
	how(pod)
	if err := s.clientset.Tracker().Update(podsResource, pod, "test-ns"); err != nil {
		s.t.Error(err)
	}
}

func (s *foundPodStep) podsMadeAndDeleted() (made, deleted int) {
	for _, action := range s.clientset.Actions() {
		switch {
		case action.Matches("create", "pods"):
			made++
		case action.Matches("delete", "pods"):
			deleted++
		}
	}
	return made, deleted
}

func (s *foundPodStep) wantPodsUntouched(execs int) {
	s.t.Helper()
	if made, deleted := s.podsMadeAndDeleted(); made != 0 || deleted != 0 {
		s.t.Errorf("the web made %d pods and deleted %d, want none", made, deleted)
	}
	if s.executor.execs != execs {
		s.t.Errorf("the command was exec'd %d times, want %d", s.executor.execs, execs)
	}
}

func podSucceeded(pod *corev1.Pod) { pod.Status = corev1.PodStatus{Phase: corev1.PodSucceeded} }

func podEvicted(pod *corev1.Pod) {
	pod.Status = corev1.PodStatus{Phase: corev1.PodFailed, Reason: "Evicted"}
}

func podOOMKilled(pod *corev1.Pod) {
	pod.Status = corev1.PodStatus{Phase: corev1.PodFailed, ContainerStatuses: []corev1.ContainerStatus{{
		Name:  mainContainerName,
		State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{ExitCode: 137, Reason: "OOMKilled"}},
	}}}
}

func podMarkedForDeletion(pod *corev1.Pod) {
	now := metav1.Now()
	pod.DeletionTimestamp = &now
}

func TestAFoundPausePodThatIsLostIsAnInterruptionNotARerun(t *testing.T) {
	for _, kind := range []db.ContainerType{db.ContainerTypeTask, db.ContainerTypeGet, db.ContainerTypePut} {
		for _, test := range []struct {
			name   string
			lose   func(*corev1.Pod)
			reason runtime.InterruptionReason
			// node is empty for a pod gone before this web read its node.
			node string
		}{
			{"succeeded", podSucceeded, runtime.InterruptionPodDeleted, "node-1"},
			{"evicted", podEvicted, runtime.InterruptionEvicted, "node-1"},
			{"killed for memory", podOOMKilled, runtime.InterruptionPodDeleted, "node-1"},
			{"gone", nil, runtime.InterruptionPodDeleted, ""},
		} {
			t.Run(string(kind)+" "+test.name+" before it is seen running", func(t *testing.T) {
				step := followFoundPod(t, kind)
				step.lose(test.lose)
				result, err := step.process.Wait(context.Background())
				step.wantPodsUntouched(0)
				wantInterruption(t, result, err, runtime.Interruption{
					Reason: test.reason, Pod: step.container.podName, Node: test.node, CommandStarted: true,
				})
			})
		}
		for _, test := range []struct {
			name   string
			lose   func(*corev1.Pod)
			reason runtime.InterruptionReason
		}{
			{"succeeded", podSucceeded, runtime.InterruptionPodDeleted},
			{"evicted", podEvicted, runtime.InterruptionEvicted},
			{"being deleted", podMarkedForDeletion, runtime.InterruptionPodDeleted},
			{"gone", nil, runtime.InterruptionPodDeleted},
		} {
			t.Run(string(kind)+" "+test.name+" at the exec dial", func(t *testing.T) {
				step := followFoundPod(t, kind)
				step.executor.onExec = func(exec int, _ ExecAttrs) error {
					if exec > 1 {
						return nil
					}
					step.lose(test.lose)
					return errDialRefused
				}
				result, err := step.process.Wait(context.Background())
				step.wantPodsUntouched(1)
				wantInterruption(t, result, err, runtime.Interruption{
					Reason: test.reason, Pod: step.container.podName, Node: "node-1", CommandStarted: true,
				})
			})
		}
	}
}

func TestAHealthyPausePodIsLeftAloneWhenItsExecFails(t *testing.T) {
	wantExecError := func(t *testing.T, err error) {
		t.Helper()
		if !errors.Is(err, errDialRefused) || !strings.Contains(err.Error(), "exec in pod") {
			t.Errorf("Wait = %v, want the exec's own error", err)
		}
		if _, lost := runtime.InterruptionOf(err); lost {
			t.Errorf("Wait = %v, an interruption of a pod that is running", err)
		}
	}
	t.Run("a pod a web before this one left", func(t *testing.T) {
		step := followFoundPod(t, db.ContainerTypeTask)
		step.executor.onExec = func(int, ExecAttrs) error { return errDialRefused }
		_, err := step.process.Wait(context.Background())
		step.wantPodsUntouched(1)
		wantExecError(t, err)
	})
	t.Run("a pod whose kubelet accepted this web's exec", func(t *testing.T) {
		step := followFoundPod(t, db.ContainerTypeTask)
		step.process.(*execProcess).foundPod = false
		step.executor.onExec = func(_ int, attrs ExecAttrs) error {
			attrs.Accepted()
			return errDialRefused
		}
		_, err := step.process.Wait(context.Background())
		step.wantPodsUntouched(1)
		wantExecError(t, err)
	})
}

func TestACancelledStepIsNotSaidToBeInterrupted(t *testing.T) {
	step := followFoundPod(t, db.ContainerTypeTask)
	ctx, cancel := context.WithCancel(context.Background())
	step.clientset.PrependReactor("get", "pods", func(k8stesting.Action) (bool, apiruntime.Object, error) {
		cancel()
		return false, nil, nil
	})
	step.lose(podSucceeded)
	_, err := step.process.Wait(ctx)
	if _, lost := runtime.InterruptionOf(err); lost || !errors.Is(err, context.Canceled) {
		t.Errorf("Wait = %v, want the cancellation", err)
	}
}

func TestAFoundPausePodWhoseInitFailedIsReportedAsThatFailure(t *testing.T) {
	step := followFoundPod(t, db.ContainerTypeTask)
	step.lose(func(pod *corev1.Pod) {
		pod.Status = corev1.PodStatus{Phase: corev1.PodFailed, InitContainerStatuses: []corev1.ContainerStatus{{
			Name:  fetchInitContainerName,
			State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{ExitCode: 1, Reason: "Error"}},
		}}}
	})
	_, err := step.process.Wait(context.Background())
	step.wantPodsUntouched(0)
	if _, lost := runtime.InterruptionOf(err); lost || err == nil || !strings.Contains(err.Error(), fetchInitContainerName) {
		t.Errorf("Wait = %v, want the init container's failure", err)
	}
}

// A check reuses its container and pause pod, so the pod it finds is an
// earlier check's and is replaced as before.
func TestACheckReplacesAFoundPausePodThatDied(t *testing.T) {
	step := followFoundPod(t, db.ContainerTypeCheck)
	step.lose(podSucceeded)
	if result, err := step.process.Wait(context.Background()); err != nil || result.ExitStatus != 0 {
		t.Fatalf("Wait = (exit %d, %v), want exit 0", result.ExitStatus, err)
	}
	if made, _ := step.podsMadeAndDeleted(); made != 1 || step.executor.execs != 1 {
		t.Errorf("%d pods made and %d execs, want one of each", made, step.executor.execs)
	}
}
