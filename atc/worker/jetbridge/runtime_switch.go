package jetbridge

// A step in flight when the web's step runtime changes.
//
// The step runtime is the web's setting, so a deployment that changes it has,
// for a while, steps the other runtime started: a pause pod of the step's own
// name under a web that now runs step Jobs, or a step Job of that name under
// a web that now runs pause pods. The rule is the same in both directions,
// for an ordinary step and an exact execution alike, and it is decided here
// and nowhere else:
//
//	A step that has a pod or a Job made by the other step runtime is not
//	this web's to run. The web makes nothing for it -- no step Job beside a
//	pause pod, no pause pod beside a step Job -- execs into nothing, deletes
//	nothing, and ends the step with an error that names the runtime the
//	step belongs to.
//
// Why nothing is made: whatever the other runtime's pod is doing, a second
// pod of the same handle mounts the same step host path, and its cleanup
// init container would empty it under a command that may still be running
// there; and a second pod is a second chance for the command to run, which a
// step that may have started never gets.
//
// Why nothing is exec'd: the job runtime's web is to run without an exec
// transport at all, and a step Job's pod has no supervisor or resource
// session to exec to.
//
// Why nothing is deleted: the other runtime's pod is the only witness of its
// command. A pause pod holds the exit journal of a command the exec runtime
// started, and only an exec reads it; deleted, the command's fate is
// unprovable for good, and the ledger says executing for ever. Kept, the
// command runs to its end and a web on the runtime that made the pod can
// still read its outcome. The pod is collected the usual way, by the reaper,
// once its container is gone.
//
// What becomes of an exact execution is the ledger's word, asked once here
// and not acted on beyond retaining what it already holds:
//
//	closed          the node holds the outcome; the Run retains it (it may
//	                have lost its web before it could), so the execution is
//	                closed and the build ends errored
//	never started   nothing ran and this web will run nothing for it; the
//	                execution stays admitted and unstarted, which aborting
//	                the build closes (Run cancellation's stop of a
//	                never-started execution needs no pod)
//	anything else   the outcome is unresolved (ErrExactOutcomeUnresolved): a
//	                start exists, or nobody could say. It is not failed and
//	                not stopped by inference. Only a web on the runtime that
//	                started it can prove what it did
//
// So a deployment that switches step runtime should let its builds drain
// first. One that does not gets an error on every step caught in flight, and
// a Run whose exact execution had started stays open until the deployment is
// switched back (deploy/chart/MIGRATING.md).

