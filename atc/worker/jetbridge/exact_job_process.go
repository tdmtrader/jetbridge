package jetbridge

// An exact execution on the job step runtime -- a task, check, get or put --
// and its start gate.
//
// The exec runtime starts an exact command by exec'ing its supervisor after
// the web has recorded the start (process_control.go: beginExactCommand). A
// step Job's pod runs its command from its own spec, so there is no exec to
// put the start in front of. What every launcher does before it runs the
// command is fetch its step envelope, and the command never runs without one.
// So the envelope fetch is the start gate:
//
//	admit (the Job's pod, once bound)  ->  the launcher asks for its envelope
//	  ->  classify  ->  confirm the admitted pod  ->  START RECORD  ->  Run witness
//	    ->  the envelope is served  ->  the command
//	the command  ->  main's terminated status and the launcher's record
//	  ->  OUTCOME RECORD (recordExactOutcome, unchanged)  ->  the result
//
// The web stays the ledger's only writer. The start names the pod the
// TokenReview bound the launcher's token to and the process identity
// job-v1:<step Job UID>; nothing else about the ledger or the Run witness
// differs from the exec runtime's. A launcher that asks again is served only
// on the ledger's idempotent replay of the start it holds for that pod and
// process. Another pod is refused before anything is recorded, and an
// execution the ledger does not classify never_started is never served
// unless it is that replay. Wait shuts the gate before it decides what to do
// with the Job, so a start is never recorded for a Job it deleted.
//
// What happens after the start -- the outcome, a stop, a web restart, a
// replaced or moved pod -- is exact_job_wait.go.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/concourse/concourse/atc/runtime"
	"github.com/concourse/concourse/hangar/executioncontrol"
	"github.com/concourse/concourse/hangar/output"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes"
)

// jobIdentityPrefix starts the process identity an exact start on the job
// runtime names: the step Job's UID, which is one command run once.
const jobIdentityPrefix = executioncontrol.JobProcessIdentityPrefix

// jobProcessIdentity is the process identity of an exact start in the Job
// of this UID.
func jobProcessIdentity(job types.UID) executioncontrol.ProcessIdentity {
	return executioncontrol.ProcessIdentity(jobIdentityPrefix + string(job))
}

// stepJobOfIdentity is the step Job a retained start's process identity
// names, if it names one.
func stepJobOfIdentity(identity executioncontrol.ProcessIdentity) (types.UID, bool) {
	uid, ok := strings.CutPrefix(string(identity), jobIdentityPrefix)
	if !ok || uid == "" {
		return "", false
	}
	return types.UID(uid), true
}

// ErrStepEnvelopeNotReady is a start gate that cannot answer yet: the
// execution is not admitted, or the ledger or the Run did not answer. The
// launcher is told to retry.
var ErrStepEnvelopeNotReady = errors.New("the step envelope is not ready yet")

// exactJobAdmissionWait bounds how long one envelope request waits for the
// execution's admission before the launcher is told to retry.
var exactJobAdmissionWait = 10 * time.Second

// exactJobExecution is the control state of one step Job of an exact
// execution: its admission and its start gate. A replaced or moved Job gets a
// new one. Its admission, witness and outcome are the exec runtime's own
// code, run on an execProcess that never execs anything: it holds the control
// envelope and the node's client, and names the Job's pod.
type exactJobExecution struct {
	container *Container
	control   *execProcess
	// jobUID is the step Job this gate belongs to; its pod's start names it.
	jobUID types.UID
	// reattached is a Job this web found rather than made: a web before it
	// may have started its command, so its Wait asks the ledger first.
	reattached bool

	admitOnce   sync.Once
	admitCancel context.CancelFunc
	admitted    chan struct{}
	admitErr    error

	// mu serializes the start gate: two requests (a launcher retry racing
	// its first, or another pod) never interleave a classify and a start.
	// It also orders the gate against Wait: closed, set under it, means no
	// start is recorded after Wait decided what to do with the Job.
	mu       sync.Mutex
	closed   bool
	started  atomic.Bool
	startAck *executioncontrol.Acknowledgement

	// beforeStart, when set, runs inside the gate (mu held) before the
	// ledger is asked anything. Only a test sets it, to hold the gate open.
	beforeStart func()
}

// errExactJobClosed is a start gate whose Job is done with: its Wait has
// returned, or it was replaced or moved.
var errExactJobClosed = errors.New("the exact step job is over: its envelope is never served")

