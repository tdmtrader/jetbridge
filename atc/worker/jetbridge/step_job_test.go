package jetbridge

import (
	"bytes"
	"code.cloudfoundry.org/lager/v3/lagertest"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/concourse/concourse/atc"
	"github.com/concourse/concourse/atc/db"
	"github.com/concourse/concourse/atc/runtime"
	"github.com/concourse/concourse/hangar/executioncontrol"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	k8sruntime "k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"
)

func jobRuntimeConfig() Config {
	config := NewConfig("test-ns", "")
	config.StepRuntime = StepRuntimeJob
	config.LauncherImage = "registry.example/jetbridge:1"
	config.StepEnvelopeURL = stepChannelTestURL
	config.StepChannelCA = stepChannelTestAnchor()
	config.ArtifactDaemonHostPath = "/var/concourse/artifacts"
	return config
}

func jobRuntimeContainer(t *testing.T, clientset *fake.Clientset, kind db.ContainerType, spec runtime.ContainerSpec) *Container {
	t.Helper()
	spec.Type = kind
	if spec.ImageSpec.ImageURL == "" {
		spec.ImageSpec.ImageURL = "docker:///busybox"
	}
	metadata := db.ContainerMetadata{Type: kind, PipelineName: "p", JobName: "j", BuildName: "1", StepName: "s"}
	container := newContainer("step-handle", metadata, spec, nil, clientset, jobRuntimeConfig(), "worker",
		nil, nil, nil, stepPodIdentities{}, false, false)
	container.envelopes = NewStepEnvelopes()
	return container
}

func TestBuildStepJobShape(t *testing.T) {
	container := jobRuntimeContainer(t, fake.NewSimpleClientset(), db.ContainerTypeTask, runtime.ContainerSpec{
		Dir:      "/tmp/build/task",
		Sidecars: []atc.SidecarConfig{{Name: "db", Image: "postgres:16"}},
	})
	job, _, err := container.buildStepJob(runtime.ProcessSpec{Path: "sh", Args: []string{"-c", "echo hi"}, TTY: &runtime.TTYSpec{}}, false)
	if err != nil {
		t.Fatalf("buildStepJob: %v", err)
	}
	if job.Spec.Suspend == nil || !*job.Spec.Suspend {
		t.Error("the Job is not created suspended")
	}
	if job.Spec.BackoffLimit == nil || *job.Spec.BackoffLimit != 0 {
		t.Error("the Job controller may retry: backoffLimit is not 0")
	}
	if job.Name != container.podName {
		t.Errorf("Job name %q is not the container's pod name %q", job.Name, container.podName)
	}
	pod := job.Spec.Template.Spec
	if job.Spec.Template.Labels[runtimeLabelKey] != StepRuntimeJob {
		t.Errorf("pod template lacks the %s=%s label", runtimeLabelKey, StepRuntimeJob)
	}
	if len(pod.InitContainers) == 0 || pod.InitContainers[0].Name != launcherInitName {
		t.Fatalf("the launcher init is not first: %+v", pod.InitContainers)
	}
	if pod.InitContainers[0].Image != "registry.example/jetbridge:1" {
		t.Errorf("launcher init image = %q", pod.InitContainers[0].Image)
	}
	if len(pod.Containers) != 1 {
		t.Fatalf("expected the sidecar to leave the containers list, got %d containers", len(pod.Containers))
	}
	main := pod.Containers[0]
	if strings.Join(main.Command, " ") != "/jb/jb-launcher" {
		t.Errorf("main command = %v", main.Command)
	}
	if got := strings.Join(main.Args, " "); got != "-- sh -c echo hi" {
		t.Errorf("main args = %q", got)
	}
	if !main.TTY {
		t.Error("a task with a TTY spec runs without one")
	}
	for _, volume := range pod.Volumes {
		if volume.Name == stepTokenVolumeName {
			t.Error("a task without stdin mounts a step token")
		}
		if volume.Name == answerVolumeName {
			t.Error("a task mounts an answer directory")
		}
	}
	sidecar := pod.InitContainers[len(pod.InitContainers)-1]
	if sidecar.Name != "db" || sidecar.RestartPolicy == nil || *sidecar.RestartPolicy != corev1.ContainerRestartPolicyAlways {
		t.Errorf("the sidecar is not a native sidecar: %+v", sidecar)
	}
	if pod.TerminationGracePeriodSeconds == nil || *pod.TerminationGracePeriodSeconds != stepJobTerminationGrace {
		t.Error("the termination grace is not the launcher's")
	}
}