import (
	"context"
	"errors"
	"fmt"

	"github.com/concourse/concourse/hangar/executioncontrol"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// otherRuntimeStepError is a step that the other step runtime started.
type otherRuntimeStepError struct {
	handle string
	// madeBy is the step runtime that made the step's pod or Job; thisWeb is
	// the one this web runs steps under.
	madeBy, thisWeb string
	// object is what was found: "pod" or "Job", and its name.
	object, name string
}

func (e *otherRuntimeStepError) Error() string {
	return fmt.Sprintf("step %q belongs to the %s step runtime: its %s %q was made under it, and this web runs steps under %s. "+
		"The step is not run again and its %s is not followed; rerun the build",
		e.handle, e.madeBy, e.object, e.name, e.thisWeb, e.object)
}

// refuseExecRuntimeStep is the job runtime's half of the rule: a pod of the
// step's own name is a pause pod, since a step Job's pod is named by the Job
// controller, after the Job. Any phase counts, a pod being deleted included:
// until it is gone it still mounts the step's host path.
func (c *Container) refuseExecRuntimeStep(ctx context.Context) error {
	pod, err := c.clientset.CoreV1().Pods(c.config.Namespace).Get(ctx, c.podName, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return nil
	}
	if err != nil {
		return wrapIfTransient(fmt.Errorf("reading whether step %q has a pause pod of the exec step runtime: %w", c.handle, err))
	}
	return c.stepOfOtherRuntime(ctx, pod.Spec.NodeName, &otherRuntimeStepError{
		handle: c.handle, madeBy: StepRuntimeExec, thisWeb: StepRuntimeJob, object: "pod", name: pod.Name,
	})
}

// refuseJobRuntimeStep is the exec runtime's half: a Job of the step's name
// is a step Job, whether or not it has a pod yet. The exec runtime's Role
// lists step Jobs (the reaper collects the ones a job deployment left) and
// need not get them, so this lists by name. A Role that cannot list them at
// all belongs to a deployment that never made one, and the step proceeds.
func (c *Container) refuseJobRuntimeStep(ctx context.Context) error {
	jobs, err := c.clientset.BatchV1().Jobs(c.config.Namespace).List(ctx, metav1.ListOptions{
		FieldSelector: "metadata.name=" + c.podName,
	})
	if apierrors.IsForbidden(err) {
		return nil
	}
	if err != nil {
		return wrapIfTransient(fmt.Errorf("reading whether step %q has a step Job of the job step runtime: %w", c.handle, err))
	}
	for i := range jobs.Items {
		job := &jobs.Items[i]
		if job.Name != c.podName {
			continue
		}
		node := ""
		if pod, err := findPodOfJob(ctx, c.clientset, c.config.Namespace, job.Name, job.UID); err == nil {
			node = pod.Spec.NodeName
		}
		return c.stepOfOtherRuntime(ctx, node, &otherRuntimeStepError{
			handle: c.handle, madeBy: StepRuntimeJob, thisWeb: StepRuntimeExec, object: "Job", name: job.Name,
		})
	}
	return nil
}

// stepOfOtherRuntime is the refusal itself. An ordinary step has nothing
// more to it. An exact execution's refusal says what the ledger holds: see
// the table above.
func (c *Container) stepOfOtherRuntime(ctx context.Context, nodeName string, refusal *otherRuntimeStepError) error {
	if !c.exactExecution() {
		return refusal
	}
	classified, err := c.classifyOtherRuntimeExecution(ctx, nodeName)
	if err != nil {
		return fmt.Errorf("%w: %w (the node did not say what became of it: %v)", ErrExactOutcomeUnresolved, refusal, err)
	}
	switch {
	case classified.Classification == executioncontrol.ClassificationNeverStarted:
		return fmt.Errorf("%w; its command never started, and aborting the build closes the execution", refusal)
	case closedOutcome(classified):
		if c.recordWitness != nil {
			witnessCtx, cancel := detachedLedgerContext(ctx)
			defer cancel()
			if err := c.recordWitness(witnessCtx, *classified.Acknowledgement); err != nil {
				return fmt.Errorf("%w: %w (retaining the node's outcome in the Run: %v)", ErrExactOutcomeUnresolved, refusal, err)
			}
		}
		return fmt.Errorf("%w; the node holds its outcome, exit %d", refusal, classified.Acknowledgement.Outcome.ExitCode)
	default:
		return fmt.Errorf("%w: %w (the node classifies the execution %s; only a web on the %s step runtime can read its outcome)",
			ErrExactOutcomeUnresolved, refusal, classified.Classification, refusal.madeBy)
	}
}

// classifyOtherRuntimeExecution asks the node the other runtime's pod is on,
// or failing a pod with a node, the node the Run bound the execution to.
func (c *Container) classifyOtherRuntimeExecution(ctx context.Context, nodeName string) (executioncontrol.ClassifyResult, error) {
	control := c.containerSpec.ExecutionControl
	if bound := boundExecutionNode(control); nodeName == "" && bound != nil {
		nodeName = bound.Name
	}
	if nodeName == "" {
		return executioncontrol.ClassifyResult{}, errors.New("the step has no node to ask")
	}
	ctx, cancel := detachedLedgerContext(ctx)
	defer cancel()
	client, err := c.outputControls.ForNode(ctx, nodeName)
	if err != nil {
		return executioncontrol.ClassifyResult{}, err
	}
	if client == nil {
		return executioncontrol.ClassifyResult{}, fmt.Errorf("node %q has no output control", nodeName)
	}
	classified, err := client.Classify(ctx, control.Identity)
	if err != nil {
		return executioncontrol.ClassifyResult{}, err
	}
	if err := classified.Validate(); err != nil {
		return executioncontrol.ClassifyResult{}, err
	}
	if classified.Identity != control.Identity {
		return executioncontrol.ClassifyResult{}, errors.New("the classification names a different execution")
	}
	return classified, nil
}
