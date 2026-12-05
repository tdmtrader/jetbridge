package jetbridge

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/concourse/concourse/atc/db"
	"github.com/concourse/concourse/atc/runtime"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	k8sruntime "k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"
)

// A step that an interruption ended and that is not run again (its repeats
// are spent, or its job turned them off) has no repeat after it to show the
// lost run dead, and its build may be rerun. The error the run ended with
// carries the way to ask (runtime.ConfirmLostRunDead): the same deletion, the
// same wait and the same refusal as a repeat's setup.
func TestAStepJobsLostRunIsShownDeadWhenTheStepIsNotRunAgain(t *testing.T) {
	ctx := context.Background()
	io := runtime.ProcessIO{Stdout: &bytes.Buffer{}, Stderr: &bytes.Buffer{}}
	command := runtime.ProcessSpec{ID: "task", Path: "sh", Args: []string{"-c", "make"}}

	// start makes the cluster one where a step's pod is killed by its node's
	// shutdown and still reads phase. Deleting the Job removes no pod here:
	// the pod goes when its node confirms, which each case decides.
	start := func(clientset *fake.Clientset, phase corev1.PodPhase) {
		jobControllerDouble(clientset, func(job *batchv1.Job) *corev1.Pod {
			pod := terminatedJobPod("lost-pod", 143)
			pod.Status.Reason = "Shutdown"
			pod.Status.Phase = phase
			return pod
		})
		clientset.PrependReactor("delete", "jobs", func(action k8stesting.Action) (bool, k8sruntime.Object, error) {
			_ = clientset.Tracker().Delete(schema.GroupVersionResource{Group: "batch", Version: "v1", Resource: "jobs"},
				action.GetNamespace(), action.(k8stesting.DeleteAction).GetName())
			return true, nil, nil
		})
	}
	// lose runs such a step and returns what the run ended with. The run
	// deletes its own Job on the way out (jobProcess.Wait); the pod is what
	// is left.
	lose := func(t *testing.T, clientset *fake.Clientset, spec runtime.ContainerSpec, phase corev1.PodPhase) (*Container, error) {
		t.Helper()
		start(clientset, phase)
		container := jobRuntimeContainer(t, clientset, db.ContainerTypeTask, spec)
		process, err := runtime.AttachOrRun(ctx, container, command, io)
		if err != nil {
			t.Fatalf("the run: %v", err)
		}
		result, err := process.Wait(ctx)
		wantInterruption(t, result, err, runtime.Interruption{
			Reason: runtime.InterruptionNodeLost, Pod: "lost-pod", Node: "node-1", CommandStarted: true,
		})
		return container, err
	}
	// neverConfirmed is a node that does not answer: a pod's deletion is
	// recorded and never confirmed. forced counts deletions with no grace.
	neverConfirmed := func(clientset *fake.Clientset) *int {
		forced := 0
		clientset.PrependReactor("delete", "pods", func(action k8stesting.Action) (bool, k8sruntime.Object, error) {
			if grace := action.(k8stesting.DeleteActionImpl).DeleteOptions.GracePeriodSeconds; grace != nil && *grace == 0 {
				forced++
			}
			return true, nil, nil
		})
		return &forced
	}
	podIsThere := func(clientset *fake.Clientset) bool {
		_, err := clientset.CoreV1().Pods("test-ns").Get(ctx, "lost-pod", metav1.GetOptions{})
		return err == nil
	}
	jobIsThere := func(clientset *fake.Clientset, name string) bool {
		_, err := clientset.BatchV1().Jobs("test-ns").Get(ctx, name, metav1.GetOptions{})
		return err == nil
	}
	wantMayBeAlive := func(t *testing.T, clientset *fake.Clientset, forced *int, waited time.Duration, err error) {
		t.Helper()
		if !errors.Is(err, runtime.ErrEarlierRunMayBeAlive) {
			t.Fatalf("ConfirmLostRunDead = %v, want an error that is runtime.ErrEarlierRunMayBeAlive", err)
		}
		for _, want := range []string{"lost-pod", "node-1", "has not left the API", "may still be running"} {
			if !strings.Contains(err.Error(), want) {
				t.Errorf("the refusal %q does not say %q", err, want)
			}
		}
		if waited < interruptedRunGrace {
			t.Errorf("the run was given up on after %s, before the wait of %s", waited, interruptedRunGrace)
		}
		if *forced != 0 || !podIsThere(clientset) {
			t.Errorf("forced %d, pod still there %v; want the pod left alone", *forced, podIsThere(clientset))
		}
	}

	t.Run("a first run's terminal pod is removed with its Job, at once", func(t *testing.T) {
		clientset := fake.NewSimpleClientset()
		container, lost := lose(t, clientset, runtime.ContainerSpec{Dir: "/d"}, corev1.PodFailed)
		started := time.Now()
		if err := runtime.ConfirmLostRunDead(ctx, lost); err != nil {
			t.Fatalf("ConfirmLostRunDead: %v", err)
		}
		if waited := time.Since(started); waited >= interruptedRunGrace {
			t.Errorf("a terminal pod was waited on for %s", waited)
		}
		if podIsThere(clientset) || jobIsThere(clientset, container.podName) {
			t.Errorf("pod still there %v, Job still there %v; want both gone", podIsThere(clientset), jobIsThere(clientset, container.podName))
		}
		// Asked again (a step inside another, a web that restarted), there
		// is nothing left to wait for.
		if err := runtime.ConfirmLostRunDead(ctx, lost); err != nil {
			t.Fatalf("ConfirmLostRunDead, asked again: %v", err)
		}
	})

	// A step whose repeats are spent: the lost run is the last repeat's own,
	// which a repeat's setup would leave.
	t.Run("the last repeat's own lost run is disposed of too", func(t *testing.T) {
		clientset := fake.NewSimpleClientset(readyNode("node-1", nil), readyNode("node-2", nil))
		container, lost := lose(t, clientset, runtime.ContainerSpec{Dir: "/d", Repeat: repeatOf(2, "node-0")}, corev1.PodFailed)
		if err := runtime.ConfirmLostRunDead(ctx, lost); err != nil {
			t.Fatalf("ConfirmLostRunDead: %v", err)
		}
		if podIsThere(clientset) || jobIsThere(clientset, container.podName) {
			t.Errorf("pod still there %v, Job still there %v; want both gone", podIsThere(clientset), jobIsThere(clientset, container.podName))
		}
	})

	t.Run("a pod that has not ended and does not leave the API is left alone, and the run may be alive", func(t *testing.T) {
		clientset := fake.NewSimpleClientset()
		_, lost := lose(t, clientset, runtime.ContainerSpec{Dir: "/d"}, corev1.PodRunning)
		forced := neverConfirmed(clientset)
		started := time.Now()
		err := runtime.ConfirmLostRunDead(ctx, lost)
		wantMayBeAlive(t, clientset, forced, time.Since(started), err)
	})

	// Whatever the step is: a get, a put and a check end in a build that may
	// be rerun as a task does.
	for _, kind := range []db.ContainerType{db.ContainerTypeGet, db.ContainerTypePut, db.ContainerTypeCheck} {
		t.Run("the same holds for a "+string(kind), func(t *testing.T) {
			clientset := fake.NewSimpleClientset()
			start(clientset, corev1.PodRunning)
			container := jobRuntimeContainer(t, clientset, kind, runtime.ContainerSpec{Dir: "/d"})
			process, err := runtime.AttachOrRun(ctx, container, runtime.ProcessSpec{ID: "resource", Path: "/opt/resource/" + string(kind)}, io)
			if err != nil {
				t.Fatalf("the run: %v", err)
			}
			_, lost := process.Wait(ctx)
			if _, ok := runtime.InterruptionOf(lost); !ok {
				t.Fatalf("Wait = %v, want an interruption", lost)
			}
			forced := neverConfirmed(clientset)
			started := time.Now()
			err = runtime.ConfirmLostRunDead(ctx, lost)
			wantMayBeAlive(t, clientset, forced, time.Since(started), err)
		})
	}

	t.Run("the last repeat's pod that has not ended is left alone as well", func(t *testing.T) {
		clientset := fake.NewSimpleClientset(readyNode("node-1", nil), readyNode("node-2", nil))
		_, lost := lose(t, clientset, runtime.ContainerSpec{Dir: "/d", Repeat: repeatOf(2, "node-0")}, corev1.PodRunning)
		forced := neverConfirmed(clientset)
		started := time.Now()
		err := runtime.ConfirmLostRunDead(ctx, lost)
		wantMayBeAlive(t, clientset, forced, time.Since(started), err)
	})

	t.Run("a pod that leaves the API by its ordinary deletion is dead, and nothing forces it", func(t *testing.T) {
		clientset := fake.NewSimpleClientset()
		_, lost := lose(t, clientset, runtime.ContainerSpec{Dir: "/d"}, corev1.PodRunning)
		forced := neverConfirmed(clientset)
		go func() {
			// The kubelet confirms the termination; the API server removes the pod.
			time.Sleep(interruptedRunGrace / 3)
			_ = clientset.Tracker().Delete(schema.GroupVersionResource{Version: "v1", Resource: "pods"}, "test-ns", "lost-pod")
		}()
		started := time.Now()
		if err := runtime.ConfirmLostRunDead(ctx, lost); err != nil {
			t.Fatalf("ConfirmLostRunDead: %v", err)
		}
		if waited := time.Since(started); waited < interruptedRunGrace/3 || waited >= interruptedRunGrace {
			t.Errorf("waited %s; want until the pod left the API and no longer", waited)
		}
		if *forced != 0 {
			t.Errorf("%d pods were deleted with no grace", *forced)
		}
	})

	// The web that started the step went away before it saw the step end.
	// The web that is finds the lost pod of the Job on its first look, with
	// no repeat, and asks the same.
	t.Run("a web that restarted attaches to the lost pod and asks the same", func(t *testing.T) {
		clientset := fake.NewSimpleClientset()
		start(clientset, corev1.PodRunning)
		before := jobRuntimeContainer(t, clientset, db.ContainerTypeTask, runtime.ContainerSpec{Dir: "/d"})
		if _, err := before.Run(ctx, command, io); err != nil {
			t.Fatalf("the run before the restart: %v", err)
		}
		forced := neverConfirmed(clientset)

		after := jobRuntimeContainer(t, clientset, db.ContainerTypeTask, runtime.ContainerSpec{Dir: "/d"})
		process, err := after.Attach(ctx, "task", io)
		if err != nil {
			t.Fatalf("Attach: %v", err)
		}
		result, lost := process.Wait(ctx)
		wantInterruption(t, result, lost, runtime.Interruption{
			Reason: runtime.InterruptionNodeLost, Pod: "lost-pod", Node: "node-1", CommandStarted: true,
		})
		started := time.Now()
		err = runtime.ConfirmLostRunDead(ctx, lost)
		wantMayBeAlive(t, clientset, forced, time.Since(started), err)
	})

	// The Job says its pod was disrupted and the pod is gone: it left the
	// API, and what is left is the Job.
	t.Run("a Job whose pod is already gone has only its Job removed", func(t *testing.T) {
		clientset := fake.NewSimpleClientset()
		container := jobRuntimeContainer(t, clientset, db.ContainerTypeTask, runtime.ContainerSpec{Dir: "/d"})
		failed := &batchv1.Job{
			ObjectMeta: metav1.ObjectMeta{Name: container.podName, Namespace: "test-ns", UID: "lost-job"},
			Status: batchv1.JobStatus{Conditions: []batchv1.JobCondition{{
				Type: batchv1.JobFailed, Status: corev1.ConditionTrue, Reason: "PodFailurePolicy",
			}}},
		}
		if _, err := clientset.BatchV1().Jobs("test-ns").Create(ctx, failed, metav1.CreateOptions{}); err != nil {
			t.Fatal(err)
		}
		process, err := container.Attach(ctx, "task", io)
		if err != nil {
			t.Fatalf("Attach: %v", err)
		}
		_, lost := process.Wait(ctx)
		if _, ok := runtime.InterruptionOf(lost); !ok {
			t.Fatalf("Wait = %v, want an interruption", lost)
		}
		if err := runtime.ConfirmLostRunDead(ctx, lost); err != nil {
			t.Fatalf("ConfirmLostRunDead: %v", err)
		}
		if jobIsThere(clientset, container.podName) {
			t.Error("the lost run's Job is still there")
		}
	})

	t.Run("a build that is aborted does not wait", func(t *testing.T) {
		clientset := fake.NewSimpleClientset()
		_, lost := lose(t, clientset, runtime.ContainerSpec{Dir: "/d"}, corev1.PodRunning)
		neverConfirmed(clientset)
		aborted, abort := context.WithCancel(ctx)
		abort()
		started := time.Now()
		err := runtime.ConfirmLostRunDead(aborted, lost)
		// The run was not shown dead, and the error does not carry the
		// cancellation: what drops a cancelled step's error must keep it.
		if !errors.Is(err, runtime.ErrEarlierRunMayBeAlive) || errors.Is(err, context.Canceled) {
			t.Fatalf("ConfirmLostRunDead = %v, want a run that may be alive, without the cancellation in its chain", err)
		}
		if waited := time.Since(started); waited >= interruptedRunGrace {
			t.Errorf("an aborted build waited %s", waited)
		}
	})
}

