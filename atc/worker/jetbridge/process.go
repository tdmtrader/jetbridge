package jetbridge

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/concourse/concourse/atc/runtime"
	corev1 "k8s.io/api/core/v1"
)

// Compile-time checks that Process types satisfy runtime.Process.
var _ runtime.Process = (*Process)(nil)
var _ runtime.Process = (*execProcess)(nil)
var _ runtime.Process = (*interruptedProcess)(nil)

const (
	// maxConsecutiveAPIErrors is the number of consecutive K8s API errors
	// tolerated before failing the task. Used by PodWatcher for both initial
	// sync and watch fallback.
	maxConsecutiveAPIErrors = 3

	// logStreamRetryDelay is how long to wait before retrying log stream
	// attachment when the container isn't ready yet.
	logStreamRetryDelay = 500 * time.Millisecond
)

// sidecarLogGrace is how long the step will wait for sidecar log streams to
// drain once the main container has finished.
const sidecarLogGrace = 2 * time.Second

// execSidecarLogGrace is how long an exec step waits for its sidecar log
// streams to end on their own once the command has finished. A variable so a
// test can shorten it.
var execSidecarLogGrace = 5 * time.Second

// sidecarFlushGrace is how long a step waits, once it has cancelled the
// sidecar log streams still following, for them to end: an exec step's close
// their writers as they do, a step Job's are closed after (closeSidecarLogs).
const sidecarFlushGrace = time.Second

// waitWithGrace waits for wg, giving up after grace. It reports whether the
// group finished, so the bound is observable rather than implicit.
func waitWithGrace(wg *sync.WaitGroup, grace time.Duration) bool {
	done := make(chan struct{})
	go func() {
		wg.Wait()
		close(done)
	}()
	select {
	case <-done:
		return true
	case <-time.After(grace):
		return false
	}
}

// exitedProcess is returned by Attach when the process has already completed.
type exitedProcess struct {
	id     string
	result runtime.ProcessResult
}

func (p *exitedProcess) ID() string {
	return p.id
}

func (p *exitedProcess) Wait(_ context.Context) (runtime.ProcessResult, error) {
	return p.result, nil
}

func (p *exitedProcess) SetTTY(_ runtime.TTYSpec) error {
	return nil
}

// interruptionReasonForPod uses structured Kubernetes lifecycle state only.
// Status messages are diagnostic text, never recovery evidence.
//
// A preemption notice on the pod turns whatever took it into a preemption:
// the notice is why the node went.
func interruptionReasonForPod(pod *corev1.Pod, deleted bool) (runtime.InterruptionReason, bool) {
	if pod == nil {
		return "", false
	}
	return noticedReason(pod)(lifecycleReasonForPod(pod, deleted, mainExitedOnSignal(pod)))
}

// interruptionReasonForKilledCommand is the same reading for a pod whose
// command the caller knows was killed or cut off: it exited on a termination
// signal, or its exec stream ended with no exit at all. The exec runtime asks
// it, because there main is the pause process and says nothing of the command.
func interruptionReasonForKilledCommand(pod *corev1.Pod) (runtime.InterruptionReason, bool) {
	if pod == nil {
		return "", false
	}
	return noticedReason(pod)(lifecycleReasonForPod(pod, false, true))
}

func noticedReason(pod *corev1.Pod) func(runtime.InterruptionReason, bool) (runtime.InterruptionReason, bool) {
	return func(reason runtime.InterruptionReason, ok bool) (runtime.InterruptionReason, bool) {
		if ok && pod.Annotations[preemptionAnnotation] == "true" {
			return runtime.InterruptionPreempted, true
		}
		return reason, ok
	}
}

