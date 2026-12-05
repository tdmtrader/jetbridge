package jetbridge

// A step run again after an interruption, on the job step runtime: the Job
// and pod its lost run left are disposed of, a new Job is made whose pod keeps
// off the lost nodes, and the step's result is the new run's.

import (
	"archive/tar"
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"code.cloudfoundry.org/lager/v3/lagertest"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	discoveryv1 "k8s.io/api/discovery/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	k8sruntime "k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"

	"github.com/concourse/concourse/atc/db"
	"github.com/concourse/concourse/atc/runtime"
)

// A test does not wait out the grace a repeat gives the earlier run.
func init() { interruptedRunGrace = 300 * time.Millisecond }

func repeatOf(number int, lost ...string) *runtime.Repeat {
	return &runtime.Repeat{Number: number, ID: fmt.Sprintf("run-%d", number), LostNodes: lost}
}

// readyNode is a Node object that is there and Ready.
func readyNode(name string, labels map[string]string) *corev1.Node {
	return &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{Name: name, Labels: labels},
		Status:     corev1.NodeStatus{Conditions: []corev1.NodeCondition{{Type: corev1.NodeReady, Status: corev1.ConditionTrue}}},
	}
}

// excludedNodes are the nodes a pod spec's required node affinity keeps it
// off, by name.
func excludedNodes(t *testing.T, spec corev1.PodSpec) []string {
	t.Helper()
	if spec.Affinity == nil || spec.Affinity.NodeAffinity == nil || spec.Affinity.NodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution == nil {
		return nil
	}
	terms := spec.Affinity.NodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution.NodeSelectorTerms
	if len(terms) == 0 {
		return nil
	}
	var first []string
	for i, term := range terms {
		var nodes []string
		for _, field := range term.MatchFields {
			if field.Key == "metadata.name" && field.Operator == corev1.NodeSelectorOpNotIn {
				if len(field.Values) != 1 {
					t.Fatalf("a node field requirement names %d values; the scheduler takes exactly one", len(field.Values))
				}
				nodes = append(nodes, field.Values[0])
			}
		}
		if i == 0 {
			first = nodes
		} else if len(nodes) != len(first) {
			// Terms are ORed: a term without the exclusion lets the pod back on.
			t.Fatalf("term %d excludes %v, term 0 excludes %v", i, nodes, first)
		}
	}
	return first
}

func TestAStepJobLostWithItsNodeIsRunAgainAsANewJobOffThatNode(t *testing.T) {
	stepJobIsRunAgainOffTheLostNode(t)
}

// A put is run again in place like a task: the runtime treats no step kind
// differently, only an exact execution. Its answer is read from the node the
// repeat ran on, not from the lost one.
func TestAPutJobLostWithItsNodeIsRunAgainAndAnswersFromTheNewNode(t *testing.T) {
	ctx := context.Background()
	var asked []string
	node2 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		asked = append(asked, r.URL.Path)
		answer := []byte(`{"version":{"ref":"v2"}}`)
		archive := tar.NewWriter(w)
		_ = archive.WriteHeader(&tar.Header{Name: answerFile, Typeflag: tar.TypeReg, Mode: 0o644, Size: int64(len(answer))})
		_, _ = archive.Write(answer)
		_ = archive.Close()
	}))
	defer node2.Close()
	// Node 1 is gone: nothing answers at its address.
	transport := routingTransport{routes: map[string]string{"10.0.0.2:7780": node2.URL}}
	backend := repeatBackend(t, transport, map[string]string{"node-2": "10.0.0.2"})
	backend.nodeIPResolver = fakeNodeIPResolver(testNode("node-1", "10.0.0.1"), testNode("node-2", "10.0.0.2"))
	backend.config = jobRuntimeConfig()

	clientset := fake.NewSimpleClientset()
	jobsMade := 0
	jobControllerDouble(clientset, func(job *batchv1.Job) *corev1.Pod {
		jobsMade++
		if jobsMade == 1 {
			pod := terminatedJobPod(job.Name+"-first", 143)
			pod.Status.Reason = "Shutdown"
			return pod
		}
		pod := terminatedJobPod(job.Name+"-again", 0)
		pod.Spec.NodeName = "node-2"
		return pod
	})
	spec := runtime.ContainerSpec{}
	command := runtime.ProcessSpec{ID: "resource", Path: "/opt/resource/out", Args: []string{"/tmp/build/put"}}

	first := jobRuntimeContainer(t, clientset, db.ContainerTypePut, spec)
	first.storageBackend = backend
	process, err := runtime.AttachOrRun(ctx, first, command, runtime.ProcessIO{Stdout: &bytes.Buffer{}, Stderr: &bytes.Buffer{}})
	if err != nil {
		t.Fatalf("first run: %v", err)
	}
	result, err := process.Wait(ctx)
	wantInterruption(t, result, err, runtime.Interruption{
		Reason: runtime.InterruptionNodeLost, Pod: first.podName + "-first", Node: "node-1", CommandStarted: true,
	})

	spec.Repeat = repeatOf(1, "node-1")
	again := jobRuntimeContainer(t, clientset, db.ContainerTypePut, spec)
	again.storageBackend = backend
	if err := again.prepareRepeat(ctx); err != nil {
		t.Fatalf("prepareRepeat: %v", err)
	}
	stdout := &bytes.Buffer{}
	process, err = runtime.AttachOrRun(ctx, again, command, runtime.ProcessIO{Stdout: stdout, Stderr: &bytes.Buffer{}})
	if err != nil {
		t.Fatalf("the repeat: %v", err)
	}
	result, err = process.Wait(ctx)
	if err != nil || result.ExitStatus != 0 {
		t.Fatalf("the repeat = (exit %d, %v), want the second run's exit 0", result.ExitStatus, err)
	}
	if jobsMade != 2 {
		t.Fatalf("%d Jobs were made, want 2: the repeat is a new Job", jobsMade)
	}
	if got := stdout.String(); got != `{"version":{"ref":"v2"}}` {
		t.Errorf("the put answered %q, want the answer the repeat wrote on node-2", got)
	}
	// The repeat's answer is in the repeat's own step directory.
	if want := "/artifacts/steps/step-handle.repeat-run-1/answer"; len(asked) != 1 || asked[0] != want {
		t.Errorf("the answer was read from %v on node-2, want [%s]", asked, want)
	}
	job, err := clientset.BatchV1().Jobs("test-ns").Get(ctx, again.podName, metav1.GetOptions{})
	if err != nil {
		t.Fatalf("reading the repeat's Job: %v", err)
	}
	if got := excludedNodes(t, job.Spec.Template.Spec); len(got) != 1 || got[0] != "node-1" {
		t.Errorf("the repeat's pod is kept off %v, want [node-1]", got)
	}
}

