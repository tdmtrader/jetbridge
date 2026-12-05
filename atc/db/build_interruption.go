package db

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	sq "github.com/Masterminds/squirrel"
	"github.com/concourse/concourse/atc"
	"github.com/concourse/concourse/atc/event"
)

// InterruptionReruns is how many reruns are created automatically for one
// original build that was lost with a node. A rerun of a rerun counts
// against the same original; a rerun a person made counts against nothing.
const InterruptionReruns = 2

// InterruptionRerun is what FinishInterrupted did about rerunning the build.
type InterruptionRerun struct {
	// Build is the rerun that was created, nil when none was.
	Build Build
	// NotRerun says why no rerun was created, in the words the build's log
	// has. It is empty when a rerun was created, and when the build is one
	// that is never rerun here and is told nothing: a build with no job, a
	// Run's build, a build its user aborted.
	NotRerun string
	// Refusal is why no rerun was created, as one of a closed set of
	// classes: what the refusals are counted by. It is empty when a rerun
	// was created, and when the build had already been finished.
	Refusal InterruptionRerunRefusal
}

// InterruptionRerunRefusal is the class of reason a build that ended by an
// interruption was not rerun automatically.
type InterruptionRerunRefusal string

const (
	// The build is one that is never rerun here and is told nothing.
	RerunRefusedNoJob    InterruptionRerunRefusal = "no_job"
	RerunRefusedRunBuild InterruptionRerunRefusal = "run_build"
	RerunRefusedAborted  InterruptionRerunRefusal = "aborted"
	// A step's lost run could not be shown to have ended.
	RerunRefusedLostRunMayBeAlive InterruptionRerunRefusal = "lost_run_may_be_alive"
	// A pod of a build that was run before is not known dead, or the
	// build's pods could not be asked about.
	RerunRefusedEarlierPods InterruptionRerunRefusal = "earlier_pods"
	// A child run the build's call was asked to stop was not seen to end.
	RerunRefusedStoppedChildRun  InterruptionRerunRefusal = "stopped_child_run"
	RerunRefusedConfigUnreadable InterruptionRerunRefusal = "config_unreadable"
	// The job says repeat_on_node_loss: false.
	RerunRefusedOptedOut         InterruptionRerunRefusal = "opted_out"
	RerunRefusedJobRemoved       InterruptionRerunRefusal = "job_removed"
	RerunRefusedPipelineArchived InterruptionRerunRefusal = "pipeline_archived"
	RerunRefusedPipelinePaused   InterruptionRerunRefusal = "pipeline_paused"
	RerunRefusedJobPaused        InterruptionRerunRefusal = "job_paused"
	// InterruptionReruns automatic reruns of the original already exist.
	RerunRefusedBudgetSpent InterruptionRerunRefusal = "budget_spent"
)

// InterruptionRerunRefusals is every class of refusal.
func InterruptionRerunRefusals() []InterruptionRerunRefusal {
	return []InterruptionRerunRefusal{
		RerunRefusedNoJob, RerunRefusedRunBuild, RerunRefusedAborted,
		RerunRefusedLostRunMayBeAlive, RerunRefusedEarlierPods, RerunRefusedStoppedChildRun,
		RerunRefusedConfigUnreadable,
		RerunRefusedOptedOut, RerunRefusedJobRemoved, RerunRefusedPipelineArchived,
		RerunRefusedPipelinePaused, RerunRefusedJobPaused, RerunRefusedBudgetSpent,
	}
}