// lifecycleReasonForPod reads what took the pod. killed says its command
// ended on a termination signal: 143 and 137 are what a pod's termination
// leaves, and are evidence only beside a sign the pod was being taken. The
// kubelet writes that sign before it kills the containers, so a killed
// command's pod is read whatever phase it still reports.
func lifecycleReasonForPod(pod *corev1.Pod, deleted, killed bool) (runtime.InterruptionReason, bool) {
	failed := pod.Status.Phase == corev1.PodFailed

	// The pod's own reason first: the kubelet's graceful node shutdown also
	// sets the TerminationByKubelet condition a node-pressure eviction does,
	// and only the reason tells them apart.
	if failed || killed {
		switch pod.Status.Reason {
		case "NodeLost", "Shutdown", "Terminated", "NodeShutdown":
			return runtime.InterruptionNodeLost, true
		case "Evicted":
			return runtime.InterruptionEvicted, true
		}
	}

	if failed || deleted || killed {
		for _, condition := range pod.Status.Conditions {
			if condition.Type != corev1.DisruptionTarget || condition.Status != corev1.ConditionTrue {
				continue
			}
			switch condition.Reason {
			case "PreemptionByScheduler":
				return runtime.InterruptionPreempted, true
			case "DeletionByPodGC":
				return runtime.InterruptionNodeLost, true
			case "DeletionByTaintManager", "EvictionByEvictionAPI", "TerminationByKubelet":
				return runtime.InterruptionEvicted, true
			}
			if killed {
				// A disruption of a reason this code does not know.
				return runtime.InterruptionEvicted, true
			}
		}
	}

	if deleted {
		return runtime.InterruptionPodDeleted, true
	}
	if killed && pod.DeletionTimestamp != nil {
		return runtime.InterruptionPodDeleted, true
	}
	if killed && pod.Annotations[preemptionAnnotation] == "true" {
		return runtime.InterruptionPreempted, true
	}
	return "", false
}

// mainExitedOnSignal reports whether the main container ended with the exit
// code of a termination signal: 143 (SIGTERM) or 137 (SIGKILL).
func mainExitedOnSignal(pod *corev1.Pod) bool {
	for _, cs := range pod.Status.ContainerStatuses {
		if cs.Name == mainContainerName && cs.State.Terminated != nil {
			code := cs.State.Terminated.ExitCode
			return code == 143 || code == 137
		}
	}
	return false
}

// interruptionErrorForPod is the interruption the pod's state shows, or nil.
// commandStarted is the caller's: only the runtime path knows whether the
// step's command had started in this pod.
func interruptionErrorForPod(pod *corev1.Pod, deleted, commandStarted bool, cause error) runtime.InterruptionError {
	reason, ok := interruptionReasonForPod(pod, deleted)
	if !ok {
		return nil
	}
	if cause == nil {
		cause = fmt.Errorf("pod interrupted: %s", reason)
	}
	return runtime.NewInterruptionError(runtime.Interruption{
		Reason:         reason,
		Pod:            pod.Name,
		Node:           pod.Spec.NodeName,
		CommandStarted: commandStarted,
	}, cause)
}

// podDeletedInterruption is the interruption of a step whose pod a watch saw
// deleted: classified by what the pod's last state shows took it, a plain
// deletion otherwise. A step that was itself cancelled reports that instead.
func podDeletedInterruption(ctx context.Context, pod *corev1.Pod, commandStarted bool, cause error) error {
	return preferContextCancellation(ctx, interruptionErrorForPod(pod, true, commandStarted, cause))
}

// interruptedProcess is returned by Attach when the step's pod is already
// known to have been lost: there is nothing to wait for, and nothing is run.
type interruptedProcess struct {
	id  string
	err runtime.InterruptionError
	// container is the step's, which can show the lost run dead (lostRun).
	container *Container
}

func (p *interruptedProcess) ID() string { return p.id }

func (p *interruptedProcess) Wait(context.Context) (runtime.ProcessResult, error) {
	return runtime.ProcessResult{}, p.container.lostRun(p.err)
}

func (p *interruptedProcess) SetTTY(runtime.TTYSpec) error { return nil }

func preferContextCancellation(ctx context.Context, err error) error {
	var interruption runtime.InterruptionError
	if errors.As(err, &interruption) && ctx.Err() != nil {
		return ctx.Err()
	}
	return err
}