// Kubernetes expands $(VAR) in a container's args and env values and
// collapses $$ to $. The exec runtime never met that: its command reached the
// pod only through exec. A task script such as `POD="builder-$$"` must reach
// the launcher as written, so every $ the step carries is escaped.
func TestBuildStepJobKeepsDollarSignsLiteral(t *testing.T) {
	container := jobRuntimeContainer(t, fake.NewSimpleClientset(), db.ContainerTypeTask, runtime.ContainerSpec{
		Dir: "/tmp/build/task",
		Env: []string{"FROM_CONTAINER=a$$b$(HOME)"},
	})
	job, _, err := container.buildStepJob(runtime.ProcessSpec{
		Path: "sh",
		Args: []string{"-exc", `POD="builder-$$"; echo "$(hostname)" $(HOME) $$$`},
		Env:  []string{"FROM_PROCESS=$(PATH)$"},
	}, false)
	if err != nil {
		t.Fatalf("buildStepJob: %v", err)
	}
	main := job.Spec.Template.Spec.Containers[0]
	wantArgs := []string{"--", "sh", "-exc", `POD="builder-$$$$"; echo "$$(hostname)" $$(HOME) $$$$$$`}
	if strings.Join(main.Args, "\x00") != strings.Join(wantArgs, "\x00") {
		t.Errorf("main args = %q, want %q", main.Args, wantArgs)
	}
	want := map[string]string{"FROM_CONTAINER": "a$$$$b$$(HOME)", "FROM_PROCESS": "$$(PATH)$$"}
	for _, e := range main.Env {
		if w, ok := want[e.Name]; ok {
			if e.Value != w {
				t.Errorf("env %s = %q, want %q", e.Name, e.Value, w)
			}
			delete(want, e.Name)
		}
	}
	if len(want) > 0 {
		t.Errorf("env missing: %v", want)
	}
}

func TestBuildStepJobForAResourceCommandCarriesTokenAndAnswer(t *testing.T) {
	container := jobRuntimeContainer(t, fake.NewSimpleClientset(), db.ContainerTypeCheck, runtime.ContainerSpec{})
	job, _, err := container.buildStepJob(runtime.ProcessSpec{Path: "/opt/resource/check"}, true)
	if err != nil {
		t.Fatalf("buildStepJob: %v", err)
	}
	pod := job.Spec.Template.Spec
	main := pod.Containers[0]
	args := strings.Join(main.Args, " ")
	for _, want := range []string{"--envelope-url=" + container.config.StepEnvelopeURL, "--token-file=/var/run/jetbridge/token", "--stdout-file=/jb/answer/stdout", "-- /opt/resource/check"} {
		if !strings.Contains(args, want) {
			t.Errorf("main args %q lack %q", args, want)
		}
	}
	var token, answer *corev1.Volume
	for i := range pod.Volumes {
		switch pod.Volumes[i].Name {
		case stepTokenVolumeName:
			token = &pod.Volumes[i]
		case answerVolumeName:
			answer = &pod.Volumes[i]
		}
	}
	if token == nil || token.Projected == nil || len(token.Projected.Sources) != 1 || token.Projected.Sources[0].ServiceAccountToken == nil {
		t.Fatal("no projected ServiceAccount token volume")
	}
	projection := token.Projected.Sources[0].ServiceAccountToken
	if projection.Audience != StepTokenAudience || projection.ExpirationSeconds == nil || *projection.ExpirationSeconds != stepTokenExpirySecond {
		t.Errorf("token projection = %+v", projection)
	}
	if answer == nil || answer.HostPath == nil || answer.HostPath.Path != "/var/concourse/artifacts/steps/step-handle/answer" {
		t.Fatalf("answer volume = %+v", answer)
	}
	for _, init := range pod.InitContainers {
		for _, mount := range init.VolumeMounts {
			if mount.Name == stepTokenVolumeName {
				t.Errorf("init container %q mounts the step token", init.Name)
			}
		}
	}
}

// jobPodLabels are the labels the Job controller gives a Job's pod: the pod
// template's, which carry the step's handle, and its own two.
func jobPodLabels(job *batchv1.Job) map[string]string {
	labels := map[string]string{}
	for key, value := range job.Spec.Template.Labels {
		labels[key] = value
	}
	labels[jobNameLabelKey] = job.Name
	labels[jobUIDLabelKey] = string(job.UID)
	labels[runtimeLabelKey] = StepRuntimeJob
	return labels
}

// jobControllerOption changes what jobControllerDouble does.
type jobControllerOption func(*jobControllerOptions)

type jobControllerOptions struct {
	podsOutliveJob bool
}

// podsLeftTerminating has a deleted Job leave its pods there, being deleted:
// what a pod on a node that no longer answers is, for as long as the node
// takes. The pod keeps its phase and gets a deletion timestamp.
func podsLeftTerminating() jobControllerOption {
	return func(o *jobControllerOptions) { o.podsOutliveJob = true }
}

