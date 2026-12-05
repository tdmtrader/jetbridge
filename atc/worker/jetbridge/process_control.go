package jetbridge

// The exact-execution half of execProcess.
//
// One ordering runs through all of it, and it is the whole point of the phase:
//
//	admit  ->  hold  ->  START RECORD  ->  the command
//	the command  ->  OUTCOME RECORD  ->  durable acknowledgement  ->  the result
//
// Every arrow is a durable write that happens before the thing on its right,
// and none of them is a Pod phase, a container status or an in-memory value. A
// ProcessResult that reached the engine before the daemon acknowledged the
// outcome would be a terminal answer the ledger cannot corroborate. The durable
// outcome must precede every terminal result exposed to the engine.
//
// What it must never do is run the command twice. From exact process start
// onward recovery may query, attach and report -- and may not re-invoke. The
// in-pod supervisor enforces its half (a recorded start with no outcome exits
// unresolved rather than relaunching); this file enforces the ATC's, by
// classifying rather than retrying whenever the transport lost an answer.

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"net"
	"net/url"
	"syscall"
	"time"

	"code.cloudfoundry.org/lager/v3"
	"code.cloudfoundry.org/lager/v3/lagerctx"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/concourse/concourse/atc/runtime"
	"github.com/concourse/concourse/hangar/executioncontrol"
)

// OutputControlResolver produces the control client for the node an execution
// landed on.
//
// An execution's truth lives on exactly one node's ledger, and which node that
// is is decided by the scheduler after the ATC has composed the Pod. So the
// client cannot be built at construction time and cannot be shared between
// executions.
type OutputControlResolver interface {
	ForNode(ctx context.Context, nodeName string) (OutputControl, error)
}

// ErrExactOutcomeUnresolved is a producer that started and whose outcome nobody
// can prove.
//
// It is deliberately not a failure. A failure is a command that ran and lost; a
// step may be failed on one, cleanup may proceed and the source may be
// released. This is a command whose fate is unknown, and every one of those
// actions would be a decision taken on an inference. Inability to prove
// success becomes a typed unresolved or lost outcome and cannot authorize
// capture.
var ErrExactOutcomeUnresolved = errors.New("jetbridge: the exact execution's outcome is unresolved")

// errExactReconcile means start admission is closed. Recovery may read the
// original supervisor or the ledger; it must not send another launch command.
var errExactReconcile = errors.New("jetbridge: the exact execution requires reconciliation")

// exactExecution is one controlled execution's live control state.
type exactExecution struct {
	control  *runtime.ExecutionControl
	client   OutputControl
	podUID   executioncontrol.PodUID
	nodeName string

	// unretainedStart is the node's recorded start while the Run has not
	// retained it. The node answers for a start only until an outcome exists,
	// so no outcome is recorded while this is set: a Run that lost its start
	// could never close the execution it admitted.
	unretainedStart *executioncontrol.Acknowledgement
}

// startWitnessError is a start the node committed and the Run could not
// retain. The command is still owed its delivery and its stop; the error is
// surfaced once both have happened. It unwraps to the unresolved outcome it
// is, never to the witness budget's deadline.
type startWitnessError struct{ err error }

func (e *startWitnessError) Error() string {
	return "retaining the node's exact start in the Run: " + e.err.Error()
}

func (e *startWitnessError) Unwrap() error { return unresolvedLedgerError(e.err) }

// exactLedgerBudget bounds a ledger or Run witness call made after the
// command's start, when the step's own context may already be cancelled: the
// node is owed the question whether or not anyone is still waiting for the
// step. A variable only so specs need not wait it out.
var exactLedgerBudget = 30 * time.Second

// unresolvedLedgerError is every failure raised under that budget.
//
// The budget's deadline is not the step's timeout, and the steps read a
// context.DeadlineExceeded in their error as one: a ledger that stalled past
// it would fail the step, and a failed step is a decision taken on an outcome
// nobody proved. So the cause is flattened into the typed unresolved outcome
// it is, and keeps only its text. A cancelled or timed-out step's own context
// error is joined by Wait, from the step's context, never carried through here.
func unresolvedLedgerError(err error) error {
	if err == nil {
		return nil
	}
	var flattened *unresolvedOutcomeError
	if errors.As(err, &flattened) && flattened == err {
		return err
	}
	message := err.Error()
	if !errors.Is(err, ErrExactOutcomeUnresolved) {
		message = ErrExactOutcomeUnresolved.Error() + ": " + message
	}
	return &unresolvedOutcomeError{message: message}
}

// unresolvedOutcomeError is ErrExactOutcomeUnresolved with its cause as text.
type unresolvedOutcomeError struct{ message string }

func (e *unresolvedOutcomeError) Error() string { return e.message }
func (e *unresolvedOutcomeError) Unwrap() error { return ErrExactOutcomeUnresolved }

func detachedLedgerContext(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.WithoutCancel(ctx), exactLedgerBudget)
}

