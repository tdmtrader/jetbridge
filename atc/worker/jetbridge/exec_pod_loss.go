package jetbridge

// The exec runtime waits on the exec stream, and a stream says nothing about
// the pod under it: a pod deleted or taken with its node can leave the stream
// open until the transport gives up. So a watch on the pause pod runs beside
// each exec of the step's command. When the pod is lost under a command that
// has started, the watch gives the stream a moment to deliver what it still
// carries and end on its own (execLossDrain), then ends the exec, and Wait
// reports the classified interruption.
//
// It is scoped to one exec. The pause pod's own end -- a finished Run task's
// (pause_pod_finish.go), a released capture's, the one replacement of a pod
// that died before its command -- happens outside it.

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/concourse/concourse/atc/runtime"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
)

// execLossSettle is how long an exec that ended like a killed command -- an
// exit on a termination signal, or no exit at all -- waits for its pod to say
// what happened to it. The stream carries the signal's exit out before the
// kubelet's status reaches the API server. A variable so a test can shorten it.
var execLossSettle = 3 * time.Second

// execLossDrain is how long an exec whose pod was seen lost is left to end on
// its own before the watch ends it. A pod that is being deleted closes its
// exec stream within moments, and until it does the stream is still carrying
// the command's last output and its exit; only a stream that stays open -- a
// node that went, a connection nobody will close -- is cut. A variable so a
// test can shorten it.
var execLossDrain = 3 * time.Second

// podLossRetryDelay is how long the watch waits before asking again after the
// API server failed to answer.
const podLossRetryDelay = time.Second

type podLossWatch struct {
	// ctx is the exec's context. It ends when the pod is lost under a
	// started command.
	ctx     context.Context
	endExec context.CancelFunc

	stop    context.CancelFunc
	done    chan struct{}
	found   chan struct{}
	started func() bool
	// settles is whether an exec that ended with execErr waits for the pod
	// to say why.
	settles func(execErr error) bool

	mu   sync.Mutex
	lost *podLoss
}

// podLoss is what the watch saw take the pod.
type podLoss struct {
	reason   runtime.InterruptionReason
	evidence string
	// pod is the pod as last seen, nil when it was already gone.
	pod *corev1.Pod
	// taken is whether something says the pod was taken: it left the API,
	// it is being deleted, or it shows one of the signs an interruption is
	// read from. A pod that only reached a terminal phase shows none.
	taken bool
}

// watchPodLoss starts the watch for one exec of the step's command.
func (p *execProcess) watchPodLoss(ctx context.Context) *podLossWatch {
	execCtx, endExec := context.WithCancel(ctx)
	watchCtx, stop := context.WithCancel(ctx)
	w := &podLossWatch{
		ctx:     execCtx,
		endExec: endExec,
		stop:    stop,
		done:    make(chan struct{}),
		found:   make(chan struct{}),
		// Before the kubelet accepted the exec nothing of the command ran,
		// and a pod that died then is replaced once (recreatePausePod).
		started: func() bool { return p.execAccepted.Load() || p.execTransportLive.Load() },
		settles: endedLikeAKilledCommand,
	}
	if p.control != nil {
		// An exact execution's stream that ended with no exit is asked of
		// the ledger whatever the pod says, so only an exit waits: recorded
		// there, the signal that took the pod would be the command's own
		// failure for good.
		w.settles = exitedOnTerminationSignal
	}
	go func() {
		defer close(w.done)
		lost := p.awaitPodLoss(watchCtx)
		if lost == nil {
			return
		}
		w.mu.Lock()
		w.lost = lost
		w.mu.Unlock()
		close(w.found)
		// A loss seen before the command started ends nothing: the dial
		// fails on its own and the retry loop decides. One the kubelet
		// accepts after that -- a pod still in its deletion grace -- is
		// ended as soon as it starts.
		for !w.started() {
			select {
			case <-watchCtx.Done():
				return
			case <-time.After(50 * time.Millisecond):
			}
		}
		// The stream is left to finish what it is carrying; finish stops
		// the watch when the exec returns on its own.
		select {
		case <-watchCtx.Done():
			return
		case <-time.After(execLossDrain):
		}
		endExec()
	}()
	return w
}