// jobControllerDouble stands in for the Job controller on the fake
// clientset: a Job gets the pod the caller describes, labelled and owned the
// way the controller does it, once it is not suspended (at its creation, or
// at the patch that unsuspends it), and a deleted Job takes its pods
// (podsLeftTerminating leaves them being deleted).
//
// Every Job made has a UID of its own, as on the API server: "uid-<name>"
// for the first Job of a name and "uid-<name>-<n>" for the nth after it. A
// delete honours a UID precondition.
func jobControllerDouble(clientset *fake.Clientset, podFor func(job *batchv1.Job) *corev1.Pod, opts ...jobControllerOption) {
	var options jobControllerOptions
	for _, opt := range opts {
		opt(&options)
	}
	var madeMu sync.Mutex
	made := map[string]int{}
	makePod := func(job *batchv1.Job) error {
		pod := podFor(job)
		if pod == nil {
			return nil
		}
		pod.Namespace = job.Namespace
		pod.Labels = jobPodLabels(job)
		controller := true
		pod.OwnerReferences = []metav1.OwnerReference{{APIVersion: "batch/v1", Kind: "Job", Name: job.Name, UID: job.UID, Controller: &controller}}
		return clientset.Tracker().Add(pod)
	}
	jobs := schema.GroupVersionResource{Group: "batch", Version: "v1", Resource: "jobs"}
	clientset.PrependReactor("create", "jobs", func(action k8stesting.Action) (bool, k8sruntime.Object, error) {
		job := action.(k8stesting.CreateAction).GetObject().(*batchv1.Job)
		if _, err := clientset.Tracker().Get(jobs, job.Namespace, job.Name); err == nil {
			return true, nil, apierrors.NewAlreadyExists(schema.GroupResource{Group: "batch", Resource: "jobs"}, job.Name)
		}
		madeMu.Lock()
		made[job.Name]++
		n := made[job.Name]
		madeMu.Unlock()
		job.UID = types.UID("uid-" + job.Name)
		if n > 1 {
			job.UID = types.UID(fmt.Sprintf("uid-%s-%d", job.Name, n))
		}
		if err := clientset.Tracker().Add(job); err != nil {
			return true, nil, err
		}
		if job.Spec.Suspend == nil || !*job.Spec.Suspend {
			if err := makePod(job); err != nil {
				return true, nil, err
			}
		}
		return true, job, nil
	})
	clientset.PrependReactor("patch", "jobs", func(action k8stesting.Action) (bool, k8sruntime.Object, error) {
		patch := action.(k8stesting.PatchAction)
		if !strings.Contains(string(patch.GetPatch()), `"suspend":false`) {
			return false, nil, nil
		}
		stored, err := clientset.Tracker().Get(jobs, action.GetNamespace(), patch.GetName())
		if err != nil {
			return false, nil, nil
		}
		job := stored.(*batchv1.Job)
		if job.Spec.Suspend == nil || !*job.Spec.Suspend {
			return false, nil, nil
		}
		if err := makePod(job); err != nil {
			return true, nil, err
		}
		return false, nil, nil
	})
	clientset.PrependReactor("delete", "jobs", func(action k8stesting.Action) (bool, k8sruntime.Object, error) {
		// The tracker, not the clientset: a reactor runs under the fake's
		// lock, and a clientset call from inside it deadlocks.
		// The garbage collector takes the pods the Job owns, by its UID: a
		// pod of a Job of this name that went before is not this Job's.
		del := action.(k8stesting.DeleteAction)
		name := del.GetName()
		stored, err := clientset.Tracker().Get(jobs, action.GetNamespace(), name)
		if err != nil {
			return false, nil, nil
		}
		uid := string(stored.(*batchv1.Job).UID)
		if p := del.GetDeleteOptions().Preconditions; p != nil && p.UID != nil && string(*p.UID) != uid {
			return true, nil, apierrors.NewConflict(schema.GroupResource{Group: "batch", Resource: "jobs"}, name, errors.New("UID precondition failed"))
		}
		podsResource := schema.GroupVersionResource{Version: "v1", Resource: "pods"}
		listed, _ := clientset.Tracker().List(podsResource, schema.GroupVersionKind{Version: "v1", Kind: "Pod"}, action.GetNamespace(), metav1.ListOptions{})
		if pods, ok := listed.(*corev1.PodList); ok {
			for i := range pods.Items {
				pod := &pods.Items[i]
				if pod.Labels[jobNameLabelKey] != name || pod.Labels[jobUIDLabelKey] != uid {
					continue
				}
				if options.podsOutliveJob {
					now := metav1.Now()
					pod.DeletionTimestamp = &now
					_ = clientset.Tracker().Update(podsResource, pod, pod.Namespace)
					continue
				}
				_ = clientset.Tracker().Delete(podsResource, pod.Namespace, pod.Name)
			}
		}
		return false, nil, nil
	})
}

func terminatedJobPod(name string, exit int32) *corev1.Pod {
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: name, UID: types.UID("pod-uid-" + name)},
		Spec:       corev1.PodSpec{NodeName: "node-1", Containers: []corev1.Container{{Name: mainContainerName}}},
		Status: corev1.PodStatus{
			Phase: map[bool]corev1.PodPhase{true: corev1.PodSucceeded, false: corev1.PodFailed}[exit == 0],
			ContainerStatuses: []corev1.ContainerStatus{{
				Name:  mainContainerName,
				State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{ExitCode: exit}},
			}},
		},
	}
}

