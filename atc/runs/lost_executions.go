package runs

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"time"

	"github.com/concourse/concourse/atc"
	"github.com/concourse/concourse/atc/db"
	"github.com/concourse/concourse/atc/runtime"
	"github.com/concourse/concourse/hangar/executioncontrol"
	"github.com/concourse/concourse/hangar/output"
)

// LostExecutionSource is the cluster and the node plane as the decision that
// an exact execution is lost sees them. Everything in it reads; nothing
// starts, stops or removes anything.
type LostExecutionSource interface {
	ExecutionPods(ctx context.Context, handle, node, nodeUID string, started executioncontrol.PodUID) (runtime.ExecutionPods, error)
	ClassifyExecution(context.Context, string, string, executioncontrol.Identity) (executioncontrol.ClassifyResult, error)
	ExecutionStart(context.Context, string, string, executioncontrol.Identity) (executioncontrol.Acknowledgement, error)
	RecoverExecutionOutcome(context.Context, string, executioncontrol.Acknowledgement) (executioncontrol.ClassifyResult, error)
}

// LostExecutionGrace is how long the web waits, once a build ended on an
// execution with no closure, for the two things that can still change the
// answer: a pod that is being taken to end or leave the API, and the ledger
// of a node that still exists to answer. It is the grace a step's repeat
// gives a lost run's pod (ADR-0015).
const LostExecutionGrace = 2 * time.Minute

// lostExecutionProbeFloor is the least time one ask of Kubernetes or of a
// node is given, when less than that is left of the grace.
const lostExecutionProbeFloor = 10 * time.Second

// LostExecutions decides, for a Run build that ended while an exact
// execution of it had no closure, whether that execution is lost, and closes
// it as lost when it is (ADR-0017). It holds nothing in memory: every answer
// is read from the Run's rows, the cluster and the node, so a web that
// restarted anywhere before the closure is written asks again from the top
// and reaches the same closure.
//
// The rule, for one open execution:
//
//   - Its pod is not known dead (runtime.ExecutionPods.Dead) and nothing is
//     taking it: it is not lost. It stays open, as it was before.
//   - Its pod is being taken and is still not dead when the grace has passed.
//     The ledger of its node, if Kubernetes still shows the node, is asked
//     once: an outcome there is the execution's outcome and is retained, and
//     it is not lost. Otherwise it is closed as lost with the pod not shown
//     dead. Its Run ends saying a lost run may be alive, and nothing is
//     admitted in its place.
//   - Its pod is known dead. Then the ledger of its node is asked. An outcome
//     there is the execution's outcome and is retained: it is not lost. No
//     outcome there, after what the dead pod left was read, is lost. A ledger
//     whose node Kubernetes shows gone is lost. A ledger that does not answer
//     on a node that still exists -- whatever it says instead, the node
//     plane's not-found and its refusal of an identity included, which a node
//     that is there also answers about other things -- is asked again until
//     the grace has passed, and is then lost: the command is dead either way,
//     and an outcome that node delivers later is refused by the closure.
//   - Its node says it never started: it is not lost. Closing a start that
//     never happened is the cancellation worker's, by the node's stop fence.
type LostExecutions struct {
	Conn    db.DbConn
	Factory db.PipelineRunFactory
	Source  LostExecutionSource
	// Grace and Poll default to LostExecutionGrace and one second.
	Grace time.Duration
	Poll  time.Duration
}

// ClosedLostExecutions is what became of a build's open executions.
type ClosedLostExecutions = db.ClosedLostRunExecutions

// CloseLost closes every open execution of the build that is lost, retains
// the outcome of every one whose node still holds it, and says what is left.
// The lost closures it answers are all the build's, read back: a web that
// restarted between two of them answers the earlier one too.
func (s *LostExecutions) CloseLost(ctx context.Context, buildID int) (ClosedLostExecutions, error) {
	var closed ClosedLostExecutions
	if s == nil || s.Conn == nil || s.Factory == nil || s.Source == nil {
		return closed, errors.New("incomplete lost execution handler")
	}
	var open []db.OpenRunExecution
	if err := inTransaction(ctx, s.Conn, func(tx db.Tx) error {
		var err error
		open, err = s.Factory.OpenRunExecutions(ctx, tx, buildID)
		return err
	}); err != nil {
		return closed, err
	}
	for _, execution := range open {
		lost, resolved, err := s.close(ctx, execution)
		if err != nil {
			return closed, err
		}
		switch {
		case lost != nil:
		case resolved:
			closed.Retained++
		default:
			closed.Open++
		}
	}
	err := inTransaction(ctx, s.Conn, func(tx db.Tx) error {
		var err error
		closed.Lost, err = s.Factory.LostRunExecutions(ctx, tx, buildID)
		return err
	})
	return closed, err
}

