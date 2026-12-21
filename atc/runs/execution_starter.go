package runs

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/concourse/concourse/atc"
	"github.com/concourse/concourse/atc/db"
	"github.com/concourse/concourse/atc/hangaroutput"
	"github.com/concourse/concourse/atc/runtime"
	"github.com/concourse/concourse/hangar/executioncontrol"
)

type ExecutionSource interface {
	SelectNode(context.Context, runtime.ContainerSpec) (string, string, error)
	BaseRuntimeControl(context.Context, string, string, executioncontrol.Identity) (*runtime.ExecutionControl, error)
}

// ExecutionStarter supplies the Run gate at the shared worker boundary. Node
// capabilities remain transient and the database retains only attribution.
type ExecutionStarter struct {
	Conn            db.DbConn
	Factory         db.PipelineRunFactory
	Source          ExecutionSource
	Output          *OutputStarter
	inputReadMinter hangaroutput.WarrantMinter
	// Grace and Poll default to LostExecutionGrace and one second.
	Grace time.Duration
	Poll  time.Duration
}

func (s *ExecutionStarter) PrepareContainer(ctx context.Context, owner db.ContainerOwner, metadata db.ContainerMetadata, spec runtime.ContainerSpec) (runtime.ContainerSpec, error) {
	buildID, planID, teamID, isBuild := db.BuildStepContainerIdentity(owner)
	if !isBuild {
		buildID = metadata.BuildID
	}
	var owned, found bool
	var existing db.RunExecutionAdmission
	var closure *db.RunExecutionClosure
	err := s.transaction(ctx, func(tx db.Tx) error {
		_, yes, err := s.Factory.RunExecutionOwner(ctx, tx, buildID)
		owned = yes
		if err != nil || !owned {
			return err
		}
		existing, found, err = s.Factory.RunExecution(ctx, tx, buildID, planID)
		if err != nil || !found {
			return err
		}
		closure, err = s.Factory.RunExecutionClosure(ctx, tx, buildID, planID)
		return err
	})
	if err != nil || !owned {
		return spec, err
	}
	if closure != nil && closure.Lost != nil {
		// The step is being run again, by a web that restarted or by the
		// tracker, and its execution was closed as lost. It is never run
		// again: the step ends by the interruption the closure records,
		// before any node is asked and before any pod is made.
		return spec, LostExecutionError(*closure.Lost)
	}
	if !isBuild || teamID != spec.TeamID || (metadata.BuildID != 0 && metadata.BuildID != buildID) || metadata.Type != spec.Type || s.Source == nil {
		return spec, atc.ErrRunResultsUnavailable
	}
	req := db.RunExecutionRequest{BuildID: buildID, PlanID: planID, Kind: spec.Type}
	if found {
		req.NodeName, req.NodeUID = existing.NodeName, existing.NodeUID
	}
	if spec.ExecutionControl.HasDurableOutputCapture() {
		capture := spec.ExecutionControl.Capture
		req.Capture = capture.Key()
		if !found {
			req.NodeName, req.NodeUID = capture.Node, string(capture.NodeUID)
		}
	} else if !found {
		req.NodeName, req.NodeUID, err = s.Source.SelectNode(ctx, spec)
		if err != nil {
			return spec, err
		}
	}
	var admission db.RunExecutionAdmission
	err = s.transaction(ctx, func(tx db.Tx) error {
		var err error
		admission, _, err = s.Factory.AdmitRunExecution(ctx, tx, req)
		return err
	})
	if err != nil {
		return spec, err
	}
	if spec.ExecutionControl != nil && spec.ExecutionControl.Identity != admission.Identity {
		return spec, errors.New("Run execution control does not match its admission")
	}
	control, err := askNode(ctx, s.Grace, s.Poll, func() (*runtime.ExecutionControl, error) {
		return s.Source.BaseRuntimeControl(ctx, req.NodeName, req.NodeUID, admission.Identity)
	})
	if err != nil {
		if found {
			// A step run again over an execution the Run had already
			// admitted (replayFailure).
			return spec, s.replayFailure(ctx, existing, err)
		}
		return spec, err
	}
	if control == nil {
		return spec, atc.ErrRunResultsUnavailable
	}
	if spec.ExecutionControl.HasDurableOutputCapture() {
		capture := *spec.ExecutionControl.Capture
		if err = control.SelectCapture(capture); err != nil {
			return spec, err
		}
	}
	spec.ExecutionControl = control
	if err = control.Validate(spec); err != nil {
		return spec, err
	}
	// A cancellation may have committed while the node was being contacted.
	return spec, s.CheckStart(ctx, owner, spec)
}

