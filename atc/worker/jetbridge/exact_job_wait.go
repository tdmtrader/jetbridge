package jetbridge

// The life of an exact execution on the job step runtime once its step Job
// exists: the outcome, a stop, a web restart, and a pod or node lost before
// the command started. Each case mirrors the exec runtime's; where the two
// differ on purpose, it says so.
//
//	outcome    main terminated + the launcher's record -> OUTCOME RECORD -> result
//	           (exec: the supervisor's or the resource session's exit journal,
//	           read through the exec)
//	stop       ledger stop request -> the pod's activeDeadlineSeconds cut to now
//	           -> the kubelet SIGTERMs the launcher, which ends the command and
//	           writes its record -> OUTCOME RECORD from it
//	           (exec: the stop record in the journal and a kill of the group;
//	           the pod is not deleted either way, so the terminated status that
//	           witnesses the outcome stays readable)
//	restart    a new web finds the Job of the step's name, admits its pod again,
//	           and asks the ledger: never_started -> the gate serves as usual;
//	           executing -> the ledger's replay of the start must name this
//	           Job's pod and job-v1:<its UID>, then the pod is followed;
//	           closed -> the ledger's outcome is reported, nothing is followed
//	           (exec: the supervisor is re-exec'd and its log replayed)
//	replace    a pod that died before any start is replaced once, never under
//	           a capture hold, never after its own init container failed, never
//	           once the ledger holds a start (exec: pause-pod replacement)
//	relocate   a pod pinned to its node and never bound there moves once to
//	           another node the Run admits it on (exec: relocation)
//
// The proof a command never ran is the closed start gate with no start in
// it: a launcher runs nothing without its envelope, and the envelope is only
// served after the start is recorded for that pod. So a Job is deleted only
// on that proof, and kept on every path on which a start exists and no
// outcome was recorded.
//
// A task and a resource command (a check, get or put) share all of it. What
// a resource command does differently is its own, in four named places:
//
//	log        main's log is the command's stderr, so it goes to the step's
//	           stderr (commandLogWriter); the command's stdout is its answer
//	answer     read from the answer directory through the node's artifact
//	           daemon, and handed to the step only once the outcome is the
//	           node's and the Run's: on completion, and with an outcome the
//	           ledger already held (exposeExactAnswer). (exec: the transport's
//	           stdout held until the outcome is recorded, or the journal's.)
//	           Attach never answers for one from an exit status alone
//	           (answerComesWithOutcome)
//	stopped    a start never delivered is closed with the resource's stopped
//	           exit, 130, as a task's is with 143 (exactStoppedExit)
//	cancelled  a step whose context ended reports that, and no exit, whatever
//	           its command made of the stop (cancelledResourceStep), and is
//	           handed no answer (answerWanted)

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"time"

	"code.cloudfoundry.org/lager/v3"
	"code.cloudfoundry.org/lager/v3/lagerctx"
	"github.com/concourse/concourse/atc/metric"
	"github.com/concourse/concourse/atc/runtime"
	"github.com/concourse/concourse/hangar/executioncontrol"
	"github.com/concourse/concourse/hangar/output"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes"
)

// errExactRelocate is followPod handing back an Unschedulable pod that may
// move to another node.
var errExactRelocate = errors.New("the step job's pod is to move to another node")

// exactJobStopBudget bounds a stop: the pod's termination grace, the
// kubelet's latency in acting on the deadline, and the outcome's record. A
// variable only so specs need not wait it out.
var exactJobStopBudget = time.Duration(stepJobTerminationGrace)*time.Second + 30*time.Second

type exactNext int

const (
	exactNextDone exactNext = iota
	exactNextReplace
	exactNextRelocate
)

// runExactAsJob runs an exact execution as a step Job. A Job of the step's
// name that is already there is this execution's: made by a web before this
// one, or by an earlier Run on the same container, either of which may have
// started its command. It is resumed under its own UID, never replaced, and
// Wait asks the ledger what became of it before anything else.
func (c *Container) runExactAsJob(ctx context.Context, processID string, spec runtime.ProcessSpec, pio runtime.ProcessIO, stdin []byte) (runtime.Process, error) {
	if c.envelopes == nil {
		return nil, errors.New("job step runtime: no step envelope store; an exact execution's start gate is its envelope")
	}
	p := newJobProcess(processID, c, pio)
	p.spec, p.stdin = spec, stdin
	p.relocatable = p.canRelocateExact

	existing, err := c.stepJob(ctx)
	switch {
	case err == nil:
		// Whose Job it is comes first: another execution's is not this one's
		// to re-admit, and a refusal of its privilege would be said of the
		// wrong step.
		if err := c.ownsExactStepJob(existing); err != nil {
			return nil, err
		}
		// The resumed Job passes the step pod admission again before anything
		// is done for it. A refusal deletes nothing and replaces nothing: the
		// Job may have started its command, and it is not this path's to
		// stop. Its envelope is not registered, so a pod that has not fetched
		// it never starts (readmitStepJob): its launcher, once its envelope
		// timeout runs out, exits with the never-received record, which
		// closes as stopped any start a web before this one recorded and
		// never delivered (jobPodExit).
		allowance, err := c.readmissionAllowance()
		if err != nil {
			return nil, err
		}
		if err := c.readmitStepJob(ctx, existing, allowance); err != nil {
			return nil, err
		}
		// A web that died between creating the Job and unsuspending it left
		// it suspended with no pod. Unsuspending is idempotent, and the gate
		// still decides whether its pod starts anything.
		// That web may also have died before making the Job's params Secret,
		// which its pod cannot start without: it is made afresh, owned by the
		// Job, before the unsuspend lets the Job have a pod.
		if existing.Spec.Suspend != nil && *existing.Spec.Suspend {
			if existing.Spec.Template.Annotations[stepEnvSecretAnnotation] != "" {
				if err := c.ensureStepJobEnvSecret(ctx, existing.Name, existing.UID); err != nil {
					return nil, wrapIfTransient(err)
				}
			}
			// The Job that is started is the one judged above: the patch
			// names its UID, as a new Job's does (launchCreatedStepJob).
			patch := []byte(fmt.Sprintf(`{"metadata":{"uid":%q},"spec":{"suspend":false}}`, string(existing.UID)))
			if _, err := c.clientset.BatchV1().Jobs(c.config.Namespace).Patch(ctx, c.podName, types.MergePatchType, patch, metav1.PatchOptions{}); err != nil {
				return nil, wrapIfTransient(fmt.Errorf("unsuspending the resumed step job: %w", err))
			}
		}
		e := newExactJobExecution(c, processID, spec, pio, existing.UID)
		e.reattached = true
		c.envelopes.RegisterWithStartGate(c.podName, StepEnvelope{Stdin: stdin}, e.startGate())
		p.exact, p.jobUID = e, existing.UID
	case apierrors.IsNotFound(err):
		if err := p.startExactJob(ctx); err != nil {
			metric.Metrics.FailedContainers.Inc()
			return nil, wrapIfTransient(err)
		}
		metric.Metrics.ContainersCreated.Inc()
	default:
		return nil, fmt.Errorf("reading the step job before an exact start: %w", err)
	}
	c.bindVolumesToPod(c.podName)
	return p, nil
}

