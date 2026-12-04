package jetbridge

// A finished Run task reserves nothing.
//
// Kubernetes counts a Pod's requests against its node until the Pod's phase is
// Succeeded or Failed. A pause Pod's main container sleeps for a day, so a Run
// task that finished kept reserving its CPU and memory until its build ended
// and the reaper collected it, and a later step of the same build that needed
// that room could not be scheduled. Now the Wait that recorded the outcome
// ends the pause container -- `kill -TERM 1`, whose trap exits 0 -- once the
// outcome is the node's and the exit status is on the Pod. The Pod object, and
// the annotation a restarted web reads, stay until the build is over.

import (
	"bytes"
	"context"
	"errors"
	"io"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	k8sruntime "k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"

	"github.com/concourse/concourse/atc"
	"github.com/concourse/concourse/atc/db"
	"github.com/concourse/concourse/atc/runtime"
)

// stepPodEvents is one ordered record of what was done to the step's Pod: the
// patches that write its exit status, and the execs into it.
type stepPodEvents struct {
	mu     sync.Mutex
	events []string
}

func (e *stepPodEvents) add(event string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.events = append(e.events, event)
}

func (e *stepPodEvents) list() []string {
	e.mu.Lock()
	defer e.mu.Unlock()
	return slices.Clone(e.events)
}

// finishRecordingExecutor runs the step command on controlExecutor and records,
// without running anything, every exec that ends the pause container.
type finishRecordingExecutor struct {
	step   *controlExecutor
	events *stepPodEvents

	mu       sync.Mutex
	finishes []recordedFinish
}

type recordedFinish struct {
	pod, container string
	command        []string
}

func (e *finishRecordingExecutor) ExecInPod(ctx context.Context, namespace, podName, containerName string, command []string,
	stdin io.Reader, stdout, stderr io.Writer, tty bool, attrs ExecAttrs) error {
	if IsPausePodFinish(command, attrs) {
		e.events.add("finish")
		e.mu.Lock()
		e.finishes = append(e.finishes, recordedFinish{pod: podName, container: containerName, command: command})
		e.mu.Unlock()
		return nil
	}
	e.events.add("exec:" + attrs.Purpose)
	return e.step.ExecInPod(ctx, namespace, podName, containerName, command, stdin, stdout, stderr, tty, attrs)
}

func (e *finishRecordingExecutor) finished() []recordedFinish {
	e.mu.Lock()
	defer e.mu.Unlock()
	return slices.Clone(e.finishes)
}

// recordExitStatusPatches records every Pod patch that writes the exit status,
// and refuses them when failing is set.
func recordExitStatusPatches(clientset *fake.Clientset, events *stepPodEvents, failing bool) {
	clientset.PrependReactor("patch", "pods", func(action k8stesting.Action) (bool, k8sruntime.Object, error) {
		patch := string(action.(k8stesting.PatchAction).GetPatch())
		if !strings.Contains(patch, exitStatusAnnotationKey) {
			return false, nil, nil
		}
		if failing {
			events.add("refused-patch:" + patch)
			return true, nil, errors.New("the API server is away")
		}
		events.add("patch:" + patch)
		return false, nil, nil
	})
}

// waitFinishing runs one exec-mode step on the fixture's pause Pod with the
// recording executor, after mutate has shaped its Container.
func waitFinishing(t *testing.T, fixture *exactPausePodFixture, events *stepPodEvents,
	mutate func(*Container)) (*finishRecordingExecutor, runtime.ProcessResult) {
	t.Helper()

	executor := &finishRecordingExecutor{step: fixture.executor, events: events}
	fixture.container.executor = executor
	if mutate != nil {
		mutate(fixture.container)
	}
	process := newExecProcess("proc-1", fixture.container.podName, fixture.clientset,
		fixture.container.config, fixture.container, executor,
		runtime.ProcessSpec{Path: "/bin/sh", Args: []string{"-c", "true"}},
		runtime.ProcessIO{Stdout: &bytes.Buffer{}, Stderr: &bytes.Buffer{}}, nil)
	result, err := process.Wait(t.Context())
	if err != nil {
		t.Fatalf("the step failed: %v", err)
	}

	return executor, result
}

