package jetbridge

// A repeat writes a step directory of its own.
//
// The lost run may have written part of an output under steps/<handle> on the
// lost node, and that node may come back with its disk. A daemon resolves a
// key from its own disk before it asks a peer, so if the repeat's outputs
// were filed under the same key, a later step landing on the returned node
// would be handed the lost run's partial bytes. The repeat's directory is
// steps/<handle>.repeat-<id>, its outputs are filed under that name, and the
// lost run's directory is a key no step is told to resolve, whether or not it
// could be deleted. What a daemon does with the two keys is pinned in
// cmd/artifact-daemon (repeat_step_directory_test.go), with the same names.

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"

	"code.cloudfoundry.org/lager/v3/lagertest"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	discoveryv1 "k8s.io/api/discovery/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"

	"github.com/concourse/concourse/artifactwire"
	"github.com/concourse/concourse/atc/db"
	"github.com/concourse/concourse/atc/runtime"
)

// repeatDirFixture is a cluster whose node-1 was lost and does not answer,
// and whose node-2 has a daemon that records what it is asked.
type repeatDirFixture struct {
	clientset *fake.Clientset
	backend   *DaemonSetBackend
	locator   *ArtifactLocator
	config    Config

	mu         sync.Mutex
	registered []artifactwire.RegisterRequest
	deleted    []string
}

