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

// sidecarFlushGrace is how long an exec step waits, once it has cancelled the
// sidecar log streams still following, for them to end and close their
// writers.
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
	reason, ok := lifecycleReasonForPod(pod, deleted)
	if ok && pod.Annotations[preemptionAnnotation] == "true" {
		return runtime.InterruptionPreempted, true
	}
	return reason, ok
}

func lifecycleReasonForPod(pod *corev1.Pod, deleted bool) (runtime.InterruptionReason, bool) {
	failed := pod.Status.Phase == corev1.PodFailed
	// A command killed by its pod's termination exits with the signal's code.
	// That is evidence only beside a sign the pod was being taken.
	signalled := mainExitedOnSignal(pod)

	// The pod's own reason first: the kubelet's graceful node shutdown also
	// sets the TerminationByKubelet condition a node-pressure eviction does,
	// and only the reason tells them apart.
	if failed {
		switch pod.Status.Reason {
		case "NodeLost", "Shutdown", "Terminated", "NodeShutdown":
			return runtime.InterruptionNodeLost, true
		case "Evicted":
			return runtime.InterruptionEvicted, true
		}
	}

	if failed || deleted || signalled {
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
			if signalled {
				return runtime.InterruptionEvicted, true
			}
		}
	}

	if deleted {
		return runtime.InterruptionPodDeleted, true
	}
	if signalled && pod.DeletionTimestamp != nil {
		return runtime.InterruptionPodDeleted, true
	}
	if signalled && pod.Annotations[preemptionAnnotation] == "true" {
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

func preferContextCancellation(ctx context.Context, err error) error {
	var interruption runtime.InterruptionError
	if errors.As(err, &interruption) && ctx.Err() != nil {
		return ctx.Err()
	}
	return err
}