func (fixture *exactPausePodFixture) pod(t *testing.T) *corev1.Pod {
	t.Helper()
	pod, err := fixture.clientset.CoreV1().Pods("test-ns").Get(t.Context(), "capture-pod", metav1.GetOptions{})
	if err != nil {
		t.Fatalf("the step's pause Pod is gone: %v", err)
	}
	return pod
}

func TestAFinishedRunTaskEndsItsPausePodOnceItsExitStatusIsOnThePod(t *testing.T) {
	for _, exit := range []int{0, 3} {
		t.Run("exit "+string(rune('0'+exit)), func(t *testing.T) {
			fixture := newExactPausePodFixture(t, false)
			if exit != 0 {
				fixture.executor.run = func(int) error { return &ExecExitError{ExitCode: exit} }
			}
			deletes := recordPodDeletes(fixture.clientset)
			events := &stepPodEvents{}
			recordExitStatusPatches(fixture.clientset, events, false)

			executor, result := waitFinishing(t, fixture, events, nil)
			if result.ExitStatus != exit {
				t.Fatalf("the step exited %d, want %d", result.ExitStatus, exit)
			}

			// Ended once, in its main container, by the pause shell's own trap.
			finishes := executor.finished()
			if len(finishes) != 1 {
				t.Fatalf("the pause container was ended %d times, want once (events %q)", len(finishes), events.list())
			}
			if finishes[0].pod != "capture-pod" || finishes[0].container != mainContainerName ||
				!slices.Equal(finishes[0].command, []string{"sh", "-c", "kill -TERM 1"}) {
				t.Errorf("the pause container was ended with %+v", finishes[0])
			}

			// Only after the patch that carries both the exit status and the
			// owed end -- the result is on the Pod before its container ends.
			list := events.list()
			finishAt := slices.Index(list, "finish")
			patchAt := slices.IndexFunc(list, func(event string) bool {
				return strings.HasPrefix(event, "patch:") && strings.Contains(event, pauseFinishOwedAnnotationKey)
			})
			if patchAt < 0 || patchAt > finishAt {
				t.Fatalf("the pause container was ended before the patch that marks its end owed: %q", list)
			}
			// And that patch is the only one that writes the exit status: no
			// state exists in which the Pod says it exited but not that its
			// end is owed, which is a Pod nothing would ever end.
			exitPatches := 0
			for _, event := range list {
				if strings.HasPrefix(event, "patch:") {
					exitPatches++
				}
			}
			if exitPatches != 1 {
				t.Fatalf("the exit status was written by %d patches, want the one marked patch: %q", exitPatches, list)
			}

			// Ended, never deleted: the Pod object and the annotation a
			// restarted web reads stay until the build is over.
			if len(deletes.options) != 0 {
				t.Errorf("the finished step's pause Pod was deleted %d times", len(deletes.options))
			}
			pod := fixture.pod(t)
			if got := pod.Annotations[exitStatusAnnotationKey]; got != string(rune('0'+exit)) {
				t.Errorf("the Pod's exit status is %q", got)
			}
			if pod.Annotations[pauseFinishOwedAnnotationKey] == "" {
				t.Error("the Pod does not say its end is owed; the reaper could not retry it")
			}
		})
	}
}

// A terminal pause Pod without the exit-status annotation is a Pod whose step
// a restarted web cannot answer for: Attach finds no completion and Run
// replaces it (container.go). So a Pod whose patch failed keeps running.
func TestAFinishedRunTaskWhoseExitStatusPatchFailedKeepsItsPausePodRunning(t *testing.T) {
	fixture := newExactPausePodFixture(t, false)
	events := &stepPodEvents{}
	recordExitStatusPatches(fixture.clientset, events, true)

	executor, result := waitFinishing(t, fixture, events, nil)
	if result.ExitStatus != 0 {
		t.Fatalf("the step exited %d", result.ExitStatus)
	}
	if finishes := executor.finished(); len(finishes) != 0 {
		t.Fatalf("the pause container was ended with no exit status on its Pod: %q", events.list())
	}
	if !slices.ContainsFunc(events.list(), func(event string) bool { return strings.HasPrefix(event, "refused-patch:") }) {
		t.Fatalf("the spec refused no patch; it proves nothing: %q", events.list())
	}
}