// admitWhenScheduled admits the exact identity as soon as the scheduler has
// bound the Pod, and returns a function that joins the attempt.
//
// It races the capture control init deliberately. The init container runs when
// the kubelet starts the Pod and the ATC can admit as soon as the Pod is bound;
// there is no ordering between those two events, so the init RETRIES while the
// daemon says the execution is not admitted, and this admits as early as it
// possibly can. Making the ATC wait for Running instead would put the admission
// after the init container it is waiting for.
//
// The returned function joins whichever attempt is current: a relocation
// (process_relocation.go) stops the attempt watching the pod it deletes and
// starts another for the pod it creates in its place.
func (p *execProcess) admitWhenScheduled(ctx context.Context) func() error {
	if p.control == nil {
		return func() error { return nil }
	}
	p.startAdmission(ctx)

	return func() error {
		select {
		case err := <-p.admission.done:
			return err
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

// admissionAttempt is one admitExactExecution running in the background.
type admissionAttempt struct {
	cancel context.CancelFunc
	done   chan error
}

func (p *execProcess) startAdmission(ctx context.Context) {
	attemptCtx, cancel := context.WithCancel(ctx)
	attempt := &admissionAttempt{cancel: cancel, done: make(chan error, 1)}
	go func() { attempt.done <- p.admitExactExecution(attemptCtx) }()
	p.admission = attempt
}

// stopAdmission ends the current attempt and waits for it, so that nothing
// reads the execution's control while a relocation replaces it. It reports
// whether the attempt had already admitted: a pod that was bound and admitted
// is not one a relocation may move.
func (p *execProcess) stopAdmission() (admitted bool) {
	if p.admission == nil {
		return false
	}
	p.admission.cancel()
	err := <-p.admission.done
	if err == nil {
		// Put the answer back for the join.
		p.admission.done <- nil
		return true
	}
	return false
}

// admitDialBudget is how long an admission keeps dialling a node's artifact
// daemon that is not accepting connections -- restarting, as a rollout or a
// crash restarts it. Variables so that a spec need not wait minutes.
var (
	admitDialBudget     = 2 * time.Minute
	admitDialBackoff    = 250 * time.Millisecond
	admitDialBackoffCap = 5 * time.Second
)

func (p *execProcess) admitExactExecution(ctx context.Context) error {
	pod, err := p.awaitScheduledPod(ctx)
	if err != nil {
		return err
	}

	client, err := p.outputControls.ForNode(ctx, pod.Spec.NodeName)
	if err != nil {
		return fmt.Errorf("reaching the output plane on node %s: %w", pod.Spec.NodeName, err)
	}

	// The node UID, not the node NAME. A name can be reused for new hardware,
	// and a ledger sequence is only meaningful alongside the node that issued
	// it -- so the daemon is configured with its own UID from the Downward API
	// and refuses an envelope that names a different one. The ATC reads it off
	// the Node object rather than assuming the name is the identity.
	node, err := p.clientset.CoreV1().Nodes().Get(ctx, pod.Spec.NodeName, metav1.GetOptions{})
	if err != nil {
		return fmt.Errorf("reading the UID of node %s: %w", pod.Spec.NodeName, err)
	}
	if pinned := p.control.Node; pinned != nil && (pinned.Name != node.Name || string(pinned.UID) != string(node.UID)) {
		return fmt.Errorf("%w: execution was scheduled on a different node incarnation", ErrExactOutcomeUnresolved)
	}

	// The envelope names no Pod, and the ATC could not honestly put one here
	// even though it happens to have read one: an admission precedes the Pod
	// by construction. The Pod UID this process holds below is for the START
	// record and for comparing against the hold the init container took.
	envelope := executioncontrol.Envelope{
		ProtocolVersion: executioncontrol.ProtocolVersion,
		Identity:        p.control.Identity,
		NodeUID:         executioncontrol.NodeUID(node.UID),
		Capability:      p.control.Capability,
	}
	if err := admitThroughRestart(ctx, client, envelope, pod.Spec.NodeName); err != nil {
		return fmt.Errorf("admitting the exact execution: %w", err)
	}

	p.exact = &exactExecution{
		control:  p.control,
		client:   client,
		podUID:   executioncontrol.PodUID(pod.UID),
		nodeName: pod.Spec.NodeName,
	}

	return nil
}

// admitThroughRestart admits, dialling again while the node's daemon accepts
// no connection, for admitDialBudget under the step's context.
//
// Repeating an admission is safe: the daemon's ledger answers the same
// identity at the same fence with the admission it already has and changes
// nothing (ExecutionLedger.Admit), and each attempt mints its own warrant. Only
// a failure to reach the daemon is retried. An answer -- any status -- is
// final, exactly as before.
func admitThroughRestart(ctx context.Context, client OutputControl,
	envelope executioncontrol.Envelope, node string) error {
	deadline := time.Now().Add(admitDialBudget)
	delay := admitDialBackoff
	for {
		_, err := client.Admit(ctx, envelope)
		if err == nil || !daemonUnreachable(err) {
			return err
		}
		if time.Now().Add(delay).After(deadline) {
			return fmt.Errorf("the artifact daemon on node %s accepted no connection for %s: %w",
				node, admitDialBudget, err)
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("the artifact daemon on node %s accepted no connection before the step ended: %w",
				node, errors.Join(ctx.Err(), err))
		case <-time.After(delay):
		}
		delay = min(2*delay, admitDialBackoffCap)
	}
}

// daemonUnreachable is a failure to get an answer from the daemon at all:
// nothing is listening, the connection was reset or closed before a response
// (a dying daemon accepts and then goes), there is no route to the node, or
// nothing answered within the client's timeout. A daemon's refusal is an
// answer and is never one, and neither is a TLS or certificate failure: that
// is a daemon that answered as someone it should not be.
func daemonUnreachable(err error) bool {
	var refusal *OutputControlRefusal
	if errors.As(err, &refusal) {
		return false
	}
	var (
		unknownAuthority x509.UnknownAuthorityError
		hostname         x509.HostnameError
		invalid          x509.CertificateInvalidError
		verification     *tls.CertificateVerificationError
		header           tls.RecordHeaderError
		alert            tls.AlertError
	)
	if errors.As(err, &unknownAuthority) || errors.As(err, &hostname) || errors.As(err, &invalid) ||
		errors.As(err, &verification) || errors.As(err, &header) || errors.As(err, &alert) {
		return false
	}
	var op *net.OpError
	if errors.As(err, &op) && op.Op == "dial" {
		return true
	}
	// net/http flattens the cause of a Client.Timeout into text, but the
	// url.Error it returns still says it was a timeout.
	var request *url.Error
	if errors.As(err, &request) && request.Timeout() {
		return true
	}
	return errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) ||
		errors.Is(err, syscall.ECONNREFUSED) || errors.Is(err, syscall.ECONNRESET) ||
		errors.Is(err, syscall.EHOSTUNREACH) || errors.Is(err, syscall.ENETUNREACH)
}

// awaitScheduledPod waits for the Pod to be BOUND, not running. The node is
// what the admission needs and the node is decided at binding; waiting for
// Running would wait for the init container that is waiting for this.
func (p *execProcess) awaitScheduledPod(ctx context.Context) (*corev1.Pod, error) {
	ticker := time.NewTicker(200 * time.Millisecond)
	defer ticker.Stop()

	for {
		pod, err := p.clientset.CoreV1().Pods(p.config.Namespace).
			Get(ctx, p.podName, metav1.GetOptions{})
		if err == nil && pod.Spec.NodeName != "" && pod.UID != "" {
			return pod, nil
		}

		select {
		case <-ctx.Done():
			return nil, fmt.Errorf("waiting for pod %s to be scheduled: %w", p.podName, ctx.Err())
		case <-ticker.C:
		}
	}
}

// beginExactCommand is everything that must be durable before the command runs.
//
// The order is the contract. A capture's hold is not revalidated here: the
// control init took it before any other container could start, and a seal
// refuses a marker naming another Pod. The start record is last, immediately
// before the exec, because it is the record that closes start admission.
func (p *execProcess) beginExactCommand(ctx context.Context) error {
	if p.exact == nil {
		return errors.New("the exact execution was never admitted")
	}
	logger := lagerctx.FromContext(ctx).Session("exact-execution", lager.Data{
		"execution": string(p.control.Identity.ExecutionID),
		"pod":       p.podName,
	})

	// Recovery asks first, and asking is what makes it recovery rather than a
	// second run. An execution the ledger already has an outcome for is
	// reported, never re-issued: from exact process start onward the
	// producer command is not executed again. The daemon refuses a second
	// start too -- that is its half -- but a caller that only learned so from
	// a 409 would have had to try, and trying is the thing.
	classified, err := p.exact.client.Classify(ctx, p.control.Identity)
	if err != nil {
		return fmt.Errorf("classifying before launching the command: %w", err)
	}
	if err := classified.Validate(); err != nil {
		return err
	}
	if classified.Identity != p.control.Identity {
		return fmt.Errorf("%w: classification names a different execution", ErrExactOutcomeUnresolved)
	}
	if classified.Classification != executioncontrol.ClassificationNeverStarted {
		logger.Info("reconcile-existing-execution", lager.Data{"classification": string(classified.Classification)})

		return errExactReconcile
	}
	if p.container != nil && p.container.checkStart != nil {
		if err := p.container.checkStart(ctx); err != nil {
			return err
		}
	}

	// A capture needs no step here. The capture control init wrote the
	// node's held marker before any other container could start, and a seal
	// refuses a step directory with no marker naming exactly this Pod.

	if err := p.confirmAdmittedPod(ctx); err != nil {
		return err
	}

	start, err := p.exact.client.RecordStart(ctx, p.control.Identity, p.exact.podUID, p.exactProcessIdentity())
	if err != nil {
		return fmt.Errorf("recording the exact start before launching the command: %w", err)
	}
	// Start admission is now committed. Closing the Run gate cannot retract
	// this start: its original command must be delivered and stopped through
	// the execution's interruption protocol, never abandoned at another gate.
	// That holds when the Run fails to retain the start too -- returning here
	// would leave an executing ledger with no supervisor to write its outcome.
	p.control.MarkStarted()
	if err = p.recordRunWitness(ctx, start); err != nil {
		p.exact.unretainedStart = &start

		return &startWitnessError{err: unresolvedLedgerError(err)}
	}

	return nil
}

// confirmAdmittedPod makes the Pod the start names the Pod the command is sent
// to. Admission read the Pod when it was bound; the readiness watch may since
// have replaced a pause pod that died before Running, and the replacement is a
// new Pod UID. A start naming the dead one could never be recovered or
// interrupted: every reader compares the live Pod against the start. So the
// live Pod is read again here, after the readiness watch and before the start.
// A replacement on another node is refused, because admission named the node;
// a UID other than the one this step's replacement was created with is
// refused, because nothing here knows what runs in it.
func (p *execProcess) confirmAdmittedPod(ctx context.Context) error {
	pod, err := p.clientset.CoreV1().Pods(p.config.Namespace).Get(ctx, p.podName, metav1.GetOptions{})
	if err != nil {
		return fmt.Errorf("reading pod %s before recording the exact start: %w", p.podName, err)
	}
	if pod.Spec.NodeName != p.exact.nodeName {
		return fmt.Errorf("pod %s is on node %q, not node %q where the exact execution was admitted",
			p.podName, pod.Spec.NodeName, p.exact.nodeName)
	}
	live := executioncontrol.PodUID(pod.UID)
	if live == p.exact.podUID {
		return nil
	}
	if p.recreatedPodUID == "" || live != p.recreatedPodUID {
		return fmt.Errorf("pod %s was replaced by something other than this step since the exact execution was admitted", p.podName)
	}
	p.exact.podUID = live

	return nil
}

// retainStartWitness retries retaining a start the Run could not retain at
// launch. It must succeed before any outcome is recorded at the node.
func (p *execProcess) retainStartWitness(ctx context.Context) error {
	if p.exact == nil || p.exact.unretainedStart == nil {
		return nil
	}
	if err := p.recordRunWitness(ctx, *p.exact.unretainedStart); err != nil {
		return unresolvedLedgerError(fmt.Errorf("the Run has not retained the node's start, so "+
			"the outcome stays with the node until it does: %w", err))
	}
	p.exact.unretainedStart = nil

	return nil
}

// exactStopGrace is how long a stopped command has to report its exit before
// its transport is abandoned. A variable only so specs need not wait it out.
var exactStopGrace = 30 * time.Second

// A recorded start commits us to delivering this command once. Cancellation must
// reach its interruption protocol, even before the exec transport opens;
// abandoning delivery would leave an executing ledger with no outcome writer.
// Give the original command a bounded grace period to report its stopped exit,
// then detach if the node is unavailable. Never retry the launch.
func exactCommandContext(ctx context.Context, stop func(context.Context) error) (context.Context, func()) {
	executionCtx, cancelExecution := context.WithCancel(context.WithoutCancel(ctx))
	stopped := make(chan struct{})
	stopCancellation := context.AfterFunc(ctx, func() {
		defer close(stopped)
		stopCtx, cancelStop := context.WithTimeout(context.WithoutCancel(ctx), exactStopGrace)
		defer cancelStop()
		if err := stop(stopCtx); err != nil {
			lagerctx.FromContext(ctx).Error("failed-to-stop-admitted-command", err)
		}
		select {
		case <-executionCtx.Done():
		case <-stopCtx.Done():
			cancelExecution()
		}
	})
	return executionCtx, func() {
		cancelExecution()
		if !stopCancellation() {
			<-stopped
		}
	}
}

// finishExactCommand records the outcome and waits for the daemon to
// acknowledge it, before the caller may expose a ProcessResult. Anything that
// stops it short leaves the outcome unresolved, whatever the cause.
func (p *execProcess) finishExactCommand(ctx context.Context, outcome executioncontrol.ExitOutcome,
	kind executioncontrol.AcknowledgementKind) error {
	return unresolvedLedgerError(p.recordExactOutcome(ctx, outcome, kind))
}

func (p *execProcess) recordExactOutcome(ctx context.Context, outcome executioncontrol.ExitOutcome,
	kind executioncontrol.AcknowledgementKind) error {
	if p.exact == nil {
		return errors.New("the exact execution was never admitted")
	}
	ctx, cancel := detachedLedgerContext(ctx)
	defer cancel()
	if err := p.retainStartWitness(ctx); err != nil {
		return err
	}

	if _, err := p.exact.client.RecordOutcome(ctx, p.control.Identity, kind, outcome); err != nil {
		return fmt.Errorf("recording the exact outcome before exposing a result: %w", err)
	}

	// The acknowledgement, not the write. RecordOutcome returning is this
	// ATC's own knowledge; Observe is the ledger's, read back, and that is
	// what a result may be exposed on.
	observed, err := p.exact.client.Observe(ctx, p.control.Identity, 0)
	if err != nil {
		return fmt.Errorf("observing the durable acknowledgement: %w", err)
	}
	if !observed.Classification.Authoritative() {
		return fmt.Errorf("%w: the daemon classifies this execution as %s after its outcome was "+
			"recorded", ErrExactOutcomeUnresolved, observed.Classification)
	}
	if err = observed.Validate(); err != nil {
		return err
	}
	if observed.Identity != p.control.Identity {
		return ErrExactOutcomeUnresolved
	}
	if err = p.recordRunWitness(ctx, *observed.Acknowledgement); err != nil {
		return err
	}
	p.exactOutcomeAcknowledged.Store(true)

	return nil
}

// reportExactOutcomeWithoutRerunning is the recovery path.
//
// The transport lost its answer, or the supervisor reported that it found a
// recorded start with no outcome. Either way the command may have run, so the
// ATC asks the ledger what is durably known. An executing task may also recover
// its original supervisor's completed exit journal and record that outcome at
// the daemon before returning it. It never reruns the launch script. Missing or
// foreign state stays unresolved, rather than becoming an execution failure.
func (p *execProcess) reportExactOutcomeWithoutRerunning(ctx context.Context) (runtime.ProcessResult, error) {
	if p.exact == nil {
		return runtime.ProcessResult{}, fmt.Errorf("%w: no control client for %s",
			ErrExactOutcomeUnresolved, p.control.Identity.ExecutionID)
	}

	// The step's context may be the thing that ended; the ledger's answer is
	// still owed. Recovery reads it detached and bounded, never re-launching.
	// Its own errors are flattened with %v on purpose: the budget's deadline
	// is not the step's timeout, and task_step reads DeadlineExceeded as one.
	// A cancelled step's own context error is joined by Wait instead.
	stepCtx := ctx
	ctx, cancel := detachedLedgerContext(ctx)
	defer cancel()

	classified, err := p.exact.client.Classify(ctx, p.control.Identity)
	if err != nil {
		return runtime.ProcessResult{}, fmt.Errorf("%w: classifying after a lost answer: %v",
			ErrExactOutcomeUnresolved, err)
	}
	if err := classified.Validate(); err != nil {
		return runtime.ProcessResult{}, fmt.Errorf("%w: invalid classification: %v", ErrExactOutcomeUnresolved, err)
	}
	if classified.Identity != p.control.Identity {
		return runtime.ProcessResult{}, fmt.Errorf("%w: classification names a different execution", ErrExactOutcomeUnresolved)
	}
	if classified.Classification.Authoritative() && classified.Acknowledgement != nil &&
		classified.Acknowledgement.Outcome != nil {
		if err := p.retainStartWitness(ctx); err != nil {
			return runtime.ProcessResult{}, err
		}
		if err := p.recordRunWitness(ctx, *classified.Acknowledgement); err != nil {
			return runtime.ProcessResult{}, unresolvedLedgerError(fmt.Errorf(
				"retaining the node's outcome in the Run: %w", err))
		}
		p.exactOutcomeAcknowledged.Store(true)
		exitCode := classified.Acknowledgement.Outcome.ExitCode
		if err := p.exposeJournaledAnswer(ctx, *classified.Acknowledgement, exitCode); err != nil {
			return runtime.ProcessResult{}, err
		}
		return runtime.ProcessResult{ExitStatus: exitCode}, nil
	}
	if state, resource, journaled := p.exactJournal(); classified.Classification == executioncontrol.ClassificationExecuting && journaled {
		if !resource {
			// A task still running when its web restarted has no exit to
			// read yet. Wait for it under the step's own context, then read
			// the journal under a fresh ledger budget: the wait is as long
			// as the task, and the budget is not.
			p.followJournaledTask(stepCtx, state)
			cancel()
			ctx, cancel = detachedLedgerContext(stepCtx)
			defer cancel()
		}
		outcome, start, err := p.recoverJournaledOutcome(ctx)
		if err != nil {
			return runtime.ProcessResult{}, fmt.Errorf("%w: reading the original journaled outcome: %v", ErrExactOutcomeUnresolved, err)
		}
		if err := p.finishExactCommand(ctx, outcome, executioncontrol.AcknowledgementFinish); err != nil {
			return runtime.ProcessResult{}, fmt.Errorf("%w: retaining recovered journaled outcome: %v", ErrExactOutcomeUnresolved, err)
		}
		// The outcome is now the node's. A resource command's answer is read
		// from the same journal; failing to read it errors the step and
		// leaves the outcome as recorded.
		if err := p.exposeJournaledAnswer(ctx, start, outcome.ExitCode); err != nil {
			return runtime.ProcessResult{}, err
		}
		return runtime.ProcessResult{ExitStatus: outcome.ExitCode}, nil
	}

	return runtime.ProcessResult{}, fmt.Errorf(
		"%w: execution %s is %s. The producer started and no durable outcome exists, so it is "+
			"neither re-executed nor reported as a failure; its source stays held",
		ErrExactOutcomeUnresolved, p.control.Identity.ExecutionID, classified.Classification)
}

func (p *execProcess) recordRunWitness(ctx context.Context, witness executioncontrol.Acknowledgement) error {
	if p.container != nil && p.container.recordWitness != nil {
		if witness.Kind == executioncontrol.AcknowledgementStart {
			// The node already committed this fact. Retaining it is no longer
			// start admission, and task cancellation must not erase its reply.
			var cancel context.CancelFunc
			ctx, cancel = detachedLedgerContext(ctx)
			defer cancel()
		}
		return p.container.recordWitness(ctx, witness)
	}
	return nil
}

// refuseIfCaptureHeld is the hijack and pod-replacement door.
//
// A capture-selected step LOSES post-completion hijack, and a
// capture-held source may not receive a new write-capable mount or a new Pod
// UID. The ATC has no execution identity for a looked-up container,
// so the honest answer is a typed refusal.
func (c *Container) refuseIfCaptureHeld(ctx context.Context, why string) error {
	if !c.config.OutputPlaneEnabled {
		return nil
	}
	if c.captureClass == nil {
		return nil
	}

	// WHICH path is asked matters more than that one is.
	//
	// The step handle is the wrong question for a capture-selected step. Its
	// declared output is mounted from the capture's step directory --
	// `steps/<execution>.capture/<output>` -- which is a SIBLING of
	// `steps/<handle>`, so a classifier asked about the handle correctly
	// answers `unmanaged` and this refusal never fires. Asking about the step
	// directory is what makes the guard load-bearing rather than a call that
	// always says yes.
	//
	// An ordinary step has no capture and the handle is still the right
	// question: its whole workspace is `steps/<handle>`.
	asked := c.stepDirectory()
	if reserved := c.captureStepDirectoryOf(ctx); reserved != "" {
		asked = reserved
	}

	class, err := c.captureClass.CaptureClass(ctx, asked, c.captureNodeName(ctx))
	if err != nil {
		// Fail closed: an unreadable ledger is not an empty one, and the
		// operation being refused is destructive or write-capable in every
		// caller.
		return fmt.Errorf("%s is refused: the output ledger could not be read for %s: %w",
			why, asked, err)
	}
	// Only unmanaged permits it (outputplane.Class.Destructive). A
	// sealed source is still owed its publication, and unavailable -- or an
	// answer this runtime does not know -- is not "probably fine".
	if class != captureClassUnmanaged {
		return fmt.Errorf("%s is refused: the output ledger classifies the source for %s as %q, "+
			"and only an unmanaged source may be touched: a durable output capture holds the "+
			"source until it is released. A capture-enabled task loses post-completion hijack "+
			"and a held incarnation may not receive a new write-capable mount or a new Pod UID",
			why, asked, class)
	}

	return nil
}

// captureStepDirectoryOf is the capture step directory this container's step
// mounted, from whichever of the two places knows it.
//
// The spec knows it on every path that HAS a spec -- pod replacement, the
// producer's own start -- and a looked-up container has none: `LookupContainer`
// builds its Container from a handle and a DB row, with `runtime.ContainerSpec{}`.
// That is the hijack path, and it is the one path the hijack rule is about, so the guard
// there was asking about the handle and being correctly told `unmanaged`.
//
// So the Pod is asked. It is the object that exists for exactly as long as the
// thing being hijacked, and `buildPod` stamped the daemon's own answer on it.
// An unreadable Pod yields "", and the caller then asks about the handle: this
// is not the fail-closed decision, the classifier call after it is, and an
// ordinary step's handle IS the right question.
func (c *Container) captureStepDirectoryOf(ctx context.Context) string {
	if reserved := captureStepDirectory(c.containerSpec); reserved != "" {
		return reserved
	}
	if !c.lookedUp {
		return ""
	}

	// A looked-up container is taken only on the exec step runtime
	// (InterceptRefusal), so its pod is the pause pod of its name.
	pod, err := c.clientset.CoreV1().Pods(c.config.Namespace).Get(ctx, c.podName, metav1.GetOptions{})
	if err != nil {
		return ""
	}

	return pod.Annotations[captureStepAnnotation]
}

// captureNodeName is the node whose ledger answers for this step's source:
// the node its pod is on. "" when the pod does not say, which the classifier
// refuses.
//
// Under the job step runtime the step's pod is not the step: the Job is, and
// its pod may be gone or not yet bound while the Job stands. The node the Run
// bound the execution to before any pod existed then answers. The exec
// runtime asks its pause pod and nothing else.
func (c *Container) captureNodeName(ctx context.Context) string {
	if pod, err := c.stepPod(ctx); err == nil && pod.Spec.NodeName != "" {
		return pod.Spec.NodeName
	}
	if !c.jobRuntime() {
		return ""
	}
	if bound := boundExecutionNode(c.containerSpec.ExecutionControl); bound != nil {
		return bound.Name
	}
	return ""
}

// stepPod reads the pod this container's step runs in: the pause pod of the
// step's name, or under the job step runtime its Job's pod.
func (c *Container) stepPod(ctx context.Context) (*corev1.Pod, error) {
	name, err := c.resolvePodName(ctx)
	if err != nil {
		return nil, err
	}
	return c.clientset.CoreV1().Pods(c.config.Namespace).Get(ctx, name, metav1.GetOptions{})
}

// boundExecutionNode is the node an exact execution was bound to before its
// pod existed, or nil for one the scheduler places: the node the Run pinned
// it to, or the node its capture's step directory is on. An envelope naming
// both names the same node (runtime.ExecutionControl.Validate).
func boundExecutionNode(control *runtime.ExecutionControl) *runtime.ExecutionNode {
	switch {
	case control == nil:
		return nil
	case control.Node != nil:
		return control.Node
	case control.Capture != nil && control.Capture.Node != "":
		return &runtime.ExecutionNode{Name: control.Capture.Node, UID: control.Capture.NodeUID}
	}
	return nil
}

// captureClassifier is a read of the output ledger. It is its own small
// interface, held as its own field, rather than a StorageBackend method: a
// deployment with no output plane never has one, and the assertion "this
// operation asked the ledger" is then about a collaborator a test can supply
// rather than about a whole storage backend it would have to stub.
type captureClassifier interface {
	CaptureClass(ctx context.Context, handle, nodeName string) (string, error)
}

const (
	captureClassHeld      = "held"
	captureClassUnmanaged = "unmanaged"
)

// stopPreservingSource is the whole of source-preserving termination, written
// once.
//
// The order is the contract and it is the reason this is one function rather
// than a flag on the delete path:
//
//	classify  ->  request the stop  ->  observe the acknowledgement  ->  ask
//	whether anything may be destroyed  ->  only then destroy it
//
// Classifying FIRST is what makes the stop safe to issue: an execution that
// never started needs no interrupting, and one that already finished must not
// be interrupted into looking stopped. Observing before asking about cleanup is
// what stops a Pod phase standing in for a witness. And DestructiveCleanupEligible
// has the last word, because the capture extension's own gates hang off it: a
// held source keeps cleanup withheld however finished the process is.
//
// It reports whether the caller may now destroy the Pod. It never destroys
// anything itself, and it never deletes a Pod, an artifact path or a hold as
// part of stopping -- "source-preserving" is the name of the operation.
//
// The sibling `exact_execution_control` track reuses this unchanged for
// executions with no capture extension: nothing below mentions one.
func (p *execProcess) stopPreservingSource(ctx context.Context) (bool, error) {
	if p.exact == nil {
		return false, errors.New("the exact execution was never admitted")
	}
	logger := lagerctx.FromContext(ctx).Session("source-preserving-stop", lager.Data{
		"execution": string(p.control.Identity.ExecutionID),
	})

	classified, err := p.exact.client.Classify(ctx, p.control.Identity)
	if err != nil {
		return false, fmt.Errorf("classifying before interrupting: %w", err)
	}

	// Only an execution that is actually running is interrupted. A stop
	// offered to one that never started, or to one that already has a durable
	// outcome, would be a request the daemon must refuse -- and issuing it
	// anyway is how "accepted" starts meaning "we asked".
	if classified.Classification == executioncontrol.ClassificationExecuting {
		stopped, err := p.exact.client.RequestStop(ctx, p.control.Identity)
		if err != nil {
			return false, fmt.Errorf("requesting a source-preserving stop: %w", err)
		}
		logger.Info("stop-requested", lager.Data{
			"accepted":       stopped.Accepted,
			"classification": string(stopped.Classification),
		})
		if state, resource, journaled := p.exactJournal(); stopped.Accepted && journaled {
			start, err := p.exact.client.RecordStart(ctx, p.control.Identity, p.exact.podUID, p.exactProcessIdentity())
			if err != nil {
				return false, err
			}
			stop := requestSupervisorStop
			if resource {
				stop = requestResourceStop
			}
			if err := stop(ctx, p.clientset, p.executor, p.config.Namespace, p.podName, p.exact.nodeName, state, start); err != nil {
				return false, err
			}
		}
	}

	// The acknowledgement, not the request. Accepted is not an outcome.
	observed, err := p.exact.client.Observe(ctx, p.control.Identity, 0)
	if err != nil {
		return false, fmt.Errorf("observing the stop acknowledgement: %w", err)
	}
	if !observed.Classification.Authoritative() {
		logger.Info("no-durable-acknowledgement", lager.Data{
			"classification": string(observed.Classification),
		})

		return false, nil
	}

	eligible, err := p.exact.client.CleanupEligible(ctx, p.control.Identity)
	if err != nil {
		return false, fmt.Errorf("asking whether cleanup is eligible: %w", err)
	}
	if !eligible.Eligible {
		logger.Info("cleanup-withheld", lager.Data{
			"reason": eligible.WithheldReason,
			"gates":  eligible.OpenExtensionGates,
		})
	}

	return eligible.Eligible, nil
}

// releasesCapturedPod is whether this process gives its pause Pod back once its
// outcome is acknowledged: a capture-selected TASK, run by the step itself.
//
// A capture is one declared output of one finished task, so a task is the only
// producer that selects one. The restriction is still spelled out, because a
// resource command's answer is journaled inside its Pod and recovery reads it
// from there (process_outcome_recovery.go: exposeJournaledAnswer): deleting
// that Pod would lose an answer the ledger cannot give back. A looked-up
// container is a hijack session on somebody else's Pod and never deletes it.
func (p *execProcess) releasesCapturedPod() bool {
	return p.control.HasDurableOutputCapture() && p.supervised() && !p.container.lookedUp
}

// recoverReleasedCapture answers for a capture-selected task whose pause Pod
// is already gone because its acknowledged outcome released it.
//
// Every later Wait on the same execution -- a web that restarted and
// re-attached, a replayed step -- would otherwise wait for a Pod that will not
// come back, and a replacement Pod is a new incarnation the held source may
// not take. The outcome lives on the capture's node, so it is read there and
// reported without re-running anything. It answers recovered=false whenever
// the Pod exists, or the node holds no acknowledged outcome: the ordinary path
// then runs and says what is wrong, exactly as before.
func (p *execProcess) recoverReleasedCapture(ctx context.Context) (runtime.ProcessResult, bool, error) {
	if !p.releasedCaptureAcknowledged(ctx) {
		return runtime.ProcessResult{}, false, nil
	}
	result, err := p.reportExactOutcomeWithoutRerunning(ctx)

	return result, true, err
}

// releasedCaptureAcknowledged binds the execution to its capture node's ledger
// when its Pod is gone and that ledger holds its acknowledged outcome.
func (p *execProcess) releasedCaptureAcknowledged(ctx context.Context) bool {
	if !p.releasesCapturedPod() || p.outputControls == nil {
		return false
	}
	_, err := p.clientset.CoreV1().Pods(p.config.Namespace).Get(ctx, p.podName, metav1.GetOptions{})
	if !apierrors.IsNotFound(err) {
		return false
	}
	node := p.control.Capture.Node
	client, err := p.outputControls.ForNode(ctx, node)
	if err != nil {
		return false
	}
	classified, err := client.Classify(ctx, p.control.Identity)
	if err != nil || classified.Identity != p.control.Identity || !classified.Classification.Authoritative() ||
		classified.Acknowledgement == nil || classified.Acknowledgement.Outcome == nil {
		return false
	}
	p.exact = &exactExecution{control: p.control, client: client, nodeName: node}

	return true
}

// capturedPodDeleteTimeout bounds the graceful delete of a captured execution's
// pause Pod. Its own budget, because the step's context may already be done.
const capturedPodDeleteTimeout = 10 * time.Second

// releaseCapturedPod gives back the pause Pod of a capture-selected execution
// once the node has acknowledged its outcome.
//
// The capture's seal waits until every container of the producing Pod has
// terminated, or the Pod is gone. The pause container sleeps for a day and
// nothing else ends it while the build is running -- the reaper keeps a
// running build's Pods, and the build does not finish until its capture does --
// so without this the seal sits out its deadline and the Run never finishes.
//
// Why here, and why it needs nothing more than the acknowledgement:
//
//   - A captured task has given up post-completion hijack (hangar/CONTEXT.md,
//     "Capture"), so no reader is left for the Pod once its outcome is the
//     node's. The outcome, not the transport's exit: a Pod deleted before the
//     acknowledgement would make an unresolved outcome unrecoverable.
//   - It is NOT gated on DestructiveCleanupEligible, which stays false while
//     the hold is open. A Pod delete destroys no source: the selected output
//     lives in the capture's step directory on the node's hostPath, which the
//     daemon's held marker protects and no Pod deletion touches.
//   - It is GRACEFUL: default DeleteOptions, never a zero grace period, never
//     a force. The pause container's trap exits 0 on SIGTERM; the kubelet's
//     own termination is what the seal then observes.
//
// A Pod already gone is success. A failed delete is logged and the step is not
// failed; the reaper retries it on its next sweep (reaper.go,
// releaseCapturedPods), from the exit-status annotation that only an
// acknowledged outcome writes.
func (p *execProcess) releaseCapturedPod(logger lager.Logger) {
	if !p.releasesCapturedPod() || !p.exactOutcomeAcknowledged.Load() {
		return
	}

	ctx, cancel := context.WithTimeout(context.Background(), capturedPodDeleteTimeout)
	defer cancel()

	err := p.clientset.CoreV1().Pods(p.config.Namespace).Delete(ctx, p.podName, metav1.DeleteOptions{})
	switch {
	case err == nil, apierrors.IsNotFound(err):
		logger.Info("released-captured-pod", lager.Data{"pod": p.podName})
	default:
		logger.Error("failed-to-release-captured-pod", err, lager.Data{"pod": p.podName})
	}
}