func newExactJobExecution(c *Container, processID string, spec runtime.ProcessSpec, pio runtime.ProcessIO, job types.UID) *exactJobExecution {
	return &exactJobExecution{
		container: c,
		control:   newExecProcess(processID, "", c.clientset, c.config, c, nil, spec, pio, c.storageBackend),
		jobUID:    job,
		admitted:  make(chan struct{}),
	}
}

// startGate is what the envelope store runs before it serves this Job's
// envelope.
func (e *exactJobExecution) startGate() func(context.Context, *corev1.Pod) error {
	return e.beforeServe
}

// admit admits the execution against the Job's pod as soon as it is bound,
// in the background, exactly as the exec runtime admits its pause pod: the
// same Admit, the same node UID check. Called once the pod exists.
func (e *exactJobExecution) admit(ctx context.Context, podName string) {
	e.admitOnce.Do(func() {
		e.control.podName = podName
		attemptCtx, cancel := context.WithCancel(ctx)
		e.admitCancel = cancel
		go func() {
			e.admitErr = e.control.admitExactExecution(attemptCtx)
			close(e.admitted)
		}()
	})
}

// stopAdmission ends an admission still waiting for its pod to be bound, and
// reports whether it had admitted: a pod that was bound and admitted is not
// one a relocation may move.
func (e *exactJobExecution) stopAdmission() (admitted bool) {
	if e.admitCancel == nil {
		return false
	}
	e.admitCancel()
	<-e.admitted
	return e.admitErr == nil
}

// awaitAdmission waits for the admission to finish and returns its error.
func (e *exactJobExecution) awaitAdmission(ctx context.Context) error {
	select {
	case <-e.admitted:
		return e.admitErr
	case <-ctx.Done():
		return ctx.Err()
	}
}

// isAdmitted reports whether the admission finished and admitted.
func (e *exactJobExecution) isAdmitted() bool {
	select {
	case <-e.admitted:
		return e.admitErr == nil
	default:
		return false
	}
}

// recordedStart reports whether this web holds the execution's start for
// this Job, after which the command may be running and the Job is kept.
func (e *exactJobExecution) recordedStart() bool {
	return e != nil && e.started.Load()
}

