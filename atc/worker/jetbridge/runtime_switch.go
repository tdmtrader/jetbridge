package jetbridge

// A step the other step runtime started.
//
// The step runtime is the web's setting, so a deployment that changes it has,
// for a while, steps the other runtime started: a pause pod of the step's own
// name under a web that runs step Jobs, or a step Job of that name under a web
// that runs pause pods. The rule is the same in both directions, for an
// ordinary step and an exact execution alike, and it is decided here:
//
//	A step that has a pod or a Job made by the other step runtime is not
//	this web's to run. The web makes nothing for it -- no step Job beside a
//	pause pod, no pause pod beside a step Job -- and deletes nothing.
//
//	A step that had FINISHED there, with a result that is durable and that
//	this web can read without the other runtime's transport, is reported
//	with that result. Every other step ends with an error that names the
//	runtime it belongs to.
//
// So a change of step runtime costs only the steps that were mid-command.
//
// Why nothing is made: whatever the other runtime's pod is doing, a second
// pod of the same handle mounts the same step host path, and its cleanup
// init container would empty it under a command that may still be running
// there; and a second pod is a second chance for the command to run, which a
// step that may have started never gets.
//
// Why nothing is deleted: the other runtime's pod is the only witness of its
// command. A pause pod holds the exit journal of a command the exec runtime
// started, and only an exec reads it; deleted, the command's fate is
// unprovable for good. The pod is collected the usual way, by the reaper,
// once its build is over.
//
// What a durable result is:
//
//	ordinary step    the exit status the web that ran it wrote on its pod
//	                 (and, for a resource step, the result beside it): what
//	                 either runtime's own Attach answers a finished step from
//	exact execution  the ledger's closed outcome, which the Run retains. A
//	                 resource command that succeeded also needs its answer:
//	                 a step Job's is in the answer directory, read through
//	                 the artifact daemon; a pause pod's is in its exit
//	                 journal, which only an exec reads, so that step errors
//	                 with its outcome recorded
//
// For an exact execution the ledger is asked once, and nothing is inferred:
//
//	closed          reported, as above
//	never started   nothing ran and this web runs nothing for it; the
//	                execution stays admitted and unstarted, which aborting
//	                the build closes (a stop of a never-started execution
//	                needs no pod)
//	executing       a step Job's command that has ended left the launcher's
//	                record on its pod, readable from the API: the outcome is
//	                recorded from it, exactly as a Run's recovery records it
//	                (exact_job_recovery.go), and reported. A command still
//	                running, and any command in a pause pod, is unresolved
//	                (ErrExactOutcomeUnresolved): not failed, not stopped by
//	                inference
//	anything else   unresolved
//
// An unresolved execution is closed by aborting its build: the cancellation
// worker interrupts and recovers it through the Run's OutputSource, which
// goes by the process identity the start names, not by this web's runtime
// (output_source.go). A step Job's start needs only the API. A pause pod's
// start needs the exec transport, so only a web that holds one closes it, and
// only while its pause container lives (pausePodLifetime).
//
// One answer is given outside this file and agrees with it: under the exec
// runtime, Attach reports a capture-selected task whose pause pod is absent
// from its capture node's closed outcome (process_control.go:
// releasedCaptureAcknowledged). A step Job's pod has another name, so a
// finished capture-selected task the job runtime made is answered there, from
// the same ledger outcome this rule reports.
//
// deploy/chart/MIGRATING.md says what an operator does about each case.

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"sync/atomic"

	"code.cloudfoundry.org/lager/v3"
	"code.cloudfoundry.org/lager/v3/lagerctx"
	"github.com/concourse/concourse/atc/runtime"
	"github.com/concourse/concourse/hangar/executioncontrol"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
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

// otherRuntimeStep is what the other step runtime left of a step: the
// refusal that names it, its Job when it is a step Job, and its pod when it
// has one.
type otherRuntimeStep struct {
	refusal *otherRuntimeStepError
	job     *batchv1.Job
	pod     *corev1.Pod
}

