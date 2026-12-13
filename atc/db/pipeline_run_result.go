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
	// An interrupted Run says so in the same publication, and so does any
	// Run a lost run of which may be alive, whatever ended it.
	var interruption []byte
	lost, err := runInterruption(ctx, tx, runID, completion)
	if err != nil {
		return false, err
	}
	if lost != nil {
		if interruption, err = json.Marshal(lost); err != nil {
			return false, err
		}
	}
	if _, err := tx.ExecContext(ctx, `UPDATE pipeline_runs SET status=$2,completed_at=$3,result_manifest=$4,interruption=$5 WHERE id=$1`, runID, completion.Status, now, body, interruption); err != nil {
		return false, err
	}
	_, err = tx.ExecContext(ctx, `UPDATE pipelines SET paused=true,paused_at=now(),paused_by='run-completed' WHERE id=$1 AND paused=false`, payload)
	return err == nil, err
}

// runInterruption is the Run's interruption record (atc.RunInterruption),
// nil for a Run that has none. It says two things, and the second holds
// whether or not the first does.
//
// The Run is an interrupted Run when it errored and nothing but
// interruptions ended it: every build that decides its status as errored
// records an interruption (builds.interruption, written only for a build that
// nothing else ended) and was not aborted by a person, and none of its
// deciding builds ended aborted. A build that failed is no error and decides
// nothing, as for a job's build (ADR-0016). The record names the first lost
// build, by id, and says that no Run is admitted in its place when a lost run
// may be alive or, failing that, when a lost build's job turned repeats off.
//
// A lost run of the Run may be alive when any build of it says so
// (builds.lost_run_may_be_alive, which a build says whatever it ends as, a
// succeeded or an aborted one included), when the record of a build ended by
// an interruption was written by a web that did not say either way, or when
// an exact execution of it was closed as lost with its pod not shown dead.
// A build that did not see a child run it asked to stop end is held the
// same way: the Run says lost_run_may_be_alive, and why.
// That is read from every build and every closure of the Run, not from the
// builds that decided its status, and it is said whatever ended the Run: a
// Run that is not an interrupted Run keeps a record that says so
// (EndedOtherwise) and nothing else.
func runInterruption(ctx context.Context, tx Tx, runID int, completion runCompletionState) (*atc.RunInterruption, error) {
	jobOf := map[int]string{}
	var errored []int
	aborted := false
	for job, build := range completion.Builds {
		jobOf[build.ID] = job
		switch build.Status {
		case BuildStatusAborted:
			aborted = true
		case BuildStatusErrored:
			errored = append(errored, build.ID)
		}
	}
	sort.Ints(errored)

	// A record with no lost_run_may_be_alive was written by a web that did
	// not say.
	type buildRecord struct {
		atc.BuildInterruption
		Said *bool `json:"lost_run_may_be_alive"`
	}
	type runBuild struct {
		id       int
		record   *buildRecord
		alive    bool
		byPerson bool
	}
	rows, err := tx.QueryContext(ctx, `SELECT b.id, coalesce(j.name,''), b.interruption, b.lost_run_may_be_alive, b.aborted
 FROM builds b LEFT JOIN jobs j ON j.id=b.job_id WHERE b.pipeline_run_id=$1 ORDER BY b.id`, runID)
	if err != nil {
		return nil, err
	}
	var all []runBuild
	byID := map[int]runBuild{}
	for rows.Next() {
		var build runBuild
		var job string
		var body sql.NullString
		if err := rows.Scan(&build.id, &job, &body, &build.alive, &build.byPerson); err != nil {
			Close(rows)
			return nil, err
		}
		if body.Valid {
			build.record = new(buildRecord)
			if err := json.Unmarshal([]byte(body.String), build.record); err != nil {
				Close(rows)
				return nil, err
			}
		}
		all = append(all, build)
		byID[build.id] = build
		if _, known := jobOf[build.id]; !known {
			jobOf[build.id] = job
		}
	}
	err = rows.Err()
	Close(rows)
	if err != nil {
		return nil, err
	}
	named := func(build runBuild) *atc.RunInterruption {
		lost := &atc.RunInterruption{Job: jobOf[build.id]}
		if build.record != nil {
			lost.Reason, lost.Pod, lost.Node = build.record.Reason, build.record.Pod, build.record.Node
		}
		return lost
	}

	// What may be alive, and the loss that says so: a build's own word
	// first, then a closure, then a record that does not say.
	var mayBeAlive string
	var alive *atc.RunInterruption
	for _, build := range all {
		if build.alive || (build.record != nil && build.record.Said != nil && *build.record.Said) {
			mayBeAlive = "a lost run of a step of job " + jobOf[build.id] + " could not be shown to have ended, and nothing is run beside a command that may still be running"
			alive = named(build)
			break
		}
	}
	if alive == nil {
		var buildID int
		var body []byte
		err := tx.QueryRowContext(ctx, `SELECT e.build_id, c.observation FROM pipeline_run_executions e
 JOIN pipeline_run_execution_closures c USING(execution_id,execution_fence)
 WHERE e.run_id=$1 AND c.classification='lost' AND (c.observation->>'pod_known_dead')::boolean IS NOT TRUE
 ORDER BY e.build_id, e.plan_id LIMIT 1`, runID).Scan(&buildID, &body)
		switch {
		case err == sql.ErrNoRows:
		case err != nil:
			return nil, err
		default:
			var closure LostRunExecution
			if err := json.Unmarshal(body, &closure); err != nil {
				return nil, err
			}
			mayBeAlive = "an exact execution of job " + jobOf[buildID] + " was closed as lost with its pod not shown to have ended, and nothing is run beside a command that may still be running"
			alive = &atc.RunInterruption{Reason: closure.Interruption.Reason, Pod: closure.Interruption.Pod, Node: closure.Interruption.Node, Job: jobOf[buildID]}
		}
	}
	if alive == nil {
		for _, build := range all {
			if build.record != nil && build.record.Said == nil {
				mayBeAlive = "the web that recorded the loss of job " + jobOf[build.id] + "'s build did not say whether its lost run had ended, and nothing is run beside a command that may still be running"
				alive = named(build)
				break
			}
		}
	}

	// A child run a build's step asked to stop, which the build did not see
	// end: a Run admitted in this one's place makes the call again, and
	// would admit a child beside that one. It is held like a lost run that
	// may be alive, and says what it is.
	if alive == nil {
		for _, build := range all {
			if build.record != nil && build.record.StoppedChildRunNotSeenToEnd {
				mayBeAlive = "a child run that a step of job " + jobOf[build.id] + " asked to stop was not seen to end, and nothing is admitted beside a run that may still be running"
				alive = named(build)
				break
			}
		}
	}

	interrupted := completion.Status == atc.RunStatusErrored && !aborted && len(errored) > 0
	for _, id := range errored {
		if build := byID[id]; build.record == nil || build.byPerson {
			interrupted = false
		}
	}
	if !interrupted {
		if alive == nil {
			return nil, nil
		}
		alive.EndedOtherwise, alive.LostRunMayBeAlive, alive.NotRepeated = true, true, mayBeAlive
		return alive, nil
	}

	run := named(byID[errored[0]])
	switch {
	case alive != nil:
		run.LostRunMayBeAlive, run.NotRepeated = true, mayBeAlive
	default:
		for _, id := range errored {
			if byID[id].record.RepeatOff {
				run.NotRepeated = "job " + jobOf[id] + " of its template says repeat_on_node_loss: false"
				break
			}
		}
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
