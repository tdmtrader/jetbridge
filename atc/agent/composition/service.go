package composition

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"

	"github.com/concourse/concourse/atc"
	"github.com/concourse/concourse/atc/runs"
	"github.com/lib/pq"
)

// Request is one node of one build asking for one child run.
type Request struct {
	// BuildID and PlanID are the call identity, and the only things it is
	// derived from.
	BuildID int
	PlanID  atc.PlanID

	Template  runs.TemplateRef
	Params    atc.RunParams
	Principal runs.Principal

	// Inputs binds the child's declared run inputs to results of earlier
	// runs. They go to the port as they are; its replay compares them with
	// the inputs the run was first admitted with.
	Inputs map[string]atc.RunInputSource

	// InputDigest is the sealed inputs of the call, recorded on first
	// admission and verified on every later one. Never part of the key.
	InputDigest string

	// Readmission is 0 for the call's first Run and n for the nth Run
	// admitted in place of one that was interrupted. Part of the key.
	Readmission int

	// ExistingOnly asks for the Run already admitted for this identity and
	// admits none: a call that has none is answered with a Result that
	// says Absent.
	ExistingOnly bool

	// After is the plans of the calls the same step of the same build made
	// before this one: the earlier attempts of an `attempts:`. A Run is
	// admitted for this call only once the last Run of each of them has
	// ended, and not at all when one says a lost run of it may be alive;
	// the Result then names that Run as Earlier and nothing was admitted.
	// A call that already has its Run re-attaches to it whatever the
	// earlier ones say.
	After []atc.PlanID

	// Before is the plans of the calls the same step of the same build
	// makes after this one: the later attempts of an `attempts:`. Once one
	// of them has a Run, this call's attempt is over, and no Run is
	// admitted for it that it does not already have; the Result then says
	// Superseded. A build's plan that is run again from the top asks for
	// the earlier attempt's calls again, and the later attempt's Run may be
	// running.
	Before []atc.PlanID
}

// Result is what the caller gets back: the child run, and whether this call
// admitted it or re-attached to it.
type Result struct {
	RunID int

	// Number is the run's number within its template -- the ordinal a person
	// sees in the web and passes to fly, as distinct from RunID, which is a
	// primary key nothing outside the database is addressed by. The port
	// returns it on both paths, so this package never reads pipeline_runs.
	Number int

	Replayed bool

	// Absent answers an ExistingOnly request for which no Run was ever
	// admitted. Nothing else of the Result is set.
	Absent bool

	// Earlier answers a request with After for which nothing was admitted:
	// the Run of an earlier call that has not ended, or that ended saying
	// a lost run of it may be alive. Nothing else of the Result is set.
	Earlier *runs.RunStatus

	// Superseded answers a request with Before for which nothing was
	// admitted: a later call of the same step already has a Run. Nothing
	// else of the Result is set.
	Superseded bool

	// EarlierReadmissions is how many Runs the calls in the request's After
	// were given in place of interrupted ones: every iteration of each
	// after its first. It is set on every answer but one that names an
	// Earlier Run, and is the record a caller's budget for the step is
	// kept by across webs.
	EarlierReadmissions int
}

// Service admits child runs through the port.
type Service struct {
	admitter runs.Admitter
}

// NewService builds the service over the admission port.
func NewService(admitter runs.Admitter) *Service {
	return &Service{admitter: admitter}
}