// startExactJob makes a new step Job for the execution, with a start gate of
// its own, registered before the Job exists so its pod never asks for nothing.
func (p *jobProcess) startExactJob(ctx context.Context) error {
	c := p.container
	job, _, err := c.buildExactStepJob(p.spec)
	if err != nil {
		return err
	}
	e := newExactJobExecution(c, p.id, p.spec, p.processIO, "")
	c.envelopes.RegisterWithStartGate(c.podName, StepEnvelope{Stdin: p.stdin}, e.startGate())
	// The envelope is the start gate's, not the creation's to publish: the
	// gate serves nothing before this execution's own Wait admits it
	// (beforeServe), which an error here never reaches.
	created, err := c.createExactStepJob(ctx, job)
	if err != nil {
		c.envelopes.Forget(c.podName)
		return err
	}
	e.mu.Lock()
	e.jobUID = created
	e.mu.Unlock()
	p.exact, p.jobUID = e, created
	return nil
}

// createExactStepJob creates an exact execution's step Job and unsuspends it:
// a plain create. The job runtime's own creation (createStepJob) follows a
// running Job of the same name and replaces a finished one, which is right
// for a step that may be run again and never for an exact execution. A Job
// that appeared since runExactAsJob looked -- another web running the same
// step -- may have started the command, so it is left exactly as it is and
// the step errors; the Run that comes back to the container resumes it
// through runExactAsJob, where its ownership and its admission are checked.
func (c *Container) createExactStepJob(ctx context.Context, job *batchv1.Job) (types.UID, error) {
	created, err := c.clientset.BatchV1().Jobs(c.config.Namespace).Create(ctx, job, metav1.CreateOptions{})
	if apierrors.IsAlreadyExists(err) {
		return "", fmt.Errorf("step job %q appeared while an exact execution's Job was being made: it is neither followed, replaced nor deleted", job.Name)
	}
	if err != nil {
		return "", fmt.Errorf("create step job: %w", err)
	}
	if err := c.launchCreatedStepJob(ctx, created, nil); err != nil {
		return "", err
	}
	return created.UID, nil
}

// buildExactStepJob is buildStepJob for an exact execution: the Job and its
// pod are labelled with the execution they run. The reaper keeps such a Job
// while its build runs even once it has lost its pod (reaper.go:
// reapPodlessStepJobs), and a later Run resumes it only for that execution
// (ownsExactStepJob).
func (c *Container) buildExactStepJob(spec runtime.ProcessSpec) (*batchv1.Job, privilegeAllowance, error) {
	job, allowance, err := c.buildStepJob(spec, true)
	if err != nil {
		return nil, allowance, err
	}
	execution := string(c.containerSpec.ExecutionControl.Identity.ExecutionID)
	job.Labels = withLabel(job.Labels, exactExecutionLabelKey, execution)
	job.Spec.Template.Labels = withLabel(job.Spec.Template.Labels, exactExecutionLabelKey, execution)
	return job, allowance, nil
}

// ownsExactStepJob refuses a step Job that is already there and was not made
// for this container's execution.
//
// A container's handle and its execution are both one build's one plan (the
// container's owner; atc/runs: the execution starter), for a check as for a
// task, get or put, so a Job of the step's name is this execution's own: a
// second Run on a check's container is the same check, answered from the
// ledger, never another check for which the non-exact job runtime would
// replace the finished Job (createStepJob). That is what makes "resumed,
// never replaced" hold for a reused handle, and this is where it is checked
// rather than assumed. Resuming another execution's Job would serve this
// execution's envelope to a pod built for something else, or record that
// pod's exit as this execution's outcome. Nothing is deleted or replaced:
// the Job may have started its command, and it is not this execution's to
// stop.
func (c *Container) ownsExactStepJob(job *batchv1.Job) error {
	execution := string(c.containerSpec.ExecutionControl.Identity.ExecutionID)
	if made := job.Labels[exactExecutionLabelKey]; made != execution {
		return fmt.Errorf("step job %q is already there and was not made for exact execution %q (it names %q): it is neither resumed, replaced nor deleted",
			job.Name, execution, made)
	}
	return nil
}

// withLabel is labels, copied, with key set to value. The Job's labels and
// its template's are the same map (buildStepJob), so each gets its own copy.
func withLabel(labels map[string]string, key, value string) map[string]string {
	out := make(map[string]string, len(labels)+1)
	for k, v := range labels {
		out[k] = v
	}
	out[key] = value
	return out
}

// waitExact is Wait for an exact execution: each of its Jobs in turn, at
// most one replacement and the relocations the Run allows.
func (p *jobProcess) waitExact(ctx context.Context) (runtime.ProcessResult, error) {
	defer p.container.forgetEnvelope()
	result, err := p.followExactJobs(ctx)
	return p.cancelledResourceStep(ctx, result, err)
}

// followExactJobs follows the execution's Jobs, one after another, to the
// step's result.
func (p *jobProcess) followExactJobs(ctx context.Context) (runtime.ProcessResult, error) {
	for {
		result, next, err := p.followExactJob(ctx)
		switch next {
		case exactNextReplace:
			if err := p.replaceExactJob(ctx, err); err != nil {
				return runtime.ProcessResult{}, err
			}
		case exactNextRelocate:
			if err := p.relocateExactJob(ctx); err != nil {
				return runtime.ProcessResult{}, err
			}
		default:
			return result, err
		}
	}
}