// StepJobListing remembers, for one web process, that its Role cannot list
// step Jobs, so the exec runtime asks once and not before every step. Share
// one among the workers of a process (WorkerDeps.StepJobListing).
type StepJobListing struct {
	forbidden atomic.Bool
}

// execRuntimeStep is the job runtime's half of the rule: a pod of the step's
// own name is a pause pod, since a step Job's pod is named by the Job
// controller, after the Job. Any phase counts, a pod being deleted included:
// until it is gone it still mounts the step's host path. It returns the
// finished step's process, or the refusal, or neither when the step has no
// pause pod.
func (c *Container) execRuntimeStep(ctx context.Context, processID string, pio runtime.ProcessIO) (runtime.Process, error) {
	pod, err := c.clientset.CoreV1().Pods(c.config.Namespace).Get(ctx, c.podName, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return nil, nil
	}
	if err != nil {
		return nil, wrapIfTransient(fmt.Errorf("reading whether step %q has a pause pod of the exec step runtime: %w", c.handle, err))
	}
	return c.reportOrRefuse(ctx, processID, pio, otherRuntimeStep{pod: pod, refusal: &otherRuntimeStepError{
		handle: c.handle, madeBy: StepRuntimeExec, thisWeb: StepRuntimeJob, object: "pod", name: pod.Name,
	}})
}

// jobRuntimeStep is the exec runtime's half: a Job of the step's name is a
// step Job, whether or not it has a pod yet. The exec runtime's Role lists
// step Jobs (the reaper collects the ones a job deployment left) and need not
// get them, so this lists by name.
//
// A Role that cannot list them at all is the Role of a chart older than step
// Jobs, whose deployment never made one, and the step proceeds; the refusal
// is remembered for the process so it is met once. A Role an operator wrote
// by hand without the rule, on a deployment that did run step Jobs, is the
// case this cannot see: that web makes a pause pod beside a step Job
// (deploy/chart/MIGRATING.md). Any other failure to list fails the step: a
// step is not started while nobody can say whether it has a step Job.
func (c *Container) jobRuntimeStep(ctx context.Context, processID string, pio runtime.ProcessIO) (runtime.Process, error) {
	if c.stepJobListing != nil && c.stepJobListing.forbidden.Load() {
		return nil, nil
	}
	jobs, err := c.clientset.BatchV1().Jobs(c.config.Namespace).List(ctx, metav1.ListOptions{
		FieldSelector: "metadata.name=" + c.podName,
	})
	if apierrors.IsForbidden(err) {
		if c.stepJobListing == nil || c.stepJobListing.forbidden.CompareAndSwap(false, true) {
			lagerctx.FromContext(ctx).Info("step-jobs-not-listed", lager.Data{
				"note": "this web's Role cannot list batch/jobs, so it does not look for step Jobs a job step runtime left; " +
					"apply the chart's Role if this deployment ever ran the job step runtime",
			})
		}
		return nil, nil
	}
	if err != nil {
		return nil, wrapIfTransient(fmt.Errorf("reading whether step %q has a step Job of the job step runtime: %w", c.handle, err))
	}
	for i := range jobs.Items {
		job := &jobs.Items[i]
		if job.Name != c.podName {
			continue
		}
		left := otherRuntimeStep{job: job, refusal: &otherRuntimeStepError{
			handle: c.handle, madeBy: StepRuntimeJob, thisWeb: StepRuntimeExec, object: "Job", name: job.Name,
		}}
		if pod, err := findPodOfJob(ctx, c.clientset, c.config.Namespace, job.Name, job.UID); err == nil {
			left.pod = pod
		}
		return c.reportOrRefuse(ctx, processID, pio, left)
	}
	return nil, nil
}