// Admit admits a child run for the request's call identity, or re-attaches to
// the one already admitted for it. The identity is (build_id, plan_id) and,
// for a Run admitted in place of an interrupted one, which readmission it is:
// each is one iteration of the call, in composition_iterations by ordinal.
//
// There is exactly one dedup path and it is core's: the
// versioned port keys the invocation on ContractKey(build_id, plan_id), scoped
// to the calling build's team and pipeline, and answers whether it created the
// Run or replayed it. composition_calls and composition_iterations are a join
// recording which call the Run belongs to and the sealed-input digest the call
// presented. They are written after the port has decided, in the same
// transaction, and they follow its decision: no consumer row can admit, refuse
// or suppress a Run.
//
// The digest is compared, never keyed on. A replay whose digest moved is a
// typed conflict, returned before commit, so nothing is recorded.
func (s *Service) Admit(ctx context.Context, req Request) (Result, error) {
	// The earlier attempts' Runs are read through the port, which no
	// transaction of this package's may be held across, so they are read
	// first and read again, by id, under the lock the admission is made
	// under (admitUnderLock). A reading that moved in between is made
	// again from the top.
	for range admissionReadings {
		var observed []int
		if len(req.After) > 0 {
			earlier, runIDs, err := s.earlier(ctx, req)
			if err != nil {
				return Result{}, err
			}
			if earlier != nil {
				return Result{Earlier: earlier}, nil
			}
			observed = runIDs
		}
		result, moved, err := s.admitUnderLock(ctx, req, observed)
		if err != nil || !moved {
			return result, err
		}
	}
	return Result{}, fmt.Errorf("the calls of the earlier attempts of the step kept being given Runs: build %d, plan %s", req.BuildID, req.PlanID)
}

// admissionReadings is how often an admission reads the earlier attempts'
// Runs before it gives up: each further reading is for a Run another web was
// given meanwhile, which the reading after it finds running.
const admissionReadings = 4

