package runtime

import (
	"errors"
	"fmt"
)

// ErrExactOutcomeUnresolved is in the chain of the error of an exact
// execution that started and whose outcome nobody can prove. It is not a
// failure and not an interruption: the command may have run to its end, and
// may still be running. The step ends on it, and the web then decides, from
// what Kubernetes and the execution's node say, whether the execution is
// lost (ADR-0017).
var ErrExactOutcomeUnresolved = errors.New("jetbridge: the exact execution's outcome is unresolved")

// ExecutionPods is what Kubernetes says of the pods of one exact execution,
// asked when the execution's outcome is unresolved.
type ExecutionPods struct {
	// Dead is true when no pod that could be running the execution's command
	// is alive: the pod its start names is terminal or has left the API, or,
	// for an execution with no start, every pod of its step is. It is what
	// ADR-0015 counts as known dead. A pod that is being removed and has not
	// gone is not dead, and a Node object that is gone proves nothing here.
	Dead bool
	// Taken is true when a pod that is not dead is being taken from the
	// step: it is being deleted, or carries a sign of an eviction, a
	// preemption or its node's shutdown. A pod that is neither dead nor
	// taken is simply running, and nothing here says it was lost.
	Taken bool
	// NodeGone is true when the node the execution was admitted on no longer
	// exists as that node: its Node object is gone, or the name now belongs
	// to another. The ledger that would hold the execution's outcome went
	// with it.
	NodeGone bool
	// Interruption is what the pod was lost with, as far as its last state
	// or its absence shows. CommandStarted is the caller's to set.
	Interruption Interruption
}

// RecordedOutcomeError is the error of a step that is run again over an exact
// execution whose outcome its Run has already recorded, on a node that is
// gone or cannot be asked. It is not an interruption and not an unresolved
// outcome: the command ended, and how it ended is known and is not replaced
// by the loss of the node it ran on. A step that needs nothing more of the
// node than the exit ends by it (a task); one that needs what the node held
// (a resource's answer) errors for a reason of its own.
//
// The cause is kept as text: it is the node plane's, and neither its
// deadline nor its not-found is the step's.
type RecordedOutcomeError struct {
	ExitStatus int
	Node       string
	Cause      string
}

func (e *RecordedOutcomeError) Error() string {
	return fmt.Sprintf("the exact execution ended with exit status %d, which its Run recorded, and node %s it ran on can no longer be asked for anything else of it: %s",
		e.ExitStatus, e.Node, e.Cause)
}

// RecordedOutcomeOf reads a recorded outcome out of an error chain.
func RecordedOutcomeOf(err error) (*RecordedOutcomeError, bool) {
	var recorded *RecordedOutcomeError
	if !errors.As(err, &recorded) {
		return nil, false
	}
	return recorded, true
}