func stepJobIsRunAgainOffTheLostNode(t *testing.T) {
	t.Helper()
	ctx := context.Background()
	clientset := fake.NewSimpleClientset()
	jobsMade := 0
	jobControllerDouble(clientset, func(job *batchv1.Job) *corev1.Pod {
		jobsMade++
		if jobsMade == 1 {
			pod := terminatedJobPod(job.Name+"-first", 143)
			pod.Status.Reason = "Shutdown"
			return pod
		}
		pod := terminatedJobPod(job.Name+"-again", 0)
		pod.Spec.NodeName = "node-2"
		return pod
	})
	spec := runtime.ContainerSpec{Dir: "/tmp/build/task"}
	io := runtime.ProcessIO{Stdout: &bytes.Buffer{}, Stderr: &bytes.Buffer{}}
	command := runtime.ProcessSpec{ID: "task", Path: "sh", Args: []string{"-c", "make"}}

	first := jobRuntimeContainer(t, clientset, db.ContainerTypeTask, spec)
	process, err := runtime.AttachOrRun(ctx, first, command, io)
	if err != nil {
		t.Fatalf("first run: %v", err)
	}
	result, err := process.Wait(ctx)
	wantInterruption(t, result, err, runtime.Interruption{
		Reason: runtime.InterruptionNodeLost, Pod: first.podName + "-first", Node: "node-1", CommandStarted: true,
	})

	spec.Repeat = repeatOf(1, "node-1")
	again := jobRuntimeContainer(t, clientset, db.ContainerTypeTask, spec)
	if err := again.prepareRepeat(ctx); err != nil {
		t.Fatalf("prepareRepeat: %v", err)
	}
	process, err = runtime.AttachOrRun(ctx, again, command, io)
	if err != nil {
		t.Fatalf("the repeat: %v", err)
	}
	result, err = process.Wait(ctx)
	if err != nil || result.ExitStatus != 0 {
		t.Fatalf("the repeat = (exit %d, %v), want the second run's exit 0", result.ExitStatus, err)
	}
	if jobsMade != 2 {
		t.Fatalf("%d Jobs were made, want 2: the repeat is a new Job", jobsMade)
	}
	job, err := clientset.BatchV1().Jobs("test-ns").Get(ctx, again.podName, metav1.GetOptions{})
	if err != nil {
		t.Fatalf("reading the repeat's Job: %v", err)
	}
	if got := job.Labels[repeatLabelKey]; got != "1" {
		t.Errorf("the repeat's Job is labelled %s=%q, want 1", repeatLabelKey, got)
	}
	if got := excludedNodes(t, job.Spec.Template.Spec); len(got) != 1 || got[0] != "node-1" {
		t.Errorf("the repeat's pod is kept off %v, want [node-1]", got)
	}
	if _, err := clientset.CoreV1().Pods("test-ns").Get(ctx, first.podName+"-first", metav1.GetOptions{}); !apierrors.IsNotFound(err) {
		t.Errorf("the lost run's pod is still there (%v)", err)
	}
}

// A first run has no exclusion and no label: its Job is the one it always was.
func TestAStepJobsFirstRunIsKeptOffNoNode(t *testing.T) {
	container := jobRuntimeContainer(t, fake.NewSimpleClientset(), db.ContainerTypeTask, runtime.ContainerSpec{Dir: "/tmp/build/task"})
	job, _, err := container.buildStepJob(runtime.ProcessSpec{Path: "true"}, false)
	if err != nil {
		t.Fatal(err)
	}
	if got := excludedNodes(t, job.Spec.Template.Spec); got != nil {
		t.Errorf("a first run is kept off %v", got)
	}
	if _, labelled := job.Labels[repeatLabelKey]; labelled {
		t.Error("a first run's Job is labelled a repeat")
	}
}

