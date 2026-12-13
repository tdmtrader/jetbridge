// Package landing is the landing queue's engine (ADR-0011): one bounded pass
// at a time over every queue, settling the Runs its intents name and
// admitting the next compose, gate or land Run. It decides from Run statuses
// and one small verdict result; it never runs git and never holds a
// repository credential.
package landing

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"code.cloudfoundry.org/lager/v3"
	"github.com/concourse/concourse/atc"
	"github.com/concourse/concourse/atc/db"
	"github.com/concourse/concourse/atc/runs"
	"github.com/concourse/concourse/hangar"
)

// Runs is what the engine reads of a Run, its status and number, and the one
// thing it asks of one: to stop a gate Run whose verdict no longer counts.
type Runs interface {
	GetRunByID(int) (db.PipelineRun, bool, error)
	AcceptRunCancellation(context.Context, db.Tx, int, string, *string) (atc.RunCancelOutcome, error)
}

// Results reads a Run's small named result. runs.ResultReader is the
// production one; it opens its own transaction and locks the Run row, so the
// engine reads before it opens the settle transaction, never inside it.
type Results interface {
	Read(context.Context, int, string) (*hangar.CapturedTree, error)
}

// Verdict is the land Run's one-line result, verdict/verdict.json.
type Verdict struct {
	Outcome string `json:"outcome"`
	SHA     string `json:"sha,omitempty"`
	Reason  string `json:"reason,omitempty"`
}

const (
	VerdictLanded = "landed"
	VerdictMoved  = "moved"
	VerdictFailed = "failed"
)

// Engine is the component's state: the tables and the port.
type Engine struct {
	Logger  lager.Logger
	Conn    db.DbConn
	Queues  db.LandingQueueFactory
	Runs    Runs
	Results Results
	Port    runs.Admitter
}

// Run is one pass over every queue. An error on one queue is logged and the
// others still get their pass; the component's interval brings the next.
func (e *Engine) Run(ctx context.Context) error {
	queues, err := e.Queues.Queues(ctx)
	if err != nil {
		return err
	}
	for _, queue := range queues {
		if err := e.pass(ctx, queue); err != nil {
			e.Logger.Error("landing-queue-pass", err, lager.Data{"team": queue.TeamName, "queue": queue.Name})
		}
	}
	return nil
}

// pass settles every open intent of the queue whose Run is terminal, then
// composes the oldest queued entry if nothing is in flight. A paused queue
// gets no pass: it admits and settles nothing until it is resumed.
func (e *Engine) pass(ctx context.Context, queue db.LandingQueue) error {
	if queue.Paused {
		return nil
	}
	intents, err := e.openIntents(ctx, queue)
	if err != nil {
		return err
	}
	inFlight := false
	for _, intent := range intents {
		open, err := e.settle(ctx, queue, intent)
		if err != nil {
			return err
		}
		inFlight = inFlight || open
	}
	if inFlight {
		return nil
	}
	return e.compose(ctx, queue)
}

func (e *Engine) openIntents(ctx context.Context, queue db.LandingQueue) ([]db.LandingIntent, error) {
	tx, err := e.Conn.Begin()
	if err != nil {
		return nil, err
	}
	defer db.Rollback(tx)
	intents, err := e.Queues.OpenIntents(ctx, tx, queue.ID)
	if err != nil {
		return nil, err
	}
	return intents, tx.Commit()
}

// settle advances one intent by what its Run did. It reports whether the
// intent is still open afterwards.
func (e *Engine) settle(ctx context.Context, queue db.LandingQueue, intent db.LandingIntent) (bool, error) {
	switch intent.State {
	case db.LandingIntentComposing:
		return e.settleCompose(ctx, queue, intent)
	case db.LandingIntentGating:
		return e.settleGates(ctx, queue, intent)
	case db.LandingIntentLanding:
		return e.settleLand(ctx, queue, intent)
	}
	return false, nil
}

