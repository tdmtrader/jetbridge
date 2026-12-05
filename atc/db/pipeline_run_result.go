package db

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"sort"
	"time"

	sq "github.com/Masterminds/squirrel"
	"github.com/concourse/concourse/atc"
	"github.com/concourse/concourse/hangar"
	"github.com/concourse/concourse/hangar/executioncontrol"
	"github.com/concourse/concourse/hangar/output"
)

// The retained observation and public wire result share one declaration.
type RunResultBinding = atc.RunResultBinding
type RunTerminalResult = atc.RunTerminalResult

func (f *pipelineRunFactory) TerminalResult(ctx context.Context, runID int) (RunTerminalResult, bool, error) {
	var result RunTerminalResult
	var body []byte
	err := f.conn.QueryRowContext(ctx, `SELECT status,completed_at,result_manifest FROM pipeline_runs
 WHERE id=$1 AND status<>'running'`, runID).Scan(&result.Status, &result.CompletedAt, &body)
	if err == sql.ErrNoRows {
		return result, false, nil
	}
	if err != nil {
		return result, false, err
	}
	if err := json.Unmarshal(body, &result.Results); err != nil {
		return result, false, err
	}
	return result, true, nil
}

func (f *pipelineRunFactory) AfterRunCompleted() { announceRunCompletion(f.conn.Bus()) }

func (f *pipelineRunFactory) PendingOutputRuns(ctx context.Context, tx Tx, afterID, limit int) ([]int, error) {
	rows, err := tx.QueryContext(ctx, `SELECT id FROM pipeline_runs WHERE status='running' AND id>$1 ORDER BY id LIMIT $2`, afterID, limit)
	if err != nil {
		return nil, err
	}
	defer Close(rows)
	var ids []int
	for rows.Next() {
		var id int
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

// FinalizeOutputRun is called in a fresh transaction. All producer and scheduler
// mutations share its Run lock. It takes the entire Hangar suffix once before
// selecting or releasing claims, and makes no network calls.
func (f *pipelineRunFactory) FinalizeOutputRun(ctx context.Context, tx Tx, runID int) (bool, error) {
	return f.finalizeOutputRun(ctx, tx, runID, nil)
}

func (f *pipelineRunFactory) finalizeOutputRun(ctx context.Context, tx Tx, runID int, cancellation *runCancellationCommit) (bool, error) {
	run, err := lockRunResultPublication(ctx, tx, runID)
	if err != nil {
		return false, err
	}
	if run.Status() != atc.RunStatusRunning {
		if cancellation != nil && run.Status() == atc.RunStatusAborted && run.CancellationRequested() {
			return true, cancellation.check(ctx, tx)
		}
		return false, nil
	}
	// Only a current cancellation operation may publish after the fence. The
	// ordinary result component leaves accepted cancellation to its worker.
	if run.CancellationRequested() && cancellation == nil {
		return false, nil
	}
	if cancellation != nil && !run.CancellationRequested() {
		return false, ErrRunCancellationProgressStale
	}
	// A build closure still settling an aborted build's work holds back both
	// publications; the finalizer retries on its next pass.
	if open, err := runHasOpenBuildClosure(ctx, tx, runID); err != nil || open {
		return false, err
	}
	payload, found := run.PayloadID()
	if !found {
		return false, ErrPipelineRunPayloadGone
	}
	var completion runCompletionState
	var ready bool
	if cancellation != nil {
		ready, err = inspectRunCancellationQuiescence(ctx, tx, runID, payload)
		completion.Status = atc.RunStatusAborted
	} else {
		completion, ready, err = inspectRunCompletion(tx, runID, payload)
	}
	if err != nil || !ready {
		return false, err
	}
	var pending bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM pipeline_run_captures s JOIN hangar_captures c USING(execution_id, output_name)
 WHERE s.run_id=$1 AND c.state IN ('pending','publishing'))`, runID).Scan(&pending); err != nil {
		return false, err
	}
	if pending {
		return false, nil
	}
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM builds b
 WHERE b.pipeline_run_id=$1 AND NOT run_execution_closed(b.id))`, runID).Scan(&pending); err != nil {
		return false, err
	}
	if pending {
		return false, nil
	}
	definition, found, err := readRunDefinition(tx, runID)
	if err != nil {
		return false, err
	}
	if !found {
		return false, fmt.Errorf("Run %d has no retained definition", runID)
	}
	declarations, err := atc.RunTaskDeclarations(definition.Materialized)
	if err != nil {
		return false, err
	}
	candidates, err := readRunCandidates(ctx, tx, runID)
	if err != nil {
		return false, err
	}
	repository, err := lockRunCandidateClaims(ctx, tx, candidates)
	if err != nil {
		return false, err
	}
	results := map[string]RunResultBinding{}
	if completion.Status == atc.RunStatusSucceeded {
		for _, d := range declarations {
			if d.Result == nil {
				continue
			}
			build, ok := completion.Builds[d.JobName]
			selected := false
			if ok && build.Status == BuildStatusSucceeded {
				for _, c := range candidates {
					if c.BuildID == build.ID && c.TaskID == d.TaskID && c.Name == d.Result.Name {
						results[d.Result.Name] = c.RunResultBinding
						selected = true
						break
					}
				}
			}
			if !selected {
				completion.Status = atc.RunStatusErrored
				results = map[string]RunResultBinding{}
				break
			}
		}
	}
	var now time.Time
	if err := tx.QueryRowContext(ctx, `SELECT now()`).Scan(&now); err != nil {
		return false, err
	}
	now = now.UTC()
	selected := map[output.ClaimID]bool{}
	for _, r := range results {
		selected[r.ClaimID] = true
	}
	for _, c := range candidates {
		if !selected[c.ClaimID] {
			if err := repository.ReleaseClaim(ctx, tx, output.ClaimRelease{ProtocolVersion: output.ProtocolVersion, ClaimID: c.ClaimID, Ref: c.Ref, RequestedAt: output.NewTimestamp(now)}); err != nil {
				return false, err
			}
		}
	}
	body, err := json.Marshal(results)
	if err != nil {
		return false, err
	}
	if cancellation != nil {
		if err := cancellation.check(ctx, tx); err != nil {
			return false, err
		}
	}
	// An interrupted Run says so in the same publication. A Run that was
	// cancelled is aborted, and one that errored here over a result it could
	// not select has builds that did not error.
	var interruption []byte
	if cancellation == nil && completion.Status == atc.RunStatusErrored {
		lost, err := runInterruption(ctx, tx, completion)
		if err != nil {
			return false, err
		}
		if lost != nil {
			if interruption, err = json.Marshal(lost); err != nil {
				return false, err
			}
		}
	}
	if _, err := tx.ExecContext(ctx, `UPDATE pipeline_runs SET status=$2,completed_at=$3,result_manifest=$4,interruption=$5 WHERE id=$1`, runID, completion.Status, now, body, interruption); err != nil {
		return false, err
	}
	_, err = tx.ExecContext(ctx, `UPDATE pipelines SET paused=true,paused_at=now(),paused_by='run-completed' WHERE id=$1 AND paused=false`, payload)
	return err == nil, err
}