// A web that restarted finds the Job its pod failure policy failed, and Attach
// reports the interruption (job_interruption_test.go). The repeat must not
// find that Job again and report the same interruption for ever.
func TestARepeatReplacesAStepJobThatAttachWouldReportAsInterrupted(t *testing.T) {
	ctx := context.Background()
	clientset := fake.NewSimpleClientset()
	spec := runtime.ContainerSpec{Dir: "/tmp/build/task"}
	first := jobRuntimeContainer(t, clientset, db.ContainerTypeTask, spec)
	failed := &batchv1.Job{
		ObjectMeta: metav1.ObjectMeta{Name: first.podName, Namespace: "test-ns", UID: "lost-job"},
		Status: batchv1.JobStatus{Conditions: []batchv1.JobCondition{{
			Type: batchv1.JobFailed, Status: corev1.ConditionTrue, Reason: "PodFailurePolicy",
		}}},
	}
	if _, err := clientset.BatchV1().Jobs("test-ns").Create(ctx, failed, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	jobControllerDouble(clientset, func(job *batchv1.Job) *corev1.Pod {
		return terminatedJobPod(job.Name+"-again", 0)
	})

	spec.Repeat = repeatOf(1)
	again := jobRuntimeContainer(t, clientset, db.ContainerTypeTask, spec)
	if err := again.prepareRepeat(ctx); err != nil {
		t.Fatalf("prepareRepeat: %v", err)
	}
	process, err := runtime.AttachOrRun(ctx, again, runtime.ProcessSpec{ID: "task", Path: "true"},
		runtime.ProcessIO{Stdout: &bytes.Buffer{}, Stderr: &bytes.Buffer{}})
	if err != nil {
		t.Fatalf("the repeat: %v", err)
	}
	result, err := process.Wait(ctx)
	if err != nil || result.ExitStatus != 0 {
		t.Fatalf("the repeat = (exit %d, %v), want the new run's exit 0, not the lost Job's interruption", result.ExitStatus, err)
	}
	job, err := clientset.BatchV1().Jobs("test-ns").Get(ctx, again.podName, metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if job.UID == "lost-job" {
		t.Error("the lost run's Job is still the step's Job")
	}
}

// Preparing the same repeat twice leaves the repeat's own Job alone. Its own
// is the one that carries this run's ID, not one that carries its number.
func TestPreparingARepeatLeavesThatRepeatsOwnJob(t *testing.T) {
	ctx := context.Background()
	clientset := fake.NewSimpleClientset()
	spec := runtime.ContainerSpec{Dir: "/tmp/build/task", Repeat: repeatOf(2, "node-1")}
	container := jobRuntimeContainer(t, clientset, db.ContainerTypeTask, spec)
	own := &batchv1.Job{ObjectMeta: metav1.ObjectMeta{
		Name: container.podName, Namespace: "test-ns", UID: "own",
		Labels: map[string]string{repeatLabelKey: "2", repeatIDLabelKey: spec.Repeat.ID},
	}}
	if _, err := clientset.BatchV1().Jobs("test-ns").Create(ctx, own, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	if err := container.prepareRepeat(ctx); err != nil {
		t.Fatalf("prepareRepeat: %v", err)
	}
	if _, err := clientset.BatchV1().Jobs("test-ns").Get(ctx, container.podName, metav1.GetOptions{}); err != nil {
		t.Fatalf("the repeat's own Job was deleted: %v", err)
	}
}

// A web that restarts while repeat 1 runs counts from the start again. When
// that Job is lost too, the new web's repeat 1 finds a dead Job labelled
// repeat 1. It is not its own: it is replaced, and the command runs.
func TestARepeatAfterAWebRestartReplacesADeadJobOfTheSameNumber(t *testing.T) {
	ctx := context.Background()
	clientset := fake.NewSimpleClientset()
	jobsMade := 0
	jobControllerDouble(clientset, func(job *batchv1.Job) *corev1.Pod {
		jobsMade++
		if jobsMade == 1 {
			pod := terminatedJobPod(job.Name+"-before", 143)
			pod.Status.Reason = "Shutdown"
			return pod
		}
		pod := terminatedJobPod(job.Name+"-after", 0)
		pod.Spec.NodeName = "node-2"
		return pod
	})
	io := runtime.ProcessIO{Stdout: &bytes.Buffer{}, Stderr: &bytes.Buffer{}}
	command := runtime.ProcessSpec{ID: "task", Path: "true"}

	// The web that was: its repeat 1, a Job labelled so, lost with its node
	// while that web was away.
	before := jobRuntimeContainer(t, clientset, db.ContainerTypeTask, runtime.ContainerSpec{Dir: "/tmp/build/task"})
	dead := &batchv1.Job{
		ObjectMeta: metav1.ObjectMeta{
			Name: before.podName, Namespace: "test-ns",
			Labels: map[string]string{repeatLabelKey: "1", repeatIDLabelKey: "before-restart"},
		},
		Status: batchv1.JobStatus{Conditions: []batchv1.JobCondition{{
			Type: batchv1.JobFailed, Status: corev1.ConditionTrue, Reason: "PodFailurePolicy",
		}}},
	}
	if _, err := clientset.BatchV1().Jobs("test-ns").Create(ctx, dead, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}

	// The web that is: it found that interruption on its first run, and this
	// is its repeat 1.
	after := jobRuntimeContainer(t, clientset, db.ContainerTypeTask, runtime.ContainerSpec{
		Dir: "/tmp/build/task", Repeat: &runtime.Repeat{Number: 1, ID: "after-restart", LostNodes: []string{"node-1"}},
	})
	if err := after.prepareRepeat(ctx); err != nil {
		t.Fatalf("prepareRepeat: %v", err)
	}
	process, err := runtime.AttachOrRun(ctx, after, command, io)
	if err != nil {
		t.Fatalf("repeat 1 after the restart: %v", err)
	}
	result, err := process.Wait(ctx)
	if err != nil || result.ExitStatus != 0 {
		t.Fatalf("repeat 1 after the restart = (exit %d, %v), want a new run's exit 0", result.ExitStatus, err)
	}
	if jobsMade != 2 {
		t.Fatalf("%d Jobs were made, want 2: the dead Job of the same number is replaced", jobsMade)
	}
}

// An exact execution runs as a step Job on the job step runtime, and is no
// more repeated there than on a pause pod: the refusal is of the execution,
// not of where it runs, and it comes before anything of the lost run is
// touched. The Job and its pod are the only witnesses of its command.
func TestAnExactExecutionsStepJobIsNeverRepeatedAndIsLeftAsItIs(t *testing.T) {
	ctx := context.Background()
	clientset := fake.NewSimpleClientset(readyNode("node-1", nil), readyNode("node-2", nil))
	container := jobRuntimeContainer(t, clientset, db.ContainerTypeTask, runtime.ContainerSpec{
		Dir: "/d", Repeat: repeatOf(1, "node-1"), ExecutionControl: &runtime.ExecutionControl{},
	})
	if !container.jobRuntime() {
		t.Fatal("the exact execution is not on the job step runtime")
	}
	job := &batchv1.Job{ObjectMeta: metav1.ObjectMeta{Name: container.podName, Namespace: "test-ns", UID: "lost-job"}}
	if _, err := clientset.BatchV1().Jobs("test-ns").Create(ctx, job, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	pod := terminatedJobPod("lost-pod", 143)
	pod.Namespace = "test-ns"
	pod.Labels = map[string]string{jobNameLabelKey: container.podName}
	pod.Status.Reason = "Terminated"
	if _, err := clientset.CoreV1().Pods("test-ns").Create(ctx, pod, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	clientset.ClearActions()

	err := container.prepareRepeat(ctx)
	if !errors.Is(err, runtime.ErrNeverRepeated) {
		t.Fatalf("prepareRepeat = %v, want runtime.ErrNeverRepeated", err)
	}
	if errors.Is(err, runtime.ErrRepeatNotStarted) {
		t.Errorf("the refusal reads as a repeat that may be tried again: %v", err)
	}
	if actions := clientset.Actions(); len(actions) != 0 {
		t.Errorf("the refusal touched the API: %v", actions)
	}
	if got := container.stepDirectory(); got != container.handle {
		t.Errorf("the step directory is %q: an exact execution has no repeat's directory, and its answer is read from %q", got, container.handle)
	}
	if got, err := clientset.BatchV1().Jobs("test-ns").Get(ctx, container.podName, metav1.GetOptions{}); err != nil || got.UID != "lost-job" {
		t.Errorf("the step Job is not as it was: %v, %v", got, err)
	}
	if _, err := clientset.CoreV1().Pods("test-ns").Get(ctx, "lost-pod", metav1.GetOptions{}); err != nil {
		t.Errorf("the step Job's pod is gone: %v", err)
	}
}

// The repeat runs only when the earlier run is known to be dead: its pod is
// terminal, or its pod left the API, which Kubernetes or an operator decides
// and the web never does. A pod that is only being deleted may be running its
// command, whether or not its Node object is still there: nothing forces it
// away and nothing is run beside it.
func TestARepeatRunsOnlyWhenTheEarlierRunIsKnownDead(t *testing.T) {
	ctx := context.Background()
	lostPod := func(name string) *corev1.Pod {
		pod := terminatedJobPod("lost-pod", 0)
		pod.Namespace = "test-ns"
		pod.Labels = map[string]string{jobNameLabelKey: name, handleLabelKey: "step-handle"}
		pod.Status = corev1.PodStatus{Phase: corev1.PodRunning}
		deleting := metav1.Now()
		pod.DeletionTimestamp = &deleting
		return pod
	}
	// forced are the pods deleted with no grace.
	watchForced := func(clientset *fake.Clientset) *[]string {
		var forced []string
		clientset.PrependReactor("delete", "pods", func(action k8stesting.Action) (bool, k8sruntime.Object, error) {
			deletion := action.(k8stesting.DeleteActionImpl)
			if grace := deletion.DeleteOptions.GracePeriodSeconds; grace != nil && *grace == 0 {
				forced = append(forced, deletion.Name)
			}
			return false, nil, nil
		})
		return &forced
	}
	prepare := func(t *testing.T, clientset *fake.Clientset, pod func(string) *corev1.Pod) (*Container, time.Duration, error) {
		t.Helper()
		container := jobRuntimeContainer(t, clientset, db.ContainerTypeTask, runtime.ContainerSpec{Dir: "/d", Repeat: repeatOf(1, "node-1")})
		if _, err := clientset.CoreV1().Pods("test-ns").Create(ctx, pod(container.podName), metav1.CreateOptions{}); err != nil {
			t.Fatal(err)
		}
		started := time.Now()
		err := container.prepareRepeat(ctx)
		return container, time.Since(started), err
	}
	podIsThere := func(clientset *fake.Clientset) bool {
		_, err := clientset.CoreV1().Pods("test-ns").Get(ctx, "lost-pod", metav1.GetOptions{})
		return err == nil
	}

	t.Run("a terminal pod has no command left and is removed at once", func(t *testing.T) {
		clientset := fake.NewSimpleClientset(readyNode("node-1", nil), readyNode("node-2", nil))
		_, waited, err := prepare(t, clientset, func(name string) *corev1.Pod {
			pod := lostPod(name)
			pod.Status.Phase = corev1.PodFailed
			return pod
		})
		if err != nil {
			t.Fatalf("prepareRepeat: %v", err)
		}
		if waited >= interruptedRunGrace {
			t.Errorf("a terminal pod was waited on for %s", waited)
		}
		if podIsThere(clientset) {
			t.Error("the terminal pod is still there")
		}
	})

	t.Run("a pod that leaves the API by its ordinary deletion is dead, and nothing forces it", func(t *testing.T) {
		clientset := fake.NewSimpleClientset(readyNode("node-1", nil), readyNode("node-2", nil))
		forced := watchForced(clientset)
		go func() {
			// The kubelet confirms the termination; the API server removes the pod.
			time.Sleep(interruptedRunGrace / 3)
			_ = clientset.Tracker().Delete(schema.GroupVersionResource{Version: "v1", Resource: "pods"}, "test-ns", "lost-pod")
		}()
		_, waited, err := prepare(t, clientset, lostPod)
		if err != nil {
			t.Fatalf("prepareRepeat: %v", err)
		}
		if waited >= interruptedRunGrace {
			t.Errorf("the repeat waited %s, the whole grace, for a pod that had gone", waited)
		}
		if len(*forced) != 0 {
			t.Errorf("pods %v were deleted with no grace", *forced)
		}
	})

	// Deleting a Node object stops no machine: one cut off from the API
	// server goes on running its containers. The web does not take the
	// missing object for the command's end.
	t.Run("a pod that still reads Running on a node whose Node object is gone is not forced away, and the step is not run again", func(t *testing.T) {
		clientset := fake.NewSimpleClientset(readyNode("node-2", nil))
		forced := watchForced(clientset)
		_, waited, err := prepare(t, clientset, lostPod)
		if !errors.Is(err, runtime.ErrRepeatNotStarted) {
			t.Fatalf("prepareRepeat = %v, want an error that is runtime.ErrRepeatNotStarted", err)
		}
		if waited < interruptedRunGrace {
			t.Errorf("the repeat was refused after %s, before the wait of %s", waited, interruptedRunGrace)
		}
		if len(*forced) != 0 || !podIsThere(clientset) {
			t.Errorf("forced %v, pod still there %v; want the pod left alone", *forced, podIsThere(clientset))
		}
	})

	// A machine taken with no notice: the cloud deletes the Node object and
	// Kubernetes' pod garbage collector removes the pod. That removal is
	// Kubernetes' decision, and the repeat goes on from it.
	t.Run("a pod on a node whose Node object is gone is dead once Kubernetes removes it, and the web forces nothing", func(t *testing.T) {
		clientset := fake.NewSimpleClientset(readyNode("node-2", nil))
		forced := watchForced(clientset)
		go func() {
			time.Sleep(interruptedRunGrace / 3)
			_ = clientset.Tracker().Delete(schema.GroupVersionResource{Version: "v1", Resource: "pods"}, "test-ns", "lost-pod")
		}()
		_, waited, err := prepare(t, clientset, lostPod)
		if err != nil {
			t.Fatalf("prepareRepeat: %v", err)
		}
		if waited < interruptedRunGrace/3 || waited >= interruptedRunGrace {
			t.Errorf("the repeat waited %s; want it to wait until the pod left the API and no longer", waited)
		}
		if len(*forced) != 0 {
			t.Errorf("pods %v were deleted with no grace", *forced)
		}
	})

	// The API server removes a pod no node ever took as soon as it is
	// deleted; one still there is waited on like any other.
	t.Run("a pod never bound to a node is not forced away either", func(t *testing.T) {
		clientset := fake.NewSimpleClientset(readyNode("node-1", nil), readyNode("node-2", nil))
		forced := watchForced(clientset)
		_, _, err := prepare(t, clientset, func(name string) *corev1.Pod {
			pod := lostPod(name)
			pod.Spec.NodeName = ""
			return pod
		})
		if !errors.Is(err, runtime.ErrRepeatNotStarted) {
			t.Fatalf("prepareRepeat = %v, want an error that is runtime.ErrRepeatNotStarted", err)
		}
		if len(*forced) != 0 || !podIsThere(clientset) {
			t.Errorf("forced %v, pod still there %v; want the pod left alone", *forced, podIsThere(clientset))
		}
	})

	t.Run("a pod still there on a node that still exists is not forced away, and the step is not run again", func(t *testing.T) {
		clientset := fake.NewSimpleClientset(readyNode("node-1", nil), readyNode("node-2", nil))
		forced := watchForced(clientset)
		_, waited, err := prepare(t, clientset, lostPod)
		if !errors.Is(err, runtime.ErrRepeatNotStarted) {
			t.Fatalf("prepareRepeat = %v, want an error that is runtime.ErrRepeatNotStarted", err)
		}
		// Whatever reruns the build has to know the command may be alive.
		if !errors.Is(err, runtime.ErrEarlierRunMayBeAlive) {
			t.Errorf("prepareRepeat = %v, want an error that is runtime.ErrEarlierRunMayBeAlive", err)
		}
		for _, want := range []string{"node-1", "has not left the API", "may still be running"} {
			if !strings.Contains(err.Error(), want) {
				t.Errorf("the refusal %q does not say %q", err, want)
			}
		}
		if waited < interruptedRunGrace {
			t.Errorf("the repeat was refused after %s, before the wait of %s", waited, interruptedRunGrace)
		}
		if len(*forced) != 0 || !podIsThere(clientset) {
			t.Errorf("forced %v, pod still there %v; want the pod left alone", *forced, podIsThere(clientset))
		}
	})
}

// Any failure to prepare a repeat is one the engine can tell: the repeat was
// not started, and the step ends with its interruption.
func TestARepeatThatCannotBePreparedSaysItWasNotStarted(t *testing.T) {
	clientset := fake.NewSimpleClientset()
	clientset.PrependReactor("get", "jobs", func(k8stesting.Action) (bool, k8sruntime.Object, error) {
		return true, nil, errors.New("the API server is away")
	})
	container := jobRuntimeContainer(t, clientset, db.ContainerTypeTask, runtime.ContainerSpec{Dir: "/d", Repeat: repeatOf(1, "node-1")})
	err := container.prepareRepeat(context.Background())
	if !errors.Is(err, runtime.ErrRepeatNotStarted) || !strings.Contains(err.Error(), "the API server is away") {
		t.Fatalf("prepareRepeat = %v, want runtime.ErrRepeatNotStarted carrying the cause", err)
	}
	if errors.Is(err, runtime.ErrNoNodeForRepeat) {
		t.Errorf("prepareRepeat = %v, which says no node took the repeat", err)
	}
	// The earlier run could not be disposed of, so it is not known dead.
	if !errors.Is(err, runtime.ErrEarlierRunMayBeAlive) {
		t.Errorf("prepareRepeat = %v, want an error that is runtime.ErrEarlierRunMayBeAlive", err)
	}
}

// A repeat's pod that no node will take ends as a repeat that was not
// started, not as a plain scheduling timeout: the step's cause is still the
// interruption.
func TestARepeatWhosePodIsNeverScheduledSaysItWasNotStarted(t *testing.T) {
	wait := func(repeat *runtime.Repeat) error {
		clientset := fake.NewSimpleClientset()
		jobControllerDouble(clientset, func(job *batchv1.Job) *corev1.Pod {
			pod := terminatedJobPod(job.Name+"-pending", 0)
			pod.Spec.NodeName = ""
			pod.Status = corev1.PodStatus{Phase: corev1.PodPending, Conditions: []corev1.PodCondition{{
				Type: corev1.PodScheduled, Status: corev1.ConditionFalse, Reason: "Unschedulable",
				Message: "0/1 nodes are available: 1 node(s) didn't match Pod's node affinity/selector",
			}}}
			return pod
		})
		container := jobRuntimeContainer(t, clientset, db.ContainerTypeTask, runtime.ContainerSpec{Dir: "/tmp/build/task", Repeat: repeat})
		container.config.PodStartupTimeout = 200 * time.Millisecond
		container.config.PodSchedulingTimeout = 200 * time.Millisecond
		if err := container.prepareRepeat(context.Background()); err != nil {
			t.Fatalf("prepareRepeat: %v", err)
		}
		process, err := container.Run(context.Background(), runtime.ProcessSpec{Path: "true"},
			runtime.ProcessIO{Stdout: &bytes.Buffer{}, Stderr: &bytes.Buffer{}})
		if err != nil {
			t.Fatalf("Run: %v", err)
		}
		_, err = process.Wait(context.Background())
		if err == nil || !strings.Contains(err.Error(), "pod scheduling timeout") {
			t.Fatalf("Wait = %v, want a scheduling timeout", err)
		}
		return err
	}
	if err := wait(repeatOf(1, "node-1")); !errors.Is(err, runtime.ErrRepeatNotStarted) || !strings.Contains(err.Error(), "node-1") {
		t.Errorf("a repeat never scheduled = %v, want runtime.ErrRepeatNotStarted naming the node it is kept off", err)
	} else if !errors.Is(err, runtime.ErrNoNodeForRepeat) {
		t.Errorf("a repeat never scheduled = %v, want an error that is runtime.ErrNoNodeForRepeat", err)
	}
	if err := wait(nil); errors.Is(err, runtime.ErrRepeatNotStarted) {
		t.Errorf("a first run never scheduled = %v, which claims to be a repeat", err)
	}
}

// The repeat's pod is on another node, where its fetch init asks for the
// step's inputs. An input whose only copy was on the lost node is not there
// to fetch. The repeat ends saying so, in a way the engine can tell from any
// other failure, so that nothing spins on it.
func TestARepeatWhoseInputsCannotBeFetchedSaysTheInputWasLost(t *testing.T) {
	failedFetch := func(job *batchv1.Job) *corev1.Pod {
		pod := terminatedJobPod(job.Name+"-abcde", 1)
		pod.Status = corev1.PodStatus{Phase: corev1.PodFailed, InitContainerStatuses: []corev1.ContainerStatus{{
			Name:  fetchInitContainerName,
			State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{ExitCode: 1}},
		}}}
		return pod
	}
	wait := func(repeat *runtime.Repeat) error {
		clientset := fake.NewSimpleClientset()
		jobControllerDouble(clientset, failedFetch)
		container := jobRuntimeContainer(t, clientset, db.ContainerTypeTask, runtime.ContainerSpec{Dir: "/tmp/build/task", Repeat: repeat})
		process, err := container.Run(context.Background(), runtime.ProcessSpec{Path: "true"},
			runtime.ProcessIO{Stdout: &bytes.Buffer{}, Stderr: &bytes.Buffer{}})
		if err != nil {
			t.Fatalf("Run: %v", err)
		}
		_, err = process.Wait(context.Background())
		if err == nil {
			t.Fatal("Wait returned no error for a pod whose fetch init failed")
		}
		return err
	}

	if err := wait(repeatOf(1, "node-1")); !errors.Is(err, runtime.ErrInputLost) {
		t.Errorf("a repeat whose fetch init failed = %v, want an error that is runtime.ErrInputLost", err)
	}
	// A first run's fetch failure is an ordinary error: no node was lost.
	if err := wait(nil); errors.Is(err, runtime.ErrInputLost) {
		t.Errorf("a first run whose fetch init failed = %v, which claims an input was lost", err)
	}
}

func daemonsOn(nodes map[string]string) *discoveryv1.EndpointSlice {
	slice := &discoveryv1.EndpointSlice{ObjectMeta: metav1.ObjectMeta{
		Name: "artifact-daemon-fixture", Namespace: "ns", Labels: map[string]string{discoveryv1.LabelServiceName: "artifact-daemon"},
	}}
	for node, ip := range nodes {
		node := node
		slice.Endpoints = append(slice.Endpoints, discoveryv1.Endpoint{Addresses: []string{ip}, NodeName: &node})
	}
	return slice
}

func repeatBackend(t *testing.T, transport http.RoundTripper, daemons map[string]string) *DaemonSetBackend {
	t.Helper()
	client := &DaemonClient{
		logger:    lagertest.NewTestLogger("test"),
		clientset: fake.NewSimpleClientset(daemonsOn(daemons)),
		namespace: "ns",
		service:   "artifact-daemon",
		wire:      plainWire(t, 7780, transport),
	}
	return &DaemonSetBackend{daemonClient: client, wire: client.wire, nodeIPResolver: fakeNodeIPResolver()}
}

// The repeat's pod is required to keep off the lost nodes when another node
// can take it. A node can take it when it exists, is Ready and schedulable,
// carries the required step node label if one is configured, and has a ready
// artifact daemon. When only a lost node can -- a cluster of one node that
// came back -- the repeat is let back onto it. When no node can, the repeat
// ends at once instead of waiting out the scheduling timeout.
func TestWhereARepeatMayRun(t *testing.T) {
	ctx := context.Background()
	unreachable := routingTransport{routes: map[string]string{}}
	type cluster struct {
		nodes    []k8sruntime.Object
		daemons  map[string]string
		required *StepNodeLabel
		noDaemon bool
	}
	keptOff := func(c cluster) ([]string, error) {
		container := jobRuntimeContainer(t, fake.NewSimpleClientset(c.nodes...), db.ContainerTypeCheck, runtime.ContainerSpec{Repeat: repeatOf(1, "node-1")})
		container.config.RequiredStepNode = c.required
		if !c.noDaemon {
			container.storageBackend = repeatBackend(t, unreachable, c.daemons)
		}
		err := container.prepareRepeat(ctx)
		return container.excludedNodes, err
	}
	both := map[string]string{"node-1": "10.0.0.1", "node-2": "10.0.0.2"}
	pool := map[string]string{"pool": "steps"}

	for name, test := range map[string]struct {
		cluster cluster
		want    []string
		refused string
	}{
		"another node with a daemon": {
			cluster: cluster{nodes: []k8sruntime.Object{readyNode("node-1", nil), readyNode("node-2", nil)}, daemons: both},
			want:    []string{"node-1"},
		},
		"the lost node is gone and another node remains": {
			cluster: cluster{nodes: []k8sruntime.Object{readyNode("node-2", nil)}, daemons: map[string]string{"node-2": "10.0.0.2"}},
			want:    []string{"node-1"},
		},
		"only the lost node, back and ready": {
			cluster: cluster{nodes: []k8sruntime.Object{readyNode("node-1", nil)}, daemons: map[string]string{"node-1": "10.0.0.1"}},
			want:    nil,
		},
		"another node, but only the lost one carries the required step node label": {
			cluster: cluster{
				nodes:   []k8sruntime.Object{readyNode("node-1", pool), readyNode("node-2", nil)},
				daemons: both, required: &StepNodeLabel{Key: "pool", Value: "steps"},
			},
			want: nil,
		},
		"another node that carries the required step node label": {
			cluster: cluster{
				nodes:   []k8sruntime.Object{readyNode("node-1", pool), readyNode("node-2", pool)},
				daemons: both, required: &StepNodeLabel{Key: "pool", Value: "steps"},
			},
			want: []string{"node-1"},
		},
		"the lost node is gone and no other node carries the required step node label": {
			cluster: cluster{
				nodes:   []k8sruntime.Object{readyNode("node-2", nil)},
				daemons: map[string]string{"node-2": "10.0.0.2"}, required: &StepNodeLabel{Key: "pool", Value: "steps"},
			},
			refused: "pool=steps",
		},
		"the lost node is gone and the other node has no ready daemon": {
			cluster: cluster{nodes: []k8sruntime.Object{readyNode("node-2", nil)}, daemons: map[string]string{"node-3": "10.0.0.3"}},
			refused: "no node",
		},
		"the other node is cordoned and the lost node is gone": {
			cluster: cluster{nodes: []k8sruntime.Object{func() *corev1.Node {
				node := readyNode("node-2", nil)
				node.Spec.Unschedulable = true
				return node
			}()}, daemons: map[string]string{"node-2": "10.0.0.2"}},
			refused: "no node",
		},
		"nothing says which nodes there are": {
			cluster: cluster{noDaemon: true},
			want:    []string{"node-1"},
		},
		"no ready daemon is known": {
			cluster: cluster{nodes: []k8sruntime.Object{readyNode("node-1", nil), readyNode("node-2", nil)}},
			want:    []string{"node-1"},
		},
	} {
		t.Run(name, func(t *testing.T) {
			started := time.Now()
			got, err := keptOff(test.cluster)
			if test.refused != "" {
				if !errors.Is(err, runtime.ErrRepeatNotStarted) || !strings.Contains(err.Error(), test.refused) {
					t.Fatalf("prepareRepeat = %v, want runtime.ErrRepeatNotStarted saying %q", err, test.refused)
				}
				// Which of the reasons a repeat is not started this is: what
				// the step is counted by.
				if !errors.Is(err, runtime.ErrNoNodeForRepeat) {
					t.Errorf("prepareRepeat = %v, want an error that is runtime.ErrNoNodeForRepeat", err)
				}
				// The earlier run was disposed of: no node taking the
				// repeat leaves nothing alive.
				if errors.Is(err, runtime.ErrEarlierRunMayBeAlive) {
					t.Errorf("prepareRepeat = %v, which says the earlier run may be alive", err)
				}
				if waited := time.Since(started); waited > 5*time.Second {
					t.Errorf("the refusal took %s", waited)
				}
				return
			}
			if err != nil {
				t.Fatalf("prepareRepeat: %v", err)
			}
			if fmt.Sprint(got) != fmt.Sprint(test.want) {
				t.Errorf("the repeat is kept off %v, want %v", got, test.want)
			}
		})
	}
}

// The lost run's step directory is deleted from a lost node that still
// answers: the first run's, and that of an earlier repeat whose pod is still
// there to name it. Disk hygiene only; the repeat writes a directory of its
// own (repeat_step_directory_test.go).
func TestARepeatDeletesTheEarlierRunsStepDirectoriesFromALostNodeThatAnswers(t *testing.T) {
	var deleted []string
	daemon := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodDelete {
			deleted = append(deleted, r.URL.Path)
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	defer daemon.Close()
	transport := routingTransport{routes: map[string]string{"10.0.0.1:7780": daemon.URL}}

	t.Run("after the first run", func(t *testing.T) {
		deleted = nil
		container := jobRuntimeContainer(t, fake.NewSimpleClientset(), db.ContainerTypeTask, runtime.ContainerSpec{Dir: "/d", Repeat: repeatOf(1, "node-1")})
		container.storageBackend = repeatBackend(t, transport, map[string]string{"node-1": "10.0.0.1", "node-2": "10.0.0.2"})
		if err := container.prepareRepeat(context.Background()); err != nil {
			t.Fatalf("prepareRepeat: %v", err)
		}
		if len(deleted) != 1 || deleted[0] != "/artifacts/steps/step-handle" {
			t.Errorf("deleted %v from the lost node's daemon, want [/artifacts/steps/step-handle]", deleted)
		}
	})

	t.Run("after an earlier repeat whose pod is still there", func(t *testing.T) {
		deleted = nil
		clientset := fake.NewSimpleClientset()
		container := jobRuntimeContainer(t, clientset, db.ContainerTypeTask, runtime.ContainerSpec{Dir: "/d", Repeat: repeatOf(2, "node-1")})
		container.storageBackend = repeatBackend(t, transport, map[string]string{"node-1": "10.0.0.1", "node-2": "10.0.0.2"})
		earlier := terminatedJobPod("earlier-repeat", 143)
		earlier.Namespace = "test-ns"
		earlier.Labels = map[string]string{jobNameLabelKey: container.podName, handleLabelKey: container.handle, repeatIDLabelKey: "run-1"}
		earlier.Annotations = map[string]string{stepDirectoryAnnotation: "step-handle.repeat-run-1"}
		if _, err := clientset.CoreV1().Pods("test-ns").Create(context.Background(), earlier, metav1.CreateOptions{}); err != nil {
			t.Fatal(err)
		}
		if err := container.prepareRepeat(context.Background()); err != nil {
			t.Fatalf("prepareRepeat: %v", err)
		}
		want := []string{"/artifacts/steps/step-handle", "/artifacts/steps/step-handle.repeat-run-1"}
		if len(deleted) != 2 || deleted[0] != want[0] || deleted[1] != want[1] {
			t.Errorf("deleted %v from the lost node's daemon, want %v", deleted, want)
		}
	})
}

// A repeat's Job takes the lost run's name. The lost run's error can show
// that run dead (ConfirmLostRunDead), and it asks by that name: asked once
// the repeat stands there, it would take the repeat's Job, and the record of
// the finished command with it, for the lost run. So the setup of a repeat
// says when it has disposed of the earlier runs, and the step asks about none
// of them afterwards (exec.repeatInterruptedRuns).
func TestARepeatsSetupSaysItDisposedOfTheEarlierRuns(t *testing.T) {
	ctx := context.Background()

	t.Run("a repeat set up over a dead run says so, and its finished Job stays", func(t *testing.T) {
		clientset := fake.NewSimpleClientset()
		jobsMade := 0
		jobControllerDouble(clientset, func(job *batchv1.Job) *corev1.Pod {
			jobsMade++
			if jobsMade == 1 {
				pod := terminatedJobPod(job.Name+"-first", 143)
				pod.Status.Reason = "Shutdown"
				return pod
			}
			pod := terminatedJobPod(job.Name+"-again", 0)
			pod.Spec.NodeName = "node-2"
			return pod
		})
		spec := runtime.ContainerSpec{Dir: "/tmp/build/task"}
		io := runtime.ProcessIO{Stdout: &bytes.Buffer{}, Stderr: &bytes.Buffer{}}
		command := runtime.ProcessSpec{ID: "task", Path: "sh", Args: []string{"-c", "make"}}

		first := jobRuntimeContainer(t, clientset, db.ContainerTypeTask, spec)
		process, err := runtime.AttachOrRun(ctx, first, command, io)
		if err != nil {
			t.Fatalf("first run: %v", err)
		}
		if _, err = process.Wait(ctx); err == nil {
			t.Fatal("the first run was not lost")
		}
		var confirmer runtime.LostRunConfirmer
		if !errors.As(err, &confirmer) {
			t.Fatalf("the lost run's error %v cannot show its run dead", err)
		}

		spec.Repeat = repeatOf(1, "node-1")
		again := jobRuntimeContainer(t, clientset, db.ContainerTypeTask, spec)
		repeatCtx, disposal := runtime.WithLostRunsDisposal(ctx)
		started := 0
		repeatCtx = runtime.WithRepeatStarted(repeatCtx, func() { started++ })
		if err := again.prepareRepeat(repeatCtx); err != nil {
			t.Fatalf("prepareRepeat: %v", err)
		}
		if started != 1 {
			t.Fatalf("the repeat's setup told the step %d times that the repeat started, want once", started)
		}
		if !disposal.Disposed() {
			t.Fatal("the repeat's setup did not say it disposed of the earlier run")
		}
		process, err = runtime.AttachOrRun(repeatCtx, again, command, io)
		if err != nil {
			t.Fatalf("the repeat: %v", err)
		}
		if result, err := process.Wait(repeatCtx); err != nil || result.ExitStatus != 0 {
			t.Fatalf("the repeat = (exit %d, %v), want exit 0", result.ExitStatus, err)
		}
		if _, err := clientset.BatchV1().Jobs("test-ns").Get(ctx, again.podName, metav1.GetOptions{}); err != nil {
			t.Fatalf("the repeat's finished Job: %v", err)
		}
	})

	t.Run("a repeat that was refused says nothing", func(t *testing.T) {
		grace := interruptedRunGrace
		interruptedRunGrace = 200 * time.Millisecond
		defer func() { interruptedRunGrace = grace }()

		clientset := fake.NewSimpleClientset(readyNode("node-1", nil), readyNode("node-2", nil))
		container := jobRuntimeContainer(t, clientset, db.ContainerTypeTask, runtime.ContainerSpec{Dir: "/d", Repeat: repeatOf(1, "node-1")})
		stuck := terminatedJobPod("lost-pod", 0)
		stuck.Namespace = "test-ns"
		// As every step pod does, it carries the step's handle, by which a
		// repeat's setup finds what the earlier runs left.
		stuck.Labels = map[string]string{jobNameLabelKey: container.podName, handleLabelKey: container.handle}
		stuck.Status = corev1.PodStatus{Phase: corev1.PodRunning}
		deleting := metav1.Now()
		stuck.DeletionTimestamp = &deleting
		if _, err := clientset.CoreV1().Pods("test-ns").Create(ctx, stuck, metav1.CreateOptions{}); err != nil {
			t.Fatal(err)
		}
		repeatCtx, disposal := runtime.WithLostRunsDisposal(ctx)
		repeatCtx = runtime.WithRepeatStarted(repeatCtx, func() { t.Error("a refused repeat told the step it started") })
		if err := container.prepareRepeat(repeatCtx); !errors.Is(err, runtime.ErrEarlierRunMayBeAlive) {
			t.Fatalf("prepareRepeat = %v, want a refusal", err)
		}
		if disposal.Disposed() {
			t.Fatal("a refused repeat said it disposed of the earlier run")
		}
	})

	t.Run("a first run says nothing", func(t *testing.T) {
		clientset := fake.NewSimpleClientset()
		container := jobRuntimeContainer(t, clientset, db.ContainerTypeTask, runtime.ContainerSpec{Dir: "/d"})
		firstCtx, disposal := runtime.WithLostRunsDisposal(ctx)
		firstCtx = runtime.WithRepeatStarted(firstCtx, func() { t.Error("a first run told a step its repeat started") })
		if err := container.prepareRepeat(firstCtx); err != nil {
			t.Fatal(err)
		}
		if disposal.Disposed() {
			t.Fatal("a first run said it disposed of an earlier run")
		}
	})
}