func (e *Engine) settleCompose(ctx context.Context, queue db.LandingQueue, intent db.LandingIntent) (bool, error) {
	status, lost, found, err := e.statusAndInterruption(intent.ComposeRunID)
	if err != nil {
		return true, err
	}
	switch {
	case !found:
		return e.eject(ctx, intent, "compose Run is gone")
	case status == atc.RunStatusRunning:
		return true, nil
	case status == atc.RunStatusSucceeded && len(queue.Config.Gates) > 0:
		return e.admitGates(ctx, queue, intent)
	case status == atc.RunStatusSucceeded:
		return e.admitLand(ctx, queue, intent)
	case status == atc.RunStatusErrored && lost.Interrupted():
		return e.composeInterrupted(ctx, intent, fmt.Sprintf("compose Run %d was lost with %s", intent.ComposeRunID, lostWith(*lost)), *lost)
	case lost.MayBeAlive():
		// Something else ended the Run, and a lost run of it may be alive
		// all the same: nothing is composed beside it.
		return e.composeInterrupted(ctx, intent, fmt.Sprintf("compose Run %d %s", intent.ComposeRunID, status), *lost)
	default:
		return e.eject(ctx, intent, fmt.Sprintf("compose Run %d %s", intent.ComposeRunID, status))
	}
}

// composeInterrupted settles a candidate whose compose Run was interrupted
// (atc.RunInterruption). A compose Run changes nothing outside itself: it
// reads the trunk and the submit ref and publishes a composition. So the
// entry is composed again, another compose Run in place of the lost one, at
// most atc.InterruptedRunReadmissions times for the entry, and is not
// ejected for a node it happened to be on.
//
// A Run that left a lost run possibly alive is not composed beside,
// whatever ended it -- an interruption or, beside one, a reason of its own:
// the queue is paused naming it, and the entry is composed again when a
// person resumes the queue. was says how the Run ended. With the entry's budget spent, or a compose template
// whose job says repeat_on_node_loss: false, the entry is ejected, as it is
// for any compose Run that did not succeed.
func (e *Engine) composeInterrupted(ctx context.Context, intent db.LandingIntent, was string, lost atc.RunInterruption) (bool, error) {
	entry, err := e.Queues.Entry(ctx, intent.EntryRowID)
	if err != nil {
		return true, err
	}
	switch {
	case lost.LostRunMayBeAlive:
		reason := fmt.Sprintf("%s; nothing is composed in its place: %s, so the queue is paused", was, lost.NotRepeated)
		e.Logger.Info("landing-compose-held", lager.Data{"entry": entry.EntryID, "reason": reason})
		// Reported as still open, so that this pass, which read the queue
		// before it was paused, composes nothing after it.
		return e.inTx(ctx, intent, func(tx db.Tx, intent db.LandingIntent) (bool, error) {
			_, err := e.Queues.HoldCompose(ctx, tx, intent, reason)
			return true, err
		})
	case lost.NotRepeated != "":
		return e.eject(ctx, intent, fmt.Sprintf("%s; it is not composed again on that account: %s", was, lost.NotRepeated))
	case entry.ComposeInterruptions >= atc.InterruptedRunReadmissions:
		return e.eject(ctx, intent, fmt.Sprintf("%s; %d compose Runs were already admitted in place of interrupted ones", was, entry.ComposeInterruptions))
	}
	reason := fmt.Sprintf("%s; composing again in its place (%d of %d)", was, entry.ComposeInterruptions+1, atc.InterruptedRunReadmissions)
	e.Logger.Info("landing-compose-readmitted", lager.Data{"entry": entry.EntryID, "reason": reason})
	return e.inTx(ctx, intent, func(tx db.Tx, intent db.LandingIntent) (bool, error) {
		_, err := e.Queues.ReadmitCompose(ctx, tx, intent, reason)
		return false, err
	})
}