// admitUnderLock makes the admission, with every check of the step's other
// attempts that this package makes from its own tables, in one transaction
// that holds a lock of the build's from before the first check until it
// commits.
//
// One child of a step runs at a time, across its attempts too, whichever
// web asks. Two webs can ask for one build at once, and need not ask the
// same thing: the build's tracking lock is released while a draining web's
// step is still live, and the web that takes the build over runs the plan
// again and may be cut short in an attempt the first web is still in. One
// then asks for a Run in place of an earlier attempt's interrupted one while
// the other asks for a later attempt's first. Each call has a key of its
// own at the port, so the port keeps neither from the other, and without
// the lock each would make its check before the other's Run was committed
// and both would be admitted.
//
// The lock is the build's and not the step's: the service is told the plans
// of a step's other attempts, not which step they are, and admissions of
// one build are few. Only a request that names other attempts takes it.
//
// moved says the last Runs of the earlier calls are not the ones observed:
// another web was given one since, nothing was admitted, and the caller
// reads again.
//
// What the decision goes by, and where each is read:
//   - which Runs are the earlier calls' last, whether this request's own
//     Run is recorded, whether a later call has a Run, whether the
//     iteration before this one is recorded, and how many Runs the earlier
//     calls were given in place of interrupted ones: under the lock, in
//     this transaction;
//   - that each of those earlier Runs has ended without saying a lost run
//     of it may be alive: before the lock, through the port (ObserveRun
//     may not be called while a transaction of Begin's is held). That does
//     not move. A Run's terminal status is final, and what it says of a
//     lost run is published in the one statement that ends it, so a Run
//     observed ended and silent is so for good; and the Runs observed are
//     the ones found again here, by id.
//
// Nothing else is read. A request that names no other attempt is one call
// on its own, kept from itself by the port's key.
func (s *Service) admitUnderLock(ctx context.Context, req Request, observed []int) (_ Result, moved bool, _ error) {
	tx, err := s.admitter.Begin(ctx)
	if err != nil {
		return Result{}, false, err
	}
	defer tx.Rollback()

	if len(req.After) > 0 || len(req.Before) > 0 {
		if _, err := tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock(hashtext('composition-build:' || ($1::bigint)::text))`, req.BuildID); err != nil {
			return Result{}, false, err
		}
	}
	var readmissions int
	if len(req.After) > 0 {
		runIDs, err := earlierRunsIn(ctx, tx, req)
		if err != nil {
			return Result{}, false, err
		}
		if !slices.Equal(runIDs, observed) {
			return Result{}, true, nil
		}
		// Counted here and nowhere earlier: a Run another web was given
		// for an earlier call before this lock was taken is in the count,
		// and none is given after this request's own Run is committed (a
		// later attempt has then followed it). A count that fails admits
		// nothing.
		if readmissions, err = earlierReadmissionsIn(ctx, tx, req); err != nil {
			return Result{}, false, err
		}
	}

	result, err := s.admitIn(ctx, tx, req)
	if err != nil {
		return Result{}, false, err
	}
	result.EarlierReadmissions = readmissions
	return result, false, nil
}

// earlierReadmissionsIn is how many Runs the calls in req.After were given in
// place of interrupted ones: every iteration of each after its first.
func earlierReadmissionsIn(ctx context.Context, tx runs.Tx, req Request) (int, error) {
	plans := make([]string, len(req.After))
	for i, plan := range req.After {
		plans[i] = string(plan)
	}
	var readmissions int
	err := tx.QueryRowContext(ctx, `
		SELECT count(*) FROM composition_iterations i
		JOIN composition_calls c ON c.id = i.call_id
		WHERE c.build_id = $1 AND c.plan_id = ANY($2) AND i.ordinal > 1
	`, req.BuildID, pq.Array(plans)).Scan(&readmissions)
	return readmissions, err
}

func (s *Service) admitIn(ctx context.Context, tx runs.Transaction, req Request) (Result, error) {
	// An attempt a later attempt of the same step has followed is over: it
	// keeps the Runs it has and is given no other. The later call's Run may
	// be running, and one child of a step runs at a time. This is read from
	// the calls this package recorded, in the transaction that would admit,
	// so it holds for a plan run again by a web that knows nothing of what
	// the one before it counted.
	if len(req.Before) > 0 {
		plans := make([]string, len(req.Before))
		for i, plan := range req.Before {
			plans[i] = string(plan)
		}
		var own, followed bool
		err := tx.QueryRowContext(ctx, `
			SELECT EXISTS (
				SELECT 1 FROM composition_iterations i
				JOIN composition_calls c ON c.id = i.call_id
				WHERE c.build_id = $1 AND c.plan_id = $2 AND i.ordinal = $3
			), EXISTS (
				SELECT 1 FROM composition_iterations i
				JOIN composition_calls c ON c.id = i.call_id
				WHERE c.build_id = $1 AND c.plan_id = ANY($4)
			)
		`, req.BuildID, string(req.PlanID), req.Readmission+1, pq.Array(plans)).Scan(&own, &followed)
		if err != nil {
			return Result{}, err
		}
		if followed && !own {
			return Result{Superseded: true}, nil
		}
	}

	// A Run admitted in place of an interrupted one is the call's next
	// iteration, and there is none without the one before it. The caller
	// asks only once it has seen that one end; this is the half of that
	// rule this package can see in its own tables.
	if req.Readmission > 0 {
		var recorded bool
		err := tx.QueryRowContext(ctx, `
			SELECT EXISTS (
				SELECT 1 FROM composition_iterations i
				JOIN composition_calls c ON c.id = i.call_id
				WHERE c.build_id = $1 AND c.plan_id = $2 AND i.ordinal = $3
			)
		`, req.BuildID, string(req.PlanID), req.Readmission).Scan(&recorded)
		if err != nil {
			return Result{}, err
		}
		if !recorded {
			return Result{}, fmt.Errorf("readmission %d of a call that has no run %d: build %d, plan %s",
				req.Readmission, req.Readmission, req.BuildID, req.PlanID)
		}
	}

	// A caller that would admit nothing more asks only for what the call
	// already has. The iteration is the record of it: a Run of this
	// identity is recorded in the transaction that admits it.
	if req.ExistingOnly {
		var recorded bool
		err := tx.QueryRowContext(ctx, `
			SELECT EXISTS (
				SELECT 1 FROM composition_iterations i
				JOIN composition_calls c ON c.id = i.call_id
				WHERE c.build_id = $1 AND c.plan_id = $2 AND i.ordinal = $3
			)
		`, req.BuildID, string(req.PlanID), req.Readmission+1).Scan(&recorded)
		if err != nil {
			return Result{}, err
		}
		if !recorded {
			return Result{Absent: true}, nil
		}
	}

	run, replayed, err := s.admitter.AdmitVersionedRun(ctx, tx, runs.Admission{
		Template:  req.Template,
		Params:    req.Params,
		Inputs:    req.Inputs,
		Principal: req.Principal,

		ContractKey: ReadmissionKey(req.BuildID, req.PlanID, req.Readmission),
	})
	if err != nil {
		return Result{}, err
	}

	if replayed {
		err = s.verify(ctx, tx, req, run)
	} else {
		err = s.record(ctx, tx, req, run)
	}
	if err != nil {
		return Result{}, err
	}

	if err := tx.Commit(); err != nil {
		return Result{}, err
	}

	return Result{RunID: run.ID, Number: run.Number, Replayed: replayed}, nil
}

// earlier is the Run of an earlier call of the request's step that stands in
// the way of a new one: the last Run of a call in req.After that has not
// ended, or that ended saying a lost run of it may be alive. It is nil when
// there is none, and when the request's own Run is already recorded, which
// is re-attached to whatever the earlier ones say. The Runs are read through
// the port, as the request's principal, once this package's own reading is
// done.
//
// runIDs is the Runs that were read, for the admission to find unchanged
// under its lock.
func (s *Service) earlier(ctx context.Context, req Request) (_ *runs.RunStatus, runIDs []int, _ error) {
	runIDs, err := s.earlierRuns(ctx, req)
	if err != nil {
		return nil, nil, err
	}
	for _, runID := range runIDs {
		status, err := s.admitter.ObserveRun(ctx, runID, req.Principal)
		if err != nil {
			return nil, nil, err
		}
		if status.Status == atc.RunStatusRunning || status.Interruption.MayBeAlive() {
			return &status, nil, nil
		}
	}
	return nil, runIDs, nil
}

func (s *Service) earlierRuns(ctx context.Context, req Request) ([]int, error) {
	tx, err := s.admitter.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	return earlierRunsIn(ctx, tx, req)
}

// earlierRunsIn is the last Run of each call in req.After, in the order the
// calls were first made; none when the request's own Run is recorded.
func earlierRunsIn(ctx context.Context, tx runs.Tx, req Request) ([]int, error) {
	var recorded bool
	err := tx.QueryRowContext(ctx, `
		SELECT EXISTS (
			SELECT 1 FROM composition_iterations i
			JOIN composition_calls c ON c.id = i.call_id
			WHERE c.build_id = $1 AND c.plan_id = $2 AND i.ordinal = $3
		)
	`, req.BuildID, string(req.PlanID), req.Readmission+1).Scan(&recorded)
	if err != nil || recorded {
		return nil, err
	}

	plans := make([]string, len(req.After))
	for i, plan := range req.After {
		plans[i] = string(plan)
	}
	rows, err := tx.QueryContext(ctx, `
		SELECT DISTINCT ON (c.id) i.run_id FROM composition_calls c
		JOIN composition_iterations i ON i.call_id = c.id
		WHERE c.build_id = $1 AND c.plan_id = ANY($2)
		ORDER BY c.id, i.ordinal DESC
	`, req.BuildID, pq.Array(plans))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var runIDs []int
	for rows.Next() {
		var runID int
		if err := rows.Scan(&runID); err != nil {
			return nil, err
		}
		runIDs = append(runIDs, runID)
	}
	return runIDs, rows.Err()
}

// Observe reads a child run's status through the port. It holds no
// transaction of this package's: the port opens and finishes its own.
func (s *Service) Observe(ctx context.Context, runID int, principal runs.Principal) (runs.RunStatus, error) {
	return s.admitter.ObserveRun(ctx, runID, principal)
}

// RunsOfBuild reads the last run of every call the build made, in the order
// the calls were first made, through the port and as the principal. It is
// what a build has by way of child runs whatever its plan reached this time:
// the calls are this package's record, written with each admission. A build
// that made no call has none, and the port is not asked.
func (s *Service) RunsOfBuild(ctx context.Context, buildID int, principal runs.Principal) ([]runs.RunStatus, error) {
	runIDs, err := s.lastRuns(ctx, buildID)
	if err != nil {
		return nil, err
	}
	statuses := make([]runs.RunStatus, 0, len(runIDs))
	for _, runID := range runIDs {
		status, err := s.admitter.ObserveRun(ctx, runID, principal)
		if err != nil {
			return nil, err
		}
		statuses = append(statuses, status)
	}
	return statuses, nil
}

func (s *Service) lastRuns(ctx context.Context, buildID int) ([]int, error) {
	tx, err := s.admitter.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()

	rows, err := tx.QueryContext(ctx, `
		SELECT DISTINCT ON (c.id) i.run_id FROM composition_calls c
		JOIN composition_iterations i ON i.call_id = c.id
		WHERE c.build_id = $1
		ORDER BY c.id, i.ordinal DESC
	`, buildID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var runIDs []int
	for rows.Next() {
		var runID int
		if err := rows.Scan(&runID); err != nil {
			return nil, err
		}
		runIDs = append(runIDs, runID)
	}
	return runIDs, rows.Err()
}

// Cancel asks the port to stop a child run. It is nil for a run already being
// cancelled or already finished, as the port is.
func (s *Service) Cancel(ctx context.Context, runID int, principal runs.Principal, reason string) error {
	return s.admitter.CancelRun(ctx, runID, principal, reason)
}

// record writes the join to the Run the port decided on. A stale call row for
// the same (build_id, plan_id) -- one recorded before run_pipeline admitted
// through the versioned port, or one whose iteration was lost -- is repointed
// at the admitted Run rather than allowed to refuse it.
func (s *Service) record(ctx context.Context, tx runs.Tx, req Request, run runs.Run) error {
	// A readmission is recorded under the call its first Run made, whose
	// digest it must present: the call row is kept, never overwritten.
	if req.Readmission > 0 {
		var (
			callID   int64
			recorded string
		)
		err := tx.QueryRowContext(ctx, `SELECT id, input_digest FROM composition_calls WHERE build_id = $1 AND plan_id = $2`,
			req.BuildID, string(req.PlanID)).Scan(&callID, &recorded)
		if err != nil {
			return err
		}
		if recorded != req.InputDigest {
			return DigestConflictError{Recorded: recorded, Presented: req.InputDigest}
		}
		_, err = tx.ExecContext(ctx, `
			INSERT INTO composition_iterations (call_id, ordinal, run_id) VALUES ($1, $2, $3)
			ON CONFLICT (call_id, ordinal) DO UPDATE SET run_id = EXCLUDED.run_id
		`, callID, req.Readmission+1, run.ID)
		return err
	}

	var callID int64
	err := tx.QueryRowContext(ctx, `
		INSERT INTO composition_calls (build_id, plan_id, input_digest)
		VALUES ($1, $2, $3)
		ON CONFLICT (build_id, plan_id) DO UPDATE SET input_digest = EXCLUDED.input_digest
		RETURNING id
	`, req.BuildID, string(req.PlanID), req.InputDigest).Scan(&callID)
	if err != nil {
		return err
	}

	_, err = tx.ExecContext(ctx, `
		INSERT INTO composition_iterations (call_id, ordinal, run_id) VALUES ($1, 1, $2)
		ON CONFLICT (call_id, ordinal) DO UPDATE SET run_id = EXCLUDED.run_id
	`, callID, run.ID)

	return err
}

// verify checks a replay against the digest the admitting call recorded. A
// replay whose join is missing, or names another Run, is re-recorded against
// the Run the port replayed: the key decided, and the join only follows it.
func (s *Service) verify(ctx context.Context, tx runs.Tx, req Request, run runs.Run) error {
	var (
		recordedDigest string
		recordedRunID  int
	)

	err := tx.QueryRowContext(ctx, `
		SELECT c.input_digest, i.run_id
		FROM composition_calls c
		JOIN composition_iterations i ON i.call_id = c.id AND i.ordinal = $3
		WHERE c.build_id = $1 AND c.plan_id = $2
	`, req.BuildID, string(req.PlanID), req.Readmission+1).Scan(&recordedDigest, &recordedRunID)
	if errors.Is(err, sql.ErrNoRows) || (err == nil && recordedRunID != run.ID) {
		return s.record(ctx, tx, req, run)
	}
	if err != nil {
		return err
	}

	if recordedDigest != req.InputDigest {
		return DigestConflictError{Recorded: recordedDigest, Presented: req.InputDigest}
	}

	return nil
}