func (s *ExecutionStarter) RecordWitness(ctx context.Context, owner db.ContainerOwner, witness executioncontrol.Acknowledgement) error {
	buildID, planID, _, isBuild := db.BuildStepContainerIdentity(owner)
	if !isBuild {
		return nil
	}
	recorded := false
	err := s.transaction(ctx, func(tx db.Tx) error {
		_, owned, err := s.Factory.RunExecutionOwner(ctx, tx, buildID)
		if err != nil || !owned {
			return err
		}
		if err := s.Factory.RecordRunExecutionWitness(ctx, tx, buildID, planID, witness); err != nil {
			return err
		}
		recorded = true
		return nil
	})
	if err == nil && recorded && witness.Kind == executioncontrol.AcknowledgementStart {
		// Off the start path: the release takes Hangar suffix locks, and
		// contention on them must not delay the command's exec.
		go s.releaseInputReads(context.WithoutCancel(ctx), buildID, planID)
	}
	return err
}

func (s *ExecutionStarter) CheckStart(ctx context.Context, owner db.ContainerOwner, spec runtime.ContainerSpec) error {
	buildID, planID, teamID, isBuild := db.BuildStepContainerIdentity(owner)
	if !isBuild {
		return nil
	}
	return s.transaction(ctx, func(tx db.Tx) error {
		_, owned, err := s.Factory.RunExecutionOwner(ctx, tx, buildID)
		if err != nil || !owned {
			return err
		}
		control := spec.ExecutionControl
		if control == nil || control.Node == nil || teamID != spec.TeamID {
			return atc.ErrRunResultsUnavailable
		}
		req := db.RunExecutionRequest{BuildID: buildID, PlanID: planID, Kind: spec.Type, NodeName: control.Node.Name, NodeUID: string(control.Node.UID)}
		if control.HasDurableOutputCapture() {
			req.Capture = control.Capture.Key()
		}
		admission, _, err := s.Factory.AdmitRunExecution(ctx, tx, req)
		if err != nil {
			return err
		}
		if admission.Identity != control.Identity {
			return atc.ErrRunResultsUnavailable
		}
		return nil
	})
}

func (s *ExecutionStarter) CheckIntercept(ctx context.Context, handle string) error {
	return s.transaction(ctx, func(tx db.Tx) error {
		owned, err := s.Factory.RunExecutionContainer(ctx, tx, handle)
		if err != nil {
			return err
		}
		if owned {
			return fmt.Errorf("%w: Run containers cannot admit an untracked intercepted command", atc.ErrRunResultsUnavailable)
		}
		return nil
	})
}

func (s *ExecutionStarter) transaction(ctx context.Context, f func(db.Tx) error) error {
	if s.Conn == nil || s.Factory == nil {
		return atc.ErrRunResultsUnavailable
	}
	tx, err := s.Conn.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer db.Rollback(tx)
	if err = f(tx); err != nil {
		return err
	}
	return tx.Commit()
}