func (e *Engine) settleLand(ctx context.Context, queue db.LandingQueue, intent db.LandingIntent) (bool, error) {
	if intent.LandRunID == nil {
		// An earlier land Run did not land; admit another for the same candidate.
		return e.admitLand(ctx, queue, intent)
	}
	landRun := *intent.LandRunID
	status, lost, found, err := e.statusAndInterruption(landRun)
	if err != nil {
		return true, err
	}
	switch {
	case !found:
		return e.failLand(ctx, intent, "land Run is gone")
	case status == atc.RunStatusRunning:
		return true, nil
	case status == atc.RunStatusErrored && lost.Interrupted():
		return e.landInterrupted(ctx, queue, intent, fmt.Sprintf("land Run %d was lost with %s", landRun, lostWith(*lost)), *lost)
	case status != atc.RunStatusSucceeded && lost.MayBeAlive():
		// Something else ended the Run, and a lost run of it may be alive
		// all the same: the land Run an ordinary failure is given at once
		// would run beside it.
		return e.landInterrupted(ctx, queue, intent, fmt.Sprintf("land Run %d %s", landRun, status), *lost)
	case status != atc.RunStatusSucceeded:
		return e.failLand(ctx, intent, fmt.Sprintf("land Run %d %s", landRun, status))
	}
	// Before the settle transaction: the reader locks the Run row itself. A
	// verdict that cannot be read is a landing that cannot be proven: it counts
	// as failed and the candidate gets another land Run, rather than the queue
	// waiting on a result that may never come back.
	//
	// A Run that succeeded did not thereby land: its verdict says whether it
	// did. One that succeeded beside a lost run that may be alive (a `try`
	// over the step that left it) and did not land is held like any other
	// land Run that did not: the land Run a failed landing is given at once,
	// and the compose, gate and land Runs a moved trunk leads to, would all
	// run beside that command. Only a verdict of landed settles it, and
	// that admits nothing in the Run's place.
	verdict, err := e.verdict(ctx, landRun)
	if err != nil {
		if lost.MayBeAlive() {
			return e.landInterrupted(ctx, queue, intent, fmt.Sprintf("land Run %d succeeded with a verdict that could not be read", landRun), *lost)
		}
		return e.failLand(ctx, intent, fmt.Sprintf("land Run %d: verdict unread: %s", landRun, err.Error()))
	}
	if verdict.Outcome != VerdictLanded && lost.MayBeAlive() {
		said := string(verdict.Outcome)
		if verdict.Reason != "" {
			said += " " + verdict.Reason
		}
		return e.landInterrupted(ctx, queue, intent, fmt.Sprintf("land Run %d succeeded without landing (%s)", landRun, said), *lost)
	}
	switch verdict.Outcome {
	case VerdictLanded:
		return e.inTx(ctx, intent, func(tx db.Tx, intent db.LandingIntent) (bool, error) {
			_, err := e.Queues.LandEntry(ctx, tx, intent, fmt.Sprintf("landed by Run %d as %s", landRun, verdict.SHA))
			return false, err
		})
	case VerdictMoved:
		return e.inTx(ctx, intent, func(tx db.Tx, intent db.LandingIntent) (bool, error) {
			_, err := e.Queues.Recompose(ctx, tx, intent, fmt.Sprintf("trunk moved under land Run %d; composing again", landRun))
			return false, err
		})
	default:
		return e.failLand(ctx, intent, fmt.Sprintf("land Run %d: %s %s", landRun, verdict.Outcome, verdict.Reason))
	}
}

// landInterrupted settles a candidate whose land Run was interrupted
// (atc.RunInterruption), or ended for another reason beside a lost run that
// may be alive; was says which, naming the Run. A land Run is not admitted
// in its place.
//
// The land step pushes the trunk. A land Run lost with its node may have
// pushed before it was lost, and the land step cannot find that out: it
// compares the trunk with the candidate's base, so a trunk that this
// candidate already moved reads to it exactly as a trunk that something
// else moved, and its verdict is "moved". The engine would then compose
// again an entry that has landed. So the queue is paused, naming the
// interruption and what to look at, and the intent is freed for another land
// Run of the same candidate, which is admitted when a person resumes the
// queue. It is not an ordinary failed land, which is admitted again at once,
// and the entry is not ejected.
func (e *Engine) landInterrupted(ctx context.Context, queue db.LandingQueue, intent db.LandingIntent, was string, lost atc.RunInterruption) (bool, error) {
	reason := fmt.Sprintf("%s and may have pushed %s before it was lost; "+
		"no land Run is admitted in its place, so the queue is paused. If %s already holds the candidate, eject the entry; "+
		"resume the queue to land it again", was, queue.Config.Trunk, queue.Config.Trunk)
	if lost.LostRunMayBeAlive {
		reason += ". " + lost.NotRepeated + ": do not resume until its node is known to be gone"
	}
	e.Logger.Info("landing-land-held", lager.Data{"queue": queue.Name, "reason": reason})
	return e.inTx(ctx, intent, func(tx db.Tx, intent db.LandingIntent) (bool, error) {
		_, err := e.Queues.HoldLand(ctx, tx, intent, reason)
		return true, err
	})
}