// InterruptedBuild is how a build ended by an interruption is finished.
type InterruptedBuild struct {
	// Interruption is what the build was lost with.
	Interruption atc.BuildInterruption
	// CommandMayBeAlive is true when a step's lost run could not be shown to
	// have ended: its pod was still there, on a node that still exists, when
	// the step gave up on running again. Such a build is never rerun
	// automatically: the rerun would run the command beside one that may
	// still be running.
	CommandMayBeAlive bool
	// EarlierPodMayBeAlive says, when it is not empty, that a pod the
	// build's steps were given is not known dead, on the runtime's answer:
	// the clause the build's log gives as the reason. A build that was run before -- by a web before this one -- is
	// asked about its pods as it ends, because a plan run again from the top
	// does not reach every step it reached before. Such a build is never
	// rerun automatically either.
	EarlierPodMayBeAlive string
	// EarlierPodsUnanswered says, when it is not empty, that the pods of a
	// build that was run before could not be asked about, and why: the
	// clause the build's log gives. Nobody answered, so it is not a lost
	// run that may be alive, and the build's row is not told of one; a
	// job's build is not rerun automatically all the same, because the
	// rerun would be made without knowing.
	EarlierPodsUnanswered string
	// StoppedChildRun says, when it is not empty, that a child run a waited
	// run_pipeline step of the build asked to stop was not seen to end
	// before the build finished: the clause the build's log gives. A run
	// that is stopping is not a lost run, and the row is told nothing; a
	// job's build is not rerun automatically, because the rerun is a new
	// build whose step would admit another run beside that one.
	StoppedChildRun string
}

// interruptedFinish is a finish by an interruption, carried into the
// transaction that writes the build's status.
type interruptedFinish struct {
	InterruptedBuild
	// optedOut and unreadable are read before the transaction opens: the
	// job's config is on another row, behind the one connection a test's
	// pool has. unreadable is why the job's config could not be read.
	optedOut   bool
	unreadable error
	// jobGone is true when the build's job is no longer in its pipeline.
	// Nothing says whether it repeats, which counts as off (ADR-0017).
	jobGone bool

	outcome InterruptionRerun
}

// FinishInterrupted finishes a build that ended because a step's pod was
// lost with its node and nothing could repeat the step in place. The build
// ends errored and keeps the interruption (Interruption).
//
// In the same transaction, a job's build is rerun: a new build of the same
// original, with the inputs that one had, made as a rerun a person asks for
// is made and scheduled as one. No rerun is made
//
//   - for a build with no job (a one-off build, a check: a check runs again
//     on its interval);
//   - for a Run's build: a Run recovers as a Run, not build by build;
//   - for a build its user aborted;
//   - for a build one of whose lost runs may still be running its command;
//   - for a build that was run before and has a pod that is not known
//     dead, or whose pods could not be asked about (which is recorded as
//     that, and not as a lost run that may be alive);
//   - for a build one of whose steps asked a child run to stop that was
//     not seen to end;
//   - for a job that says `repeat_on_node_loss: false`, or whose config
//     cannot be read to tell;
//   - for a job that is paused or no longer in its pipeline, or whose
//     pipeline is paused or archived: nothing reruns it later either;
//   - once InterruptionReruns automatic reruns of the original exist.
//
// Exactly one rerun is made for one interrupted build. The decision and the
// rerun are in the transaction that completes the build, which holds the
// build's row: a second finish waits, finds the build completed and does
// nothing. The unique index on builds.interrupted_build_id stands behind
// that. The budget is counted holding the job's row, so two builds of one
// original that end together are counted one after the other.
func (b *build) FinishInterrupted(ended InterruptedBuild) (InterruptionRerun, error) {
	lost := &interruptedFinish{InterruptedBuild: ended}

	// A job whose config cannot be read still has its build finished: left
	// started, the build would be tracked, lost and finished again for as
	// long as the config stays unreadable.
	if b.jobID != 0 {
		job, found, err := b.Job()
		if err != nil {
			lost.unreadable = err
		} else if found {
			config, err := job.Config()
			if err != nil {
				lost.unreadable = err
			}
			lost.optedOut = !config.RepeatsOnNodeLoss()
		} else {
			lost.jobGone = true
		}
	}

	if err := b.finish(context.Background(), BuildStatusErrored, nil, lost); err != nil {
		return InterruptionRerun{}, err
	}
	return lost.outcome, nil
}