func TestRunAsJobCreatesASuspendedJobAndFollowsItsPod(t *testing.T) {
	clientset := fake.NewSimpleClientset()
	var createdSuspended bool
	jobControllerDouble(clientset, func(job *batchv1.Job) *corev1.Pod {
		createdSuspended = job.Spec.Suspend != nil && *job.Spec.Suspend
		return terminatedJobPod(job.Name+"-abcde", 3)
	})
	container := jobRuntimeContainer(t, clientset, db.ContainerTypeTask, runtime.ContainerSpec{Dir: "/tmp/build/task"})
	stdout := &bytes.Buffer{}
	process, err := container.Run(context.Background(), runtime.ProcessSpec{Path: "sh", Args: []string{"-c", "exit 3"}}, runtime.ProcessIO{Stdout: stdout, Stderr: &bytes.Buffer{}})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if !createdSuspended {
		t.Error("the Job was not created suspended")
	}
	job, err := clientset.BatchV1().Jobs("test-ns").Get(context.Background(), container.podName, metav1.GetOptions{})
	if err != nil {
		t.Fatalf("the Job was not created: %v", err)
	}
	if job.Spec.Suspend != nil && *job.Spec.Suspend {
		t.Error("the Job was never unsuspended")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	result, err := process.Wait(ctx)
	if err != nil {
		t.Fatalf("Wait: %v", err)
	}
	if result.ExitStatus != 3 {
		t.Errorf("exit = %d, want 3 from main's terminated status", result.ExitStatus)
	}
	if stdout.String() != "fake logs" {
		t.Errorf("stdout = %q, want the pod's log", stdout.String())
	}
	properties, _ := container.Properties()
	if properties[exitStatusPropertyName] != "3" {
		t.Errorf("exit status property = %q", properties[exitStatusPropertyName])
	}
	pod, err := clientset.CoreV1().Pods("test-ns").Get(ctx, container.podName+"-abcde", metav1.GetOptions{})
	if err != nil {
		t.Fatalf("the Job's pod is gone: %v", err)
	}
	if pod.Annotations[exitStatusAnnotationKey] != "3" {
		t.Errorf("the Job's pod carries no exit-status annotation: %v", pod.Annotations)
	}
}

func TestRunAsJobReplacesAFinishedJobOnTheSameHandle(t *testing.T) {
	clientset := fake.NewSimpleClientset()
	created := 0
	jobControllerDouble(clientset, func(job *batchv1.Job) *corev1.Pod {
		created++
		return terminatedJobPod(job.Name+"-"+strings.Repeat("x", created), int32(created))
	})
	container := jobRuntimeContainer(t, clientset, db.ContainerTypeCheck, runtime.ContainerSpec{})
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	for want := 1; want <= 2; want++ {
		process, err := container.Run(ctx, runtime.ProcessSpec{Path: "/opt/resource/check"}, runtime.ProcessIO{Stdin: strings.NewReader(`{}`), Stderr: &bytes.Buffer{}})
		if err != nil {
			t.Fatalf("Run %d: %v", want, err)
		}
		result, err := process.Wait(ctx)
		if err != nil {
			t.Fatalf("Wait %d: %v", want, err)
		}
		if result.ExitStatus != want {
			t.Fatalf("run %d reported exit %d: a finished Job's pod was followed again", want, result.ExitStatus)
		}
	}
	if created != 2 {
		t.Errorf("%d Jobs created, want 2", created)
	}
	pods, _ := clientset.CoreV1().Pods("test-ns").List(ctx, metav1.ListOptions{})
	if len(pods.Items) != 1 {
		t.Errorf("%d pods remain, want the second Job's one", len(pods.Items))
	}
}

// A new Job is created suspended, and its pod exists only once it is
// unsuspended: the envelope is registered between the two, so the pod never
// asks for nothing, and never before the Job is created, when a Job of the
// same name may exist that re-admission has not judged
// (step_pod_readmission_test.go).
func TestRunAsJobRegistersTheEnvelopeBeforeTheJobIsUnsuspended(t *testing.T) {
	clientset := fake.NewSimpleClientset()
	var registeredAtCreate, registeredAtPod, podMade bool
	var container *Container
	// The double makes the pod at the unsuspend, as the Job controller does.
	jobControllerDouble(clientset, func(job *batchv1.Job) *corev1.Pod {
		podMade = true
		_, err := container.envelopes.Take(job.Name, "any")
		registeredAtPod = err == nil
		return terminatedJobPod(job.Name+"-abcde", 0)
	})
	clientset.PrependReactor("create", "jobs", func(action k8stesting.Action) (bool, k8sruntime.Object, error) {
		_, err := container.envelopes.Take(action.(k8stesting.CreateAction).GetObject().(*batchv1.Job).Name, "any")
		registeredAtCreate = err == nil
		return false, nil, nil
	})
	container = jobRuntimeContainer(t, clientset, db.ContainerTypeGet, runtime.ContainerSpec{Dir: "/tmp/build/get"})
	_, err := container.Run(context.Background(), runtime.ProcessSpec{Path: "/opt/resource/in"}, runtime.ProcessIO{Stdin: strings.NewReader(`{"source":{}}`), Stderr: &bytes.Buffer{}})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if registeredAtCreate {
		t.Error("the envelope was registered before the Job was created")
	}
	if !podMade || !registeredAtPod {
		t.Errorf("the envelope was not registered before the unsuspended Job's pod existed (pod made: %t)", podMade)
	}
	envelope, err := container.envelopes.Take(container.podName, "any")
	if err != nil || string(envelope.Stdin) != `{"source":{}}` {
		t.Errorf("envelope = %q, %v", envelope.Stdin, err)
	}
}

func TestAttachJob(t *testing.T) {
	ctx := context.Background()
	newContainerWithPod := func(pod *corev1.Pod) *Container {
		clientset := fake.NewSimpleClientset()
		container := jobRuntimeContainer(t, clientset, db.ContainerTypeTask, runtime.ContainerSpec{Dir: "/tmp/build/task"})
		job := &batchv1.Job{ObjectMeta: metav1.ObjectMeta{Name: container.podName, Namespace: "test-ns", UID: "job-uid"}}
		if _, err := clientset.BatchV1().Jobs("test-ns").Create(ctx, job, metav1.CreateOptions{}); err != nil {
			t.Fatal(err)
		}
		if pod != nil {
			pod.Namespace = "test-ns"
			pod.Labels = map[string]string{jobNameLabelKey: container.podName, jobUIDLabelKey: "job-uid"}
			if _, err := clientset.CoreV1().Pods("test-ns").Create(ctx, pod, metav1.CreateOptions{}); err != nil {
				t.Fatal(err)
			}
		}
		return container
	}
	t.Run("no pod yet is an error so Run follows the Job", func(t *testing.T) {
		if _, err := newContainerWithPod(nil).Attach(ctx, "p", runtime.ProcessIO{}); !errors.Is(err, errJobPodNotFound) {
			t.Errorf("Attach = %v, want the no-pod error", err)
		}
	})
	t.Run("an annotated pod answers from the annotation", func(t *testing.T) {
		pod := terminatedJobPod("job-pod", 0)
		pod.Annotations = map[string]string{exitStatusAnnotationKey: "4"}
		process, err := newContainerWithPod(pod).Attach(ctx, "p", runtime.ProcessIO{})
		if err != nil {
			t.Fatal(err)
		}
		if result, _ := process.Wait(ctx); result.ExitStatus != 4 {
			t.Errorf("exit = %d, want 4", result.ExitStatus)
		}
	})
	t.Run("a terminated pod without an annotation answers from the kubelet", func(t *testing.T) {
		process, err := newContainerWithPod(terminatedJobPod("job-pod", 5)).Attach(ctx, "p", runtime.ProcessIO{})
		if err != nil {
			t.Fatal(err)
		}
		if result, _ := process.Wait(ctx); result.ExitStatus != 5 {
			t.Errorf("exit = %d, want 5", result.ExitStatus)
		}
	})
	t.Run("a running pod is an error so Run follows the Job", func(t *testing.T) {
		pod := terminatedJobPod("job-pod", 0)
		pod.Status = corev1.PodStatus{Phase: corev1.PodRunning}
		if _, err := newContainerWithPod(pod).Attach(ctx, "p", runtime.ProcessIO{}); err == nil || !strings.Contains(err.Error(), "still running") {
			t.Errorf("Attach = %v, want a still-running error", err)
		}
	})
}

func TestDeleteStepPodGoesThroughTheJob(t *testing.T) {
	ctx := context.Background()
	clientset := fake.NewSimpleClientset()
	jobControllerDouble(clientset, func(job *batchv1.Job) *corev1.Pod { return terminatedJobPod(job.Name+"-abcde", 0) })
	job := &batchv1.Job{ObjectMeta: metav1.ObjectMeta{Name: "step", Namespace: "test-ns"}}
	if _, err := clientset.BatchV1().Jobs("test-ns").Create(ctx, job, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	pod, err := clientset.CoreV1().Pods("test-ns").Get(ctx, "step-abcde", metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if err := deleteStepPod(ctx, clientset, "test-ns", pod.ObjectMeta, metav1.DeleteOptions{}); err != nil {
		t.Fatal(err)
	}
	if _, err := clientset.BatchV1().Jobs("test-ns").Get(ctx, "step", metav1.GetOptions{}); !apierrors.IsNotFound(err) {
		t.Errorf("the Job survived its pod's deletion: %v", err)
	}
	if _, err := clientset.CoreV1().Pods("test-ns").Get(ctx, "step-abcde", metav1.GetOptions{}); !apierrors.IsNotFound(err) {
		t.Errorf("the pod survived: %v", err)
	}

	pause := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "pause", Namespace: "test-ns"}}
	if _, err := clientset.CoreV1().Pods("test-ns").Create(ctx, pause, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	if err := deleteStepPod(ctx, clientset, "test-ns", pause.ObjectMeta, metav1.DeleteOptions{}); err != nil {
		t.Fatal(err)
	}
	if _, err := clientset.CoreV1().Pods("test-ns").Get(ctx, "pause", metav1.GetOptions{}); !apierrors.IsNotFound(err) {
		t.Errorf("the pause pod survived: %v", err)
	}
}

func TestStepEnvelopesAreHandedToOnePod(t *testing.T) {
	envelopes := NewStepEnvelopes()
	if _, err := envelopes.Take("job", "pod-a"); !errors.Is(err, errEnvelopeUnknown) {
		t.Errorf("unknown job: %v", err)
	}
	envelopes.Register("job", StepEnvelope{Stdin: []byte("in")})
	if envelope, err := envelopes.Take("job", "pod-a"); err != nil || string(envelope.Stdin) != "in" {
		t.Errorf("first take: %q %v", envelope.Stdin, err)
	}
	if _, err := envelopes.Take("job", "pod-a"); err != nil {
		t.Errorf("the same pod may take again: %v", err)
	}
	if _, err := envelopes.Take("job", "pod-b"); !errors.Is(err, errEnvelopeTaken) {
		t.Errorf("another pod: %v", err)
	}
	envelopes.Forget("job")
	if _, err := envelopes.Take("job", "pod-a"); !errors.Is(err, errEnvelopeUnknown) {
		t.Errorf("after forget: %v", err)
	}
}

func TestTheReaperTakesAStepJobWithNoPod(t *testing.T) {
	ctx := context.Background()
	clientset := fake.NewSimpleClientset()
	old := metav1.NewTime(time.Now().Add(-podlessStepJobGrace - time.Minute))
	fresh := metav1.Now()
	for _, job := range []*batchv1.Job{
		{ObjectMeta: metav1.ObjectMeta{Name: "stale-no-pod", Namespace: "test-ns", UID: "u1", CreationTimestamp: old, Labels: map[string]string{workerLabelKey: "k8s-test-ns"}}},
		{ObjectMeta: metav1.ObjectMeta{Name: "fresh-no-pod", Namespace: "test-ns", UID: "u2", CreationTimestamp: fresh, Labels: map[string]string{workerLabelKey: "k8s-test-ns"}}},
		{ObjectMeta: metav1.ObjectMeta{Name: "stale-with-pod", Namespace: "test-ns", UID: "u3", CreationTimestamp: old, Labels: map[string]string{workerLabelKey: "k8s-test-ns"}}},
		{ObjectMeta: metav1.ObjectMeta{Name: "other-worker", Namespace: "test-ns", UID: "u4", CreationTimestamp: old, Labels: map[string]string{workerLabelKey: "k8s-other"}}},
	} {
		if _, err := clientset.BatchV1().Jobs("test-ns").Create(ctx, job, metav1.CreateOptions{}); err != nil {
			t.Fatal(err)
		}
	}
	pod := terminatedJobPod("stale-with-pod-abcde", 0)
	pod.Namespace = "test-ns"
	pod.Labels = map[string]string{jobUIDLabelKey: "u3"}
	if _, err := clientset.CoreV1().Pods("test-ns").Create(ctx, pod, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	reaper := &Reaper{clientset: clientset, cfg: NewConfig("test-ns", "")}
	reaper.reapPodlessStepJobs(ctx, lagertest.NewTestLogger("reaper"), "k8s-test-ns")
	remaining, _ := clientset.BatchV1().Jobs("test-ns").List(ctx, metav1.ListOptions{})
	var names []string
	for _, job := range remaining.Items {
		names = append(names, job.Name)
	}
	if got := strings.Join(names, ","); got != "fresh-no-pod,other-worker,stale-with-pod" {
		t.Errorf("remaining Jobs = %s, want only the stale pod-less one gone", got)
	}
}

func TestWebImageIsTheWebContainersImage(t *testing.T) {
	ctx := context.Background()
	clientset := fake.NewSimpleClientset(&corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "concourse-web-0", Namespace: "cicd"},
		Spec: corev1.PodSpec{Containers: []corev1.Container{
			{Name: "sidecar", Image: "registry.example/other:1"},
			{Name: "concourse-web", Image: "registry.example/jetbridge:0.4.5-rc-abc", Args: []string{"web", "--postgres-host=db"}},
		}},
	})
	image, err := WebImage(ctx, clientset, "cicd", "concourse-web-0")
	if err != nil || image != "registry.example/jetbridge:0.4.5-rc-abc" {
		t.Errorf("WebImage = %q, %v", image, err)
	}
	if _, err := WebImage(ctx, clientset, "cicd", "missing"); err == nil {
		t.Error("a missing pod is not an error")
	}
	if _, err := WebImage(ctx, clientset, "cicd", ""); err == nil {
		t.Error("an empty pod name is not an error")
	}
}

// A native sidecar is an init container only in the pod spec. The kubelet
// ends it when the pod ends, usually non-zero, and that is not the step's
// setup failing: only an ordinary init container's exit is.
func TestANativeSidecarsExitIsNotAFailedInitContainer(t *testing.T) {
	always := corev1.ContainerRestartPolicyAlways
	killed := corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{ExitCode: 137}}
	pod := &corev1.Pod{
		Spec: corev1.PodSpec{InitContainers: []corev1.Container{{Name: "stage-inputs"}, {Name: "db", RestartPolicy: &always}}},
		Status: corev1.PodStatus{InitContainerStatuses: []corev1.ContainerStatus{
			{Name: "stage-inputs", State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{}}},
			{Name: "db", State: killed},
		}},
	}
	if name, _, failed := failedInitContainer(pod); failed {
		t.Fatalf("the sidecar %q the kubelet ended was taken for a failed init container", name)
	}
	pod.Status.InitContainerStatuses[0].State = killed
	if name, exit, failed := failedInitContainer(pod); !failed || name != "stage-inputs" || exit != 137 {
		t.Fatalf("failedInitContainer = %q, %d, %v; want the ordinary init container that exited 137", name, exit, failed)
	}
}