// admitLand admits the land Run for a composed candidate, binding the compose
// Run's composition result, and records it on the intent in the same
// transaction. A candidate whose composition is no longer bindable, or was
// never published, is composed again; an admission the port refuses outright leaves the intent for
// the next pass, except a declaration mismatch, which is a defect to report.
func (e *Engine) admitLand(ctx context.Context, queue db.LandingQueue, intent db.LandingIntent) (bool, error) {
	entry, err := e.Queues.Entry(ctx, intent.EntryRowID)
	if err != nil {
		return true, err
	}
	tx, err := e.Port.Begin(ctx)
	if err != nil {
		return true, err
	}
	defer tx.Rollback()
	dbTx, ok := tx.(db.Tx)
	if !ok {
		return true, errors.New("the port's transaction is not the database's")
	}
	run, _, err := e.Port.AdmitVersionedRun(ctx, tx, runs.Admission{
		Template:  runs.TemplateRef{Team: queue.TeamName, Pipeline: atc.PipelineRef{Name: queue.Config.Land}},
		Params:    runParams(queue, entry),
		Inputs:    map[string]atc.RunInputSource{"composition": {RunID: intent.ComposeRunID, Result: "composition"}},
		Principal: runs.Principal{Queue: &runs.QueuePrincipal{TeamName: queue.TeamName, QueueName: queue.Name}},

		ContractKey: contractKey("land", entry.EntryID, intent.ComposeRunID, intent.Fails),
	})
	switch {
	case errors.Is(err, atc.ErrRunInputUnavailable):
		tx.Rollback()
		return e.inTx(ctx, intent, func(tx db.Tx, intent db.LandingIntent) (bool, error) {
			_, err := e.Queues.Recompose(ctx, tx, intent, fmt.Sprintf("compose Run %d's composition is no longer bindable; composing again", intent.ComposeRunID))
			return false, err
		})
	case errors.Is(err, atc.ErrInvalidRunInputs):
		return true, fmt.Errorf("land template %q does not declare the composition run input: %w", queue.Config.Land, err)
	case err != nil:
		e.Logger.Info("landing-land-admission-refused", lager.Data{"queue": queue.Name, "entry": entry.EntryID, "error": err.Error()})
		return true, nil
	}
	recorded, err := e.Queues.RecordLand(ctx, dbTx, intent, run.ID)
	if err != nil || !recorded {
		// Not recorded: the intent moved (ejected by hand) since it was read;
		// the deferred rollback takes the land Run's admission back.
		return true, err
	}
	return true, tx.Commit()
}

// compose admits the compose Run for the oldest queued entry and creates its
// intent in the port's transaction, so a crash between the two leaves neither.
func (e *Engine) compose(ctx context.Context, queue db.LandingQueue) error {
	tx, err := e.Port.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	dbTx, ok := tx.(db.Tx)
	if !ok {
		return errors.New("the port's transaction is not the database's")
	}
	entry, found, err := e.Queues.NextQueued(ctx, dbTx, queue.ID)
	if err != nil || !found {
		return err
	}
	attempts, err := e.Queues.ComposeAttempts(ctx, dbTx, entry.ID)
	if err != nil {
		return err
	}
	run, _, err := e.Port.AdmitVersionedRun(ctx, tx, runs.Admission{
		Template:  runs.TemplateRef{Team: queue.TeamName, Pipeline: atc.PipelineRef{Name: queue.Config.Compose}},
		Params:    runParams(queue, entry),
		Principal: runs.Principal{Queue: &runs.QueuePrincipal{TeamName: queue.TeamName, QueueName: queue.Name}},

		ContractKey: contractKey("compose", entry.EntryID, entry.ID, attempts),
	})
	if err != nil {
		e.Logger.Info("landing-compose-admission-refused", lager.Data{"queue": queue.Name, "entry": entry.EntryID, "error": err.Error()})
		return nil
	}
	if err := e.Queues.RecordCompose(ctx, dbTx, entry, run.ID); err != nil {
		return err
	}
	return tx.Commit()
}

