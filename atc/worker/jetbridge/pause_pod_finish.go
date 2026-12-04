package jetbridge

import (
	"context"
	"strconv"
	"time"

	"code.cloudfoundry.org/lager/v3"
	corev1 "k8s.io/api/core/v1"
)

// pauseFinishOwedAnnotationKey marks a pause Pod whose step's outcome is
// durable and whose pause container is owed its end. It is written in the
// same patch as the exit-status annotation, so a Pod carries it only when
// the exit status is on the Pod too; the reaper retries the end for a Pod
// that still runs with it (reaper.go).
const pauseFinishOwedAnnotationKey = "concourse.ci/pause-finish-owed"

// PausePodFinishPurpose names the exec that ends a finished step's pause
// container. Exported for the test executors that run execs on the host: they
// must never run this one (IsPausePodFinish).
const PausePodFinishPurpose = "finish-pause-pod"

// pausePodFinishCommand ends the pause container: its PID 1 is the pause
// shell, whose trap exits 0 on SIGTERM (container.go: pauseCommand), so the
// main container terminates with 0 and, with no other container left, the
// Pod is Succeeded. `kill` is the shell's builtin: the image need not ship
// a kill binary, only the sh the pause command already needs.
var pausePodFinishCommand = []string{"sh", "-c", "kill -TERM 1"}

// IsPausePodFinish is whether an exec is the one that ends a pause container.
// Inside a Pod it signals the pause shell; run on a host it signals whatever
// that host's PID 1 is. Every executor that runs execs on the host refuses it
// (pause_pod_finish_guard_test.go).
func IsPausePodFinish(command []string, attrs ExecAttrs) bool {
	if attrs.Purpose == PausePodFinishPurpose {
		return true
	}
	if len(command) != len(pausePodFinishCommand) {
		return false
	}
	for i := range command {
		if command[i] != pausePodFinishCommand[i] {
			return false
		}
	}
	return true
}

// pausePodFinishTimeout bounds one attempt to end a pause container. Its own
// budget, because the step's context may already be done.
const pausePodFinishTimeout = 10 * time.Second

// exitStatusPatchTimeout bounds the one patch that writes a step's exit
// status. Detached from the step's context: a command that exited has an exit
// status to record even when its step's context ends at that moment.
const exitStatusPatchTimeout = 10 * time.Second

// exitStatusPatchAttempts is how many times the exit-status patch is tried.
const exitStatusPatchAttempts = 2

// finishesPausePod is whether this process ends its pause Pod once its
// outcome is acknowledged and the exit status is on the Pod: a Run's task
// (an exact execution, supervised), run by the step itself, that selected no
// capture and has no sidecars.
//
// Kubernetes counts a Pod's requests against its node until the Pod is
// Succeeded or Failed, and the pause container sleeps for a day, so a finished
// step otherwise reserves its requests until its build ends. Once the outcome
// is the node's and the exit status is on the Pod, nothing needs the pause
// container: a restarted web answers from the annotation whatever the Pod's
// phase (exec_recovery.go), the artifact daemon spares the step directory
// while the Pod object is on the node, and a Run's containers refuse
// intercept. Ending it is not deleting it: the Pod object, its annotations and
// the step params Secret it owns stay until the build is over and the reaper
// collects them.
//
// The scope is deliberately narrow:
//
//   - Only a Run's task. An ordinary build's finished pause Pod is what
//     fly intercept execs into, and ending it is an owner's ruling, not yet made.
//   - Not a resource command: its answer is journaled inside its Pod and
//     recovery reads it from there (exposeJournaledAnswer).
//   - Not a capture-selected task: releaseCapturedPod already gives that Pod
//     back by a graceful delete.
//   - Not a Pod with sidecars: the Pod is Succeeded only once every container
//     has ended, so ending main alone frees nothing, and a sidecar's end is
//     the same ruling.
//   - Not a looked-up Container: that is an intercept session on the step's
//     Pod, not the step.
func (p *execProcess) finishesPausePod() bool {
	return p.control != nil && p.supervised() && !p.container.lookedUp && !p.releasesCapturedPod() &&
		len(p.container.containerSpec.Sidecars) == 0
}

// finishOwed is whether the Pod is owed its end now: this Wait is one that
// ends its pause Pod, and this Wait has itself seen the node acknowledge the
// outcome it is about to write as the exit status (recordExactOutcome). The
// recovery path (reportExactOutcomeWithoutRerunning) writes no exit status,
// so a step recovered after a web restart does not end its Pod here.
func (p *execProcess) finishOwed() bool {
	return p.finishesPausePod() && p.exactOutcomeAcknowledged.Load()
}

// recordExitStatus writes the exit status to the Pod and, when the Pod is owed
// its end, ends the pause container -- only once the patch has landed. A
// terminal pause Pod without its exit status cannot be answered for by a
// restarted web: Attach finds no completion, and Run replaces the terminal
// Pod (container.go). So a failed patch leaves the Pod running.
//
// The end is marked owed in the same patch as the exit status, and that is
// the only patch that writes the exit status: there is no state in which the
// Pod says it exited and not that its end is owed. A web that dies between the
// patch and the exec leaves a running Pod carrying both, and the reaper's next
// pass ends it (reaper.go: finishOwedPausePods). The patch runs detached from
// the step's context, so a step timing out at the moment its command exits
// still records the exit.
func (p *execProcess) recordExitStatus(ctx context.Context, logger lager.Logger, exitCode int) {
	if p.container != nil {
		p.container.rememberProperty(exitStatusPropertyName, strconv.Itoa(exitCode))
	}
	owed := p.finishOwed()
	// Tried twice, each on its own bound: one transient API error must not
	// lose the only record of the exit.
	var err error
	for attempt := 0; attempt < exitStatusPatchAttempts; attempt++ {
		patchCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), exitStatusPatchTimeout)
		err = p.annotateExitStatus(patchCtx, exitCode, owed)
		cancel()
		if err == nil {
			break
		}
	}
	if err != nil || !owed {
		return
	}
	if err := finishPausePod(context.Background(), p.executor, p.config.Namespace, p.podName); err != nil {
		logger.Info("pause-pod-finish-unconfirmed", lager.Data{"pod": p.podName, "error": err.Error()})
		return
	}
	logger.Info("finished-pause-pod", lager.Data{"pod": p.podName})
}

// finishedPausePod is a pause Pod that was owed its end: a Run task whose
// outcome is acknowledged and whose exit status is on the Pod. Whatever its
// phase: the end may have landed (Succeeded, or Failed when something else
// ended the container), or still be in flight. Only recordExitStatus writes
// the mark, in the exit status's own patch, so no other Pod -- an ordinary
// build's, a check's reused handle -- answers to it.
func finishedPausePod(pod *corev1.Pod) bool {
	_, owed := pod.Annotations[pauseFinishOwedAnnotationKey]
	_, exited := pod.Annotations[exitStatusAnnotationKey]
	return owed && exited
}

// finishPausePod ends the pause container of podName. Best effort: the exec
// may well report an error even when it worked, because the container it
// runs in stops under it. A Pod still running with its end owed is the
// reaper's to retry.
func finishPausePod(ctx context.Context, executor PodExecutor, namespace, podName string) error {
	ctx, cancel := context.WithTimeout(ctx, pausePodFinishTimeout)
	defer cancel()

	return executor.ExecInPod(ctx, namespace, podName, mainContainerName, pausePodFinishCommand,
		nil, nil, nil, false, ExecAttrs{Purpose: PausePodFinishPurpose})
}