// Outside a Run nothing changes: an ordinary build's task keeps its pause Pod
// running after its command, for fly intercept, until the reaper collects it.
func TestAnOrdinaryBuildsTaskKeepsItsPausePodRunning(t *testing.T) {
	fixture := newExactPausePodFixture(t, false)
	events := &stepPodEvents{}
	recordExitStatusPatches(fixture.clientset, events, false)

	executor, _ := waitFinishing(t, fixture, events, func(container *Container) {
		container.containerSpec.ExecutionControl = nil
	})
	if finishes := executor.finished(); len(finishes) != 0 {
		t.Fatalf("an ordinary build's task ended its pause container: %q", events.list())
	}
	if pod := fixture.pod(t); pod.Annotations[pauseFinishOwedAnnotationKey] != "" {
		t.Error("an ordinary build's task Pod says its end is owed")
	}
}

// A capture-selected task gives its Pod back by a graceful delete
// (releaseCapturedPod); it is not also ended here.
func TestACaptureSelectedRunTaskIsReleasedNotFinished(t *testing.T) {
	fixture := newExactPausePodFixture(t, true)
	deletes := recordPodDeletes(fixture.clientset)
	fixture.hold(t)
	events := &stepPodEvents{}
	recordExitStatusPatches(fixture.clientset, events, false)

	executor, _ := waitFinishing(t, fixture, events, nil)
	if finishes := executor.finished(); len(finishes) != 0 {
		t.Fatalf("a capture-selected task's pause container was ended: %q", events.list())
	}
	if len(deletes.options) != 1 {
		t.Fatalf("a capture-selected task's pause Pod was deleted %d times, want once", len(deletes.options))
	}
}

// The gate on its own, for the shapes Wait cannot be driven through cheaply.
func TestOnlyARunTaskWithNoSidecarsAndNoCaptureEndsItsPausePod(t *testing.T) {
	control := func(capture bool) *runtime.ExecutionControl {
		c := &runtime.ExecutionControl{Version: runtime.ExecutionControlVersion}
		if capture {
			c.Capture = &runtime.DurableOutputCapture{}
		}
		return c
	}
	cases := []struct {
		name      string
		kind      db.ContainerType
		control   *runtime.ExecutionControl
		sidecars  []atc.SidecarConfig
		lookedUp  bool
		stdin     io.Reader
		finishing bool
	}{
		{name: "a Run's task", kind: db.ContainerTypeTask, control: control(false), finishing: true},
		{name: "an ordinary build's task", kind: db.ContainerTypeTask},
		{name: "a Run's get", kind: db.ContainerTypeGet, control: control(false)},
		{name: "a Run's put", kind: db.ContainerTypePut, control: control(false)},
		{name: "a Run's check", kind: db.ContainerTypeCheck, control: control(false)},
		{name: "a Run's task with a sidecar", kind: db.ContainerTypeTask, control: control(false),
			sidecars: []atc.SidecarConfig{{Name: "db", Image: "postgres"}}},
		{name: "a Run's capture-selected task", kind: db.ContainerTypeTask, control: control(true)},
		{name: "an intercept into a Run's task", kind: db.ContainerTypeTask, control: control(false), lookedUp: true},
		{name: "a Run's task fed stdin", kind: db.ContainerTypeTask, control: control(false), stdin: strings.NewReader("")},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			container := &Container{
				metadata:      db.ContainerMetadata{Type: tc.kind},
				containerSpec: runtime.ContainerSpec{ExecutionControl: tc.control, Sidecars: tc.sidecars},
				lookedUp:      tc.lookedUp,
				properties:    map[string]string{},
			}
			process := newExecProcess("proc", "pod", nil, Config{}, container, nil,
				runtime.ProcessSpec{}, runtime.ProcessIO{Stdin: tc.stdin}, nil)
			if got := process.finishesPausePod(); got != tc.finishing {
				t.Fatalf("finishesPausePod() = %t, want %t", got, tc.finishing)
			}
		})
	}
}