func newRepeatDirFixture(t *testing.T) *repeatDirFixture {
	t.Helper()
	f := &repeatDirFixture{}
	daemon := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		switch {
		case r.Method == http.MethodDelete:
			f.deleted = append(f.deleted, r.URL.Path)
			w.WriteHeader(http.StatusNoContent)
		case r.URL.Path == "/register":
			var request artifactwire.RegisterRequest
			body, _ := io.ReadAll(r.Body)
			_ = json.Unmarshal(body, &request)
			f.registered = append(f.registered, request)
			w.WriteHeader(http.StatusCreated)
		case r.URL.Path == "/mirror":
			w.WriteHeader(http.StatusAccepted)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(daemon.Close)
	parsed, err := url.Parse(daemon.URL)
	if err != nil {
		t.Fatal(err)
	}
	port, err := strconv.Atoi(parsed.Port())
	if err != nil {
		t.Fatal(err)
	}
	host := parsed.Hostname()

	// node-1 has no Node object and no daemon endpoint: nothing of it answers.
	node2 := "node-2"
	f.clientset = fake.NewSimpleClientset(
		&corev1.Node{
			ObjectMeta: metav1.ObjectMeta{Name: "node-2"},
			Status:     corev1.NodeStatus{Addresses: []corev1.NodeAddress{{Type: corev1.NodeInternalIP, Address: host}}},
		},
		&discoveryv1.EndpointSlice{
			ObjectMeta: metav1.ObjectMeta{
				Name: "artifact-daemon-fixture", Namespace: "test-ns",
				Labels: map[string]string{discoveryv1.LabelServiceName: "artifact-daemon"},
			},
			Endpoints: []discoveryv1.Endpoint{{Addresses: []string{host}, NodeName: &node2}},
		},
	)
	f.config = jobRuntimeConfig()
	f.config.ArtifactDaemonPort = port
	f.config.ArtifactDaemonService = "artifact-daemon"
	f.config.ArtifactDaemonResolveCapabilityKey = capKey()
	f.config.ArtifactHelperImage = "alpine:latest"
	f.locator = NewArtifactLocator()
	f.backend = NewDaemonSetBackend(f.config, f.locator, NewNodeIPResolver(f.clientset),
		NewDaemonClient(lagertest.NewTestLogger("daemon-client"), f.clientset, "test-ns", "artifact-daemon", port, nil))
	return f
}

// container is a task container on the job step runtime, with the fixture's
// artifact store and the volumes the worker would give it.
func (f *repeatDirFixture) container(t *testing.T, handle string, spec runtime.ContainerSpec) *Container {
	t.Helper()
	spec.Type = db.ContainerTypeTask
	if spec.ImageSpec.ImageURL == "" {
		spec.ImageSpec.ImageURL = "docker:///busybox"
	}
	_, volumes := buildVolumeMounts("worker", "test-ns", nil, handle, spec)
	container := newContainer(handle, db.ContainerMetadata{Type: db.ContainerTypeTask, StepName: "s"}, spec, nil,
		f.clientset, f.config, "worker", nil, volumes, f.backend, stepPodIdentities{}, false, false)
	container.envelopes = NewStepEnvelopes()
	return container
}

// stepHostPaths are the host paths a pod spec mounts under the daemon's
// steps/ directory, relative to it.
func stepHostPaths(spec corev1.PodSpec, root string) []string {
	var paths []string
	for _, volume := range spec.Volumes {
		if volume.HostPath == nil {
			continue
		}
		if relative, ok := strings.CutPrefix(volume.HostPath.Path, root+"/steps/"); ok {
			paths = append(paths, relative)
		}
	}
	slices.Sort(paths)
	return paths
}

// resolveKeys are the keys a pod's fetch init asks its node's daemon for.
func resolveKeys(t *testing.T, spec corev1.PodSpec) []string {
	t.Helper()
	payload := regexp.MustCompile(`PAYLOAD='([^']*)'`)
	for _, init := range spec.InitContainers {
		if init.Name != fetchInitContainerName {
			continue
		}
		found := payload.FindStringSubmatch(strings.Join(init.Command, " "))
		if found == nil {
			t.Fatalf("the fetch init carries no payload: %v", init.Command)
		}
		var request artifactwire.BatchResolveRequest
		if err := json.Unmarshal([]byte(found[1]), &request); err != nil {
			t.Fatalf("the fetch init's payload: %v", err)
		}
		var keys []string
		for _, item := range request.Items {
			keys = append(keys, item.Key)
		}
		return keys
	}
	t.Fatal("the pod has no fetch init")
	return nil
}

var taskWithAnOutput = runtime.ContainerSpec{
	Dir:     "/tmp/build/task",
	Outputs: runtime.OutputPaths{"out": "/tmp/build/task/out"},
}

// A first run's pod is what it always was: steps/<handle>, and nothing said
// about it. A repeat's pod mounts only its own directory and says which.
func TestARepeatMountsAStepDirectoryOfItsOwn(t *testing.T) {
	f := newRepeatDirFixture(t)
	command := runtime.ProcessSpec{Path: "sh", Args: []string{"-c", "make"}}

	first := f.container(t, "step-handle", taskWithAnOutput)
	job, _, err := first.buildStepJob(command, false)
	if err != nil {
		t.Fatalf("the first run's Job: %v", err)
	}
	if got, want := stepHostPaths(job.Spec.Template.Spec, f.config.ArtifactDaemonHostPath), []string{"step-handle/dir", "step-handle/out"}; !slices.Equal(got, want) {
		t.Errorf("the first run mounts %v, want %v", got, want)
	}
	if _, said := job.Spec.Template.Annotations[stepDirectoryAnnotation]; said {
		t.Errorf("the first run's pod is annotated %s; it must be the pod it always was", stepDirectoryAnnotation)
	}

	spec := taskWithAnOutput
	spec.Repeat = repeatOf(1, "node-1")
	again := f.container(t, "step-handle", spec)
	if err := again.prepareRepeat(context.Background()); err != nil {
		t.Fatalf("prepareRepeat: %v", err)
	}
	job, _, err = again.buildStepJob(command, false)
	if err != nil {
		t.Fatalf("the repeat's Job: %v", err)
	}
	if got, want := stepHostPaths(job.Spec.Template.Spec, f.config.ArtifactDaemonHostPath), []string{"step-handle.repeat-run-1/dir", "step-handle.repeat-run-1/out"}; !slices.Equal(got, want) {
		t.Errorf("the repeat mounts %v, want %v", got, want)
	}
	for where, annotations := range map[string]map[string]string{"Job": job.Annotations, "pod": job.Spec.Template.Annotations} {
		if got := annotations[stepDirectoryAnnotation]; got != "step-handle.repeat-run-1" {
			t.Errorf("the repeat's %s is annotated %s=%q, want step-handle.repeat-run-1", where, stepDirectoryAnnotation, got)
		}
	}

	// A second repeat has another directory again.
	spec.Repeat = repeatOf(2, "node-1", "node-2")
	third := f.container(t, "step-handle", spec)
	if err := third.prepareRepeat(context.Background()); err != nil {
		t.Fatalf("prepareRepeat: %v", err)
	}
	if got := third.stepDirectory(); got != "step-handle.repeat-run-2" {
		t.Errorf("the second repeat writes %q, want step-handle.repeat-run-2", got)
	}
}

// The finding this closes: the lost node cannot be reached, so the lost run's
// directory cannot be deleted from it, and the node may come back with it.
// The repeat's outputs are filed under the repeat's directory, on the node
// the repeat ran on, and a later step asks its node's daemon for that key.
// The lost run's steps/step-handle/out is never asked for.
func TestALaterStepResolvesTheRepeatsDirectoryWhenTheLostRunsCouldNotBeDeleted(t *testing.T) {
	ctx := context.Background()
	f := newRepeatDirFixture(t)
	jobControllerDouble(f.clientset, func(job *batchv1.Job) *corev1.Pod {
		pod := terminatedJobPod(job.Name+"-again", 0)
		pod.Spec.NodeName = "node-2"
		return pod
	})

	spec := taskWithAnOutput
	spec.Repeat = repeatOf(1, "node-1")
	again := f.container(t, "step-handle", spec)
	if err := again.prepareRepeat(ctx); err != nil {
		t.Fatalf("prepareRepeat, with the lost node unreachable: %v", err)
	}
	if len(f.deleted) != 0 {
		t.Fatalf("the fixture's lost node answered a delete (%v); this test is about the one that does not", f.deleted)
	}
	process, err := runtime.AttachOrRun(ctx, again, runtime.ProcessSpec{ID: "task", Path: "sh", Args: []string{"-c", "make"}},
		runtime.ProcessIO{Stdout: &bytes.Buffer{}, Stderr: &bytes.Buffer{}})
	if err != nil {
		t.Fatalf("the repeat: %v", err)
	}
	if result, err := process.Wait(ctx); err != nil || result.ExitStatus != 0 {
		t.Fatalf("the repeat = (exit %d, %v), want exit 0", result.ExitStatus, err)
	}

	location, found := f.locator.Locate("step-handle-output-out")
	if !found {
		t.Fatal("the repeat's output was not filed")
	}
	if want := (ArtifactLocation{NodeName: "node-2", HostDir: "step-handle.repeat-run-1/out"}); location != want {
		t.Errorf("the repeat's output is filed at %+v, want %+v", location, want)
	}
	f.mu.Lock()
	registered := slices.Clone(f.registered)
	f.mu.Unlock()
	wantAlias := f.config.ArtifactDaemonHostPath + "/steps/step-handle.repeat-run-1/out"
	if !slices.ContainsFunc(registered, func(r artifactwire.RegisterRequest) bool {
		return r.Key == "step-handle-output-out" && r.LocalPath == wantAlias
	}) {
		t.Errorf("node-2's daemon was told %+v, want the output's key registered at %s", registered, wantAlias)
	}
	for _, request := range registered {
		if strings.Contains(request.LocalPath, "/steps/step-handle/") {
			t.Errorf("an alias names the lost run's directory: %+v", request)
		}
	}

	// A later step that takes the output, wherever it lands.
	var output *Volume
	for _, volume := range again.volumes {
		if volume.Handle() == "step-handle-output-out" {
			output = volume
		}
	}
	later := f.container(t, "later-handle", runtime.ContainerSpec{
		Dir:    "/tmp/build/later",
		Inputs: []runtime.Input{{Artifact: output, DestinationPath: "/tmp/build/later/out"}},
	})
	job, _, err := later.buildStepJob(runtime.ProcessSpec{Path: "sh", Args: []string{"-c", "test"}}, false)
	if err != nil {
		t.Fatalf("the later step's Job: %v", err)
	}
	if got, want := resolveKeys(t, job.Spec.Template.Spec), []string{"step-handle.repeat-run-1/out"}; !slices.Equal(got, want) {
		t.Errorf("the later step asks its daemon for %v, want %v: the lost run's step-handle/out must never be the key", got, want)
	}
}

// A web that restarted runs the step with no Repeat and finds the repeat's
// Job. The step directory is the one that Job's pod writes, so the outputs
// are filed where they are.
func TestAStepWithNoRepeatFollowsTheStepDirectoryOfARepeatsJobItFinds(t *testing.T) {
	ctx := context.Background()
	command := runtime.ProcessSpec{ID: "task", Path: "sh", Args: []string{"-c", "make"}}
	stdio := func() runtime.ProcessIO {
		return runtime.ProcessIO{Stdout: &bytes.Buffer{}, Stderr: &bytes.Buffer{}}
	}
	// The Job controller's pod carries its template's annotations.
	podOf := func(status func(*corev1.Pod)) func(*batchv1.Job) *corev1.Pod {
		return func(job *batchv1.Job) *corev1.Pod {
			pod := terminatedJobPod(job.Name+"-pod", 0)
			pod.Spec = *job.Spec.Template.Spec.DeepCopy()
			pod.Spec.NodeName = "node-2"
			pod.Annotations = job.Spec.Template.Annotations
			status(pod)
			return pod
		}
	}
	startRepeat := func(t *testing.T, f *repeatDirFixture) {
		t.Helper()
		spec := taskWithAnOutput
		spec.Repeat = repeatOf(1, "node-1")
		repeat := f.container(t, "step-handle", spec)
		if err := repeat.prepareRepeat(ctx); err != nil {
			t.Fatalf("prepareRepeat: %v", err)
		}
		if _, err := repeat.Run(ctx, command, stdio()); err != nil {
			t.Fatalf("the repeat: %v", err)
		}
	}

	t.Run("a repeat's Job that finished", func(t *testing.T) {
		f := newRepeatDirFixture(t)
		jobControllerDouble(f.clientset, podOf(func(*corev1.Pod) {}))
		startRepeat(t, f)

		restarted := f.container(t, "step-handle", taskWithAnOutput)
		process, err := runtime.AttachOrRun(ctx, restarted, command, stdio())
		if err != nil {
			t.Fatalf("the restarted web's step: %v", err)
		}
		if result, err := process.Wait(ctx); err != nil || result.ExitStatus != 0 {
			t.Fatalf("the restarted web's step = (exit %d, %v), want the repeat's exit 0", result.ExitStatus, err)
		}
		if got := restarted.stepDirectory(); got != "step-handle.repeat-run-1" {
			t.Errorf("the step directory is %q, want the repeat's step-handle.repeat-run-1", got)
		}
	})

	t.Run("a repeat's Job that is still running", func(t *testing.T) {
		f := newRepeatDirFixture(t)
		jobControllerDouble(f.clientset, podOf(func(pod *corev1.Pod) {
			pod.Status = corev1.PodStatus{Phase: corev1.PodRunning, ContainerStatuses: []corev1.ContainerStatus{{
				Name: mainContainerName, State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{}},
			}}}
		}))
		startRepeat(t, f)

		restarted := f.container(t, "step-handle", taskWithAnOutput)
		// Run follows the Job it finds, and takes its step directory with it.
		if _, err := restarted.Run(ctx, command, stdio()); err != nil {
			t.Fatalf("the restarted web's step did not follow the repeat's Job: %v", err)
		}
		if got := restarted.stepDirectory(); got != "step-handle.repeat-run-1" {
			t.Errorf("the step directory is %q, want the repeat's step-handle.repeat-run-1", got)
		}
		if jobs, err := f.clientset.BatchV1().Jobs("test-ns").List(ctx, metav1.ListOptions{}); err != nil || len(jobs.Items) != 1 {
			t.Errorf("there are %d Jobs (%v), want the repeat's one, followed", len(jobs.Items), err)
		}
	})
}

