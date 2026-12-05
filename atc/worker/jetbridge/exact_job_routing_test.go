package jetbridge

import (
	"bytes"
	"context"
	"testing"
	"time"

	"github.com/concourse/concourse/atc/db"
	"github.com/concourse/concourse/atc/runtime"
	"github.com/concourse/concourse/hangar/executioncontrol"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"
)

// exactRoutingContainer is a Run-owned exact step of one kind on a worker of
// one step runtime.
func exactRoutingContainer(t *testing.T, clientset *fake.Clientset, kind db.ContainerType, stepRuntime string) *Container {
	t.Helper()
	container := jobRuntimeContainer(t, clientset, kind, runtime.ContainerSpec{
		Dir: "/tmp/build/task",
		ExecutionControl: &runtime.ExecutionControl{
			Version:    runtime.ExecutionControlVersion,
			Phase:      runtime.ControlPhaseAdmitted,
			Identity:   executioncontrol.Identity{ExecutionID: "eeeeeeee-eeee-4eee-8eee-eeeeeeeeeeee", Fence: 1},
			Endpoint:   "https://127.0.0.1:1",
			Capability: "base-capability",
		},
	})
	container.config.StepRuntime = stepRuntime
	container.outputControls = staticOutputControls{}
	container.executor = &controlExecutor{run: func(int) error { return nil }}
	return container
}

// The step runtime alone decides where a Run-owned exact execution runs,
// whatever its kind: under job it is a step Job and no pod of the step's own
// name is made; under exec it is a pause pod the web execs into and no Job.
func TestTheStepRuntimeAloneRoutesAnExactExecution(t *testing.T) {
	for _, kind := range []db.ContainerType{db.ContainerTypeTask, db.ContainerTypeCheck, db.ContainerTypeGet, db.ContainerTypePut} {
		for _, stepRuntime := range []string{StepRuntimeJob, StepRuntimeExec} {
			t.Run("an exact "+string(kind)+" under "+stepRuntime, func(t *testing.T) {
				clientset := fake.NewSimpleClientset()
				container := exactRoutingContainer(t, clientset, kind, stepRuntime)
				toJob := stepRuntime == StepRuntimeJob
				if got := container.jobRuntime(); got != toJob {
					t.Fatalf("jobRuntime() = %v, want %v", got, toJob)
				}

				// Under job the fake cluster has no Job controller, so Run
				// waits for a pod that never comes: what it made by then is
				// the assertion, not how it ends.
				ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
				defer cancel()
				process, err := container.Run(ctx, runtime.ProcessSpec{Path: "/bin/sh", Args: []string{"-c", "true"}},
					runtime.ProcessIO{Stdout: &bytes.Buffer{}, Stderr: &bytes.Buffer{}})

				jobs, _ := clientset.BatchV1().Jobs("test-ns").List(context.Background(), metav1.ListOptions{})
				pods, _ := clientset.CoreV1().Pods("test-ns").List(context.Background(), metav1.ListOptions{})
				if toJob {
					if len(jobs.Items) != 1 || jobs.Items[0].Name != container.podName {
						t.Fatalf("%d step Jobs, want the one of the step's name (Run: %v)", len(jobs.Items), err)
					}
					if len(pods.Items) != 0 {
						t.Errorf("the web made %d pods itself beside the step Job", len(pods.Items))
					}
					return
				}
				if err != nil {
					t.Fatalf("Run: %v", err)
				}
				if _, ok := process.(*execProcess); !ok {
					t.Errorf("Run returned %T, want the exec runtime's process", process)
				}
				if len(jobs.Items) != 0 {
					t.Errorf("%d step Jobs created under the exec runtime", len(jobs.Items))
				}
				if len(pods.Items) != 1 || pods.Items[0].Name != container.podName {
					t.Fatalf("pods = %d, want the one pause pod", len(pods.Items))
				}
				if pods.Items[0].Labels[runtimeLabelKey] == StepRuntimeJob {
					t.Error("the pause pod carries the job runtime label")
				}
			})
		}
	}
}