// A web that restarts after the pause container ended finds a Succeeded Pod
// with its exit status, and answers from it: no new Pod, nothing exec'd again.
// The replacement of a terminal pause Pod (container.go, Run) is reached only
// when Attach finds no exit status, which is why the end waits for the patch.
func TestARestartedWebAnswersAFinishedRunTaskFromItsSucceededPod(t *testing.T) {
	fixture := newExactPausePodFixture(t, false)
	events := &stepPodEvents{}
	recordExitStatusPatches(fixture.clientset, events, false)

	executor, _ := waitFinishing(t, fixture, events, nil)
	if len(executor.finished()) != 1 {
		t.Fatalf("the pause container was not ended: %q", events.list())
	}

	// What the kubelet makes of the trap's exit 0.
	pod := fixture.pod(t)
	uid := pod.UID
	pod.Status.Phase = corev1.PodSucceeded
	for i := range pod.Status.ContainerStatuses {
		pod.Status.ContainerStatuses[i].State = corev1.ContainerState{
			Terminated: &corev1.ContainerStateTerminated{ExitCode: 0, Reason: "Completed"},
		}
	}
	if _, err := fixture.clientset.CoreV1().Pods("test-ns").Update(t.Context(), pod, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}

	creates := 0
	fixture.clientset.PrependReactor("create", "pods", func(k8stesting.Action) (bool, k8sruntime.Object, error) {
		creates++
		return false, nil, nil
	})
	execsBefore := fixture.executor.count()

	// The restarted web: the same Container, its in-memory properties gone.
	fixture.container.properties = map[string]string{}
	process, err := runtime.AttachOrRun(t.Context(), fixture.container,
		runtime.ProcessSpec{ID: "proc-1", Path: "/bin/sh", Args: []string{"-c", "true"}},
		runtime.ProcessIO{Stdout: &bytes.Buffer{}, Stderr: &bytes.Buffer{}})
	if err != nil {
		t.Fatalf("a restarted web could not attach to the finished step: %v", err)
	}
	result, err := process.Wait(t.Context())
	if err != nil || result.ExitStatus != 0 {
		t.Fatalf("the finished step answered %+v, %v; want exit 0 from its Pod", result, err)
	}
	if creates != 0 {
		t.Fatalf("a restarted web made %d new Pods for a finished step", creates)
	}
	if fixture.executor.count() != execsBefore {
		t.Fatalf("a restarted web exec'd the finished step's command again")
	}
	if got := fixture.pod(t); got.UID != uid {
		t.Fatalf("the finished step's Pod was replaced: UID %s, was %s", got.UID, uid)
	}
}

// Attach is not the only door. When its read of the Pod fails -- an API server
// that did not answer once -- AttachOrRun falls through to Run, and Run, which
// reads the Pod again, used to replace any terminal pause Pod: a new Pod UID,
// a new cleanup init over the step's directory, and its requests reserved
// again. A terminal Pod that carries its exit status is a finished step, and
// Run answers from that status instead -- a Succeeded Pod, or a Failed one (a
// pause container ended by something else after its step finished, a node that
// shut down), which carries the same exit status and owed mark.
func TestRunAnswersAFinishedRunTasksTerminalPodInsteadOfReplacingIt(t *testing.T) {
	for _, phase := range []corev1.PodPhase{corev1.PodSucceeded, corev1.PodFailed} {
		t.Run(string(phase), func(t *testing.T) { runAnswersATerminalFinishedPod(t, phase) })
	}
}