func TestFollowingAStepDirectory(t *testing.T) {
	annotated := func(directory string) map[string]string {
		return map[string]string{stepDirectoryAnnotation: directory}
	}
	container := func(repeat *runtime.Repeat) *Container {
		c := &Container{handle: "h", containerSpec: runtime.ContainerSpec{Repeat: repeat}}
		if repeat != nil {
			c.stepDir = repeatStepDirectory("h", repeat.ID)
		}
		return c
	}
	for name, test := range map[string]struct {
		repeat      *runtime.Repeat
		annotations map[string]string
		want        string
	}{
		"a first run's pod": {nil, nil, "h"},
		"a repeat's pod":    {nil, annotated("h.repeat-abc"), "h.repeat-abc"},
		"a directory of another handle is not followed": {nil, annotated("other.repeat-abc"), "h"},
		"a path is not followed":                        {nil, annotated("h.repeat-../../etc"), "h"},
		"a repeat keeps its own beside a first run's":   {repeatOf(2), nil, "h.repeat-run-2"},
	} {
		t.Run(name, func(t *testing.T) {
			c := container(test.repeat)
			c.followStepDirectory(test.annotations)
			if got := c.stepDirectory(); got != test.want {
				t.Errorf("the step directory is %q, want %q", got, test.want)
			}
		})
	}
}