// replayFailure is the error of a step that is run again over an execution
// the Run had already admitted, when the node plane, asked for that
// execution's node, answered err. It is the one place that says what a node
// that is gone or silent means for such a step, whichever preparation met it
// (PrepareContainer, and PrepareTask for a task with a Run result). A step
// run for the first time, with no admitted execution, never comes here: its
// error is its own.
//
// The execution's closure is read first, and read now: a closure wins over
// anything the node's absence would say.
//
//   - Closed as lost: the interruption the closure records.
//   - Closed by an outcome that failed: that outcome
//     (runtime.RecordedOutcomeError), which is no interruption. A task ends
//     failed by it, as it was recorded.
//   - Closed by an outcome that succeeded: what the step left on its node
//     for the steps after it is gone, and the plan cannot go on from here.
//     The step ends by the loss of the node, saying that its own outcome is
//     recorded (runtime.RecordedOutcomeError in the interruption's chain).
//     Whether the build is an interrupted one is then decided by its
//     executions and not by this step: only a build with an execution
//     closed as lost is finished by an interruption (the engine's finish).
//   - Closed any other way (stopped, or cancelled before it started): an
//     error of the step's own. Its Run was cancelled.
//   - Open, on a node that is gone: the loss of the node. Whether the
//     execution is lost is the build's finish to ask (LostExecutions).
//   - Open, on a node that is there and cannot be asked, under a step whose
//     own context has not ended: the outcome is unresolved, and that is all
//     the step knows. The cause is kept as text: its deadline is not the
//     step's timeout.
//
// Anything else the node plane answered is returned as it is.
func (s *ExecutionStarter) replayFailure(ctx context.Context, admitted db.RunExecutionAdmission, err error) error {
	gone := nodeIsGone(err)
	if !gone && (ctx.Err() != nil || !nodeNotAsked(err)) {
		return err
	}
	var closure *db.RunExecutionClosure
	// The closure is read whatever became of the step's context: a cancelled
	// step that cannot read it ends on what the node plane said.
	detached := context.WithoutCancel(ctx)
	if readErr := s.transaction(detached, func(tx db.Tx) error {
		var err error
		closure, err = s.Factory.RunExecutionClosure(detached, tx, admitted.BuildID, admitted.PlanID)
		return err
	}); readErr != nil {
		return fmt.Errorf("reading the closure of the exact execution admitted on node %s, which could not be asked (%v): %w", admitted.NodeName, err, readErr)
	}
	lostNode := runtime.Interruption{Reason: runtime.InterruptionNodeLost, Node: admitted.NodeName, CommandStarted: true}
	switch {
	case closure == nil && gone:
		return runtime.NewInterruptionError(lostNode,
			fmt.Errorf("the node its exact execution was admitted on is gone: %w", err))
	case closure == nil:
		return fmt.Errorf("%w: node %s, which its exact execution was admitted on, could not be asked: %v",
			runtime.ErrExactOutcomeUnresolved, admitted.NodeName, err)
	case closure.Lost != nil:
		return LostExecutionError(*closure.Lost)
	case closure.Outcome == nil:
		return fmt.Errorf("its exact execution is closed as %s and node %s, which it was admitted on, cannot be asked: %v",
			closure.Classification, admitted.NodeName, err)
	}
	recorded := &runtime.RecordedOutcomeError{ExitStatus: closure.Outcome.ExitCode, Node: admitted.NodeName, Cause: err.Error()}
	if recorded.ExitStatus != 0 {
		return recorded
	}
	return runtime.NewInterruptionError(lostNode, recorded)
}

// LostExecutionError is the error of a step whose exact execution is closed
// as lost: the interruption the closure records. When the execution's pod was
// not shown dead the error also says the lost run may be alive, which keeps
// anything from being run in its place.
func LostExecutionError(lost db.LostRunExecution) error {
	interruption := runtime.Interruption{
		Reason: runtime.InterruptionReason(lost.Interruption.Reason), Pod: lost.Interruption.Pod,
		Node: lost.Interruption.Node, CommandStarted: lost.Interruption.CommandStarted,
	}
	if !lost.PodKnownDead {
		return runtime.NewInterruptionError(interruption, fmt.Errorf(
			"%w: its exact execution is recorded lost, and its pod was not shown to have ended (%s)",
			runtime.ErrEarlierRunMayBeAlive, lost.Ledger))
	}
	return runtime.NewInterruptionError(interruption, fmt.Errorf(
		"its exact execution is recorded lost and is never run again (%s)", lost.Ledger))
}
