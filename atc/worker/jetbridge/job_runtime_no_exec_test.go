package jetbridge

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"

	"github.com/concourse/concourse/atc/db"
	"github.com/concourse/concourse/atc/runtime"
)

// A web on the job step runtime needs no exec transport for a step of its
// own. Here it has none: the container's executor is nil, so anything that
// reached for it would be a nil dereference and fail the test. An ordinary
// step of every kind is run to its exit, attached to while it runs and once
// it has finished, and stopped. The exact kinds, with the Run's own interrupt
// and recovery, are in exact_job_process_test.go ("needs no exec transport").
func TestAnOrdinaryStepOnTheJobRuntimeNeedsNoExecTransport(t *testing.T) {
	for _, kind := range []db.ContainerType{db.ContainerTypeTask, db.ContainerTypeCheck, db.ContainerTypeGet, db.ContainerTypePut} {
		step := func(t *testing.T, pod func(name string) *corev1.Pod) (*Container, *fake.Clientset) {
			t.Helper()
			clientset := fake.NewSimpleClientset()
			jobControllerDouble(clientset, func(job *batchv1.Job) *corev1.Pod { return pod(job.Name + "-abcde") })
			container := jobRuntimeContainer(t, clientset, kind, runtime.ContainerSpec{Dir: "/tmp/build/task"})
			if container.executor != nil {
				t.Fatal("the fixture has an exec transport; the test would prove nothing")
			}
			return container, clientset
		}
		run := func(t *testing.T, container *Container) runtime.Process {
			t.Helper()
			pio := runtime.ProcessIO{Stdout: &bytes.Buffer{}, Stderr: &bytes.Buffer{}}
			if kind != db.ContainerTypeTask {
				pio.Stdin = strings.NewReader(`{}`)
			}
			process, err := container.Run(context.Background(), runtime.ProcessSpec{Path: "sh", Args: []string{"-c", "exit 3"}}, pio)
			if err != nil {
				t.Fatalf("Run: %v", err)
			}
			return process
		}

		t.Run(string(kind)+" run to its exit and attached to", func(t *testing.T) {
			// A failed command: a resource command that fails has no answer
			// to read, so no artifact daemon is needed here.
			container, _ := step(t, func(name string) *corev1.Pod { return terminatedJobPod(name, 3) })
			process := run(t, container)
			ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
			defer cancel()
			result, err := process.Wait(ctx)
			if err != nil || result.ExitStatus != 3 {
				t.Fatalf("Wait = %+v, %v; want exit 3", result, err)
			}

			// A web that restarted has nothing in memory of the step.
			container.properties = map[string]string{}
			attached, err := container.Attach(ctx, "step-handle", runtime.ProcessIO{})
			if err != nil {
				t.Fatalf("Attach to the finished step: %v", err)
			}
			if result, err := attached.Wait(ctx); err != nil || result.ExitStatus != 3 {
				t.Fatalf("the attached step = %+v, %v; want exit 3", result, err)
			}
		})

		t.Run(string(kind)+" attached to while it runs, and stopped", func(t *testing.T) {
			container, clientset := step(t, func(name string) *corev1.Pod { return runningJobPod(name, "node-1") })
			process := run(t, container)

			// A running step has no exit to attach to: the engine runs it,
			// and Run follows the Job that is there.
			if _, err := container.Attach(context.Background(), "step-handle", runtime.ProcessIO{}); err == nil {
				t.Fatal("Attach answered for a step that is still running")
			}

			ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
			defer cancel()
			if _, err := process.Wait(ctx); !errors.Is(err, context.DeadlineExceeded) {
				t.Fatalf("Wait of a stopped step = %v, want the step's own cancellation", err)
			}
			_, err := clientset.BatchV1().Jobs("test-ns").Get(context.Background(), container.podName, metav1.GetOptions{})
			if !apierrors.IsNotFound(err) {
				t.Fatalf("the stopped step's Job is still there (%v): its command was not ended", err)
			}
		})
	}
}