// close decides one execution. lost is the closure that stands when it was
// closed as lost; resolved is true when it is closed some other way.
func (s *LostExecutions) close(ctx context.Context, e db.OpenRunExecution) (lost *db.LostRunExecution, resolved bool, err error) {
	a := e.Admission
	grace, poll := s.Grace, s.Poll
	if grace == 0 {
		grace = LostExecutionGrace
	}
	if poll == 0 {
		poll = time.Second
	}
	deadline := time.Now().Add(grace)
	wait := func() error {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(poll):
			return nil
		}
	}
	// Every ask of Kubernetes and of the node is given what is left of the
	// grace and no more, so that a request that never answers cannot hold
	// the build past it: it comes back as no answer, which the rule below
	// already has a place for. An ask made as the grace runs out, or after
	// it, still gets a little time of its own. What is decided is recorded
	// under the caller's context, not a probe's.
	probe := func() (context.Context, context.CancelFunc) {
		least := min(grace, lostExecutionProbeFloor)
		return context.WithTimeout(ctx, max(time.Until(deadline), least))
	}
	askLedger := func() (*executioncontrol.Acknowledgement, executioncontrol.Classification, error) {
		asking, done := probe()
		defer done()
		return s.askLedger(asking, e)
	}
	var started executioncontrol.PodUID
	if e.Start != nil {
		started = e.Start.PodUID
	}
	record := func(pods runtime.ExecutionPods, dead bool, ledger string) (*db.LostRunExecution, bool, error) {
		observation := db.LostRunExecution{
			Interruption: atc.BuildInterruption{
				Reason: string(pods.Interruption.Reason), Pod: pods.Interruption.Pod, Node: pods.Interruption.Node,
				CommandStarted: e.Start != nil,
			},
			PodKnownDead: dead,
			Ledger:       ledger,
		}
		var stands *db.LostRunExecution
		err := inTransaction(ctx, s.Conn, func(tx db.Tx) error {
			var err error
			stands, err = s.Factory.RecordLostRunExecution(ctx, tx, a.BuildID, a.PlanID, observation)
			return err
		})
		// A nil closure with no error is an outcome retained meanwhile.
		return stands, err == nil && stands == nil, err
	}

	for {
		asking, done := probe()
		pods, err := s.Source.ExecutionPods(asking, e.Handle, a.NodeName, a.NodeUID, started)
		done()
		if err != nil {
			// Kubernetes did not answer. Nothing is decided on no answer.
			if time.Now().After(deadline) {
				return nil, false, nil
			}
			if err := wait(); err != nil {
				return nil, false, err
			}
			continue
		}
		if !pods.Dead {
			if !pods.Taken {
				return nil, false, nil
			}
			if time.Now().After(deadline) {
				waited := fmt.Sprintf("the pod had neither ended nor left the API after %s", grace)
				if pods.NodeGone {
					return record(pods, false, "not asked: "+waited)
				}
				// The closure is immutable, and the command may have ended
				// with its outcome on the node while its pod is still being
				// taken and the web never heard. So the ledger is asked,
				// once, before anything is called lost. An outcome there is
				// the execution's and is retained. Anything else leaves it
				// what it was: lost, with its pod not shown dead.
				outcome, answer, err := askLedger()
				switch {
				case err != nil:
					return record(pods, false, fmt.Sprintf("%s, and the ledger on node %s did not answer: %v", waited, a.NodeName, err))
				case outcome != nil:
					if err := s.retain(ctx, e, *outcome); err != nil {
						return nil, false, err
					}
					return nil, true, nil
				default:
					return record(pods, false, fmt.Sprintf("%s; node %s answered %s and holds no outcome", waited, a.NodeName, answer))
				}
			}
			if err := wait(); err != nil {
				return nil, false, err
			}
			continue
		}
		if pods.NodeGone {
			return record(pods, true, "node "+a.NodeName+" is gone, and its ledger with it")
		}

		outcome, answer, err := askLedger()
		switch {
		case err != nil:
			if time.Now().After(deadline) {
				return record(pods, true, fmt.Sprintf("the ledger on node %s did not answer for %s: %v", a.NodeName, grace, err))
			}
			if err := wait(); err != nil {
				return nil, false, err
			}
			continue
		case outcome != nil:
			if err := s.retain(ctx, e, *outcome); err != nil {
				return nil, false, err
			}
			return nil, true, nil
		case answer == executioncontrol.ClassificationNeverStarted:
			return nil, false, nil
		default:
			return record(pods, true, fmt.Sprintf("node %s answered %s and holds no outcome", a.NodeName, answer))
		}
	}
}