// awaitPodLoss watches the pause pod until it is lost or ctx ends, and
// returns what took it, or nil.
func (p *execProcess) awaitPodLoss(ctx context.Context) *podLoss {
	watcher := NewPodWatcher(p.clientset, p.config.Namespace, p.podName)
	defer watcher.Stop()
	for {
		pod, err := watcher.Next(ctx)
		if ctx.Err() != nil {
			return nil
		}
		switch {
		case errors.Is(err, ErrPodDeleted) && pod != nil:
			reason, _ := interruptionReasonForPod(pod, true)
			return &podLoss{reason: reason, pod: pod, taken: true,
				evidence: fmt.Sprintf("pod %s was deleted while the step's command was running", p.podName)}
		case apierrors.IsNotFound(err):
			return p.podLostUnderCommand(nil)
		case err != nil:
			// An API server that did not answer is not a lost pod.
			select {
			case <-ctx.Done():
				return nil
			case <-time.After(podLossRetryDelay):
			}
			continue
		}
		if lost := p.podLostUnderCommand(pod); lost != nil {
			return lost
		}
	}
}

// podLostUnderCommand reads a pause pod that the step's command is, or may
// have been, running in. The pause container outlives every exec, so a pod that is being deleted or
// has reached a terminal phase has taken, or is about to take, the command
// with it. pod is nil when it is gone.
func (p *execProcess) podLostUnderCommand(pod *corev1.Pod) *podLoss {
	if pod == nil {
		return &podLoss{reason: runtime.InterruptionPodDeleted, taken: true,
			evidence: fmt.Sprintf("pod %s no longer exists", p.podName)}
	}
	if pod.DeletionTimestamp != nil {
		reason, _ := interruptionReasonForPod(pod, true)
		return &podLoss{reason: reason, pod: pod, taken: true,
			evidence: fmt.Sprintf("pod %s is being deleted", pod.Name)}
	}
	if pod.Status.Phase == corev1.PodFailed || pod.Status.Phase == corev1.PodSucceeded {
		reason, ok := interruptionReasonForKilledCommand(pod)
		if !ok {
			// Ended with nothing to say why: what a plain `kubectl delete
			// pod` leaves once the kubelet has stopped the containers.
			reason = runtime.InterruptionPodDeleted
		}
		return &podLoss{reason: reason, pod: pod, taken: ok,
			evidence: fmt.Sprintf("pod %s ended (%s) while the step's command was running", pod.Name, pod.Status.Phase)}
	}
	// A pod that is still running and not being deleted has lost nothing
	// yet, whatever it is marked: Kubernetes can set a disruption condition
	// and abandon the disruption. The mark is read once the command has
	// ended like a killed one (confirmPodSurvivedExec).
	return nil
}

// finish stops the watch once the exec has returned execErr, and returns what
// took the pod under a started command, or nil. An exec that ended like a
// killed command gives the pod execLossSettle to say so first.
func (w *podLossWatch) finish(ctx context.Context, execErr error) *podLoss {
	if w.started() && w.settles(execErr) {
		select {
		case <-w.found:
		case <-ctx.Done():
		case <-time.After(execLossSettle):
		}
	}
	w.stop()
	<-w.done
	w.endExec()
	if ctx.Err() != nil || !w.started() {
		return nil
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.lost
}

// endedLikeAKilledCommand reports whether an exec's error is what a command
// killed with its pod leaves: an exit on a termination signal, or a stream
// that ended with no exit status at all.
func endedLikeAKilledCommand(execErr error) bool {
	if execErr == nil {
		return false
	}
	var exit *ExecExitError
	if errors.As(execErr, &exit) {
		return exitedOnTerminationSignal(execErr)
	}
	return true
}

// exitedOnTerminationSignal reports whether an exec ended with the exit of a
// termination signal: 143 (SIGTERM) or 137 (SIGKILL).
func exitedOnTerminationSignal(execErr error) bool {
	var exit *ExecExitError
	return errors.As(execErr, &exit) && (exit.ExitCode == 143 || exit.ExitCode == 137)
}

// onlyEnded reports whether the pod was seen to end under a command that
// exited on a termination signal with nothing saying the pod was taken. A
// container that dies takes its pod's phase with it: one killed for memory
// ends its pod Failed, and the runtime does not always give the reason. An
// exact execution believes that exit, as it does when the pod's end reaches
// the API after the settle; it is lost only on a sign.
func (lost *podLoss) onlyEnded(execErr error) bool {
	return lost != nil && !lost.taken && exitedOnTerminationSignal(execErr)
}
