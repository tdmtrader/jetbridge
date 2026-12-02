package steps

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/brine-dev/brine-go/pkg/brine"
	"github.com/concourse/concourse/atc"
	"github.com/concourse/concourse/atc/db"
	"github.com/concourse/concourse/atc/runtime"
	"github.com/concourse/concourse/atc/worker/jetbridge"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// FinishedStepResult is what two sequential Run tasks too large to share the
// disposable node showed.
type FinishedStepResult struct{ Err error }

// A finished Run task reserves nothing (docs/adr/0014). Two tasks of one Run
// build each request more than half the node's allocatable CPU, so the second
// can be scheduled only once the first's Pod stops counting -- once it is
// Succeeded. The first Pod's object, with its exit status, stays.
func KubeletFinishedStepDefinitions() []brine.StepDefinition {
	return []brine.StepDefinition{
		brine.DefineMap[KubeletRun, FinishedStepResult]("two tasks of the Run each request more than half the node's allocatable CPU, one after the other", func(in KubeletRun, _ brine.Params, _ *brine.Recorder) (FinishedStepResult, error) {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
			defer cancel()
			return FinishedStepResult{Err: kubeletSequentialLargeTasks(ctx, in)}, nil
		}),
		CheckThat[FinishedStepResult]("both succeed on the node, the first task's Pod Succeeded with its exit status while the second runs", func(in FinishedStepResult) error { return in.Err }),
	}
}

// kubeletLargeTaskCPU is the CPU, in millicores, one task requests: what the
// node has left for it minus a margin, which must be more than half the
// node's allocatable CPU so that two such Pods can never both be counted.
func kubeletLargeTaskCPU(ctx context.Context, in KubeletRun) (int64, error) {
	allocatable := in.Node.Status.Allocatable.Cpu().MilliValue()
	if allocatable <= 0 {
		return 0, fmt.Errorf("node %s reports no allocatable CPU", in.Node.Name)
	}
	pods, err := in.Client.CoreV1().Pods(metav1.NamespaceAll).List(ctx, metav1.ListOptions{FieldSelector: "spec.nodeName=" + in.Node.Name})
	if err != nil {
		return 0, err
	}
	var used int64
	for _, pod := range pods.Items {
		if pod.Status.Phase == corev1.PodSucceeded || pod.Status.Phase == corev1.PodFailed {
			continue
		}
		for _, c := range pod.Spec.Containers {
			used += c.Resources.Requests.Cpu().MilliValue()
		}
	}
	const margin = 200
	request := allocatable - used - margin
	if request <= allocatable/2 {
		return 0, fmt.Errorf("node %s has %dm allocatable and %dm requested already: no room for a task of more than half", in.Node.Name, allocatable, used)
	}
	return request, nil
}