// cancelledResourceStep is what Wait returns for a resource command whose
// step was aborted or timed out: the step's own cancellation and no exit,
// whatever the command made of the stop and however far the stop got. It is
// the exec runtime's rule for every resource command (exec_process.go: Wait's
// deferred cancellation), kept so that an aborted get or put reads the same
// to its step on either runtime. The outcome the stop recorded is the node's
// and the Run's all the same. A task, and a step that was not cancelled, keep
// what they had: a stopped task reports the exit its stop recorded.
func (p *jobProcess) cancelledResourceStep(ctx context.Context, result runtime.ProcessResult, err error) (runtime.ProcessResult, error) {
	if !p.answer || ctx.Err() == nil {
		return result, err
	}
	if !errors.Is(err, ctx.Err()) {
		err = errors.Join(err, ctx.Err())
	}
	return runtime.ProcessResult{}, err
}

// followExactJob follows the current Job to its outcome, or says what is to
// become of it.
func (p *jobProcess) followExactJob(ctx context.Context) (runtime.ProcessResult, exactNext, error) {
	e := p.exact
	logger := lagerctx.FromContext(ctx).Session("exact-step-job", lager.Data{
		"job": p.jobName, "job-uid": string(e.jobUID),
		"execution": string(e.control.control.Identity.ExecutionID),
	})

	if e.reattached {
		if result, reported, err := p.reportOutcomeWithoutPod(ctx); reported {
			return result, exactNextDone, err
		}
	}
	pod, err := p.container.awaitJobPod(ctx)
	if err != nil {
		if e.reattached {
			// A Job a web before this one made, with no pod, whose outcome
			// the ledger does not hold (reportOutcomeWithoutPod). Nothing can
			// be admitted, so nothing can say whether it ever ran: it is kept.
			e.closeGate()
			return runtime.ProcessResult{}, exactNextDone, fmt.Errorf("%w: the resumed step job has no pod: %v", ErrExactOutcomeUnresolved, err)
		}
		e.closeGate()
		return runtime.ProcessResult{}, exactNextDone, p.abandonUnstarted(ctx, wrapIfTransient(fmt.Errorf("waiting for the step job's pod: %w", err)))
	}
	podName := pod.Name
	logger = logger.WithData(lager.Data{"pod": podName})
	e.admit(ctx, podName)

	if e.reattached {
		if result, done, err := p.reconcileReattached(ctx, pod); done {
			return result, exactNextDone, err
		}
	}

	logs, err := p.followExactLogs(ctx, podName)
	if err != nil {
		e.closeGate()
		return runtime.ProcessResult{}, exactNextDone, p.abandonUnstarted(ctx, err)
	}

	_, err = p.followPod(ctx, podName)
	if errors.Is(err, errExactRelocate) {
		logs.abandon()
		return runtime.ProcessResult{}, exactNextRelocate, nil
	}
	if err != nil {
		logs.abandon()
		if !e.closeGate() {
			// No start this web knows of: abandonUnstarted asks the node
			// before the Job goes.
			if ctx.Err() != nil {
				return runtime.ProcessResult{}, exactNextDone, p.abandonUnstarted(ctx, ctx.Err())
			}
			if why := p.exactNotReplaceable(ctx); why != nil {
				logger.Info("not-replacing-exact-step-job", lager.Data{"why": why.Error()})
				return runtime.ProcessResult{}, exactNextDone, p.abandonUnstarted(ctx, wrapIfTransient(err))
			}
			return runtime.ProcessResult{}, exactNextReplace, err
		}
		if ctx.Err() != nil {
			result, err := p.stopExactJob(ctx, podName)
			return result, exactNextDone, err
		}
		// The pod failed or went after the start. What it recorded, while it
		// can still be read, is the outcome; anything less is unresolved.
		result, recordErr := p.completeExact(ctx, podName)
		if errors.Is(recordErr, errExactAnswerUnread) {
			// Closed, not unresolved: the outcome is recorded, and only the
			// answer is missing.
			return runtime.ProcessResult{}, exactNextDone, recordErr
		}
		if _, interrupted := runtime.InterruptionOf(recordErr); interrupted {
			// Closed, and the step's error is the interruption that stopped
			// its command (stoppedWithItsPod).
			return runtime.ProcessResult{}, exactNextDone, recordErr
		}
		if recordErr != nil {
			logger.Error("exact-step-unresolved", recordErr, lager.Data{"pod-error": err.Error()})
			unresolved := unresolvedKeeping(recordErr, "following the started step job's pod: %v (%v)", err, recordErr)
			return runtime.ProcessResult{}, exactNextDone, keepingInterruption(unresolved, err)
		}
		return result, exactNextDone, nil
	}
	logs.drain()
	result, err := p.completeExact(ctx, podName)
	return result, exactNextDone, err
}

// completeExact closes the gate and records the outcome of the command in
// the Job's pod, or, with no start, deletes the Job of a command that never
// ran. An undelivered start is closed with its stopped exit, and that exit is
// the step's result (undeliveredStartNote). A resource command's answer is
// handed to the step here, after the outcome is recorded and before anything
// else is said of the step.
func (p *jobProcess) completeExact(ctx context.Context, podName string) (runtime.ProcessResult, error) {
	e := p.exact
	if !e.closeGate() {
		err := fmt.Errorf("the step job's pod %s ended before its exact start was recorded: "+
			"its launcher was never served the step envelope, so the command did not run", podName)
		select {
		case <-e.admitted:
			if e.admitErr != nil {
				err = fmt.Errorf("exact execution admission: %w", e.admitErr)
			}
		default:
		}
		return runtime.ProcessResult{}, p.abandonUnstarted(ctx, err)
	}
	recorded, err := p.recordOutcomeFromPod(ctx, podName)
	if err != nil {
		return runtime.ProcessResult{}, err
	}
	exit := recorded.exit
	if interruption := p.interruptedNotStopped(ctx, recorded.pod); interruption != nil {
		// Recorded, and reported as what it was: no answer, no outputs and no
		// exit status are the step's (stoppedWithItsPod).
		return runtime.ProcessResult{}, interruption
	}
	if recorded.undelivered && p.processIO.Stderr != nil {
		fmt.Fprintf(p.processIO.Stderr, undeliveredStartNote, exit)
	}
	nodeName := recorded.pod.Spec.NodeName
	if err := p.exposeExactAnswer(ctx, nodeName, exit); err != nil {
		return runtime.ProcessResult{}, err
	}
	if p.storageBackend != nil && p.container != nil {
		recordCtx, cancelRecord := context.WithTimeout(context.WithoutCancel(ctx), outputRecordBudget)
		defer cancelRecord()
		p.storageBackend.RecordOutputs(recordCtx, p.container.handle, p.container.stepDirectory(), nodeName, p.container.volumes, p.container.containerSpec)
	}
	p.container.SetProperty(exitStatusPropertyName, strconv.Itoa(exit))
	return runtime.ProcessResult{ExitStatus: exit}, nil
}