// runInterruption is what an errored Run was lost with, when nothing but
// interruptions ended it: every build that decides its status as errored
// records an interruption (builds.interruption, written only for a build
// that nothing else ended), and none of its deciding builds was aborted. A
// build that failed is no error and decides nothing, as for a job's build
// (ADR-0016). nil for any other Run.
//
// The Run names the first lost build, by id. It says that no Run is admitted
// in its place when any lost build left a run that may be alive, or, failing
// that, when any lost build's job turned repeats off.
func runInterruption(ctx context.Context, tx Tx, completion runCompletionState) (*atc.RunInterruption, error) {
	type lostBuild struct {
		id  int
		job string
	}
	var lost []lostBuild
	for job, build := range completion.Builds {
		switch build.Status {
		case BuildStatusAborted:
			return nil, nil
		case BuildStatusErrored:
			lost = append(lost, lostBuild{id: build.ID, job: job})
		}
	}
	if len(lost) == 0 {
		return nil, nil
	}
	sort.Slice(lost, func(i, j int) bool { return lost[i].id < lost[j].id })

	var run *atc.RunInterruption
	var mayBeAlive, repeatOff string
	for _, build := range lost {
		var recorded sql.NullString
		if err := tx.QueryRowContext(ctx, `SELECT interruption FROM builds WHERE id=$1`, build.id).Scan(&recorded); err != nil {
			return nil, err
		}
		if !recorded.Valid {
			return nil, nil
		}
		var interruption atc.BuildInterruption
		if err := json.Unmarshal([]byte(recorded.String), &interruption); err != nil {
			return nil, err
		}
		if run == nil {
			run = &atc.RunInterruption{Reason: interruption.Reason, Pod: interruption.Pod, Node: interruption.Node, Job: build.job}
		}
		if interruption.LostRunMayBeAlive && mayBeAlive == "" {
			mayBeAlive = build.job
		}
		if interruption.RepeatOff && repeatOff == "" {
			repeatOff = build.job
		}
	}
	switch {
	case mayBeAlive != "":
		run.LostRunMayBeAlive = true
		run.NotRepeated = "a lost run of a step of job " + mayBeAlive + " could not be shown to have ended, and nothing is run beside a command that may still be running"
	case repeatOff != "":
		run.NotRepeated = "job " + repeatOff + " of its template says repeat_on_node_loss: false"
	}
	return run, nil
}

// Publication takes team and Run locks, without requiring Hangar in service.
func lockRunResultPublication(ctx context.Context, tx Tx, runID int) (*pipelineRun, error) {
	run, _, err := lockRunResultPublicationUnder(ctx, tx, runID, false)
	return run, err
}