// Nothing of an exact execution is removed here: its lost outcome stays
// unresolved for its Run, and its build is never rerun.
func TestAnExactExecutionsInterruptionCarriesNoWayToRemoveIt(t *testing.T) {
	ctx := context.Background()
	clientset := fake.NewSimpleClientset()
	lost := runtime.NewInterruptionError(runtime.Interruption{Reason: runtime.InterruptionNodeLost, Pod: "lost-pod", Node: "node-1"}, nil)

	exact := jobRuntimeContainer(t, clientset, db.ContainerTypeTask, runtime.ContainerSpec{
		Dir: "/d", ExecutionControl: &runtime.ExecutionControl{},
	})
	pod := terminatedJobPod("lost-pod", 143)
	pod.Namespace = "test-ns"
	pod.Labels = map[string]string{jobNameLabelKey: exact.podName, handleLabelKey: exact.handle}
	if _, err := clientset.CoreV1().Pods("test-ns").Create(ctx, pod, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}

	err := exact.lostRun(lost)
	var confirmer runtime.LostRunConfirmer
	if errors.As(err, &confirmer) {
		t.Fatalf("an exact execution's interruption %T can be asked to remove its run", err)
	}
	if alive := runtime.ConfirmLostRunDead(ctx, err); alive != nil {
		t.Fatalf("ConfirmLostRunDead = %v, want nothing to confirm", alive)
	}
	if _, err := clientset.CoreV1().Pods("test-ns").Get(ctx, "lost-pod", metav1.GetOptions{}); apierrors.IsNotFound(err) {
		t.Error("the exact execution's pod was removed")
	}

	// Any other step's interruption does carry it, and says what it said.
	step := jobRuntimeContainer(t, clientset, db.ContainerTypeTask, runtime.ContainerSpec{Dir: "/d"})
	carried := step.lostRun(lost)
	if !errors.As(carried, &confirmer) {
		t.Fatalf("a step's interruption %T carries no way to show its run dead", carried)
	}
	if carried.Error() != lost.Error() {
		t.Errorf("the error says %q, want what the run returned, %q", carried, lost)
	}
	// An error that is no interruption is left as it is.
	other := errors.New("exit status unknown")
	if got := step.lostRun(other); got != other {
		t.Errorf("lostRun changed an error that is no interruption: %v", got)
	}
}
