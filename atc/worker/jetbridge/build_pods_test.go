package jetbridge

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"
)

// ofBuild labels a pod as one of build 42's, under handle.
func ofBuild(pod *corev1.Pod, name, handle string, job bool) *corev1.Pod {
	pod.Name = name
	pod.Namespace = "test-ns"
	pod.Labels = map[string]string{buildIDLabelKey: "42", handleLabelKey: handle}
	if job {
		pod.Labels[runtimeLabelKey] = StepRuntimeJob
	}
	return pod
}

func everyHandle(string) (bool, error) { return true, nil }

func buildPodsOf(clientset *fake.Clientset, stepRuntime string) *BuildPods {
	cfg := NewConfig("test-ns", "")
	cfg.StepRuntime = stepRuntime
	return NewBuildPods(clientset, cfg)
}

func stepJobOfBuild(name, handle string, suspended bool) *batchv1.Job {
	return &batchv1.Job{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "test-ns", Labels: map[string]string{buildIDLabelKey: "42", handleLabelKey: handle}},
		Spec:       batchv1.JobSpec{Suspend: &suspended},
	}
}

func TestBuildPodsNamesWhatIsNotKnownDead(t *testing.T) {
	deleting := metav1.Now()
	terminating := ofBuild(runningJobPod("x", "node-1"), "terminating", "h1", true)
	terminating.DeletionTimestamp = &deleting
	exited := ofBuild(runningPausePod(), "exited-pause", "h1", false)
	exited.Annotations = map[string]string{exitStatusAnnotationKey: "1"}
	otherBuild := ofBuild(runningJobPod("x", "node-1"), "other-build", "h9", true)
	otherBuild.Labels[buildIDLabelKey] = "43"
	finished := stepJobOfBuild("finished-job", "h1", false)
	finished.Status.Conditions = []batchv1.JobCondition{{Type: batchv1.JobFailed, Status: corev1.ConditionTrue}}
	goingJob := stepJobOfBuild("going-job", "h1", false)
	goingJob.DeletionTimestamp = &deleting
	goingJob.Finalizers = []string{"foregroundDeletion"}

	for name, c := range map[string]struct {
		objects []runtime.Object
		want    string
	}{
		"a running step Job's pod":                       {[]runtime.Object{ofBuild(runningJobPod("x", "node-1"), "running", "h1", true)}, "pod running"},
		"a pod being deleted that has not ended":         {[]runtime.Object{terminating}, "pod terminating"},
		"a pause pod with no exit recorded":              {[]runtime.Object{ofBuild(runningPausePod(), "pause", "h1", false)}, "pod pause"},
		"an unsuspended step Job with no pod yet":        {[]runtime.Object{stepJobOfBuild("unsuspended", "h1", false)}, "step job unsuspended"},
		"a terminal pod":                                 {[]runtime.Object{ofBuild(terminatedJobPod("x", 1), "ended", "h1", true)}, ""},
		"a pause pod with its command's exit recorded":   {[]runtime.Object{exited}, ""},
		"a suspended step Job":                           {[]runtime.Object{stepJobOfBuild("suspended", "h1", true)}, ""},
		"a finished step Job":                            {[]runtime.Object{finished}, ""},
		"a step Job being deleted":                       {[]runtime.Object{goingJob}, ""},
		"a running pod of another build":                 {[]runtime.Object{otherBuild}, ""},
		"nothing":                                        {nil, ""},
		"a terminal pod beside a running one, any order": {[]runtime.Object{ofBuild(terminatedJobPod("x", 0), "a-ended", "h1", true), ofBuild(runningJobPod("x", "node-1"), "b-running", "h2", true)}, "pod b-running"},
	} {
		t.Run(name, func(t *testing.T) {
			found, err := buildPodsOf(fake.NewSimpleClientset(c.objects...), StepRuntimeJob).NotKnownDead(context.Background(), 42, everyHandle)
			if err != nil {
				t.Fatal(err)
			}
			if found != c.want {
				t.Fatalf("named %q, want %q", found, c.want)
			}
		})
	}
}

