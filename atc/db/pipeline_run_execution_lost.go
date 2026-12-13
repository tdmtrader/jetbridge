package db

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"

	"github.com/concourse/concourse/atc"
	"github.com/concourse/concourse/hangar/executioncontrol"
	"github.com/concourse/concourse/hangar/output"
)

// LostRunExecution is what the web saw when it closed an exact execution as
// lost (ADR-0017): the closure's observation. It is the web's own
// observation of the cluster, never a node's acknowledgement, and it claims
// no outcome.
type LostRunExecution struct {
	// Interruption is what the execution's pod was lost with.
	Interruption atc.BuildInterruption `json:"interruption"`
	// PodKnownDead is true when every pod of the step was terminal or had
	// left the API. False means the pod was being taken and had neither
	// ended nor gone when the web stopped waiting: its command may still be
	// alive, and nothing is run in its place.
	PodKnownDead bool `json:"pod_known_dead"`
	// Ledger is what the node's ledger said, or why it could not be asked.
	Ledger string `json:"ledger"`
}

// ClosedLostRunExecutions is what became of a build's open executions when
// the web asked whether they are lost.
type ClosedLostRunExecutions struct {
	// Lost are the lost closures of the build that stand, in plan order:
	// every one, those a web before this one recorded included. Whether a
	// lost run of the build may be alive is read from all of them.
	Lost []LostRunExecution
	// Open is how many executions still have no closure.
	Open int
	// Retained is how many executions this asking closed by the outcome
	// their node still held. The step that ended over one never saw that
	// outcome; only running the plan again gives it to the step.
	Retained int
}

// OpenRunExecution is an admitted execution of a build with no closure.
type OpenRunExecution struct {
	Admission RunExecutionAdmission
	// Handle is the step's container handle, which every pod of the step
	// carries; empty when the step never made a container.
	Handle string
	// Start is the start the Run retained, nil when it retained none.
	Start *executioncontrol.Acknowledgement
}

// OpenRunExecutions lists the build's executions that have no closure.
func (f *pipelineRunFactory) OpenRunExecutions(ctx context.Context, tx Tx, buildID int) ([]OpenRunExecution, error) {
	rows, err := tx.QueryContext(ctx, `SELECT e.plan_id, coalesce((SELECT c.handle FROM containers c
   WHERE c.build_id=e.build_id AND c.plan_id=e.plan_id ORDER BY c.id DESC LIMIT 1),'')
 FROM pipeline_run_executions e
 LEFT JOIN pipeline_run_execution_closures c USING(execution_id,execution_fence)
 WHERE e.build_id=$1 AND c.execution_id IS NULL ORDER BY e.plan_id`, buildID)
	if err != nil {
		return nil, err
	}
	type step struct {
		plan   atc.PlanID
		handle string
	}
	var steps []step
	for rows.Next() {
		var s step
		if err := rows.Scan(&s.plan, &s.handle); err != nil {
			Close(rows)
			return nil, err
		}
		steps = append(steps, s)
	}
	err = rows.Err()
	Close(rows)
	if err != nil {
		return nil, err
	}
	var open []OpenRunExecution
	for _, s := range steps {
		admission, found, err := f.RunExecution(ctx, tx, buildID, s.plan)
		if err != nil {
			return nil, err
		}
		if !found {
			continue
		}
		start, err := retainedRunExecutionStart(ctx, tx, admission.Identity)
		if err != nil {
			return nil, err
		}
		open = append(open, OpenRunExecution{Admission: admission, Handle: s.handle, Start: start})
	}
	return open, nil
}

// RecordLostRunExecution closes the execution as lost, unless it is closed
// already, and returns the lost closure that stands: nil when the execution
// is closed by an outcome or as never started, which a lost observation never
// replaces. The first lost closure stands too; a second observation of the
// same loss changes nothing.
//
// A capture of the execution that is still pending is left to its deadline,
// which fails it (hangaroutput.Coordinator): the build's finish waits for
// that, as it does for any capture.
//
// A closure is immutable, so an outcome the node delivers afterwards is
// refused where it is retained (RecordRunExecutionWitness answers
// output.ErrConflict) and the lost closure stands.
func (f *pipelineRunFactory) RecordLostRunExecution(ctx context.Context, tx Tx, buildID int, planID atc.PlanID, lost LostRunExecution) (*LostRunExecution, error) {
	a, found, err := f.RunExecution(ctx, tx, buildID, planID)
	if err != nil {
		return nil, err
	}
	if !found {
		return nil, output.ErrInvalidIdentity
	}
	if _, err = lockRunResultPublication(ctx, tx, a.RunID); err != nil {
		return nil, err
	}
	if lost.Interruption.Reason == "" || lost.Ledger == "" {
		return nil, fmt.Errorf("%w: a lost execution names what it was lost with and what its ledger said", output.ErrIncomplete)
	}
	body, err := json.Marshal(lost)
	if err != nil {
		return nil, err
	}
	if _, err = tx.ExecContext(ctx, `INSERT INTO pipeline_run_execution_closures(execution_id,execution_fence,classification,observation)
 VALUES($1,$2,$3,$4) ON CONFLICT DO NOTHING`, string(a.Identity.ExecutionID), int64(a.Identity.Fence), string(executioncontrol.ClassificationLost), body); err != nil {
		return nil, err
	}
	return lostRunExecutionClosure(ctx, tx, a.Identity)
}