// exactJobRuntimeContainer is jobRuntimeContainer for a Run-owned exact
// execution of kind.
func exactJobRuntimeContainer(t *testing.T, kind db.ContainerType, spec runtime.ContainerSpec) *Container {
	t.Helper()
	spec.ExecutionControl = &runtime.ExecutionControl{
		Version:  runtime.ExecutionControlVersion,
		Phase:    runtime.ControlPhaseAdmitted,
		Identity: executioncontrol.Identity{ExecutionID: "22222222-2222-4222-8222-222222222222", Fence: 1},
		Endpoint: "https://node.invalid:7788", Capability: "base-capability",
	}
	container := jobRuntimeContainer(t, fake.NewSimpleClientset(), kind, spec)
	container.outputControls = staticOutputControls{}
	return container
}

// runCredentialPullEnvOf is the three variables of the Run credential pull on
// a Job's main container, by name, and their positions in its env.
func runCredentialPullEnvOf(job *batchv1.Job) (map[string]corev1.EnvVar, []int) {
	found := map[string]corev1.EnvVar{}
	var at []int
	for i, env := range job.Spec.Template.Spec.Containers[0].Env {
		if env.Name == RunCredentialURLEnv || env.Name == StepTokenFileEnv || env.Name == StepCAFileEnv {
			found[env.Name] = env
			at = append(at, i)
		}
	}
	return found, at
}