// rerunInterrupted decides, inside the build's finishing transaction, whether
// the interrupted build is rerun, creates the rerun, and says in the build's
// log what it did. It takes the job's row, after the build's, and holds it
// while it counts the reruns already made and adds one.
func (b *build) rerunInterrupted(tx Tx, lost *interruptedFinish) error {
	if b.jobID == 0 {
		lost.outcome.Refusal = RerunRefusedNoJob
		return nil
	}

	var (
		aborted, jobActive, jobPaused, pipelinePaused, pipelineArchived bool
		buildRunID, payloadRunID                                        sql.NullInt64
		originalID                                                      int
		originalName                                                    string
	)
	err := tx.QueryRow(`
		SELECT b.aborted, b.pipeline_run_id, p.pipeline_run_id,
			j.active, j.paused, p.paused, p.archived,
			o.id, o.name
		FROM builds b
		JOIN jobs j ON j.id = b.job_id
		JOIN pipelines p ON p.id = j.pipeline_id
		JOIN builds o ON o.id = COALESCE(b.rerun_of, b.rerun_of_old, b.id)
		WHERE b.id = $1
		FOR UPDATE OF j
	`, b.id).Scan(&aborted, &buildRunID, &payloadRunID,
		&jobActive, &jobPaused, &pipelinePaused, &pipelineArchived,
		&originalID, &originalName)
	if err != nil {
		return err
	}

	if aborted {
		lost.outcome.Refusal = RerunRefusedAborted
		return nil
	}
	if buildRunID.Valid || payloadRunID.Valid {
		lost.outcome.Refusal = RerunRefusedRunBuild
		return nil
	}

	refuse := func(class InterruptionRerunRefusal, why string) error {
		lost.outcome.Refusal = class
		lost.outcome.NotRerun = "this build was " + lostWith(lost.Interruption) + "; it is not rerun automatically: " + why
		return b.saveInterruptionRerunEvent(tx, lost.outcome.NotRerun)
	}

	switch {
	case lost.CommandMayBeAlive:
		return refuse(RerunRefusedLostRunMayBeAlive, "a step's lost run could not be shown to have ended, and nothing is run beside a command that may still be running")
	case lost.EarlierPodMayBeAlive != "":
		return refuse(RerunRefusedEarlierPods, lost.EarlierPodMayBeAlive+", and nothing is run beside a command that may still be running")
	case lost.EarlierPodsUnanswered != "":
		return refuse(RerunRefusedEarlierPods, lost.EarlierPodsUnanswered+", and it is not rerun while nobody can say whether one of them is still running")
	case lost.StoppedChildRun != "":
		return refuse(RerunRefusedStoppedChildRun, lost.StoppedChildRun+", and its rerun would admit another run beside it")
	case lost.unreadable != nil:
		return refuse(RerunRefusedConfigUnreadable, "its job's config could not be read ("+lost.unreadable.Error()+")")
	case lost.optedOut:
		return refuse(RerunRefusedOptedOut, "its job says repeat_on_node_loss: false")
	case !jobActive:
		return refuse(RerunRefusedJobRemoved, "its job is no longer in the pipeline")
	case pipelineArchived:
		return refuse(RerunRefusedPipelineArchived, "its pipeline is archived")
	case pipelinePaused:
		return refuse(RerunRefusedPipelinePaused, "its pipeline is paused")
	case jobPaused:
		return refuse(RerunRefusedJobPaused, "its job is paused")
	}

	var automatic int
	err = tx.QueryRow(`
		SELECT COUNT(*) FROM builds
		WHERE (rerun_of = $1 OR rerun_of_old = $1) AND interrupted_build_id IS NOT NULL
	`, originalID).Scan(&automatic)
	if err != nil {
		return err
	}
	if automatic >= InterruptionReruns {
		chain, err := interruptedRuns(tx, originalID)
		if err != nil {
			return err
		}
		return refuse(RerunRefusedBudgetSpent, fmt.Sprintf("build %s was already rerun automatically %d times, and its runs were lost with %s",
			originalName, automatic, chain))
	}

	rerun, err := createRerunBuild(tx, b.conn, b.lockFactory, b.jobID, 0, originalID, map[string]any{
		"interrupted_build_id": b.id,
	})
	if err != nil {
		return err
	}

	lost.outcome.Build = rerun
	return b.saveInterruptionRerunEvent(tx, fmt.Sprintf(
		"this build was %s; rerun %s was started automatically with the same inputs (automatic rerun %d of %d)",
		lostWith(lost.Interruption), rerun.Name(), automatic+1, InterruptionReruns))
}

