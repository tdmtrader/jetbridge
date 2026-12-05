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
	"testing"
	"time"

	"code.cloudfoundry.org/lager/v3/lagertest"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	discoveryv1 "k8s.io/api/discovery/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"

	"github.com/concourse/concourse/atc/db"
	"github.com/concourse/concourse/atc/runtime"
)

// A test does not wait out a pod's termination grace.
func init() { interruptedRunGrace = 300 * time.Millisecond }

func repeatOf(number int, lost ...string) *runtime.Repeat {
	return &runtime.Repeat{Number: number, ID: fmt.Sprintf("run-%d", number), LostNodes: lost}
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
	if want := "/artifacts/" + stepAnswerKey(again.handle); len(asked) != 1 || asked[0] != want {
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

// A pod that was deleted on a node that is still there may be running its
// command through its termination grace. The repeat waits for it to go, and
// only then, when it has not gone, removes it outright: a pod on a dead node
// never goes on its own.
func TestARepeatWaitsForTheLostRunsPodAndThenRemovesIt(t *testing.T) {
	ctx := context.Background()
	lostPod := func(name string) *corev1.Pod {
		pod := terminatedJobPod("lost-pod", 0)
		pod.Namespace = "test-ns"
		pod.Labels = map[string]string{jobNameLabelKey: name}
		pod.Status = corev1.PodStatus{Phase: corev1.PodRunning}
		deleting := metav1.Now()
		pod.DeletionTimestamp = &deleting
		return pod
	}

	t.Run("a pod that never goes is removed after the grace", func(t *testing.T) {
		clientset := fake.NewSimpleClientset()
		container := jobRuntimeContainer(t, clientset, db.ContainerTypeTask, runtime.ContainerSpec{Dir: "/d", Repeat: repeatOf(1, "node-1")})
		if _, err := clientset.CoreV1().Pods("test-ns").Create(ctx, lostPod(container.podName), metav1.CreateOptions{}); err != nil {
			t.Fatal(err)
		}
		started := time.Now()
		if err := container.prepareRepeat(ctx); err != nil {
			t.Fatalf("prepareRepeat: %v", err)
		}
		if waited := time.Since(started); waited < interruptedRunGrace {
			t.Errorf("the pod was removed after %s, before its grace of %s: its command may still have been running", waited, interruptedRunGrace)
		}
		if _, err := clientset.CoreV1().Pods("test-ns").Get(ctx, "lost-pod", metav1.GetOptions{}); !apierrors.IsNotFound(err) {
			t.Errorf("the lost run's pod is still there (%v)", err)
		}
	})

	t.Run("a pod that is already terminal is removed at once", func(t *testing.T) {
		clientset := fake.NewSimpleClientset()
		container := jobRuntimeContainer(t, clientset, db.ContainerTypeTask, runtime.ContainerSpec{Dir: "/d", Repeat: repeatOf(1, "node-1")})
		pod := lostPod(container.podName)
		pod.Status.Phase = corev1.PodFailed
		if _, err := clientset.CoreV1().Pods("test-ns").Create(ctx, pod, metav1.CreateOptions{}); err != nil {
			t.Fatal(err)
		}
		started := time.Now()
		if err := container.prepareRepeat(ctx); err != nil {
			t.Fatalf("prepareRepeat: %v", err)
		}
		if waited := time.Since(started); waited >= interruptedRunGrace {
			t.Errorf("a terminal pod was waited on for %s", waited)
		}
		if _, err := clientset.CoreV1().Pods("test-ns").Get(ctx, "lost-pod", metav1.GetOptions{}); !apierrors.IsNotFound(err) {
			t.Errorf("the lost run's pod is still there (%v)", err)
		}
	})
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

// The repeat's pod is required to keep off the lost nodes when there is
// another node to run on. A step pod runs only on a node with a ready
// artifact daemon, so when every ready daemon is on a lost node -- a cluster
// of one node that came back -- there is nowhere else, and the requirement
// would leave the repeat unschedulable.
func TestARepeatKeepsOffTheLostNodesWhenAnotherNodeExists(t *testing.T) {
	ctx := context.Background()
	keptOff := func(backend StorageBackend) []string {
		container := jobRuntimeContainer(t, fake.NewSimpleClientset(), db.ContainerTypeCheck, runtime.ContainerSpec{Repeat: repeatOf(1, "node-1")})
		container.storageBackend = backend
		if err := container.prepareRepeat(ctx); err != nil {
			t.Fatalf("prepareRepeat: %v", err)
		}
		return container.excludedNodes
	}
	unreachable := routingTransport{routes: map[string]string{}}

	if got := keptOff(repeatBackend(t, unreachable, map[string]string{"node-1": "10.0.0.1", "node-2": "10.0.0.2"})); len(got) != 1 || got[0] != "node-1" {
		t.Errorf("with a daemon on another node the repeat is kept off %v, want [node-1]", got)
	}
	if got := keptOff(repeatBackend(t, unreachable, map[string]string{"node-1": "10.0.0.1"})); got != nil {
		t.Errorf("with the only daemon on the lost node the repeat is kept off %v, want no node: there is nowhere else", got)
	}
	if got := keptOff(repeatBackend(t, unreachable, nil)); len(got) != 1 {
		t.Errorf("with no ready daemon at all the repeat is kept off %v, want [node-1]: nothing says there is nowhere else", got)
	}
	if got := keptOff(nil); len(got) != 1 {
		t.Errorf("with no daemon to ask the repeat is kept off %v, want [node-1]", got)
	}
}

// The lost run may have written part of an output into the step's directory
// on the lost node. A daemon serves a key from its own disk before it asks a
// peer, so that directory is deleted from a lost node that still answers.
func TestARepeatDeletesTheLostRunsStepDirectoryFromALostNodeThatAnswers(t *testing.T) {
	var deleted []string
	daemon := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodDelete {
			deleted = append(deleted, r.URL.Path)
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	defer daemon.Close()
	transport := routingTransport{routes: map[string]string{"10.0.0.1:7780": daemon.URL}}

	container := jobRuntimeContainer(t, fake.NewSimpleClientset(), db.ContainerTypeTask, runtime.ContainerSpec{Dir: "/d", Repeat: repeatOf(1, "node-1")})
	container.storageBackend = repeatBackend(t, transport, map[string]string{"node-1": "10.0.0.1", "node-2": "10.0.0.2"})
	if err := container.prepareRepeat(context.Background()); err != nil {
		t.Fatalf("prepareRepeat: %v", err)
	}
	if len(deleted) != 1 || deleted[0] != "/artifacts/steps/step-handle" {
		t.Errorf("deleted %v from the lost node's daemon, want [/artifacts/steps/step-handle]", deleted)
	}
}
