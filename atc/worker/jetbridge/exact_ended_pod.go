package jetbridge

// An exact execution that Run finds with no live pause pod.
//
// A step is run again over an exact execution its Run already admitted when a
// web restarts, or when the tracker runs the plan of a build a draining web
// left started. Its Attach finds no exit recorded on the pod and falls to Run.
// A pod that is still running is followed there (the supervisor's journal
// says how its command ended). One that has ended, or gone, is this file's.
//
// Run used to make a pause pod for such a step whatever had run in the one
// before: it deleted an ended pod and created its replacement at once, and
// created one in place of a pod that had gone. For an execution that had
// started that was wrong three ways:
//
//   - the command is never run again, so the new pod had nothing to do but
//     be refused its start, and deleting the pod the command ran in took the
//     last state that says what that pod was lost with;
//   - a pod that ended under a deletion keeps its name until the kubelet
//     confirms, and a creation under that name is refused meanwhile ("object
//     is being deleted: pods ... already exists");
//   - a pod made on the node the execution was admitted on is never
//     scheduled when that node is cordoned, and a started execution is not
//     relocated.
//
// Each of the last two ended the step as an error of its own in place of its
// unresolved outcome. The build's finish closes a lost execution whatever the
// plan ended as, but finishes the build by that interruption only when
// nothing else ended it; so the build finished errored with no interruption,
// and its Run published none and was not re-admitted (ADR-0017).
//
// The node's ledger says whether the command started, and it is asked before
// anything is deleted or made. An execution that started is handed to
// recovery over what is there: the outcome the ledger holds, or an unresolved
// one that the Run then closes. Only one that never started is given a pod,
// and one in place of an ended pod only once that pod has left the API.

import (
	"context"
	"errors"
	"fmt"
	"time"

	"code.cloudfoundry.org/lager/v3"
	"code.cloudfoundry.org/lager/v3/lagerctx"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/concourse/concourse/atc/runtime"
	"github.com/concourse/concourse/hangar/executioncontrol"
)

// endedPodGoneWait is how long Run waits for an ended pause pod it deleted to
// leave the API before it creates the replacement, and endedPodGonePoll how
// often it looks. Variables so that a spec need not wait them out.
var (
	endedPodGoneWait = 15 * time.Second
	endedPodGonePoll = 250 * time.Millisecond
)

// begunExecutionWithoutLivePod is the process of an exact execution whose
// command had started in a pause pod that Run now finds ended (pod), or gone
// (pod is nil). Its Wait reports what is durably known of the execution and
// sends nothing (execProcess.Wait). It is nil when the node's ledger says the
// execution never started: its pod may then be made, or replaced.
//
// The node asked is the pod's, or for a pod that is gone the one the
// execution was admitted on. An execution with neither was never admitted on
// a node, and nothing of it ran.
//
// A ledger that cannot be asked says nothing of the execution: the outcome is
// unresolved, and what is there stays as it is for whoever asks next.
func (c *Container) begunExecutionWithoutLivePod(ctx context.Context, podName string, pod *corev1.Pod, processID string,
	spec runtime.ProcessSpec, io runtime.ProcessIO) (runtime.Process, error) {
	control := c.containerSpec.ExecutionControl
	nodeName, state := "", "is gone"
	if control.Node != nil {
		nodeName = control.Node.Name
	}
	if pod != nil {
		nodeName, state = pod.Spec.NodeName, fmt.Sprintf("has ended (%s)", pod.Status.Phase)
	}
	if nodeName == "" {
		return nil, nil
	}
	unresolved := func(err error) error {
		return unresolvedLedgerError(fmt.Errorf(
			"pod %s of the exact execution %s and whether its command had started could not be read from node %s: %w",
			podName, state, nodeName, err))
	}
	if c.outputControls == nil {
		return nil, unresolved(errors.New("no output control is configured"))
	}
	client, err := c.outputControls.ForNode(ctx, nodeName)
	if err != nil {
		return nil, unresolved(err)
	}
	ledgerCtx, cancel := detachedLedgerContext(ctx)
	defer cancel()
	classified, err := client.Classify(ledgerCtx, control.Identity)
	if err == nil {
		err = classified.Validate()
	}
	if err != nil {
		return nil, unresolved(err)
	}
	if classified.Classification == executioncontrol.ClassificationNeverStarted {
		return nil, nil
	}

	// Recovery compares the pod the start names with the one it reads. For a
	// pod that is gone that is the node's own record of the start, which it
	// answers for until an outcome exists; without it nothing in a pod is
	// read, and the outcome the ledger holds is all there is.
	var podUID executioncontrol.PodUID
	if pod != nil {
		podUID = executioncontrol.PodUID(pod.UID)
		c.followStepDirectory(pod.Annotations)
	} else if start, startErr := client.InspectStart(ledgerCtx, control.Identity); startErr == nil {
		podUID = start.PodUID
	}
	lagerctx.FromContext(ctx).Session("container-run").Info("exact-execution-began-in-a-pod-that-is-not-live", lager.Data{
		"handle": c.handle, "pod": podName, "state": state, "node": nodeName,
		"classification": string(classified.Classification),
	})
	c.bindVolumesToPod(podName)
	process := newExecProcess(processID, podName, c.clientset, c.config, c, c.executor, spec, io, c.storageBackend)
	process.foundPod = true
	process.begunWithoutLivePod = true
	process.exact = &exactExecution{control: control, client: client, podUID: podUID, nodeName: nodeName}
	return process, nil
}

// awaitEndedPodGone waits, for endedPodGoneWait, until the ended pause pod
// that Run has just deleted has left the API, so that its replacement can be
// created under its name.
//
// A pod that does not go in that time is one its node is not confirming. The
// step ends with the interruption the pod stands for, as it does when a watch
// sees its pod taken before the command started; nothing is created over it.
func (c *Container) awaitEndedPodGone(ctx context.Context, ended *corev1.Pod) error {
	deadline := time.NewTimer(endedPodGoneWait)
	defer deadline.Stop()
	poll := time.NewTicker(endedPodGonePoll)
	defer poll.Stop()
	for {
		pod, err := c.clientset.CoreV1().Pods(c.config.Namespace).Get(ctx, ended.Name, metav1.GetOptions{})
		if apierrors.IsNotFound(err) || (err == nil && pod.UID != ended.UID) {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-deadline.C:
			if err != nil {
				return wrapIfTransient(fmt.Errorf("reading whether the step's ended pod %q has gone: %w", ended.Name, err))
			}
			cause := fmt.Errorf("pod %s ended (%s) and had not left the API %s after it was deleted, so no pod is made in its place",
				pod.Name, pod.Status.Phase, endedPodGoneWait)
			if lost := interruptionErrorForPod(pod, true, false, cause); lost != nil {
				return lost
			}
			return cause
		case <-poll.C:
		}
	}
}