// saveInterruptionRerunEvent says in the build's log that the build was lost
// and what was done about it. It is an error of the step that was lost, the
// one whose own error event carries the interruption: the web UI shows a
// step's errors and draws nothing for the plan's root when that is an
// in_parallel or a hook. A build none of whose steps said so is told at its
// root.
func (b *build) saveInterruptionRerunEvent(tx Tx, message string) error {
	origin, err := b.interruptedStepOrigin(tx)
	if err != nil {
		return err
	}
	return b.saveEvent(tx, event.Error{
		Message: message,
		Origin:  origin,
		Time:    time.Now().Unix(),
	})
}

// interruptedStepOrigin is the origin of the build's latest error event that
// carries an interruption, or the plan's root when there is none.
func (b *build) interruptedStepOrigin(tx Tx) (event.Origin, error) {
	rows, err := psql.Select("payload").
		From(b.eventsTable()).
		Where(sq.Eq{"build_id": b.id, "type": string(event.EventTypeError)}).
		OrderBy("event_id DESC").
		RunWith(tx).
		Query()
	if err != nil {
		return event.Origin{}, err
	}
	defer Close(rows)

	for rows.Next() {
		var payload string
		if err := rows.Scan(&payload); err != nil {
			return event.Origin{}, err
		}
		var errored event.Error
		if json.Unmarshal([]byte(payload), &errored) == nil && errored.Interruption != nil && errored.Origin.ID != "" {
			return event.Origin{ID: errored.Origin.ID}, rows.Err()
		}
	}
	return event.Origin{ID: event.OriginID(b.privatePlan.ID)}, rows.Err()
}

// interruptedRuns names each build of an original's chain that was lost, and
// what it was lost with, oldest first. The build finishing now is among them:
// its interruption is already written in this transaction.
func interruptedRuns(tx Tx, originalID int) (string, error) {
	rows, err := tx.Query(`
		SELECT name, COALESCE(interruption->>'reason', ''), COALESCE(interruption->>'pod', ''), COALESCE(interruption->>'node', '')
		FROM builds
		WHERE (id = $1 OR rerun_of = $1 OR rerun_of_old = $1) AND interruption IS NOT NULL
		ORDER BY id
	`, originalID)
	if err != nil {
		return "", err
	}
	defer Close(rows)

	var runs []string
	for rows.Next() {
		var name string
		var interruption atc.BuildInterruption
		if err := rows.Scan(&name, &interruption.Reason, &interruption.Pod, &interruption.Node); err != nil {
			return "", err
		}
		runs = append(runs, name+": "+lostTo(interruption))
	}
	if err := rows.Err(); err != nil {
		return "", err
	}
	return strings.Join(runs, ", "), nil
}

// lostWith says what a build was lost with: "lost with node spot-1
// (preempted)".
func lostWith(interruption atc.BuildInterruption) string {
	return "lost with " + lostTo(interruption)
}

func lostTo(interruption atc.BuildInterruption) string {
	what := "its pod"
	switch {
	case interruption.Node != "":
		what = "node " + interruption.Node
	case interruption.Pod != "":
		what = "its pod " + interruption.Pod
	}
	if interruption.Reason == "" {
		return what
	}
	return what + " (" + interruption.Reason + ")"
}