// interruptedNotStopped is the interruption a step reports for a started
// command that ended with its pod (stoppedWithItsPod), or nil. A step that is
// itself being stopped -- aborted or timed out -- reports its own stop: the
// signal the launcher forwarded was this web's.
func (p *jobProcess) interruptedNotStopped(ctx context.Context, pod *corev1.Pod) error {
	if p.stopping || ctx.Err() != nil {
		return nil
	}
	interruption := stoppedWithItsPod(pod)
	if interruption == nil {
		return nil
	}
	if err := noteInterruptionOnJob(ctx, p.clientset, p.config.Namespace, p.jobName, p.exact.jobUID, interruption.Interruption()); err != nil {
		lagerctx.FromContext(ctx).Info("interruption-not-noted-on-step-job", lager.Data{"job": p.jobName, "error": err.Error()})
	}
	return interruption
}

// recordedPodOutcome is an outcome recorded from the pod that started the
// command: the exit the node and the Run now hold, whether it closes an
// undelivered start, and the pod it was read from.
type recordedPodOutcome struct {
	exit        int
	undelivered bool
	pod         *corev1.Pod
}

// recordOutcomeFromPod reads the command's exit off the pod that started it
// and records it at the node through the exec runtime's recordExactOutcome.
func (p *jobProcess) recordOutcomeFromPod(ctx context.Context, podName string) (recordedPodOutcome, error) {
	e := p.exact
	pod, err := p.clientset.CoreV1().Pods(p.config.Namespace).Get(ctx, podName, metav1.GetOptions{})
	if err != nil {
		return recordedPodOutcome{}, fmt.Errorf("%w: reading the step job's pod for its exit: %v", ErrExactOutcomeUnresolved, err)
	}
	if executioncontrol.PodUID(pod.UID) != e.control.exact.podUID {
		return recordedPodOutcome{}, fmt.Errorf("%w: pod %s is not the pod the start names", ErrExactOutcomeUnresolved, podName)
	}
	exit, undelivered, err := jobPodExit(pod)
	if errors.Is(err, errMainNotTerminated) {
		return recordedPodOutcome{}, fmt.Errorf("%w: pod %s has no terminated status for its command", ErrExactOutcomeUnresolved, podName)
	}
	if err != nil {
		return recordedPodOutcome{}, err
	}
	if err := e.control.finishExactCommand(ctx, executioncontrol.ExitOutcome{ExitCode: exit}, executioncontrol.AcknowledgementFinish); err != nil {
		return recordedPodOutcome{}, err
	}
	return recordedPodOutcome{exit: exit, undelivered: undelivered, pod: pod}, nil
}

// errExactAnswerUnread is an exact resource command whose outcome is
// recorded, at the node and in the Run, and whose answer could not be read
// from the answer directory: the node's artifact daemon did not serve it for
// as long as exposeExactAnswer asks, or the step directory is gone (the
// reaper and the sweeper drop it after the build). The outcome stands and
// nothing is run again; the step errors, neither failed nor unresolved,
// exactly as the exec runtime's step does when the journaled answer of a
// recorded outcome cannot be read from its Pod
// (process_outcome_recovery.go: exposeJournaledAnswer). No exit status is
// left on the container for it, so nothing answers for the step from one.
//
// Nothing reads the answer again for this step: it has errored, and its build
// with it. Only a Run that comes back to the same container before that is
// saved -- a web that restarts in between -- resumes the Job, finds the
// ledger's outcome and reads the answer directory once more
// (reportLedgerOutcome).
var errExactAnswerUnread = errors.New("the resource command's outcome is recorded, and its answer could not be read")

// How long, and how often, an exact resource command's answer is asked for
// before its step errors. Variables so specs need not wait them out.
var (
	exactAnswerReadBudget     = 30 * time.Second
	exactAnswerReadBackoff    = 250 * time.Millisecond
	exactAnswerReadBackoffCap = 4 * time.Second
)

// exposeExactAnswer hands the step the answer of an exact resource command
// whose outcome the node and the Run now hold: only a successful command's,
// nothing for a task, and nothing for a step that was stopped (answerWanted).
// It is called once on each path that reports an outcome, after the outcome is
// recorded, so a step sees an answer exactly once, whole, and never one the
// ledger has no outcome for.
//
// The outcome is durable by now and the read changes nothing, so a read that
// fails is repeated, with backoff, for exactAnswerReadBudget under ctx: one
// artifact daemon restart must not error a step whose command succeeded. An
// answer directory that answered and holds no answer (errAnswerAbsent) is not
// asked again. The cause is kept as text: it may carry a budget's deadline,
// which is not the step's timeout (unresolvedLedgerError).
func (p *jobProcess) exposeExactAnswer(ctx context.Context, nodeName string, exit int) error {
	if !p.answerWanted(exit) {
		return nil
	}
	deadline := time.Now().Add(exactAnswerReadBudget)
	delay := exactAnswerReadBackoff
	for {
		answer, err := p.readAnswer(ctx, nodeName)
		if err == nil {
			if err := p.writeAnswer(answer); err != nil {
				return fmt.Errorf("%w: %v", errExactAnswerUnread, err)
			}
			return nil
		}
		if errors.Is(err, errAnswerAbsent) || time.Now().Add(delay).After(deadline) {
			return fmt.Errorf("%w: %v", errExactAnswerUnread, err)
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("%w: %v (%v)", errExactAnswerUnread, err, ctx.Err())
		case <-time.After(delay):
		}
		delay = min(2*delay, exactAnswerReadBackoffCap)
	}
}

// answerWanted reports whether the step is to be handed the answer of a
// command that exited with exit. A step that was aborted or timed out is
// not: its result is its cancellation whatever its command did
// (cancelledResourceStep), so nothing would read the answer, and the stop's
// budget is not spent asking for it.
func (p *jobProcess) answerWanted(exit int) bool {
	return !p.stopping && p.expectsAnswer(exit)
}