func (e *Engine) eject(ctx context.Context, intent db.LandingIntent, reason string) (bool, error) {
	return e.inTx(ctx, intent, func(tx db.Tx, intent db.LandingIntent) (bool, error) {
		_, err := e.Queues.EjectEntry(ctx, tx, intent, reason)
		return false, err
	})
}

func (e *Engine) failLand(ctx context.Context, intent db.LandingIntent, reason string) (bool, error) {
	return e.inTx(ctx, intent, func(tx db.Tx, intent db.LandingIntent) (bool, error) {
		_, err := e.Queues.FailLand(ctx, tx, intent, reason)
		return true, err
	})
}

// inTx re-reads the intent under lock and applies one settle, so a pass that
// raced another changes nothing it did not see.
func (e *Engine) inTx(ctx context.Context, intent db.LandingIntent, do func(db.Tx, db.LandingIntent) (bool, error)) (bool, error) {
	tx, err := e.Conn.Begin()
	if err != nil {
		return true, err
	}
	defer db.Rollback(tx)
	intents, err := e.Queues.OpenIntents(ctx, tx, intent.QueueID)
	if err != nil {
		return true, err
	}
	for _, current := range intents {
		if current.ID != intent.ID {
			continue
		}
		if current.State != intent.State || !sameLandRun(current.LandRunID, intent.LandRunID) {
			return true, nil
		}
		open, err := do(tx, current)
		if err != nil {
			return true, err
		}
		return open, tx.Commit()
	}
	return false, nil
}

func sameLandRun(a, b *int) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return *a == *b
}

func (e *Engine) status(runID int) (atc.RunStatus, bool, error) {
	run, found, err := e.Runs.GetRunByID(runID)
	if err != nil || !found {
		return "", false, err
	}
	return run.Status(), true, nil
}

// statusAndInterruption is a Run's status and, for one that was interrupted,
// what it was lost with.
func (e *Engine) statusAndInterruption(runID int) (atc.RunStatus, *atc.RunInterruption, bool, error) {
	run, found, err := e.Runs.GetRunByID(runID)
	if err != nil || !found {
		return "", nil, false, err
	}
	return run.Status(), run.Interruption(), true, nil
}

func (e *Engine) verdict(ctx context.Context, landRun int) (Verdict, error) {
	tree, err := e.Results.Read(ctx, landRun, "verdict")
	if err != nil {
		return Verdict{}, err
	}
	defer tree.Close()
	body, err := os.ReadFile(filepath.Join(tree.Root, "verdict.json"))
	if err != nil {
		return Verdict{}, err
	}
	var verdict Verdict
	if err := json.Unmarshal(body, &verdict); err != nil {
		return Verdict{}, fmt.Errorf("verdict.json: %w", err)
	}
	return verdict, nil
}

func runParams(queue db.LandingQueue, entry db.LandingEntryRow) atc.RunParams {
	return atc.RunParams{
		"repository": queue.Config.Repository,
		"trunk":      queue.Config.Trunk,
		"entries":    entry.EntryID + "=" + entry.Commit,
	}
}

// contractKey is the port's idempotency key for one admission: the kind, the
// entry, its row and the attempt, so a pass repeated after a crash replays the
// Run it admitted and a new attempt admits a new one. The alphabet is the port's.
func contractKey(kind, entryID string, run, attempt int) string {
	key := fmt.Sprintf("landing-%s-%s-%d-%d", kind, entryID, run, attempt)
	key = strings.Map(func(r rune) rune {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '.' || r == '_' || r == '~' || r == '-' {
			return r
		}
		return '-'
	}, key)
	if len(key) > 128 {
		key = key[:128]
	}
	return key
}