// The caller says which of the build's pods it asks about, by handle: an
// attempt asks about its own steps' and not about a sibling's that is still
// running.
func TestBuildPodsAsksOnlyAboutTheHandlesItIsGiven(t *testing.T) {
	clientset := fake.NewSimpleClientset(
		ofBuild(runningJobPod("x", "node-1"), "siblings", "sibling-handle", true),
		ofBuild(terminatedJobPod("x", 1), "attempts", "attempt-handle", true),
	)
	pods := buildPodsOf(clientset, StepRuntimeJob)

	found, err := pods.NotKnownDead(context.Background(), 42, func(handle string) (bool, error) { return handle == "attempt-handle", nil })
	if err != nil || found != "" {
		t.Fatalf("asked about the attempt's handle alone, named %q (%v); the running pod is a sibling's", found, err)
	}
	found, err = pods.NotKnownDead(context.Background(), 42, func(handle string) (bool, error) { return handle == "sibling-handle", nil })
	if err != nil || found != "pod siblings" {
		t.Fatalf("asked about the sibling's handle, named %q (%v)", found, err)
	}

	unreadable := errors.New("reading the build's containers: connection refused")
	_, err = pods.NotKnownDead(context.Background(), 42, func(string) (bool, error) { return false, unreadable })
	if !errors.Is(err, unreadable) {
		t.Fatalf("a handle that could not be told was answered with %v, want the error", err)
	}
}

// A step that was just cancelled has a pod that is ending. It is waited for,
// and is not what a rerun is refused over.
func TestBuildPodsWaitsForAPodThatIsEnding(t *testing.T) {
	deleting := metav1.Now()
	ending := ofBuild(runningJobPod("x", "node-1"), "ending", "h1", true)
	ending.DeletionTimestamp = &deleting
	clientset := fake.NewSimpleClientset(ending)
	go func() {
		time.Sleep(100 * time.Millisecond)
		_ = clientset.CoreV1().Pods("test-ns").Delete(context.Background(), "ending", metav1.DeleteOptions{})
	}()

	found, err := buildPodsOf(clientset, StepRuntimeJob).NotKnownDead(context.Background(), 42, everyHandle)
	if err != nil || found != "" {
		t.Fatalf("a pod that ended within the grace was named %q (%v)", found, err)
	}
}

func TestBuildPodsFailsWhenItCannotAsk(t *testing.T) {
	forbidden := func(resource string) k8stesting.ReactionFunc {
		return func(k8stesting.Action) (bool, runtime.Object, error) {
			return true, nil, apierrors.NewForbidden(schema.GroupResource{Resource: resource}, "", errors.New("RBAC: access denied"))
		}
	}

	t.Run("the pod list is refused", func(t *testing.T) {
		clientset := fake.NewSimpleClientset()
		clientset.PrependReactor("list", "pods", forbidden("pods"))
		found, err := buildPodsOf(clientset, StepRuntimeJob).NotKnownDead(context.Background(), 42, everyHandle)
		if !apierrors.IsForbidden(err) || found != "" {
			t.Fatalf("answered %q, %v; want the refusal", found, err)
		}
	})

	t.Run("the Job list is refused under the job step runtime", func(t *testing.T) {
		clientset := fake.NewSimpleClientset()
		clientset.PrependReactor("list", "jobs", forbidden("jobs"))
		_, err := buildPodsOf(clientset, StepRuntimeJob).NotKnownDead(context.Background(), 42, everyHandle)
		if !apierrors.IsForbidden(err) || !strings.Contains(err.Error(), "listing the step jobs of build 42") {
			t.Fatalf("answered %v; want the refusal", err)
		}
	})

	// Under exec the web makes no step Job, but a Job a web left under job
	// before the switch may have no pod yet and still make one. A Role that
	// does not grant the list of Jobs leaves that unasked.
	t.Run("the Job list is refused under the exec step runtime", func(t *testing.T) {
		clientset := fake.NewSimpleClientset()
		clientset.PrependReactor("list", "jobs", forbidden("jobs"))
		found, err := buildPodsOf(clientset, StepRuntimeExec).NotKnownDead(context.Background(), 42, everyHandle)
		if !apierrors.IsForbidden(err) || found != "" || !strings.Contains(err.Error(), "listing the step jobs of build 42") {
			t.Fatalf("answered %q, %v; want the refusal: an earlier Job with no pod yet would go unseen", found, err)
		}
	})

	t.Run("the context ends while it waits", func(t *testing.T) {
		clientset := fake.NewSimpleClientset(ofBuild(runningJobPod("x", "node-1"), "running", "h1", true))
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		found, err := buildPodsOf(clientset, StepRuntimeJob).NotKnownDead(ctx, 42, everyHandle)
		if !errors.Is(err, context.Canceled) || found != "" {
			t.Fatalf("answered %q, %v; want the cancellation", found, err)
		}
	})
}