// unresolvedKeeping is ErrExactOutcomeUnresolved with a message. Of cause
// it keeps only why the outcome is unresolved -- errNoLauncherRecord -- as a
// sentinel, and the rest as text: a cause may carry the stop budget's or a
// ledger call's context.DeadlineExceeded, which is not the step's timeout and
// must not read as one (unresolvedLedgerError).
func unresolvedKeeping(cause error, format string, a ...any) error {
	message := fmt.Sprintf(format, a...)
	if errors.Is(cause, errNoLauncherRecord) {
		return fmt.Errorf("%w: %w: %s", ErrExactOutcomeUnresolved, errNoLauncherRecord, message)
	}
	return fmt.Errorf("%w: %s", ErrExactOutcomeUnresolved, message)
}

// keepingInterruption is an unresolved outcome that still says its pod was
// lost. The pod of a started command that went with its node leaves nothing
// to read the outcome from, so the outcome is unresolved; and the step's
// error is an interruption all the same (runtime.InterruptionOf), so the
// build's error names the pod, the node and what took them. Only the
// interruption is kept from followed: anything else may carry a deadline that
// is not the step's (unresolvedKeeping).
func keepingInterruption(unresolved, followed error) error {
	var interruption runtime.InterruptionError
	if !errors.As(followed, &interruption) {
		return unresolved
	}
	return &unresolvedInterruption{unresolved: unresolved, interruption: interruption}
}

// unresolvedInterruption reads as the unresolved outcome and unwraps to both
// it and the interruption.
type unresolvedInterruption struct {
	unresolved   error
	interruption runtime.InterruptionError
}

func (e *unresolvedInterruption) Error() string   { return e.unresolved.Error() }
func (e *unresolvedInterruption) Unwrap() []error { return []error{e.unresolved, e.interruption} }

// stopExactJob stops a started command whose step was aborted or timed out,
// and records how it ended. The exec runtime's order: classify, request the
// stop at the node, interrupt the command, read its exit, record it. The
// interruption is the pod's activeDeadlineSeconds cut to now, which the
// kubelet acts on by ending the pod's containers with their grace and leaves
// the pod -- and its terminated status -- in place; deleting the pod would
// take the witness with it. A command that cannot be shown to have ended is
// unresolved, with the step's own cancellation joined, and its Job is kept.
func (p *jobProcess) stopExactJob(ctx context.Context, podName string) (runtime.ProcessResult, error) {
	e := p.exact
	p.stopping = true
	stopCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), exactJobStopBudget)
	defer cancel()
	unresolved := func(err error) (runtime.ProcessResult, error) {
		err = unresolvedKeeping(err, "stopping the started step job's command: %v", err)
		return runtime.ProcessResult{}, errors.Join(err, ctx.Err())
	}

	client, id := e.control.exact.client, e.control.control.Identity
	classified, err := client.Classify(stopCtx, id)
	if err != nil {
		return unresolved(err)
	}
	switch {
	case classified.Classification == executioncontrol.ClassificationExecuting:
		stop, err := client.RequestStop(stopCtx, id)
		if err != nil {
			return unresolved(err)
		}
		if !stop.Accepted {
			return unresolved(fmt.Errorf("the node did not accept the stop of an execution it classifies %s", stop.Classification))
		}
		if err := stopStepJobPod(stopCtx, p.clientset, p.config.Namespace, podName, types.UID(e.control.exact.podUID)); err != nil {
			return unresolved(err)
		}
		if err := awaitMainTerminated(stopCtx, p.clientset, p.config.Namespace, podName); err != nil {
			return unresolved(err)
		}
	case closedOutcome(classified):
		// It ended, and its outcome was recorded, before the stop.
		result, err := p.reportLedgerOutcome(stopCtx, classified, nil)
		if err != nil {
			return unresolved(err)
		}
		return result, nil
	default:
		return unresolved(fmt.Errorf("the node classifies the execution %s", classified.Classification))
	}
	result, err := p.completeExact(stopCtx, podName)
	if err != nil {
		return unresolved(err)
	}
	return result, nil
}

// reportLedgerOutcome answers with the outcome the node already holds, as
// the exec runtime's reportExactOutcomeWithoutRerunning does: the Run
// retains it, nothing is run or followed. A resource command's answer is
// read from the answer directory on the node the execution was admitted on,
// where the exec runtime reads its journal in the Pod.
//
// pod is the execution's pod when it is still there, nil when it is not. A
// pod that shows its command was stopped with it makes the step's error the
// interruption, as it was for the web that recorded the outcome
// (stoppedWithItsPod); with the pod gone, the note that web left on the Job
// does (interruptionAnnotationKey).
func (p *jobProcess) reportLedgerOutcome(ctx context.Context, classified executioncontrol.ClassifyResult, pod *corev1.Pod) (runtime.ProcessResult, error) {
	control := p.exact.control
	if err := control.retainStartWitness(ctx); err != nil {
		return runtime.ProcessResult{}, err
	}
	if err := control.recordRunWitness(ctx, *classified.Acknowledgement); err != nil {
		return runtime.ProcessResult{}, unresolvedLedgerError(fmt.Errorf("retaining the node's outcome in the Run: %w", err))
	}
	control.exactOutcomeAcknowledged.Store(true)
	if pod != nil {
		if interruption := p.interruptedNotStopped(ctx, pod); interruption != nil {
			return runtime.ProcessResult{}, interruption
		}
	} else if !p.stopping && ctx.Err() == nil {
		if job, err := p.container.stepJob(ctx); err == nil && job.UID == p.exact.jobUID {
			if interruption := recordedInterruption(job, nil); interruption != nil {
				return runtime.ProcessResult{}, interruption
			}
		}
	}
	exit := classified.Acknowledgement.Outcome.ExitCode
	if err := p.exposeExactAnswer(ctx, control.exact.nodeName, exit); err != nil {
		return runtime.ProcessResult{}, err
	}
	p.container.SetProperty(exitStatusPropertyName, strconv.Itoa(exit))
	return runtime.ProcessResult{ExitStatus: exit}, nil
}