// reportOrRefuse reports the durable result of a step that finished under
// the other runtime, or refuses the step: see the rule above.
func (c *Container) reportOrRefuse(ctx context.Context, processID string, pio runtime.ProcessIO, left otherRuntimeStep) (runtime.Process, error) {
	if c.exactExecution() {
		return c.reportOrRefuseExact(ctx, processID, pio, left)
	}
	if left.pod == nil {
		return nil, left.refusal
	}
	status, err := strconv.Atoi(left.pod.Annotations[exitStatusAnnotationKey])
	if err != nil {
		return nil, left.refusal
	}
	// What a restarted web of the runtime that ran it would answer from
	// (exec_recovery.go, attachJob): the exit status, and the properties
	// written beside it.
	c.mu.Lock()
	for property, annotation := range persistableAnnotations {
		if value, ok := left.pod.Annotations[annotation]; ok {
			if _, exists := c.properties[property]; !exists {
				c.properties[property] = value
			}
		}
	}
	c.mu.Unlock()
	return &exitedProcess{id: processID, result: runtime.ProcessResult{ExitStatus: status}}, nil
}

func (c *Container) reportOrRefuseExact(ctx context.Context, processID string, pio runtime.ProcessIO, left otherRuntimeStep) (runtime.Process, error) {
	refusal := left.refusal
	ledgerCtx, cancel := detachedLedgerContext(ctx)
	defer cancel()
	client, nodeName, classified, err := c.classifyOtherRuntimeExecution(ledgerCtx, left.pod)
	if err != nil {
		return nil, fmt.Errorf("%w: %w (the node did not say what became of it: %v)", ErrExactOutcomeUnresolved, refusal, err)
	}
	if classified.Classification == executioncontrol.ClassificationNeverStarted {
		return nil, fmt.Errorf("%w; its command never started, and aborting the build closes the execution", refusal)
	}
	if classified.Classification == executioncontrol.ClassificationExecuting && left.job != nil {
		classified, err = c.closeEndedJobExecution(ledgerCtx, client, left)
		if err != nil {
			return nil, fmt.Errorf("%w: %w (%v; aborting the build stops and closes it)", ErrExactOutcomeUnresolved, refusal, err)
		}
	}
	if !closedOutcome(classified) {
		return nil, fmt.Errorf("%w: %w (the node classifies the execution %s; aborting the build closes it through a web that can reach its %s)",
			ErrExactOutcomeUnresolved, refusal, classified.Classification, refusal.object)
	}
	if c.recordWitness != nil {
		if err := c.recordWitness(ledgerCtx, *classified.Acknowledgement); err != nil {
			return nil, fmt.Errorf("%w: %w (retaining the node's outcome in the Run: %v)", ErrExactOutcomeUnresolved, refusal, err)
		}
	}
	// The node holds the outcome, and the Run has retained it where a Run is
	// there to retain it. What is left is how the step reads.
	if left.job != nil && ctx.Err() == nil {
		if interruption := recordedInterruption(left.job, left.pod); interruption != nil {
			return nil, interruption
		}
	}
	exit := classified.Acknowledgement.Outcome.ExitCode
	if c.resourceStep() && exit == 0 && pio.Stdout != nil {
		if left.job == nil {
			return nil, fmt.Errorf("%w: %w; its outcome is recorded, exit 0, and its answer is in the exit journal in its pause pod, which only the exec step runtime reads",
				errExactAnswerUnread, refusal)
		}
		answer := newJobProcess(processID, c, pio)
		if err := answer.exposeExactAnswer(ctx, nodeName, exit); err != nil {
			return nil, err
		}
	}
	return &exitedProcess{id: processID, result: runtime.ProcessResult{ExitStatus: exit}}, nil
}

