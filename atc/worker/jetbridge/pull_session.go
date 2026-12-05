package jetbridge

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/concourse/concourse/hangar/executioncontrol"
	"github.com/concourse/concourse/hangar/output"
)

const (
	// pullPollGrace is how long a delivery waits for the pod to ask this web
	// for its credential, and pullPollFresh how recently a pod must have
	// asked to count as asking: a producer asks every few seconds from the
	// moment its command starts, at whichever web its request is balanced to.
	pullPollGrace = 30 * time.Second
	pullPollFresh = 10 * time.Second
	// pullAcknowledgementWait is how long a delivery keeps its offer open for
	// the pod to take, stage and acknowledge. A producer that is asking takes
	// the offer within its next poll and acknowledges within seconds.
	pullAcknowledgementWait = time.Minute
)

// PullCredentialTransport delivers a Run's credential to an exact execution's
// step Job pod, which has no exec: the pod's command asks the web for it
// (RunCredentialHandler) and this meets the request in the web's rendezvous.
//
// It binds the delivery to the retained start as ExecBoundSession does. The
// node is the start's, by UID; its ledger holds the execution as executing
// under that very start; the pod is the start's, on that node, owned by the
// step Job the start names; main is running and never restarted; the pod is
// held to the session lifetime before a byte is offered; and all of it is
// checked again after the pod acknowledges, so readiness is refused if the
// pod was replaced meanwhile.
type PullCredentialTransport struct {
	source      *OutputSource
	credentials *RunCredentials

	// pollGrace, pollFresh and acknowledgementWait replace the constants
	// above when set. Only a test sets them.
	pollGrace, pollFresh, acknowledgementWait time.Duration
}

// NewPullCredentialTransport delivers through credentials, which must be the
// rendezvous this web's RunCredentialHandler serves.
func NewPullCredentialTransport(source *OutputSource, credentials *RunCredentials) (*PullCredentialTransport, error) {
	if source == nil || credentials == nil {
		return nil, errors.New("the pull credential transport needs an output source and a rendezvous")
	}
	return &PullCredentialTransport{source: source, credentials: credentials}, nil
}

// DeliverCredential returns nil only when the start's pod took the
// credential, acknowledged having staged it, and was still the start's pod
// afterwards. Nothing is patched and no byte is offered until the pod has
// asked this web. No error it returns carries the credential.
func (t *PullCredentialTransport) DeliverCredential(ctx context.Context, node string, start executioncontrol.Acknowledgement, runID int, lifetime time.Duration, credential []byte) error {
	if lifetime <= 0 || runID < 1 || len(credential) == 0 {
		return output.ErrIncomplete
	}
	if err := start.Validate(); err != nil {
		return err
	}
	if start.Kind != executioncontrol.AcknowledgementStart {
		return output.ErrInvalidIdentity
	}
	job, ok := stepJobOfIdentity(start.ProcessIdentity)
	if !ok {
		return fmt.Errorf("%w: a Run credential is pulled only by a step Job's pod, and this start names none", output.ErrInvalidIdentity)
	}
	s := t.source
	_, classified, err := s.executingJobStart(ctx, node, start)
	if err != nil {
		return err
	}
	if classified.Classification != executioncontrol.ClassificationExecuting {
		return fmt.Errorf("%w: session execution is not running", output.ErrConflict)
	}
	pod, err := s.startedJobPod(ctx, node, start, job)
	if err != nil {
		return err
	}
	containerID, err := liveSessionContainer(pod)
	if err != nil {
		return err
	}

	// A pod that asks is running a command that pulls. One that never asks
	// would hold the offer to its end, so it is given nothing.
	switch err := t.credentials.awaitPoll(ctx, pod.UID, durationOr(t.pollFresh, pullPollFresh), durationOr(t.pollGrace, pullPollGrace)); {
	case errors.Is(err, errPodNeverAsked):
		return fmt.Errorf("%w: pod %s did not ask this web for its Run credential within %s: "+
			"its worker image predates the pull handoff, or it cannot reach the web, or its requests reached only other web replicas",
			output.ErrUnresolved, pod.Name, durationOr(t.pollGrace, pullPollGrace))
	case err != nil:
		return err
	}
	// The wait may have been most of the grace: judge the pod as it is now.
	if pod, err = s.startedJobPod(ctx, node, start, job); err != nil {
		return err
	}
	if current, err := liveSessionContainer(pod); err != nil {
		return err
	} else if current != containerID {
		return fmt.Errorf("%w: session container changed", output.ErrConflict)
	}

	pod, seconds, deadline, err := s.installSessionDeadline(ctx, pod, lifetime)
	if err != nil {
		return err
	}
	if err := s.checkBoundSession(ctx, pod.Name, node, start, containerID, seconds, deadline); err != nil {
		return err
	}

	offer, err := t.credentials.offer(pod.UID, runID, credential)
	if err != nil {
		return err
	}
	// Whatever follows, the offer ends here and its copy of the bytes is
	// zeroed: no credential outlives its delivery.
	defer offer.close()
	session, cancel := context.WithDeadline(ctx, deadline)
	defer cancel()
	waiting, cancelWait := context.WithTimeout(session, durationOr(t.acknowledgementWait, pullAcknowledgementWait))
	defer cancelWait()
	if err := offer.awaitAcknowledgement(waiting); err != nil {
		if ctx.Err() == nil && errors.Is(err, context.DeadlineExceeded) {
			return fmt.Errorf("%w: pod %s did not acknowledge its Run credential in time", output.ErrUnresolved, pod.Name)
		}
		return err
	}
	// The pod was served by its token's UID, but readiness is this check's:
	// the same one that ran before the offer, against the pod as it is now.
	// Its verdict is also what the pod's acknowledgement is answered.
	return offer.settle(s.checkBoundSession(session, pod.Name, node, start, containerID, seconds, deadline))
}

func durationOr(set, otherwise time.Duration) time.Duration {
	if set != 0 {
		return set
	}
	return otherwise
}