// A Run's result producer is an exact task, and under the job step runtime
// it asks the web for its Run's credential (ADR-0019). Its command learns
// where, with which token, and against which trust anchor it verifies the
// web, from three variables only the runtime sets. The worker reads them by
// the names and the paths the wire golden pins.
func TestAnExactTasksStepJobTellsItsCommandWhereToPullItsRunCredential(t *testing.T) {
	var golden struct {
		URLEnv       string `json:"url_env"`
		TokenFileEnv string `json:"token_file_env"`
		TokenFile    string `json:"token_file"`
		CAFileEnv    string `json:"ca_file_env"`
		CAFile       string `json:"ca_file"`
		Poll         struct {
			Path string `json:"path"`
		} `json:"poll"`
	}
	raw, err := os.ReadFile(filepath.Join("..", "..", "..", "agent", "session", "testdata", "run-credential-pull.json"))
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(raw, &golden); err != nil {
		t.Fatal(err)
	}
	if golden.URLEnv == "" || golden.TokenFileEnv == "" || golden.TokenFile == "" || golden.CAFileEnv == "" || golden.CAFile == "" || golden.Poll.Path == "" {
		t.Fatalf("the wire golden names nothing to hold the Job to: %+v", golden)
	}

	container := exactJobRuntimeContainer(t, db.ContainerTypeTask, runtime.ContainerSpec{
		Dir:    "/tmp/build/task",
		Env:    []string{"FROM_CONTAINER=1"},
		Params: []runtime.Param{{Name: "TOKEN", Value: "s3cr3t"}},
	})
	job, _, err := container.buildStepJob(runtime.ProcessSpec{Path: "sh", Env: []string{"FROM_PROCESS=1"}}, true)
	if err != nil {
		t.Fatalf("buildStepJob: %v", err)
	}
	main := job.Spec.Template.Spec.Containers[0]
	pull, at := runCredentialPullEnvOf(job)
	if len(at) != 3 || at[0] != len(main.Env)-3 || at[1] != len(main.Env)-2 || at[2] != len(main.Env)-1 {
		t.Fatalf("the pull variables are at %v of %d env entries, want the last three, once each", at, len(main.Env))
	}
	if main.Env[at[0]].Name != golden.URLEnv || main.Env[at[1]].Name != golden.TokenFileEnv || main.Env[at[2]].Name != golden.CAFileEnv {
		t.Errorf("the pull variables are %s, %s, %s, want %s, %s, %s", main.Env[at[0]].Name, main.Env[at[1]].Name, main.Env[at[2]].Name,
			golden.URLEnv, golden.TokenFileEnv, golden.CAFileEnv)
	}
	if got, want := pull[golden.URLEnv].Value, "https://web-step.test-ns.svc:8444"+golden.Poll.Path; got != want {
		t.Errorf("%s = %q, want %q", golden.URLEnv, got, want)
	}
	if got := pull[golden.TokenFileEnv].Value; got != golden.TokenFile {
		t.Errorf("%s = %q, want the golden's %q", golden.TokenFileEnv, got, golden.TokenFile)
	}
	if got := pull[golden.CAFileEnv].Value; got != golden.CAFile || got != stepTrustAnchorPath {
		t.Errorf("%s = %q, want the golden's %q, where the launcher init writes the anchor", golden.CAFileEnv, got, golden.CAFile)
	}
	// The file the worker verifies the web against is the one the launcher did.
	if args := strings.Join(main.Args, " "); !strings.Contains(args, "--ca-file="+golden.CAFile+" ") {
		t.Errorf("the launcher's arguments %q do not name %s", args, golden.CAFile)
	}
	for name, env := range pull {
		if env.ValueFrom != nil {
			t.Errorf("%s is read from %+v; it is not a secret and is a literal", name, env.ValueFrom)
		}
	}
	// The file the variable names is there: the projected token is mounted
	// on main at the directory of that path.
	mounted := false
	for _, mount := range main.VolumeMounts {
		mounted = mounted || (mount.Name == stepTokenVolumeName && mount.MountPath == filepath.Dir(golden.TokenFile) && mount.ReadOnly)
	}
	if !mounted {
		t.Errorf("no read-only step token mount at %s: %+v", filepath.Dir(golden.TokenFile), main.VolumeMounts)
	}
	// The params Secret holds the task's params and nothing of the runtime's.
	secret, err := container.buildStepEnvSecret(nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(secret.Data) != 1 {
		t.Errorf("the params Secret holds %d entries, want the one param", len(secret.Data))
	}
}

func TestOnlyAnExactTasksStepJobCarriesTheRunCredentialPullVariables(t *testing.T) {
	for _, tc := range []struct {
		name      string
		container *Container
	}{
		{"an ordinary build's task", jobRuntimeContainer(t, fake.NewSimpleClientset(), db.ContainerTypeTask, runtime.ContainerSpec{Dir: "/tmp/build/task"})},
		{"a Run's check", exactJobRuntimeContainer(t, db.ContainerTypeCheck, runtime.ContainerSpec{})},
		{"a Run's get", exactJobRuntimeContainer(t, db.ContainerTypeGet, runtime.ContainerSpec{})},
		{"a Run's put", exactJobRuntimeContainer(t, db.ContainerTypePut, runtime.ContainerSpec{})},
	} {
		t.Run(tc.name, func(t *testing.T) {
			job, _, err := tc.container.buildStepJob(runtime.ProcessSpec{Path: "/bin/true"}, true)
			if err != nil {
				t.Fatalf("buildStepJob: %v", err)
			}
			if pull, _ := runCredentialPullEnvOf(job); len(pull) != 0 {
				t.Errorf("the Job carries %v", pull)
			}
		})
	}
}

func TestAnExactTasksStepJobIsRefusedWhereItsPullVariablesCouldNotBeTrue(t *testing.T) {
	t.Run("a task param of a pull variable's name", func(t *testing.T) {
		for _, name := range []string{RunCredentialURLEnv, StepTokenFileEnv, StepCAFileEnv} {
			container := exactJobRuntimeContainer(t, db.ContainerTypeTask, runtime.ContainerSpec{
				Dir: "/tmp/build/task", Params: []runtime.Param{{Name: name, Value: "elsewhere"}},
			})
			if _, _, err := container.buildStepJob(runtime.ProcessSpec{Path: "sh"}, true); err == nil || !strings.Contains(err.Error(), name) {
				t.Errorf("a param named %s: err = %v, want a refusal naming it", name, err)
			}
		}
	})
	t.Run("no step token", func(t *testing.T) {
		container := exactJobRuntimeContainer(t, db.ContainerTypeTask, runtime.ContainerSpec{Dir: "/tmp/build/task"})
		if _, _, err := container.buildStepJob(runtime.ProcessSpec{Path: "sh"}, false); err == nil || !strings.Contains(err.Error(), "step token") {
			t.Errorf("err = %v, want a refusal for the missing step token", err)
		}
	})
	t.Run("an envelope URL the credential URL cannot be derived from", func(t *testing.T) {
		container := exactJobRuntimeContainer(t, db.ContainerTypeTask, runtime.ContainerSpec{Dir: "/tmp/build/task"})
		container.config.StepEnvelopeURL = "https://web-step.test-ns.svc:8444/elsewhere"
		if _, _, err := container.buildStepJob(runtime.ProcessSpec{Path: "sh"}, true); err == nil || !strings.Contains(err.Error(), "Run credential URL") {
			t.Errorf("err = %v, want a refusal naming the Run credential URL", err)
		}
	})
}

// The variables by which the runtime tells a Run's worker how to get its
// credential are the runtime's names on either step runtime: a Run's task
// with a param of one is refused before anything is made for it. On exec the
// param would otherwise turn a pinned worker from its socket to a URL the
// template chose. An ordinary build's task has no Run and names what it likes.
func TestARunsTaskMayNotNameAParamAsTheRuntimeNamesItsCredentialVariables(t *testing.T) {
	made := func(t *testing.T, container *Container) int {
		t.Helper()
		pods, err := container.clientset.CoreV1().Pods("").List(context.Background(), metav1.ListOptions{})
		if err != nil {
			t.Fatal(err)
		}
		jobs, err := container.clientset.BatchV1().Jobs("").List(context.Background(), metav1.ListOptions{})
		if err != nil {
			t.Fatal(err)
		}
		return len(pods.Items) + len(jobs.Items)
	}
	for _, stepRuntime := range []string{StepRuntimeExec, StepRuntimeJob} {
		for _, name := range []string{RunCredentialURLEnv, StepTokenFileEnv, StepCAFileEnv} {
			t.Run(stepRuntime+" "+name, func(t *testing.T) {
				container := exactJobRuntimeContainer(t, db.ContainerTypeTask, runtime.ContainerSpec{
					Dir: "/tmp/build/task", Params: []runtime.Param{{Name: "OTHER", Value: "x"}, {Name: name, Value: "http://elsewhere"}},
				})
				container.config.StepRuntime = stepRuntime
				_, err := container.Run(context.Background(), runtime.ProcessSpec{Path: "sh"}, runtime.ProcessIO{})
				if err == nil || !strings.Contains(err.Error(), name) || !strings.Contains(err.Error(), "rename the param") {
					t.Fatalf("Run = %v, want a refusal naming %s", err, name)
				}
				if n := made(t, container); n != 0 {
					t.Errorf("the refused step made %d pods or Jobs", n)
				}
			})
		}
	}

	t.Run("an ordinary build's task is not refused", func(t *testing.T) {
		container := jobRuntimeContainer(t, fake.NewSimpleClientset(), db.ContainerTypeTask, runtime.ContainerSpec{
			Dir: "/tmp/build/task", Params: []runtime.Param{{Name: RunCredentialURLEnv, Value: "http://elsewhere"}},
		})
		if err := container.reservedRunParam(); err != nil {
			t.Errorf("an ordinary task's param was refused: %v", err)
		}
	})
	t.Run("a Run's resource command is not refused", func(t *testing.T) {
		container := exactJobRuntimeContainer(t, db.ContainerTypeGet, runtime.ContainerSpec{
			Dir: "/tmp/build/get", Params: []runtime.Param{{Name: RunCredentialURLEnv, Value: "http://elsewhere"}},
		})
		if err := container.reservedRunParam(); err != nil {
			t.Errorf("a resource command's param was refused: %v", err)
		}
	})
}