// closeGate shuts the start gate and reports whether a start was recorded
// before it shut. A request already inside the gate finishes first; one that
// arrives after is refused. What Wait does with the Job is decided on this
// answer, so a start is never recorded for a Job already deleted.
func (e *exactJobExecution) closeGate() bool {
	if e == nil {
		return false
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	e.closed = true
	return e.started.Load()
}

// beforeServe is the start gate. pod is the pod the launcher's token is bound
// to, read from the API with the UID the TokenReview named. It returns nil
// only once the start is durable at the node and retained by the Run.
func (e *exactJobExecution) beforeServe(ctx context.Context, pod *corev1.Pod) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.closed {
		return errExactJobClosed
	}
	// A pod whose deadline was cut (a stop: stopStepJobPod) or that has
	// failed is ending; a command must not begin in it. This only narrows the
	// window: a stop the node accepted before the pod's deadline is cut is
	// fenced by the ledger itself, which refuses to replay a job-runtime start
	// after a stop (ExecutionLedger.RecordStart), and every retry below is
	// served only on that replay.
	if pod.Spec.ActiveDeadlineSeconds != nil || pod.Status.Phase == corev1.PodFailed {
		return fmt.Errorf("pod %s has been stopped: its envelope is never served", pod.Name)
	}

	wait, cancel := context.WithTimeout(ctx, exactJobAdmissionWait)
	defer cancel()
	select {
	case <-e.admitted:
	case <-wait.Done():
		return fmt.Errorf("%w: the exact execution is not admitted yet", ErrStepEnvelopeNotReady)
	}
	if e.admitErr != nil {
		return fmt.Errorf("the exact execution was not admitted: %w", e.admitErr)
	}
	if e.beforeStart != nil {
		e.beforeStart()
	}
	p := e.control

	process, err := e.processIdentity(pod)
	if err != nil {
		return err
	}

	// This web recorded the start already and the launcher asks again (it
	// lost the answer). The ledger has the last word: only its replay of the
	// same start, for the same pod and process, serves the envelope again --
	// an execution it has since closed refuses the replay -- and nothing is
	// recorded a second time.
	if e.started.Load() {
		if err := e.confirmAdmittedPod(pod); err != nil {
			return err
		}
		replay, err := p.exact.client.RecordStart(ctx, p.control.Identity, p.exact.podUID, process)
		if err != nil {
			if errors.Is(err, output.ErrConflict) {
				return fmt.Errorf("the node no longer answers for this start: %w", err)
			}
			return fmt.Errorf("%w: replaying the exact start: %v", ErrStepEnvelopeNotReady, err)
		}
		if e.startAck == nil || replay != *e.startAck {
			return fmt.Errorf("%w: the node's start is not the one this web recorded", ErrExactOutcomeUnresolved)
		}
		if unretained := p.exact.unretainedStart; unretained != nil {
			if err := p.recordRunWitness(ctx, *unretained); err != nil {
				return fmt.Errorf("%w: retaining the node's exact start in the Run: %v", ErrStepEnvelopeNotReady, err)
			}
			p.exact.unretainedStart = nil
		}
		return nil
	}

	// Classify first, as the exec runtime does: an execution the ledger knows
	// as anything but never_started is not started again. The one exception
	// is a start this web never saw the answer to, which the ledger answers
	// below with the start it already holds, or refuses.
	classified, err := p.exact.client.Classify(ctx, p.control.Identity)
	if err != nil {
		return fmt.Errorf("%w: classifying before serving the envelope: %v", ErrStepEnvelopeNotReady, err)
	}
	if err := classified.Validate(); err != nil {
		return err
	}
	if classified.Identity != p.control.Identity {
		return fmt.Errorf("%w: classification names a different execution", ErrExactOutcomeUnresolved)
	}
	switch classified.Classification {
	case executioncontrol.ClassificationNeverStarted:
		if p.container.checkStart != nil {
			if err := p.container.checkStart(ctx); err != nil {
				return err
			}
		}
	case executioncontrol.ClassificationExecuting:
		// The node committed a start whose answer this web never saw: only
		// the ledger's idempotent replay of it, by the same pod and process.
	default:
		return fmt.Errorf("execution %s is %s: its envelope is never served", p.control.Identity.ExecutionID, classified.Classification)
	}

	if err := e.confirmAdmittedPod(pod); err != nil {
		return err
	}

	start, err := p.exact.client.RecordStart(ctx, p.control.Identity, p.exact.podUID, process)
	if err != nil {
		if errors.Is(err, output.ErrConflict) {
			return fmt.Errorf("the node refused the exact start: %w", err)
		}
		// The answer may have been lost after the node committed it; the
		// launcher's retry is the ledger's replay.
		return fmt.Errorf("%w: recording the exact start: %v", ErrStepEnvelopeNotReady, err)
	}
	if err := e.adoptStart(ctx, start, process); err != nil {
		return err
	}
	return nil
}

// adoptStart takes the node's start for this Job's pod as this web's: the Job
// is kept from here whatever happens to the step, and the command is not
// served until the Run retains the start. Called with mu held.
func (e *exactJobExecution) adoptStart(ctx context.Context, start executioncontrol.Acknowledgement, process executioncontrol.ProcessIdentity) error {
	p := e.control
	if err := start.Validate(); err != nil {
		return err
	}
	if start.Kind != executioncontrol.AcknowledgementStart || start.Identity != p.control.Identity ||
		start.PodUID != p.exact.podUID || start.ProcessIdentity != process {
		return fmt.Errorf("%w: the node's start does not name this pod and process", ErrExactOutcomeUnresolved)
	}
	p.control.MarkStarted()
	e.startAck = &start
	e.started.Store(true)
	if err := p.recordRunWitness(ctx, start); err != nil {
		// The command does not run until the Run holds its start. The
		// launcher's retry replays the start and retains it again; an
		// outcome is never recorded before it is.
		p.exact.unretainedStart = &start
		return fmt.Errorf("%w: retaining the node's exact start in the Run: %v", ErrStepEnvelopeNotReady, err)
	}
	p.exact.unretainedStart = nil
	return nil
}

// confirmAdmittedPod is the job runtime's confirmAdmittedPod: the pod asking
// is the one admission read when it was bound, on the node it was admitted
// on. Any other pod -- a second pod of this Job, a pod of an earlier Job of
// the same name -- is refused before anything is recorded.
func (e *exactJobExecution) confirmAdmittedPod(pod *corev1.Pod) error {
	p := e.control
	if executioncontrol.PodUID(pod.UID) != p.exact.podUID {
		return fmt.Errorf("pod %s (%s) is not the pod %s the exact execution was admitted with",
			pod.Name, pod.UID, p.exact.podUID)
	}
	if pod.Spec.NodeName != p.exact.nodeName {
		return fmt.Errorf("pod %s is on node %q, not node %q where the exact execution was admitted",
			pod.Name, pod.Spec.NodeName, p.exact.nodeName)
	}
	return nil
}