// reportOutcomeWithoutPod reports the outcome of a resumed Job whose pod is
// gone, when the ledger holds it. On the job runtime every finished step's
// pod is terminal, so the pod garbage collector or the loss of its node takes
// it, and a web that resumes the Job after must not make an error of a step
// whose outcome is durably recorded (ADR-0014): the ledger's word needs no
// pod. The answer of a resource command comes with it, from the node's answer
// directory, as on every other path.
//
// It reports only what is proven. The node asked is the one the Run bound
// the execution to before its pod existed (boundExecutionNode: a pinned
// execution's node, or a capture's), and it must still be that node; the
// outcome must be this execution's, recorded on that node for this Job's
// process. With no such node, a node that is gone or replaced, a ledger that does not answer, or
// any classification but a closed outcome, it reports nothing and the Job is
// handled as before: followed if its pod appears, unresolved and kept if not.
func (p *jobProcess) reportOutcomeWithoutPod(ctx context.Context) (runtime.ProcessResult, bool, error) {
	e := p.exact
	if _, err := p.container.findJobPod(ctx); !errors.Is(err, errJobPodNotFound) {
		return runtime.ProcessResult{}, false, nil
	}
	logger := lagerctx.FromContext(ctx).Session("exact-step-job-without-pod", lager.Data{"job": p.jobName, "job-uid": string(e.jobUID)})
	control := e.control.control
	pinned := boundExecutionNode(control)
	if pinned == nil || p.container.outputControls == nil {
		return runtime.ProcessResult{}, false, nil
	}
	node, err := p.clientset.CoreV1().Nodes().Get(ctx, pinned.Name, metav1.GetOptions{})
	if err != nil || string(node.UID) != string(pinned.UID) {
		logger.Info("node-is-not-the-one-admitted-on", lager.Data{"node": pinned.Name})
		return runtime.ProcessResult{}, false, nil
	}
	client, err := p.container.outputControls.ForNode(ctx, pinned.Name)
	if err != nil {
		logger.Info("node-not-reached", lager.Data{"error": err.Error()})
		return runtime.ProcessResult{}, false, nil
	}
	classified, err := client.Classify(ctx, control.Identity)
	if err != nil || classified.Validate() != nil || classified.Identity != control.Identity || !closedOutcome(classified) {
		logger.Info("no-closed-outcome", lager.Data{"classification": string(classified.Classification)})
		return runtime.ProcessResult{}, false, nil
	}
	outcome := classified.Acknowledgement
	if outcome.NodeUID != pinned.UID || outcome.ProcessIdentity != jobProcessIdentity(e.jobUID) {
		logger.Info("outcome-is-not-this-jobs", lager.Data{"process": string(outcome.ProcessIdentity)})
		return runtime.ProcessResult{}, false, nil
	}
	// The outcome is the step's from here: no launcher is served again.
	e.closeGate()
	e.control.exact = &exactExecution{control: control, client: client, podUID: outcome.PodUID, nodeName: pinned.Name}
	result, err := p.reportLedgerOutcome(ctx, classified, nil)
	return result, true, err
}

// reconcileReattached asks the ledger what became of a Job a web before this
// one made, once its pod is admitted again. It answers done when the step is
// over (its outcome reported, or unresolved); otherwise the Job is followed,
// with the gate open for a never-started command or holding the start for a
// running one.
func (p *jobProcess) reconcileReattached(ctx context.Context, pod *corev1.Pod) (runtime.ProcessResult, bool, error) {
	e := p.exact
	if err := e.awaitAdmission(ctx); err != nil {
		e.closeGate()
		return runtime.ProcessResult{}, true, fmt.Errorf("%w: admitting the resumed step job's pod: %v", ErrExactOutcomeUnresolved, err)
	}
	closed, err := e.resume(ctx)
	if err != nil {
		return runtime.ProcessResult{}, true, fmt.Errorf("%w: resuming step job %s: %v", ErrExactOutcomeUnresolved, e.jobUID, err)
	}
	if closed == nil {
		return runtime.ProcessResult{}, false, nil
	}
	// The gate is shut and its lock released: the Run's witness and the
	// answer are read with nothing held.
	result, err := p.reportLedgerOutcome(ctx, *closed, pod)
	return result, true, err
}

// resume settles the start gate of a Job a web before this one made against
// what the ledger says of its execution, under the gate's lock so no launcher
// is served meanwhile. never_started leaves the gate open; executing adopts
// the node's start, which must be this Job's pod and process; a closed
// outcome shuts the gate and is returned for the step to report. Anything
// else is an error, with the gate shut.
func (e *exactJobExecution) resume(ctx context.Context) (*executioncontrol.ClassifyResult, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	control := e.control
	client, id := control.exact.client, control.control.Identity
	refuse := func(err error) (*executioncontrol.ClassifyResult, error) {
		e.closed = true
		return nil, err
	}

	classified, err := client.Classify(ctx, id)
	if err != nil {
		return refuse(err)
	}
	if err := classified.Validate(); err != nil {
		return refuse(err)
	}
	if classified.Identity != id {
		return refuse(errors.New("classification names a different execution"))
	}
	switch {
	case classified.Classification == executioncontrol.ClassificationNeverStarted:
		return nil, nil
	case classified.Classification == executioncontrol.ClassificationExecuting:
		// The ledger, not memory: its stored start must be this Job's pod
		// and this Job's process identity. It is read, not replayed: after a
		// stop the node refuses the replay, and the command already running
		// is still followed to its outcome. A launcher that asks again is
		// served only on the replay (beforeServe), so after a stop it is not.
		process := jobProcessIdentity(e.jobUID)
		start, err := client.InspectStart(ctx, id)
		if err != nil {
			return refuse(fmt.Errorf("reading the node's start: %w", err))
		}
		if start.PodUID != control.exact.podUID || start.ProcessIdentity != process {
			return refuse(fmt.Errorf("the execution started as %s/%s, not as this Job's pod %s and process %s",
				start.PodUID, start.ProcessIdentity, control.exact.podUID, process))
		}
		if err := e.adoptStart(ctx, start, process); err != nil && !errors.Is(err, ErrStepEnvelopeNotReady) {
			return refuse(err)
		}
		return nil, nil
	case closedOutcome(classified):
		e.closed = true
		return &classified, nil
	default:
		return refuse(fmt.Errorf("the node classifies the execution %s", classified.Classification))
	}
}