// lockRunResultPublicationUnder also takes the output plane's in-service row
// after the team when hangarOutput says a plane is configured,
// and reports whether it is in service, for work that must deliver something
// new under it.
func lockRunResultPublicationUnder(ctx context.Context, tx Tx, runID int, hangarOutput bool) (*pipelineRun, bool, error) {
	var teamID int
	if err := tx.QueryRowContext(ctx, `SELECT p.team_id FROM pipeline_runs r JOIN pipelines p ON p.id=r.template_pipeline_id WHERE r.id=$1`, runID).Scan(&teamID); err != nil {
		return nil, false, err
	}
	var id int
	if err := tx.QueryRowContext(ctx, `SELECT id FROM teams WHERE id=$1 FOR SHARE`, teamID).Scan(&id); err != nil {
		return nil, false, err
	}
	hangarEnabled := false
	if hangarOutput {
		var err error
		if hangarEnabled, err = hangarLockEnabled(ctx, tx); err != nil {
			return nil, false, err
		}
	}
	run := &pipelineRun{}
	if err := scanPipelineRun(run, pipelineRunsQuery.Where(sq.Eq{"r.id": runID}).Suffix("FOR NO KEY UPDATE OF r").RunWith(tx).QueryRowContext(ctx)); err != nil {
		return nil, false, err
	}
	if run.Status() != atc.RunStatusRunning {
		return run, hangarEnabled, nil
	}
	payload, found := run.PayloadID()
	if !found {
		return nil, false, ErrPipelineRunPayloadGone
	}
	if err := tx.QueryRowContext(ctx, `SELECT id FROM pipelines WHERE id=$1 FOR NO KEY UPDATE`, payload).Scan(&id); err != nil {
		return nil, false, err
	}
	if _, err := tx.ExecContext(ctx, `SELECT id FROM jobs WHERE pipeline_id=$1 ORDER BY id FOR UPDATE`, payload); err != nil {
		return nil, false, err
	}
	if _, err := tx.ExecContext(ctx, `SELECT id FROM builds WHERE pipeline_run_id=$1 ORDER BY id FOR UPDATE`, runID); err != nil {
		return nil, false, err
	}
	return run, hangarEnabled, nil
}

// runCandidate is a Run producer's published capture: the binding a result
// would carry if the Run selected it.
type runCandidate struct {
	RunResultBinding
	BuildID      int
	TaskID, Name string
	Capture      output.CaptureKey
}

// readRunCandidates reads the Run's published captures. The result binding is
// the capture's tree ref and the claim its publication took, unchanged on the
// wire: a reader still verifies the digest against the ref.
func readRunCandidates(ctx context.Context, tx Tx, runID int) ([]runCandidate, error) {
	rows, err := tx.QueryContext(ctx, `SELECT s.build_id,s.task_id,s.result_name,s.execution_id,s.output_name,c.scope,c.digest,c.generation
 FROM pipeline_run_captures s JOIN hangar_captures c USING(execution_id, output_name)
 WHERE s.run_id=$1 AND c.state='published' ORDER BY s.execution_id, s.output_name`, runID)
	if err != nil {
		return nil, err
	}
	defer Close(rows)
	var out []runCandidate
	for rows.Next() {
		var c runCandidate
		var execution, outputName string
		if err := rows.Scan(&c.BuildID, &c.TaskID, &c.Name, &execution, &outputName, &c.Ref.Scope, &c.Ref.Digest, &c.Ref.Generation); err != nil {
			return nil, err
		}
		c.Capture = output.CaptureKey{ExecutionID: executioncontrol.ExecutionID(execution), Output: output.OutputName(outputName)}
		c.ClaimID = c.Capture.ClaimID()
		out = append(out, c)
	}
	return out, rows.Err()
}

// Take the complete Hangar suffix once and verify every candidate claim.
// Cancellation settlement and terminal publication use the same claim proof.
func lockRunCandidateClaims(ctx context.Context, tx Tx, candidates []runCandidate) (*HangarOutputRepository, error) {
	repository := runCaptureOutputRepository()
	request := HangarLockRequest{}
	for _, c := range candidates {
		request.Logical = append(request.Logical, HangarLogicalKey{Scope: c.Ref.Scope, Digest: c.Ref.Digest})
		request.Exact = append(request.Exact, c.Ref)
		request.Claims = append(request.Claims, c.ClaimID)
	}
	if _, err := LockHangarSuffix(ctx, tx, repository.prefix, request); err != nil {
		return nil, err
	}
	// A candidate whose claim was released outside the Run boundary is corrupt
	// evidence, not permission to publish a different generation.
	claims := map[hangar.TreeRef][]output.ClaimRecord{}
	for _, c := range candidates {
		if _, ok := claims[c.Ref]; !ok {
			var err error
			claims[c.Ref], err = repository.ReadClaims(ctx, tx, c.Ref)
			if err != nil {
				return nil, err
			}
		}
		protected := false
		for _, claim := range claims[c.Ref] {
			if claim.ClaimID == c.ClaimID && claim.Active() && claim.ConsumerBindingID == output.OpaqueID("capture:"+c.Capture.String()) {
				protected = true
				break
			}
		}
		if !protected {
			return nil, fmt.Errorf("%w: Run candidate has no active matching claim", output.ErrIncomplete)
		}
	}
	return repository, nil
}