// askLedger asks the execution's node what it durably knows, reading what a
// dead pod left where the node holds a start and no outcome. It returns the
// outcome when there is one, and the node's classification otherwise.
func (s *LostExecutions) askLedger(ctx context.Context, e db.OpenRunExecution) (*executioncontrol.Acknowledgement, executioncontrol.Classification, error) {
	a := e.Admission
	classified, err := s.Source.ClassifyExecution(ctx, a.NodeName, a.NodeUID, a.Identity)
	if err != nil {
		return nil, "", err
	}
	if err := classified.Validate(); err != nil {
		return nil, "", err
	}
	if classified.Identity != a.Identity {
		return nil, "", output.ErrInvalidIdentity
	}
	if classified.Classification == executioncontrol.ClassificationExecuting {
		start := e.Start
		if start == nil {
			found, err := s.Source.ExecutionStart(ctx, a.NodeName, a.NodeUID, a.Identity)
			if err != nil && !errors.Is(err, output.ErrNotFound) {
				return nil, "", err
			}
			if err == nil {
				start = &found
			}
		}
		if start != nil {
			recovered, err := recoverCancellationOutcome(ctx, s.Source, a.NodeName, start, classified)
			if err != nil && !errors.Is(err, output.ErrUnresolved) {
				return nil, "", err
			}
			if err == nil {
				classified = recovered
			}
		}
	}
	if classified.Classification.Authoritative() && classified.Acknowledgement != nil && classified.Acknowledgement.Outcome != nil {
		return classified.Acknowledgement, classified.Classification, nil
	}
	return nil, classified.Classification, nil
}

// retain keeps the node's outcome in the Run, with the node's start when the
// Run had not retained it: the execution is closed by what happened.
func (s *LostExecutions) retain(ctx context.Context, e db.OpenRunExecution, outcome executioncontrol.Acknowledgement) error {
	a := e.Admission
	var start *executioncontrol.Acknowledgement
	if e.Start == nil {
		found, err := s.Source.ExecutionStart(ctx, a.NodeName, a.NodeUID, a.Identity)
		if err != nil {
			return err
		}
		start = &found
	}
	return inTransaction(ctx, s.Conn, func(tx db.Tx) error {
		if start != nil {
			if err := s.Factory.RecordRunExecutionWitness(ctx, tx, a.BuildID, a.PlanID, *start); err != nil {
				return err
			}
		}
		return s.Factory.RecordRunExecutionWitness(ctx, tx, a.BuildID, a.PlanID, outcome)
	})
}

// nodeIsGone is the node plane's answer, to a step that is being run again
// and asks for its node, that the node no longer exists or that its name now
// belongs to another node. It ends that step and decides nothing more: the
// node plane answers the same two errors about other things, so whether the
// execution is lost is decided only by what Kubernetes shows
// (LostExecutions).
func nodeIsGone(err error) bool {
	return errors.Is(err, output.ErrNotFound) || errors.Is(err, output.ErrInvalidIdentity)
}

// nodeNotAsked is a request that reached no answer: the connection was
// refused, there was no route, or nothing came back in time. A refusal is an
// answer and is not one of these, whatever it refuses.
func nodeNotAsked(err error) bool {
	var transport *url.Error
	return errors.As(err, &transport)
}

// askNode asks the node plane for an execution's control, and asks again,
// every poll, while the ask reached no answer -- the connection was refused,
// there was no route, nothing came back in time, the TLS handshake failed --
// until the grace has passed. An upgrade restarts the web and every artifact
// daemon at once, so a plan run again can ask a node whose daemon is not
// listening yet, and one refused connection is not the loss of the node.
// Asking again is safe: the node's Admit reconciles an admission it did not
// answer, and a grant is a local signature. Any answer, a 503 or a refusal
// included, and a node that is gone end the asking at once, and the last
// answer is what the step meets. A step whose context ends while it waits
// ends by its context, the node's last answer kept as text. Grace and poll
// default to LostExecutionGrace and one second.
func askNode(ctx context.Context, grace, poll time.Duration, ask func() (*runtime.ExecutionControl, error)) (*runtime.ExecutionControl, error) {
	if grace == 0 {
		grace = LostExecutionGrace
	}
	if poll == 0 {
		poll = time.Second
	}
	deadline := time.Now().Add(grace)
	for {
		control, err := ask()
		if !nodeNotAsked(err) || time.Now().After(deadline) {
			return control, err
		}
		select {
		case <-ctx.Done():
			return nil, fmt.Errorf("%w; the node had not answered: %v", ctx.Err(), err)
		case <-time.After(poll):
		}
	}
}