func runAnswersATerminalFinishedPod(t *testing.T, phase corev1.PodPhase) {
	fixture := newExactPausePodFixture(t, false)
	events := &stepPodEvents{}
	recordExitStatusPatches(fixture.clientset, events, false)
	if executor, _ := waitFinishing(t, fixture, events, nil); len(executor.finished()) != 1 {
		t.Fatalf("the pause container was not ended: %q", events.list())
	}

	pod := fixture.pod(t)
	uid := pod.UID
	pod.Status.Phase = phase
	if _, err := fixture.clientset.CoreV1().Pods("test-ns").Update(t.Context(), pod, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}

	// Attach's read fails once; every later read answers.
	var mu sync.Mutex
	gets, creates, deletes := 0, 0, 0
	fixture.clientset.PrependReactor("get", "pods", func(k8stesting.Action) (bool, k8sruntime.Object, error) {
		mu.Lock()
		defer mu.Unlock()
		gets++
		if gets == 1 {
			return true, nil, errors.New("the API server did not answer")
		}
		return false, nil, nil
	})
	fixture.clientset.PrependReactor("create", "pods", func(k8stesting.Action) (bool, k8sruntime.Object, error) {
		mu.Lock()
		defer mu.Unlock()
		creates++
		return false, nil, nil
	})
	fixture.clientset.PrependReactor("delete", "pods", func(k8stesting.Action) (bool, k8sruntime.Object, error) {
		mu.Lock()
		defer mu.Unlock()
		deletes++
		return false, nil, nil
	})
	execsBefore := fixture.executor.count()

	// Bounded: a replacement Pod never runs here, and its Wait would wait
	// for it for as long as the test let it.
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	fixture.container.properties = map[string]string{}
	process, err := runtime.AttachOrRun(ctx, fixture.container,
		runtime.ProcessSpec{ID: "proc-1", Path: "/bin/sh", Args: []string{"-c", "true"}},
		runtime.ProcessIO{Stdout: &bytes.Buffer{}, Stderr: &bytes.Buffer{}})
	if err == nil {
		var result runtime.ProcessResult
		result, err = process.Wait(ctx)
		if err == nil && result.ExitStatus != 0 {
			err = errors.New("a non-zero exit")
		}
	}
	mu.Lock()
	replaced, readsSeen := creates+deletes, gets
	mu.Unlock()
	if replaced != 0 {
		t.Fatalf("a finished step's Succeeded Pod was replaced (%d creates and deletes)", replaced)
	}
	if err != nil {
		t.Fatalf("the finished step was not answered with exit 0 from its Pod: %v", err)
	}
	if readsSeen < 2 {
		t.Fatalf("Run never read the Pod (%d reads); the spec proves nothing", readsSeen)
	}
	if fixture.executor.count() != execsBefore {
		t.Fatal("the finished step's command was exec'd again")
	}
	if got := fixture.pod(t); got.UID != uid {
		t.Fatalf("the finished step's Pod is a new one: UID %s, was %s", got.UID, uid)
	}
}

// One transient API error does not lose the exit status: the patch is tried
// once more. The pause container is ended only once a marked patch landed.
func TestAFinishedRunTaskRetriesItsExitStatusPatchOnce(t *testing.T) {
	for _, tc := range []struct {
		name      string
		refusals  int
		finishes  int
		annotated bool
	}{
		{name: "the first patch refused", refusals: 1, finishes: 1, annotated: true},
		{name: "both patches refused", refusals: 2, finishes: 0, annotated: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fixture := newExactPausePodFixture(t, false)
			events := &stepPodEvents{}
			var mu sync.Mutex
			refused := 0
			fixture.clientset.PrependReactor("patch", "pods", func(action k8stesting.Action) (bool, k8sruntime.Object, error) {
				patch := string(action.(k8stesting.PatchAction).GetPatch())
				if !strings.Contains(patch, exitStatusAnnotationKey) {
					return false, nil, nil
				}
				mu.Lock()
				defer mu.Unlock()
				if refused < tc.refusals {
					refused++
					events.add("refused-patch:" + patch)
					return true, nil, errors.New("the API server did not answer")
				}
				events.add("patch:" + patch)
				return false, nil, nil
			})

			executor, _ := waitFinishing(t, fixture, events, nil)
			if got := len(executor.finished()); got != tc.finishes {
				t.Fatalf("the pause container was ended %d times, want %d: %q", got, tc.finishes, events.list())
			}
			mu.Lock()
			gotRefused := refused
			mu.Unlock()
			if gotRefused != tc.refusals {
				t.Fatalf("%d patches were refused, want %d: %q", gotRefused, tc.refusals, events.list())
			}
			_, annotated := fixture.pod(t).Annotations[exitStatusAnnotationKey]
			if annotated != tc.annotated {
				t.Fatalf("the Pod carries its exit status: %t, want %t", annotated, tc.annotated)
			}
		})
	}
}