// processIdentity is job-v1:<step Job UID>, from the Job that owns the pod,
// which must be this gate's Job.
func (e *exactJobExecution) processIdentity(pod *corev1.Pod) (executioncontrol.ProcessIdentity, error) {
	owner := controllingJob(pod)
	if owner == "" || e.jobUID == "" || owner != e.jobUID {
		return "", fmt.Errorf("pod %s is not owned by the step job %s", pod.Name, e.jobUID)
	}
	return jobProcessIdentity(e.jobUID), nil
}

// controllingJob is the UID of the step Job that controls the pod, or "".
func controllingJob(pod *corev1.Pod) types.UID {
	for _, reference := range pod.OwnerReferences {
		if reference.Kind == "Job" && reference.APIVersion == "batch/v1" && reference.Controller != nil && *reference.Controller {
			return reference.UID
		}
	}
	return ""
}

// launcherExitRecord is the part of the launcher's termination message the
// web reads: the exit it reports for the command.
type launcherExitRecord struct {
	Exit *int `json:"exit"`
	// EnvelopeNeverReceived is a launcher that exited without its envelope,
	// so without running the command.
	EnvelopeNeverReceived bool `json:"envelope_never_received"`
	// StoppedBy is the first termination signal the launcher forwarded to
	// the command before it collected the command's exit, or 0: none was
	// forwarded, or the launcher predates the field.
	StoppedBy int `json:"stopped_by"`
}

// stoppedCommandExit is the exit recorded for a command the launcher told to
// stop: never 0.
//
// A stop on the job runtime is the pod's termination signal, which the
// launcher forwards and the command may trap. One that then exits 0 has an
// exit no different from a command that finished, and its outcome would be a
// successful finish: the capture coordinator would seal the outputs of a step
// that was stopped. Whether the stop or the finish came first is known only
// inside the pod, so the launcher says it (stopped_by: it delivered the
// signal before it collected the exit), in the record that outlives the web
// and that both recorders of an outcome read -- the step's Wait and a Run's
// recovery -- so they record the same thing. Such a command's exit is recorded
// as 128 plus that signal, the exit of a command the signal ended. A non-zero
// exit is the command's own and is kept. The rule is fail-closed: a command
// that finished in the instant before the signal reached it, and was not yet
// reaped, is recorded as stopped; it was being stopped, and its outputs are
// discarded rather than published.
//
// It applies to any termination signal the pod was sent, a stop this web
// asked for or not (an eviction, a node drain): the command was told to end
// early either way.
//
// The exec runtime needs no such evidence for a resource command, which its
// stop ends with SIGKILL (137). Its task supervisor sends SIGTERM, then
// SIGKILL two seconds later, and journals the command's own status, so a task
// that traps SIGTERM and exits 0 inside those two seconds is recorded there
// as a success; that is not copied here.
//
// A launcher that predates the field never says a command was stopped, and
// its exit 0 is recorded as before.
func stoppedCommandExit(exit, stoppedBy int) int {
	if stoppedBy != 0 && exit == 0 {
		return 128 + stoppedBy
	}
	return exit
}

// maxSignal bounds the signal a launcher's record may name.
const maxSignal = 64

// undeliveredStartNote is what the step's stderr is told when its start was
// closed as stopped because its launcher never received the step envelope, so
// its command never ran.
//
// The step's result is then the stopped exit the node and the Run hold
// (exactStoppedExit: 143 for a task, 130 for a resource command), with no
// error, whichever web reports it. That is the one rule every reporter can
// keep: the ledger's outcome is an exit and nothing more, so a web that
// resumes the Job after the outcome was recorded has that exit alone to
// report, and so has any web once the pod, whose launcher record is the only
// thing that says the command never ran, is gone. The web that reads that
// record -- the one that closes the start -- says so here, on stderr; the
// result is the same without it. The exec runtime reports a closed
// undelivered start the same way, as the journal's stopped exit.
const undeliveredStartNote = "the command never ran: its step envelope was never delivered to the launcher, and its start was closed as stopped (exit %d)\n"

// errMainNotTerminated is a step Job's pod whose command has not ended.
var errMainNotTerminated = errors.New("the step job's command has not terminated")

