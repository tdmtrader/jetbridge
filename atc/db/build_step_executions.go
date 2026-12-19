package db

import (
	"github.com/concourse/concourse/atc"
)

func (b *build) NoteLostRunMayBeAlive() error {
	_, err := b.conn.Exec(`UPDATE builds SET lost_run_may_be_alive = true WHERE id = $1 AND NOT lost_run_may_be_alive`, b.id)
	return err
}

func (b *build) OfPipelineRun() bool { return b.pipelineRunID != 0 }

func (b *build) HasOpenRunExecution() (bool, error) {
	if b.pipelineRunID == 0 {
		return false, nil
	}
	var closed bool
	err := b.conn.QueryRow(`SELECT run_execution_closed($1)`, b.id).Scan(&closed)
	return !closed, err
}

func (b *build) EndedRunExecutionPlans() (map[atc.PlanID]bool, error) {
	rows, err := b.conn.Query(`SELECT e.plan_id FROM pipeline_run_executions e
 JOIN pipeline_run_execution_closures c USING(execution_id,execution_fence)
 WHERE e.build_id=$1 AND (c.classification<>'lost' OR coalesce((c.observation->>'pod_known_dead')::boolean, false))`, b.id)
	if err != nil {
		return nil, err
	}
	defer Close(rows)
	ended := map[atc.PlanID]bool{}
	for rows.Next() {
		var plan string
		if err := rows.Scan(&plan); err != nil {
			return nil, err
		}
		ended[atc.PlanID(plan)] = true
	}
	return ended, rows.Err()
}

func (b *build) LostRunMayBeAlive() (bool, error) {
	var said bool
	err := b.conn.QueryRow(`SELECT lost_run_may_be_alive FROM builds WHERE id = $1`, b.id).Scan(&said)
	return said, err
}

// HasStepContainers reports whether a container row exists for a step of the
// build. A step's container is recorded before its pod is made, so a build
// with none has no pod of an earlier run of any of its steps.

func (b *build) HasStepContainers() (bool, error) {
	var has bool
	err := b.conn.QueryRow(`SELECT EXISTS(SELECT 1 FROM containers WHERE build_id = $1)`, b.id).Scan(&has)
	return has, err
}

// StepContainerPlans reads the plan id of every container row of the build,
// by handle. A step's container is recorded before its pod is made, so a pod
// whose handle is not here was read before its row, or is of no step.
func (b *build) StepContainerPlans() (map[string]atc.PlanID, error) {
	rows, err := b.conn.Query(`SELECT handle, COALESCE(plan_id, '') FROM containers WHERE build_id = $1`, b.id)
	if err != nil {
		return nil, err
	}
	defer Close(rows)

	plans := map[string]atc.PlanID{}
	for rows.Next() {
		var handle, plan string
		if err := rows.Scan(&handle, &plan); err != nil {
			return nil, err
		}
		plans[handle] = atc.PlanID(plan)
	}
	return plans, rows.Err()
}