// closedOutcome reports whether the ledger holds the execution's outcome.
func closedOutcome(classified executioncontrol.ClassifyResult) bool {
	return classified.Classification.Authoritative() && classified.Acknowledgement != nil && classified.Acknowledgement.Outcome != nil
}

// exactNotReplaceable says why the current Job, whose pod failed before any
// start, may not be replaced; nil when it may. The exec runtime's rules for a
// pause pod: once per step, never under a capture hold, never when the pod's
// own init container failed, never once a start exists -- here the ledger's
// word, not a flag.
func (p *jobProcess) exactNotReplaceable(ctx context.Context) error {
	e := p.exact
	if p.replaced {
		return errors.New("the step's pod has already been replaced once")
	}
	pod, err := p.container.findJobPod(ctx)
	switch {
	case err == nil:
		dead := pod.DeletionTimestamp != nil || pod.Status.Phase == corev1.PodFailed || pod.Status.Phase == corev1.PodSucceeded
		if !dead {
			return fmt.Errorf("pod %s has not died", pod.Name)
		}
		if name, exit, failed := failedInitContainer(pod); failed {
			return fmt.Errorf("pod %s did not die, its init container %q exited %d", pod.Name, name, exit)
		}
	case !errors.Is(err, errJobPodNotFound):
		return err
	}
	if err := p.container.refuseIfCaptureHeld(ctx, "replacing the step job's pod"); err != nil {
		return err
	}
	if e.isAdmitted() {
		classified, err := e.control.exact.client.Classify(ctx, e.control.control.Identity)
		if err != nil {
			return fmt.Errorf("classifying before a replacement: %w", err)
		}
		if classified.Classification != executioncontrol.ClassificationNeverStarted {
			return fmt.Errorf("the node classifies the execution %s", classified.Classification)
		}
	}
	return nil
}

// replaceExactJob replaces a Job whose pod died before any start with a new
// one. The replacement is spent whether or not it is made.
func (p *jobProcess) replaceExactJob(ctx context.Context, why error) error {
	p.replaced = true
	lagerctx.FromContext(ctx).Info("replacing-exact-step-job", lager.Data{"job": p.jobName, "why": why.Error()})
	if p.processIO.Stderr != nil {
		fmt.Fprintf(p.processIO.Stderr, "the step's pod was lost before its command started (%v): replacing it once\n", why)
	}
	if err := p.deleteExactJob(ctx); err != nil {
		return fmt.Errorf("replacing the step job: %w", err)
	}
	if err := p.startExactJob(ctx); err != nil {
		return fmt.Errorf("replacing the step job: %w", err)
	}
	return nil
}

// canRelocateExact reports whether the pod may move: its execution is pinned
// to a node the Run can move it off, the pod has never been bound, its
// admission has not happened (so no start can have), and no move was
// refused before.
func (p *jobProcess) canRelocateExact(pod *corev1.Pod) bool {
	e := p.exact
	return p.container.relocate != nil && e != nil && e.control.control != nil && e.control.control.Node != nil &&
		pod.Spec.NodeName == "" && !p.relocationSpent && !e.recordedStart() && !e.isAdmitted()
}

// relocateExactJob moves an exact execution whose pod could not be scheduled
// on the node it was admitted on. The proof the command never ran is the gate:
// the admission still waiting for a bound pod is ended first, so no start
// can be recorded, then the Job goes and the Run admits the execution
// elsewhere. A refused move puts the Job back where it was and spends the
// relocations, as the exec runtime does with its pause pod.
func (p *jobProcess) relocateExactJob(ctx context.Context) error {
	e := p.exact
	logger := lagerctx.FromContext(ctx).Session("relocate-exact-step-job", lager.Data{"job": p.jobName})
	if admitted := e.stopAdmission(); admitted {
		// Bound and admitted after all: it is not one to move. Its gate
		// serves as before.
		logger.Info("not-relocating-admitted-pod")
		p.relocationSpent = true
		return nil
	}
	if e.closeGate() {
		// Not admitted, so not started: a start here means the gate's
		// rule was broken, and the Job is not moved.
		return fmt.Errorf("%w: step job %s holds a start though its pod was never admitted", ErrExactOutcomeUnresolved, e.jobUID)
	}
	from := e.control.control.Node.Name
	if err := p.deleteExactJob(ctx); err != nil {
		return fmt.Errorf("relocating the step job: %w", err)
	}
	spec, err := p.container.relocate(ctx, p.relocatedFrom)
	if err != nil {
		logger.Info("relocation-refused", lager.Data{"error": err.Error()})
		p.relocationSpent = true
		if err := p.startExactJob(ctx); err != nil {
			return fmt.Errorf("recreating step job %s after a refused relocation: %w", p.jobName, err)
		}
		return nil
	}
	p.relocatedFrom = append(p.relocatedFrom, from)
	p.container.containerSpec = spec
	if err := p.startExactJob(ctx); err != nil {
		return fmt.Errorf("creating step job %s on node %s: %w", p.jobName, spec.ExecutionControl.Node.Name, err)
	}
	logger.Info("relocated", lager.Data{"from": from, "to": spec.ExecutionControl.Node.Name})
	if p.processIO.Stderr != nil {
		fmt.Fprintf(p.processIO.Stderr, "pod could not be scheduled on node %s: moved the step to node %s\n",
			from, spec.ExecutionControl.Node.Name)
	}
	return nil
}

// deleteExactJob deletes the current Job, by its UID, and waits for it and
// its pod to be gone, so the name is free for the next.
func (p *jobProcess) deleteExactJob(ctx context.Context) error {
	uid := p.exact.jobUID
	if err := deleteStepJob(ctx, p.clientset, p.config.Namespace, p.jobName, uid); err != nil {
		return err
	}
	deadline := time.Now().Add(time.Minute)
	for {
		job, err := p.clientset.BatchV1().Jobs(p.config.Namespace).Get(ctx, p.jobName, metav1.GetOptions{})
		jobGone := apierrors.IsNotFound(err) || (err == nil && job.UID != uid)
		if err != nil && !apierrors.IsNotFound(err) {
			return fmt.Errorf("waiting for step job %s to go: %w", p.jobName, err)
		}
		_, err = findPodOfJob(ctx, p.clientset, p.config.Namespace, p.jobName, uid)
		podGone := errors.Is(err, errJobPodNotFound)
		if jobGone && podGone {
			p.container.mu.Lock()
			p.container.jobPodName, p.container.jobUID = "", ""
			p.container.mu.Unlock()
			return nil
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("step job %s (job gone: %v, pod gone: %v) is still present a minute after its deletion", p.jobName, jobGone, podGone)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(250 * time.Millisecond):
		}
	}
}