func kubeletSequentialLargeTasks(ctx context.Context, in KubeletRun) error {
	cpu, err := kubeletLargeTaskCPU(ctx, in)
	if err != nil {
		return err
	}
	w, factory, err := in.worker("kubelet-finished-step")
	if err != nil {
		return err
	}
	build := in.Start.Creation.EntryBuilds[0]
	pods := in.Client.CoreV1().Pods(in.Config.Namespace)
	memory := uint64(64 * 1024 * 1024)
	millis := uint64(cpu)

	start := func(step, script string) (runtime.Process, string, error) {
		metadata := db.ContainerMetadata{BuildID: build.ID(), PipelineID: build.PipelineID(), Type: db.ContainerTypeTask}
		spec := runtime.ContainerSpec{TeamID: build.TeamID(), Type: db.ContainerTypeTask, ImageSpec: runtime.ImageSpec{ImageURL: "busybox:1.37"},
			Limits: runtime.ContainerLimits{CPU: &millis, Memory: &memory}}
		c, _, err := w.FindOrCreateContainer(ctx, db.NewBuildStepContainerOwner(build.ID(), atc.PlanID(step), build.TeamID()), metadata, spec, nil)
		if err != nil {
			return nil, "", err
		}
		// The step is the Run's exact execution: the worker admitted it.
		if _, err = in.execution(ctx, factory, build.ID(), step); err != nil {
			return nil, "", err
		}
		process, err := c.Run(ctx, runtime.ProcessSpec{ID: step + "-command", Path: "sh", Args: []string{"-c", script}},
			runtime.ProcessIO{Stdout: new(strings.Builder), Stderr: new(strings.Builder)})
		if err != nil {
			return nil, "", err
		}
		return process, jetbridge.GeneratePodName(metadata, c.DBContainer().Handle()), nil
	}

	first, firstName, err := start("first-task", "true")
	if err != nil {
		return err
	}
	if result, err := first.Wait(ctx); err != nil || result.ExitStatus != 0 {
		return fmt.Errorf("the first task did not succeed: %+v, %v", result, err)
	}
	finished, err := waitKubeletPod(ctx, in, firstName, func(pod *corev1.Pod) bool { return pod.Status.Phase == corev1.PodSucceeded })
	if err != nil {
		return fmt.Errorf("the first task's Pod never became Succeeded, so it still reserves its CPU: %w", err)
	}
	if err = finishedStepPod(finished, cpu); err != nil {
		return err
	}

	second, secondName, err := start("second-task", "sleep 20")
	if err != nil {
		return err
	}
	done := make(chan error, 1)
	go func() {
		result, err := second.Wait(ctx)
		if err == nil && result.ExitStatus != 0 {
			err = fmt.Errorf("the second task exited %d", result.ExitStatus)
		}
		done <- err
	}()
	running, err := waitKubeletPod(ctx, in, secondName, func(pod *corev1.Pod) bool { return pod.Status.Phase == corev1.PodRunning })
	if err != nil {
		return fmt.Errorf("the second task was never scheduled beside the finished first: %w", err)
	}
	if running.Spec.NodeName != in.Node.Name {
		return fmt.Errorf("the second task ran on %q, not the one node %q", running.Spec.NodeName, in.Node.Name)
	}
	// While the second runs, the first is still there, finished.
	now, err := pods.Get(ctx, firstName, metav1.GetOptions{})
	if err != nil {
		return fmt.Errorf("the first task's Pod object is gone while its build runs: %w", err)
	}
	if now.UID != finished.UID {
		return fmt.Errorf("the first task's Pod was replaced: UID %s, was %s", now.UID, finished.UID)
	}
	if err = finishedStepPod(now, cpu); err != nil {
		return err
	}
	select {
	case err = <-done:
		return err
	case <-ctx.Done():
		return ctx.Err()
	}
}

// finishedStepPod is a finished Run task's Pod as it must stay: Succeeded on
// the node, carrying its exit status, having requested the large CPU.
func finishedStepPod(pod *corev1.Pod, cpu int64) error {
	if pod.Status.Phase != corev1.PodSucceeded || pod.DeletionTimestamp != nil {
		return fmt.Errorf("the first task's Pod is %s (deleting=%t), want Succeeded", pod.Status.Phase, pod.DeletionTimestamp != nil)
	}
	if pod.Annotations["concourse.ci/exit-status"] != "0" {
		return fmt.Errorf("the first task's Pod carries exit status %q, want 0", pod.Annotations["concourse.ci/exit-status"])
	}
	for _, c := range pod.Spec.Containers {
		if c.Name == "main" && c.Resources.Requests.Cpu().MilliValue() == cpu {
			return nil
		}
	}
	return fmt.Errorf("the first task's Pod did not request %dm CPU in main", cpu)
}

func waitKubeletPod(ctx context.Context, in KubeletRun, name string, ok func(*corev1.Pod) bool) (*corev1.Pod, error) {
	for {
		pod, err := in.Client.CoreV1().Pods(in.Config.Namespace).Get(ctx, name, metav1.GetOptions{})
		if err == nil && ok(pod) {
			return pod, nil
		}
		select {
		case <-ctx.Done():
			if err != nil {
				return nil, fmt.Errorf("%w (last read: %v)", ctx.Err(), err)
			}
			return nil, fmt.Errorf("%w (last phase %s)", ctx.Err(), pod.Status.Phase)
		case <-time.After(250 * time.Millisecond):
		}
	}
}