// errNoLauncherRecord is a main that terminated with no launcher record: the
// launcher was killed with its command (the cgroup's OOM group kill, the
// kubelet's SIGKILL past the termination grace) or the node lost the status.
// The command may have run to any point, and nothing in the pod says how it
// ended. It is the exec runtime's supervisor that died with its command, and
// it is left exactly as exec leaves that one: unresolved, never run again,
// never failed (supervisor.go: the exact supervisor's refusal to relaunch a
// claimed start with no exit, and process_outcome_recovery.go: the outcome
// read that answers unresolved for it). A Run's cancellation over it stays
// pending; nothing here closes it.
var errNoLauncherRecord = errors.New("the step job's pod has no launcher record of the command's exit")

// jobPodExit is the exact outcome of the command in a step Job's pod: main's
// terminated status, corroborated by the record the launcher writes once the
// command has exited or could not be run. A main that terminated without
// that record (the launcher killed, out of memory, the node lost) or with a
// record that disagrees proves nothing, and the outcome stays unresolved.
//
// The exit is main's and the record's, except for a command the launcher had
// told to stop, which is never recorded as a success (stoppedCommandExit).
//
// A record saying the envelope was never received is an undelivered start:
// the node may hold the start, and the command never ran, because the
// launcher runs nothing without its envelope and has exited. It is closed as
// the exec runtime closes one, as stopped with that runtime's own stopped
// exit for the pod's kind (exactStoppedExit: 143 for a task, 130 for a
// resource command, which is the pod with an answer directory), whatever the
// launcher's own code was (125 when it gave up or was refused, 128 plus the
// signal that ended its fetch).
// Where exec claims the journal's start in the Pod so a late delivery never
// runs, here the fence is the launcher's exit -- main never restarts, and the
// Job's backoffLimit 0 makes no second pod -- and, once the outcome is
// recorded, the ledger's refusal to replay the start. undelivered says so:
// the outcome is the stopped exit, which is the step's result
// (undeliveredStartNote).
func jobPodExit(pod *corev1.Pod) (exit int, undelivered bool, err error) {
	terminated := mainTerminated(pod)
	if terminated == nil {
		return 0, false, errMainNotTerminated
	}
	var record launcherExitRecord
	if err := json.Unmarshal([]byte(terminated.Message), &record); err != nil || record.Exit == nil {
		return 0, false, fmt.Errorf("%w: %w: pod %s terminated with exit %d (reason %q)",
			ErrExactOutcomeUnresolved, errNoLauncherRecord, pod.Name, terminated.ExitCode, terminated.Reason)
	}
	if *record.Exit != int(terminated.ExitCode) {
		return 0, false, fmt.Errorf("%w: pod %s terminated with exit %d and its launcher recorded exit %d",
			ErrExactOutcomeUnresolved, pod.Name, terminated.ExitCode, *record.Exit)
	}
	if record.StoppedBy < 0 || record.StoppedBy > maxSignal {
		return 0, false, fmt.Errorf("%w: pod %s's launcher record names signal %d as the one that stopped its command",
			ErrExactOutcomeUnresolved, pod.Name, record.StoppedBy)
	}
	if record.EnvelopeNeverReceived {
		return exactStoppedExit(stepJobPodAnswers(pod)), true, nil
	}
	return stoppedCommandExit(*record.Exit, record.StoppedBy), false, nil
}

// mainTerminated is the terminated status of the command's container in a
// step Job's pod, or nil while it has none.
func mainTerminated(pod *corev1.Pod) *corev1.ContainerStateTerminated {
	for _, status := range pod.Status.ContainerStatuses {
		if status.Name == mainContainerName {
			return status.State.Terminated
		}
	}
	return nil
}