// abandonUnstarted is the end of a step whose gate shut with no start this
// web knows of. That proves nothing once the pod was admitted: the node may
// have committed a start whose answer never reached this web. Its command is
// not running and never will -- the gate is shut, so it refuses every
// launcher retry, and the launcher runs nothing without its envelope -- but
// the node holds an executing start that only the pod can close: once the
// launcher gives up it leaves its never-received record, and a Run's recovery
// closes the start as stopped from it (jobPodExit). So the node is asked
// first, and the Job is deleted only on its never_started; any other answer,
// or none, keeps the Job, and with it that witness, and leaves the outcome
// unresolved.
func (p *jobProcess) abandonUnstarted(ctx context.Context, err error) error {
	e := p.exact
	if e.isAdmitted() {
		checkCtx, cancel := detachedLedgerContext(ctx)
		defer cancel()
		classified, classifyErr := e.control.exact.client.Classify(checkCtx, e.control.control.Identity)
		if classifyErr == nil && classified.Classification != executioncontrol.ClassificationNeverStarted {
			classifyErr = fmt.Errorf("the node classifies the execution %s", classified.Classification)
		}
		if classifyErr != nil {
			lagerctx.FromContext(ctx).Info("keeping-exact-step-job-the-node-may-have-started", lager.Data{"why": classifyErr.Error()})
			unresolved := fmt.Errorf("%w: no start this web knows of, and %v; the step job is kept (%v)", ErrExactOutcomeUnresolved, classifyErr, err)
			return errors.Join(unresolved, ctx.Err())
		}
	}
	return p.abandonExactJob(ctx, err)
}

// abandonExactJob deletes the Job of a command that never ran and returns
// err. Called only with the gate shut and no start in it, and, once the pod
// was admitted, the node's word that there is none (abandonUnstarted).
func (p *jobProcess) abandonExactJob(ctx context.Context, err error) error {
	cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()
	if deleteErr := deleteStepJob(cleanupCtx, p.clientset, p.config.Namespace, p.jobName, p.exact.jobUID); deleteErr != nil {
		lagerctx.FromContext(ctx).Error("failed-to-delete-unstarted-exact-step-job", deleteErr)
	}
	return err
}

// exactLogs is one Job's log follow.
type exactLogs struct {
	cancel   context.CancelFunc
	done     chan struct{}
	follow   logFollow
	drainLog func(logFollow)
}

func (logs *exactLogs) abandon() {
	logs.cancel()
	<-logs.done
}

// drain lets a follow end on its own once main terminated, then appends what
// it did not deliver from one plain read of the finished log, as Wait does.
func (logs *exactLogs) drain() {
	select {
	case <-logs.done:
	case <-time.After(5 * time.Second):
		logs.cancel()
		<-logs.done
	}
	logs.drainLog(logs.follow)
	logs.cancel()
}

func (p *jobProcess) followExactLogs(ctx context.Context, podName string) (*exactLogs, error) {
	sidecarWriters, err := p.sidecarLogWriters()
	if err != nil {
		return nil, err
	}
	logWriter := p.commandLogWriter()
	logCtx, cancel := context.WithCancel(ctx)
	logs := &exactLogs{cancel: cancel, done: make(chan struct{})}
	logs.drainLog = func(follow logFollow) {
		if logWriter == nil {
			return
		}
		completeContainerLog(ctx, p.clientset, p.config.Namespace, podName, mainContainerName, logWriter, p.processIO.Stderr, follow)
	}
	go func() {
		defer close(logs.done)
		logs.follow = p.streamLogs(logCtx, podName, logWriter, sidecarWriters)
	}()
	return logs, nil
}

// stopStepJobPod ends the command in a step Job's pod without deleting the
// pod: its activeDeadlineSeconds, which may only be set or lowered, is cut to
// what the pod has already run, so the kubelet ends its containers with
// their termination grace -- the launcher forwards SIGTERM to the command and
// writes its record -- and the pod stays, Failed, with main's terminated
// status. The patch is refused unless the pod is still the one of uid.
func stopStepJobPod(ctx context.Context, clientset kubernetes.Interface, namespace, podName string, uid types.UID) error {
	pod, err := clientset.CoreV1().Pods(namespace).Get(ctx, podName, metav1.GetOptions{})
	if err != nil {
		return fmt.Errorf("reading the step job's pod to stop it: %w", err)
	}
	if pod.UID != uid {
		return fmt.Errorf("%w: pod %s is not the pod the start names", output.ErrInvalidIdentity, podName)
	}
	if _, _, err := jobPodExit(pod); !errors.Is(err, errMainNotTerminated) {
		return nil
	}
	started := pod.CreationTimestamp.Time
	if pod.Status.StartTime != nil {
		started = pod.Status.StartTime.Time
	}
	// At least 1, the least the API accepts: a start time ahead of this
	// web's clock would otherwise make it zero or negative.
	deadline := max(int64(time.Since(started)/time.Second)+1, 1)
	if current := pod.Spec.ActiveDeadlineSeconds; current != nil && *current <= deadline {
		return nil
	}
	patch := fmt.Sprintf(`[{"op":"test","path":"/metadata/uid","value":%q},{"op":"add","path":"/spec/activeDeadlineSeconds","value":%d}]`, uid, deadline)
	if _, err := clientset.CoreV1().Pods(namespace).Patch(ctx, podName, types.JSONPatchType, []byte(patch), metav1.PatchOptions{}); err != nil {
		return fmt.Errorf("cutting the step job's pod deadline: %w", err)
	}
	return nil
}

// awaitMainTerminated waits for the command in a step Job's pod to end.
func awaitMainTerminated(ctx context.Context, clientset kubernetes.Interface, namespace, podName string) error {
	watcher := NewPodWatcher(clientset, namespace, podName)
	defer watcher.Stop()
	for {
		pod, err := watcher.Next(ctx)
		if err != nil {
			return fmt.Errorf("waiting for the stopped command to end: %w", err)
		}
		if _, _, err := jobPodExit(pod); !errors.Is(err, errMainNotTerminated) {
			return nil
		}
	}
}