// LostRunExecution reads the lost closure of the step's execution, nil when
// it has none: it is open, or closed some other way.
func (f *pipelineRunFactory) LostRunExecution(ctx context.Context, tx Tx, buildID int, planID atc.PlanID) (*LostRunExecution, error) {
	a, found, err := f.RunExecution(ctx, tx, buildID, planID)
	if err != nil || !found {
		return nil, err
	}
	return lostRunExecutionClosure(ctx, tx, a.Identity)
}

func lostRunExecutionClosure(ctx context.Context, tx Tx, identity executioncontrol.Identity) (*LostRunExecution, error) {
	var classification string
	var body []byte
	err := tx.QueryRowContext(ctx, `SELECT classification,observation FROM pipeline_run_execution_closures
 WHERE execution_id=$1 AND execution_fence=$2`, string(identity.ExecutionID), int64(identity.Fence)).Scan(&classification, &body)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if classification != string(executioncontrol.ClassificationLost) {
		return nil, nil
	}
	var lost LostRunExecution
	if err := json.Unmarshal(body, &lost); err != nil {
		return nil, err
	}
	return &lost, nil
}

// LostRunExecutions reads every lost closure of the build, in plan order:
// those a web before this one recorded as much as this one's.
func (f *pipelineRunFactory) LostRunExecutions(ctx context.Context, tx Tx, buildID int) ([]LostRunExecution, error) {
	rows, err := tx.QueryContext(ctx, `SELECT c.observation FROM pipeline_run_executions e
 JOIN pipeline_run_execution_closures c USING(execution_id,execution_fence)
 WHERE e.build_id=$1 AND c.classification=$2 ORDER BY e.plan_id`, buildID, string(executioncontrol.ClassificationLost))
	if err != nil {
		return nil, err
	}
	defer Close(rows)
	var all []LostRunExecution
	for rows.Next() {
		var body []byte
		if err := rows.Scan(&body); err != nil {
			return nil, err
		}
		var lost LostRunExecution
		if err := json.Unmarshal(body, &lost); err != nil {
			return nil, err
		}
		all = append(all, lost)
	}
	return all, rows.Err()
}

// RunExecutionClosure is how a step's exact execution is closed, as a step
// that is run again reads it before it asks any node.
type RunExecutionClosure struct {
	Classification executioncontrol.Classification
	// Lost is the web's observation, for a closure as lost and no other.
	Lost *LostRunExecution
	// Outcome is the exit the node acknowledged, for an authoritative finish
	// and no other: the execution's recorded outcome, which nothing replaces.
	Outcome *executioncontrol.ExitOutcome
}

// RunExecutionClosure reads the closure of the step's execution, nil when
// the step has no execution or its execution is open.
func (f *pipelineRunFactory) RunExecutionClosure(ctx context.Context, tx Tx, buildID int, planID atc.PlanID) (*RunExecutionClosure, error) {
	a, found, err := f.RunExecution(ctx, tx, buildID, planID)
	if err != nil || !found {
		return nil, err
	}
	var classification string
	var body []byte
	err = tx.QueryRowContext(ctx, `SELECT classification,observation FROM pipeline_run_execution_closures
 WHERE execution_id=$1 AND execution_fence=$2`, string(a.Identity.ExecutionID), int64(a.Identity.Fence)).Scan(&classification, &body)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	closure := &RunExecutionClosure{Classification: executioncontrol.Classification(classification)}
	switch closure.Classification {
	case executioncontrol.ClassificationLost:
		closure.Lost = &LostRunExecution{}
		if err := json.Unmarshal(body, closure.Lost); err != nil {
			return nil, err
		}
	case executioncontrol.ClassificationAuthoritativeFinish:
		var observation RunOutputCancellationEvidence
		if err := json.Unmarshal(body, &observation); err != nil {
			return nil, err
		}
		if ack := observation.Execution.Acknowledgement; ack != nil && ack.Kind == executioncontrol.AcknowledgementFinish {
			closure.Outcome = ack.Outcome
		}
	}
	return closure, nil
}

// RunTaskExecution reads the admitted execution of the task's capture: the
// one a task with a Run result runs as. It is not found for a task whose
// capture was started and whose execution the Run never admitted.
func (f *pipelineRunFactory) RunTaskExecution(ctx context.Context, tx Tx, buildID int, taskID string) (RunExecutionAdmission, bool, error) {
	var plan string
	err := tx.QueryRowContext(ctx, `SELECT e.plan_id FROM pipeline_run_captures s
 JOIN pipeline_run_executions e ON e.build_id=s.build_id AND e.execution_id=s.execution_id AND e.capture_output=s.output_name
 WHERE s.build_id=$1 AND s.task_id=$2`, buildID, taskID).Scan(&plan)
	if err == sql.ErrNoRows {
		return RunExecutionAdmission{}, false, nil
	}
	if err != nil {
		return RunExecutionAdmission{}, false, err
	}
	return f.RunExecution(ctx, tx, buildID, atc.PlanID(plan))
}