// closeEndedJobExecution records the outcome of a step Job's command that has
// ended, from the launcher's record on the pod the node's start names, and
// returns the ledger's classification after it. It is a Run's recovery of a
// job-runtime start (recoverJobExecutionOutcome) done by the step that met
// the Job: the same checks, the same read, nothing exec'd and nothing
// stopped. The Run retains the start before the outcome is recorded. A
// command that has not ended, a pod that is gone or is not the start's, and
// an exit the launcher's record does not corroborate are errors, and the
// execution stays as it was.
func (c *Container) closeEndedJobExecution(ctx context.Context, client OutputControl, left otherRuntimeStep) (executioncontrol.ClassifyResult, error) {
	id := c.containerSpec.ExecutionControl.Identity
	start, err := client.InspectStart(ctx, id)
	if err != nil {
		return executioncontrol.ClassifyResult{}, fmt.Errorf("reading the node's start: %w", err)
	}
	if err := start.Validate(); err != nil {
		return executioncontrol.ClassifyResult{}, err
	}
	if start.Kind != executioncontrol.AcknowledgementStart || start.Identity != id {
		return executioncontrol.ClassifyResult{}, errors.New("the node's start is not this execution's")
	}
	if start.ProcessIdentity != jobProcessIdentity(left.job.UID) {
		return executioncontrol.ClassifyResult{}, fmt.Errorf("the execution started as %s, not as step Job %s", start.ProcessIdentity, left.job.UID)
	}
	if left.pod == nil || executioncontrol.PodUID(left.pod.UID) != start.PodUID {
		return executioncontrol.ClassifyResult{}, errors.New("the pod the start names is not there")
	}
	exit, _, err := jobPodExit(left.pod)
	if errors.Is(err, errMainNotTerminated) {
		return executioncontrol.ClassifyResult{}, errors.New("its command is still running")
	}
	if err != nil {
		return executioncontrol.ClassifyResult{}, err
	}
	if c.recordWitness != nil {
		if err := c.recordWitness(ctx, start); err != nil {
			return executioncontrol.ClassifyResult{}, fmt.Errorf("retaining the node's start in the Run: %w", err)
		}
	}
	if _, err := client.RecordOutcome(ctx, id, executioncontrol.AcknowledgementFinish, executioncontrol.ExitOutcome{ExitCode: exit}); err != nil {
		return executioncontrol.ClassifyResult{}, fmt.Errorf("recording the outcome at the node: %w", err)
	}
	return classifyExecution(ctx, client, id)
}

// classifyOtherRuntimeExecution asks the node the other runtime's pod is on,
// or failing a pod with a node, the node the Run bound the execution to.
func (c *Container) classifyOtherRuntimeExecution(ctx context.Context, pod *corev1.Pod) (OutputControl, string, executioncontrol.ClassifyResult, error) {
	control := c.containerSpec.ExecutionControl
	nodeName := ""
	if pod != nil {
		nodeName = pod.Spec.NodeName
	}
	if bound := boundExecutionNode(control); nodeName == "" && bound != nil {
		nodeName = bound.Name
	}
	if nodeName == "" {
		return nil, "", executioncontrol.ClassifyResult{}, errors.New("the step has no node to ask")
	}
	if c.outputControls == nil {
		return nil, "", executioncontrol.ClassifyResult{}, errors.New("this web has no output control")
	}
	client, err := c.outputControls.ForNode(ctx, nodeName)
	if err != nil {
		return nil, "", executioncontrol.ClassifyResult{}, err
	}
	if client == nil {
		return nil, "", executioncontrol.ClassifyResult{}, fmt.Errorf("node %q has no output control", nodeName)
	}
	classified, err := classifyExecution(ctx, client, control.Identity)
	return client, nodeName, classified, err
}

// classifyExecution is the node's classification of id, checked to be a
// valid one and to name id.
func classifyExecution(ctx context.Context, client OutputControl, id executioncontrol.Identity) (executioncontrol.ClassifyResult, error) {
	classified, err := client.Classify(ctx, id)
	if err != nil {
		return executioncontrol.ClassifyResult{}, err
	}
	if err := classified.Validate(); err != nil {
		return executioncontrol.ClassifyResult{}, err
	}
	if classified.Identity != id {
		return executioncontrol.ClassifyResult{}, errors.New("the classification names a different execution")
	}
	return classified, nil
}