// A repeat's ID becomes part of a path on a node.
func TestARepeatWhoseIDCannotNameADirectoryIsNotStarted(t *testing.T) {
	for _, id := range []string{"", "../up", "a/b", "a b", strings.Repeat("x", 65)} {
		container := jobRuntimeContainer(t, fake.NewSimpleClientset(), db.ContainerTypeTask,
			runtime.ContainerSpec{Dir: "/d", Repeat: &runtime.Repeat{Number: 1, ID: id}})
		err := container.prepareRepeat(context.Background())
		if !errors.Is(err, runtime.ErrRepeatNotStarted) {
			t.Errorf("prepareRepeat with the ID %q = %v, want an error that is runtime.ErrRepeatNotStarted", id, err)
		}
	}
}

// Reaping the container deletes the directory its outputs were filed in: the
// repeat's, and steps/<handle> with it.
func TestReapingAStepDeletesTheRepeatsStepDirectory(t *testing.T) {
	f := newReapFixture(t)
	_, volumes := buildVolumeMounts("k8s-test-ns", "test-ns", nil, "step-handle", taskWithAnOutput)
	spec := taskWithAnOutput
	spec.Type = db.ContainerTypeTask
	f.backend.RecordOutputs(context.Background(), "step-handle", "step-handle.repeat-run-1", "node-1", volumes, spec)

	f.reap("step-handle")

	deleted := f.deletes()
	slices.Sort(deleted)
	if want := []string{"/artifacts/steps/step-handle", "/artifacts/steps/step-handle.repeat-run-1"}; !slices.Equal(deleted, want) {
		t.Errorf("the Reaper deleted %v, want %v", deleted, want)
	}
	if step := f.locator.Step("step-handle"); len(step.Keys) != 0 {
		t.Errorf("the reaped step still has keys %v", step.Keys)
	}
}