// The end may be in flight when Run reads the Pod: the signal sent and the
// kubelet not yet done, or the exec unanswered and the reaper still to retry
// it. That Pod is Running and carries its exit status and the owed mark. Run
// answers it from the exit status, as Attach does whatever the phase. Handing
// it to a new Wait instead watched it become Succeeded and replaced it: the
// exit status gone with the old Pod, a new pause Pod reserving the finished
// step's requests again.
func TestRunAnswersAFinishedRunTasksPodWhoseEndIsStillInFlight(t *testing.T) {
	fixture := newExactPausePodFixture(t, false)
	events := &stepPodEvents{}
	recordExitStatusPatches(fixture.clientset, events, false)
	if executor, _ := waitFinishing(t, fixture, events, nil); len(executor.finished()) != 1 {
		t.Fatalf("the pause container was not ended: %q", events.list())
	}
	pod := fixture.pod(t)
	uid := pod.UID
	if pod.Status.Phase != corev1.PodRunning {
		t.Fatalf("the fixture's Pod is %s; the spec needs it still Running", pod.Status.Phase)
	}

	// Attach's read fails once; every later read answers.
	var mu sync.Mutex
	gets, creates, deletes := 0, 0, 0
	fixture.clientset.PrependReactor("get", "pods", func(k8stesting.Action) (bool, k8sruntime.Object, error) {
		mu.Lock()
		defer mu.Unlock()
		gets++
		if gets == 1 {
			return true, nil, errors.New("the API server did not answer")
		}
		return false, nil, nil
	})
	fixture.clientset.PrependReactor("create", "pods", func(k8stesting.Action) (bool, k8sruntime.Object, error) {
		mu.Lock()
		defer mu.Unlock()
		creates++
		return false, nil, nil
	})
	fixture.clientset.PrependReactor("delete", "pods", func(k8stesting.Action) (bool, k8sruntime.Object, error) {
		mu.Lock()
		defer mu.Unlock()
		deletes++
		return false, nil, nil
	})
	execsBefore := fixture.executor.count()

	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	fixture.container.properties = map[string]string{}
	process, err := runtime.AttachOrRun(ctx, fixture.container,
		runtime.ProcessSpec{ID: "proc-1", Path: "/bin/sh", Args: []string{"-c", "true"}},
		runtime.ProcessIO{Stdout: &bytes.Buffer{}, Stderr: &bytes.Buffer{}})
	if err != nil {
		t.Fatalf("Run did not answer the finished step: %v", err)
	}

	// The kubelet finishes the end between Run and Wait.
	pod = fixture.pod(t)
	pod.Status.Phase = corev1.PodSucceeded
	if _, err := fixture.clientset.CoreV1().Pods("test-ns").Update(t.Context(), pod, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}

	result, err := process.Wait(ctx)
	mu.Lock()
	replaced := creates + deletes
	mu.Unlock()
	if replaced != 0 {
		t.Fatalf("a finished step's Pod was replaced once its end landed (%d creates and deletes)", replaced)
	}
	if err != nil || result.ExitStatus != 0 {
		t.Fatalf("the finished step answered %+v, %v; want exit 0 from its Pod", result, err)
	}
	if fixture.executor.count() != execsBefore {
		t.Fatal("the finished step's command was exec'd again")
	}
	if got := fixture.pod(t); got.UID != uid {
		t.Fatalf("the finished step's Pod is a new one: UID %s, was %s", got.UID, uid)
	}
}