// stoppedWithItsPod is the interruption of a started exact command that
// Kubernetes ended with its pod: a node shutdown, an eviction, a preemption,
// a deletion. It is nil for a command that ended by itself and for one that
// never ran.
//
// Two things are true of such a command, and neither is given up for the
// other. Its outcome is proven -- the launcher's record outlived it -- so it
// is recorded at the node and in the Run, as the exit of a command that was
// stopped (stoppedCommandExit), and the execution is closed. And its step did
// not fail by itself: the pod was taken, which every other step reports as an
// interruption (ADR-0015), so the step's error is the interruption and its
// build ends errored with that as the cause, not failed with an exit of 143.
// An exact execution is never repeated in place (prepareRepeat), so the
// interruption is for whatever reruns the Run.
//
// Which came first, the command's own end or the pod's, is known only inside
// the pod, and the launcher's record says it: stopped_by is the signal it
// forwarded before it collected the exit. Without it the command ended by
// itself, and its exit is its result even if the pod was taken afterwards: an
// exact command runs at most once, so a finish that happened is not thrown
// away for an interruption nothing can repeat.
//
// With it the command was killed, whatever it then exited with, and the pod
// is read as any pod whose command was killed is read
// (interruptionReasonForKilledCommand): by its lifecycle state, whatever
// phase it reports. A command that trapped the signal and exited 0 leaves its
// pod Succeeded, and one that exited 3 leaves an exit that is no signal's;
// neither phase nor exit code says it was told to stop, and stopped_by does.
// So a signalled command that then failed by its own code is an interruption
// too: nothing tells a handler that exits 3 from a failure that happened to
// follow the signal, and the rule that records such a command as stopped
// (stoppedCommandExit) reports it as stopped. A stop with no sign on the pod
// of what took it is the deadline a web cut (stopExactJob, a Run's
// cancellation) or one nobody can name, and reports the recorded exit.
//
// A web that resumes the Job while its pod is still there reads the same
// record and says the same (reportLedgerOutcome). The interruption is also
// written on the Job when it is first established (interruptionAnnotationKey),
// so a web that resumes the Job after its pod is gone still says it.
func stoppedWithItsPod(pod *corev1.Pod) runtime.InterruptionError {
	terminated := mainTerminated(pod)
	if terminated == nil {
		return nil
	}
	var record launcherExitRecord
	if err := json.Unmarshal([]byte(terminated.Message), &record); err != nil || record.Exit == nil {
		return nil
	}
	if record.EnvelopeNeverReceived || record.StoppedBy == 0 {
		return nil
	}
	reason, ok := interruptionReasonForKilledCommand(pod)
	if !ok {
		return nil
	}
	return runtime.NewInterruptionError(runtime.Interruption{
		Reason: reason, Pod: pod.Name, Node: pod.Spec.NodeName, CommandStarted: true,
	}, fmt.Errorf("pod interrupted: %s", reason))
}

// interruptionAnnotationKey is, on an exact execution's step Job, the
// interruption that stopped its command (stoppedWithItsPod), as JSON. The pod
// is what shows the interruption and the pod may go; the Job is kept for as
// long as its build runs, so the fact is written where it lasts.
const interruptionAnnotationKey = "concourse.ci/interruption"

// recordedInterruption is the interruption that stopped the command of an
// exact execution's step Job, or nil: what its pod shows while the pod is
// there, else what a web wrote on the Job when the pod showed it.
func recordedInterruption(job *batchv1.Job, pod *corev1.Pod) runtime.InterruptionError {
	if pod != nil {
		if interruption := stoppedWithItsPod(pod); interruption != nil {
			return interruption
		}
	}
	if job == nil {
		return nil
	}
	var interruption runtime.Interruption
	if err := json.Unmarshal([]byte(job.Annotations[interruptionAnnotationKey]), &interruption); err != nil || interruption.Reason == "" {
		return nil
	}
	return runtime.NewInterruptionError(interruption, errors.New("recorded on the step Job when its pod was taken"))
}

// noteInterruptionOnJob writes the interruption on the step Job of uid, for a
// web that resumes it after its pod is gone. Best effort: the step's result
// is the same whether or not this lands, and a later web then has the
// recorded exit alone, as before the note existed.
func noteInterruptionOnJob(ctx context.Context, clientset kubernetes.Interface, namespace, name string, uid types.UID, interruption runtime.Interruption) error {
	value, err := json.Marshal(interruption)
	if err != nil {
		return err
	}
	noteCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	job, err := clientset.BatchV1().Jobs(namespace).Get(noteCtx, name, metav1.GetOptions{})
	if err != nil {
		return err
	}
	if job.UID != uid {
		return fmt.Errorf("step job %s is no longer the Job of this execution", name)
	}
	if job.Annotations[interruptionAnnotationKey] != "" {
		return nil
	}
	op := fmt.Sprintf(`{"op":"add","path":"/metadata/annotations/%s","value":%q}`,
		strings.ReplaceAll(interruptionAnnotationKey, "/", "~1"), string(value))
	if job.Annotations == nil {
		op = fmt.Sprintf(`{"op":"add","path":"/metadata/annotations","value":{%q:%q}}`, interruptionAnnotationKey, string(value))
	}
	patch := fmt.Sprintf(`[{"op":"test","path":"/metadata/uid","value":%q},%s]`, uid, op)
	_, err = clientset.BatchV1().Jobs(namespace).Patch(noteCtx, name, types.JSONPatchType, []byte(patch), metav1.PatchOptions{})
	return err
}
