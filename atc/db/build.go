package db

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"math"
	"strconv"
	"time"

	"github.com/jackc/pgerrcode"
	"github.com/jackc/pgx/v5/pgconn"

	"code.cloudfoundry.org/lager/v3"
	sq "github.com/Masterminds/squirrel"
	"github.com/concourse/concourse/atc/creds"
	"github.com/concourse/concourse/vars"
	"go.opentelemetry.io/otel/propagation"

	"github.com/concourse/concourse/atc"
	"github.com/concourse/concourse/atc/db/encryption"
	"github.com/concourse/concourse/atc/db/lock"
	"github.com/concourse/concourse/atc/event"
	"github.com/concourse/concourse/atc/util"
	"github.com/concourse/concourse/tracing"
)

const schema = "exec.v2"

var ErrSetByNewerBuild = errors.New("pipeline set by a newer build")

type BuildInput struct {
	Name       string
	Version    atc.Version
	ResourceID int

	FirstOccurrence bool
	ResolveError    string

	Context SpanContext
}

func (bi BuildInput) SpanContext() propagation.TextMapCarrier {
	return bi.Context
}

type BuildOutput struct {
	Name    string
	Version atc.Version
}

type BuildStatus string

const (
	BuildStatusPending   BuildStatus = "pending"
	BuildStatusStarted   BuildStatus = "started"
	BuildStatusAborted   BuildStatus = "aborted"
	BuildStatusSucceeded BuildStatus = "succeeded"
	BuildStatusFailed    BuildStatus = "failed"
	BuildStatusErrored   BuildStatus = "errored"
)

func (status BuildStatus) String() string {
	return string(status)
}

var buildsQuery = psql.Select(`
		b.id,
		b.name,
		b.job_id,
		b.resource_id,
		b.resource_type_id,
		b.team_id,
		b.status,
		b.manually_triggered,
		b.created_by,
		b.scheduled,
		b.schema,
		b.private_plan,
		b.public_plan,
		b.create_time,
		b.start_time,
		b.end_time,
		b.reap_time,
		COALESCE(j.name, b.run_job_name),
		r.name,
		b.pipeline_id,
		p.name,
		p.instance_vars,
		(SELECT template_pipeline_id FROM pipeline_runs WHERE id = COALESCE(b.pipeline_run_id, p.pipeline_run_id)),
		(SELECT name FROM pipelines WHERE id = (SELECT template_pipeline_id FROM pipeline_runs WHERE id = COALESCE(b.pipeline_run_id, p.pipeline_run_id))),
		(SELECT cache_scope FROM pipelines WHERE id = (SELECT template_pipeline_id FROM pipeline_runs WHERE id = COALESCE(b.pipeline_run_id, p.pipeline_run_id))),
		b.pipeline_run_id,
		p.pipeline_run_id AS payload_pipeline_run_id,
		b.run_job_name,
		b.run_job_key,
		t.name,
		b.nonce,
		b.aborted,
		b.completed,
		b.inputs_ready,
		COALESCE(b.rerun_of, b.rerun_of_old) AS rerun_of,
		rb.name,
		b.rerun_number,
		b.span_context,
		COALESCE(bc.comment, ''),
		b.interruption,
		b.interrupted_build_id
	`).
	From("builds b").
	JoinClause("LEFT OUTER JOIN jobs j ON b.job_id = j.id").
	JoinClause("LEFT OUTER JOIN resources r ON b.resource_id = r.id").
	JoinClause("LEFT OUTER JOIN pipelines p ON b.pipeline_id = p.id").
	JoinClause("LEFT OUTER JOIN teams t ON b.team_id = t.id").
	JoinClause("LEFT OUTER JOIN builds rb ON (rb.id = b.rerun_of OR rb.id = b.rerun_of_old)").
	JoinClause("LEFT OUTER JOIN build_comments bc ON b.id = bc.build_id")

var latestCompletedBuildQuery = psql.Select("max(id)").
	From("builds").
	Where(sq.Expr(`status NOT IN ('pending', 'started')`))

type Build interface {
	PipelineRef

	ID() int
	Name() string

	RunStateID() string

	TeamID() int
	TeamName() string

	Job() (Job, bool, error)

	// AllAssociatedTeamNames is only meaningful for check build. For a global
	// resource's check build, it may associate to resources across multiple
	// teams.
	AllAssociatedTeamNames() []string

	JobID() int
	JobName() string

	ResourceID() int
	ResourceName() string

	ResourceTypeID() int

	Schema() string
	PrivatePlan() atc.Plan
	PublicPlan() *json.RawMessage
	HasPlan() bool
	Comment() string
	Status() BuildStatus
	CreateTime() time.Time
	StartTime() time.Time
	EndTime() time.Time
	ReapTime() time.Time
	IsManuallyTriggered() bool
	IsScheduled() bool
	IsRunning() bool
	IsCompleted() bool
	InputsReady() bool
	RerunOf() int
	RerunOfName() string
	RerunNumber() int
	// Interruption is what ended the build, when it ended errored because a
	// step's pod was lost with its node; nil for every other build.
	Interruption() *atc.BuildInterruption
	// InterruptedBuildID is the build whose interruption this rerun was
	// created for automatically; 0 for a build a person or the scheduler made.
	InterruptedBuildID() int
	CreatedBy() *string
	RunJobName() string
	RunJobKey() string
	TaskCacheIdentity() (atc.TaskCacheIdentity, bool)

	LagerData() lager.Data
	TracingAttrs() tracing.Attrs

	Reload() (bool, error)

	ResourcesChecked() (bool, error)

	AcquireTrackingLock(logger lager.Logger, interval time.Duration) (lock.Lock, bool, error)

	Interceptible() (bool, error)
	Preparation() (BuildPreparation, bool, error)

	Start(atc.Plan) (bool, error)
	Finish(BuildStatus) error
	// FinishInterrupted finishes the build errored, records the interruption
	// that ended it and, in the same transaction, creates its automatic rerun
	// when it is due one (see InterruptionRerun).
	FinishInterrupted(InterruptedBuild) (InterruptionRerun, error)
	// NoteLostRunMayBeAlive records that a step of the build left a lost
	// run that may still be running its command. It is written when that is
	// learnt, not with the build's status, so it holds whatever the build
	// ends as -- succeeded and aborted included -- and whoever finishes it;
	// the build's Run reads it when the Run publishes (ADR-0017). Saying it
	// twice changes nothing.
	NoteLostRunMayBeAlive() error
	// LostRunMayBeAlive reads, from the database, whether the build was
	// said to have left such a run: by this run of it or by a web before.
	LostRunMayBeAlive() (bool, error)
	// EndedRunExecutionPlans is the plans of the build's exact executions
	// whose commands are known to have ended: those closed with an outcome,
	// a stop or as never started, and those closed as lost with the pod
	// known dead. A pod of such a step that is still there ran no command:
	// it is the pause pod a web made when it ran the step again, and the
	// execution was not started in it. One closed as lost with its pod not
	// shown dead is not among them: its pod is asked about.
	EndedRunExecutionPlans() (map[atc.PlanID]bool, error)
	// HasOpenRunExecution reports whether an exact execution of the build
	// has no closure yet: such a build does not finish (ErrRunExecutionOpen)
	// until something closes it.
	HasOpenRunExecution() (bool, error)
	// OfPipelineRun reports whether the build is a build of a pipeline
	// run: one whose terminal publication reads what the build says.
	OfPipelineRun() bool

	Variables(lager.Logger, creds.Secrets, creds.VarSourcePool) (vars.Variables, error)

	SetComment(string) error
	SetInterceptible(bool) error

	Events(uint) (EventSource, error)
	EventPage(context.Context, atc.BuildEventPageRequest) (atc.BuildEventPage, error)
	SaveEvent(event atc.Event) error

	Artifacts() ([]WorkerArtifact, error)
	Artifact(artifactID int) (WorkerArtifact, error)

	SaveOutput(string, ResourceCache, atc.Source, atc.Version, ResourceConfigMetadataFields, string, string) error
	AdoptInputsAndPipes() ([]BuildInput, bool, error)
	AdoptRerunInputsAndPipes() ([]BuildInput, bool, error)

	Resources() ([]BuildInput, []BuildOutput, error)
	SaveImageResourceVersion(ResourceCache) error

	Delete() (bool, error)
	MarkAsAborted() error
	IsAborted() bool
	IsAbortedInDB() (bool, error)
	// HasStepContainers reports whether a container has been made for a
	// step of the build. Before the build's plan is run it says that
	// something ran the plan before: a web before this one, or this one on
	// an earlier tracking of the build.
	HasStepContainers() (bool, error)
	// StepContainerPlans is the plan each container made for a step of the
	// build was made for, by the container's handle. A step's pod carries
	// that handle, so it says which part of the plan a pod is of.
	StepContainerPlans() (map[string]atc.PlanID, error)
	AbortSignal() (signal *NotifySignal, unlisten func(), err error)

	SpanContext() propagation.TextMapCarrier

	SavePipeline(
		pipelineRef atc.PipelineRef,
		teamId int,
		config atc.Config,
		from ConfigVersion,
		initiallyPaused bool,
	) (Pipeline, bool, error)

	ResourceCacheUser() ResourceCacheUser
	ContainerOwner(atc.PlanID) ContainerOwner

	OnCheckBuildStart() error
}

type build struct {
	pipelineRef

	id          int
	name        string
	status      BuildStatus
	scheduled   bool
	inputsReady bool

	teamID   int
	teamName string
	comment  string

	jobID   int
	jobName string

	resourceID   int
	resourceName string

	resourceTypeID int

	payloadPipelineRunID int

	isManuallyTriggered bool

	createdBy  *string
	runJobName string
	runJobKey  string

	// templateCacheScope is the cache_scope declared by this build's
	// template, carried inline because TaskCacheIdentity is on the step-build
	// path and must not pay for a second read.
	templateCacheScope string

	rerunOf     int
	rerunOfName string
	rerunNumber int

	interruption       *atc.BuildInterruption
	interruptedBuildID int

	schema      string
	privatePlan atc.Plan
	publicPlan  *json.RawMessage

	createTime time.Time
	startTime  time.Time
	endTime    time.Time
	reapTime   time.Time

	aborted   bool
	completed bool

	spanContext SpanContext

	eventIdSeq util.SequenceGenerator
}

func newEmptyBuild(conn DbConn, lockFactory lock.LockFactory) *build {
	return &build{pipelineRef: pipelineRef{conn: conn, lockFactory: lockFactory}}
}

var errBuildDisappeared = errors.New("build disappeared from db")
var ErrBuildHasNoPipeline = errors.New("build has no pipeline")

type ResourceNotFoundInPipeline struct {
	Resource string
	Pipeline string
}

func (r ResourceNotFoundInPipeline) Error() string {
	return fmt.Sprintf("resource %s not found in pipeline %s", r.Resource, r.Pipeline)
}

// LagerData returns attributes which are to be emitted in logs pertaining to
// the build.
func (b *build) LagerData() lager.Data {
	data := lager.Data{
		"build_id": b.id,
		"build":    b.name,
		"team":     b.teamName,
	}

	if b.pipelineID != 0 {
		data["pipeline"] = b.pipelineName
	}

	if b.jobID != 0 {
		data["job"] = b.jobName
	}

	if b.resourceID != 0 {
		data["resource"] = b.resourceName
	}

	return data
}

// TracingAttrs returns attributes which are to be emitted in spans and metrics
// pertaining to the build. Metrics emitters may depend on specific attribute
// names being set.
func (b *build) TracingAttrs() tracing.Attrs {
	data := tracing.Attrs{
		"build_id":  strconv.Itoa(b.id),
		"build":     b.name,
		"team_name": b.teamName,
	}

	if b.pipelineID != 0 {
		data["pipeline"] = b.pipelineName
	}

	if b.jobID != 0 {
		data["job"] = b.jobName
	}

	if b.resourceID != 0 {
		data["resource"] = b.resourceName
	}

	return data
}

func (b *build) ID() int                              { return b.id }
func (b *build) Name() string                         { return b.name }
func (b *build) RunStateID() string                   { return fmt.Sprintf("build:%v", b.id) }
func (b *build) JobID() int                           { return b.jobID }
func (b *build) JobName() string                      { return b.jobName }
func (b *build) ResourceID() int                      { return b.resourceID }
func (b *build) ResourceName() string                 { return b.resourceName }
func (b *build) ResourceTypeID() int                  { return b.resourceTypeID }
func (b *build) TeamID() int                          { return b.teamID }
func (b *build) TeamName() string                     { return b.teamName }
func (b *build) AllAssociatedTeamNames() []string     { return []string{b.teamName} }
func (b *build) IsManuallyTriggered() bool            { return b.isManuallyTriggered }
func (b *build) Schema() string                       { return b.schema }
func (b *build) PrivatePlan() atc.Plan                { return b.privatePlan }
func (b *build) PublicPlan() *json.RawMessage         { return b.publicPlan }
func (b *build) HasPlan() bool                        { return string(*b.publicPlan) != "{}" }
func (b *build) CreateTime() time.Time                { return b.createTime }
func (b *build) StartTime() time.Time                 { return b.startTime }
func (b *build) EndTime() time.Time                   { return b.endTime }
func (b *build) ReapTime() time.Time                  { return b.reapTime }
func (b *build) Comment() string                      { return b.comment }
func (b *build) Status() BuildStatus                  { return b.status }
func (b *build) IsScheduled() bool                    { return b.scheduled }
func (b *build) IsRunning() bool                      { return !b.completed }
func (b *build) IsAborted() bool                      { return b.aborted }
func (b *build) IsCompleted() bool                    { return b.completed }
func (b *build) InputsReady() bool                    { return b.inputsReady }
func (b *build) RerunOf() int                         { return b.rerunOf }
func (b *build) RerunOfName() string                  { return b.rerunOfName }
func (b *build) RerunNumber() int                     { return b.rerunNumber }
func (b *build) Interruption() *atc.BuildInterruption { return b.interruption }
func (b *build) InterruptedBuildID() int              { return b.interruptedBuildID }
func (b *build) CreatedBy() *string                   { return b.createdBy }
func (b *build) RunJobName() string                   { return b.runJobName }
func (b *build) RunJobKey() string                    { return b.runJobKey }

// TaskCacheIdentity reports the scope a task cache created by this build is
// keyed on, and whether it has one at all.
//
// A run payload has one only when its template opts in with
// `cache_scope: template`. The run scope is keyed on template identity, so it
// is shared by every run of that template and nothing ever reclaims the bytes
// behind it -- the artifact daemon's sweeper does not walk /caches/, and the
// task cache collector deletes rows, not directories. Defaulting run payloads
// to no scope means a template that declares `caches:` gets ephemeral per-pod
// cache directories (registerCaches does not run, and the container falls
// through to emptyDir) instead of unbounded node-disk growth.
//
// Ordinary pipelines are untouched: their caches stay keyed on their own job.
func (b *build) TaskCacheIdentity() (atc.TaskCacheIdentity, bool) {
	if b.pipelineRunID != 0 && b.templatePipelineID != 0 && b.runJobName != "" {
		if b.templateCacheScope != atc.CacheScopeTemplate {
			return atc.TaskCacheIdentity{}, false
		}
		return atc.TaskCacheIdentity{
			TeamID:             b.teamID,
			TemplatePipelineID: b.templatePipelineID,
			RunJobName:         b.runJobName,
		}, true
	}
	if b.jobID != 0 {
		return atc.TaskCacheIdentity{JobID: b.jobID}, true
	}
	return atc.TaskCacheIdentity{}, false
}

func (b *build) isNewerThanLastCheckOf(input Resource) bool {
	return b.createTime.After(input.LastCheckEndTime())
}

func (b *build) Reload() (bool, error) {
	tx, err := b.conn.Begin()
	if err != nil {
		return false, err
	}
	defer tx.Rollback()

	row := buildsQuery.Where(sq.Eq{"b.id": b.id}).
		RunWith(tx).
		QueryRow()

	err = scanBuild(b, row, b.conn.EncryptionStrategy())
	if err != nil {
		if err == sql.ErrNoRows {
			return false, nil
		}
		return false, err
	}

	err = b.refreshEventIdSeq(tx)
	if err != nil {
		return false, err
	}

	err = tx.Commit()
	if err != nil {
		return false, err
	}

	return true, nil
}

func (b *build) Interceptible() (bool, error) {
	var interceptible bool

	err := psql.Select("interceptible").
		From("builds").
		Where(sq.Eq{
			"id": b.id,
		}).
		RunWith(b.conn).
		QueryRow().Scan(&interceptible)

	if err != nil {
		return true, err
	}

	return interceptible, nil
}

func (b *build) Job() (Job, bool, error) {
	row := jobsQuery.Where(sq.Eq{
		"j.id":     b.JobID(),
		"j.active": true,
	}).RunWith(b.conn).QueryRow()

	job := newEmptyJob(b.conn, b.lockFactory)
	err := scanJob(job, row)

	if err != nil {
		if err == sql.ErrNoRows {
			return nil, false, nil
		}

		return nil, false, err
	}

	return job, true, nil
}

func (b *build) SetComment(comment string) error {
	_, err := psql.Insert("build_comments").
		Columns("build_id", "comment").
		Values(b.id, comment).
		Suffix("ON CONFLICT (build_id) DO UPDATE SET comment = EXCLUDED.comment").
		RunWith(b.conn).
		Exec()

	if err != nil {
		return err
	}

	return nil
}

func (b *build) SetInterceptible(i bool) error {
	rows, err := psql.Update("builds").
		Set("interceptible", i).
		Where(sq.Eq{
			"id": b.id,
		}).
		RunWith(b.conn).
		Exec()
	if err != nil {
		return err
	}

	affected, err := rows.RowsAffected()
	if err != nil {
		return err
	}

	if affected == 0 {
		return errBuildDisappeared
	}

	return nil
}

func (b *build) ResourcesChecked() (bool, error) {
	var notChecked bool
	err := b.conn.QueryRow(`
		SELECT EXISTS (
			SELECT 1
			FROM resources r
			JOIN job_inputs ji ON ji.resource_id = r.id
			JOIN resource_config_scopes rs ON r.resource_config_scope_id = rs.id
			WHERE ji.job_id = $1
			AND rs.last_check_end_time < $2
			AND NOT EXISTS (
				SELECT
				FROM resource_pins
				WHERE resource_id = r.id
			)
		)`, b.jobID, b.createTime).Scan(&notChecked)
	if err != nil {
		return false, err
	}

	return !notChecked, nil
}

func (b *build) Start(plan atc.Plan) (bool, error) {
	tx, err := b.conn.Begin()
	if err != nil {
		return false, err
	}

	defer Rollback(tx)

	started, err := b.start(tx, plan)
	if err != nil {
		return false, err
	}

	err = tx.Commit()
	if err != nil {
		return false, err
	}

	if !started {
		return false, nil
	}

	err = b.conn.Bus().Notify(buildEventsChannel(b.id))
	if err != nil {
		return false, err
	}

	err = b.conn.Bus().Notify(atc.ComponentBuildTracker)
	if err != nil {
		return false, err
	}

	return true, nil
}

func (b *build) start(tx Tx, plan atc.Plan) (bool, error) {
	if b.pipelineRunID != 0 {
		run, err := lockPipelineRun(tx, b.pipelineRunID)
		if err != nil {
			return false, err
		}
		if run.Status() != atc.RunStatusRunning {
			return false, ErrPipelineRunNotRunning
		}
		if run.CancellationRequested() {
			return false, ErrPipelineRunCancelling
		}
		payloadID, found := run.PayloadID()
		if !found || payloadID != b.pipelineID {
			return false, ErrPipelineRunPayloadGone
		}
	}

	metadata, err := json.Marshal(plan)
	if err != nil {
		return false, err
	}

	encryptedPlan, nonce, err := b.conn.EncryptionStrategy().Encrypt([]byte(metadata))
	if err != nil {
		return false, err
	}

	var startTime time.Time
	err = psql.Update("builds").
		Set("status", BuildStatusStarted).
		Set("start_time", sq.Expr("now()")).
		Set("schema", schema).
		Set("private_plan", encryptedPlan).
		Set("public_plan", plan.Public()).
		Set("nonce", nonce).
		Where(sq.Eq{
			"id":      b.id,
			"status":  "pending",
			"aborted": false,
		}).
		Suffix("RETURNING start_time").
		RunWith(tx).
		QueryRow().
		Scan(&startTime)
	if err != nil {
		if err == sql.ErrNoRows {
			return false, nil
		}
		return false, err
	}

	err = b.saveEvent(tx, event.Status{
		Status: atc.StatusStarted,
		Time:   startTime.Unix(),
	})
	if err != nil {
		return false, err
	}

	return true, nil
}

func (b *build) Finish(status BuildStatus) error {
	return b.finish(context.Background(), status, nil, nil)
}

func (b *build) finish(ctx context.Context, status BuildStatus, cancellation *runCancellationCommit, lost *interruptedFinish) error {
	tx, err := b.conn.BeginTx(ctx, nil)
	if err != nil {
		return err
	}

	defer Rollback(tx)
	if cancellation != nil {
		completed, err := cancellation.prepareBuild(ctx, tx, b.id)
		if err != nil {
			return err
		}
		if completed {
			if err := cancellation.check(ctx, tx); err != nil {
				return err
			}
			return tx.Commit()
		}
	}

	var runID sql.NullInt64
	if err = tx.QueryRow("SELECT pipeline_run_id FROM builds WHERE id = $1", b.id).Scan(&runID); err != nil {
		return err
	}
	if runID.Valid {
		run, lockErr := lockPipelineRun(tx, int(runID.Int64))
		if lockErr != nil {
			return lockErr
		}
		// Once the Run publishes, a repeated exact completion is harmless, but
		// changing a selected build would contradict its immutable observation.
		if run.Status() != atc.RunStatusRunning {
			var complete bool
			var previous BuildStatus
			if err := tx.QueryRow(`SELECT completed,status FROM builds WHERE id=$1`, b.id).Scan(&complete, &previous); err != nil {
				return err
			}
			if complete && previous == status {
				return nil
			}
			return ErrPipelineRunNotRunning
		}
		var aborted bool
		if err = tx.QueryRow(`SELECT aborted FROM builds WHERE id=$1 FOR UPDATE`, b.id).Scan(&aborted); err != nil {
			return err
		}
		var outputPending bool
		if err = tx.QueryRow(`SELECT EXISTS (
			SELECT 1 FROM pipeline_run_captures s
			JOIN hangar_captures c USING (execution_id, output_name)
			WHERE s.build_id=$1 AND NOT CASE c.state
				WHEN 'published' THEN ($2 IN ('succeeded','failed','errored') AND NOT $3) OR ($2='aborted' AND $3)
				WHEN 'discarded' THEN $2 IN ('failed','errored','aborted')
				WHEN 'failed' THEN $2 IN ('failed','errored','aborted')
				ELSE false END)`, b.id, string(status), aborted).Scan(&outputPending); err != nil {
			return err
		}
		// A Run-owned capture must settle before an externally terminal build:
		// a published capture for a build that ran to completion, or one that
		// was discarded or failed for a build that did not succeed. Aggregate result
		// publication remains the Run terminalizer's separate transaction.
		// Aborting a build is scoped to that build: open work it cannot close
		// itself becomes its build closure, never its Run's cancellation.
		requestClosure := func(pending error) error {
			if !aborted || status != BuildStatusAborted || cancellation != nil || run.CancellationRequested() {
				return pending
			}
			if err := recordBuildClosure(ctx, tx, int(runID.Int64), b.id); err != nil {
				return err
			}
			if err := tx.Commit(); err != nil {
				return err
			}
			return pending
		}
		if outputPending && status == BuildStatusSucceeded && !aborted {
			var lost bool
			if err = tx.QueryRow(`SELECT EXISTS (
				SELECT 1 FROM pipeline_run_captures s
				JOIN hangar_captures c USING (execution_id, output_name)
				WHERE s.build_id=$1 AND c.state IN ('discarded','failed'))`, b.id).Scan(&lost); err != nil {
				return err
			}
			if lost {
				return atc.ErrRunOutputLost
			}
		}
		if outputPending {
			return requestClosure(atc.ErrRunOutputPending)
		}
		var executionClosed bool
		if err = tx.QueryRow(`SELECT run_execution_closed($1)`, b.id).Scan(&executionClosed); err != nil {
			return err
		}
		if !executionClosed {
			return requestClosure(atc.ErrRunExecutionOpen)
		}
	}

	// A build is finished by an interruption once. A finish that finds it
	// already completed (a second web, a repeated call) records nothing and
	// reruns nothing: the row lock makes the two take turns, and the second
	// reads what the first committed.
	//
	// The lock is the one the UPDATE below takes anyway (NO KEY UPDATE),
	// taken early. It must not be FOR UPDATE: that conflicts with the KEY
	// SHARE a foreign key check takes on this row, and a transaction holding
	// the job's row while it points at this build (jobs.next_build_id, a
	// rerun's rerun_of) would deadlock with this one, which goes on to take
	// the job's row. Every finish locks its build's row and then the job's.
	if lost != nil {
		var completed bool
		if err = tx.QueryRow(`SELECT completed FROM builds WHERE id = $1 FOR NO KEY UPDATE`, b.id).Scan(&completed); err != nil {
			return err
		}
		if completed {
			lost = nil
		}
	}

	var endTime time.Time

	updateBuilder := psql.Update("builds").
		Set("status", status).
		Set("end_time", sq.Expr("now()")).
		Set("completed", true).
		Set("private_plan", nil).
		Set("nonce", nil).
		Where(sq.Eq{"id": b.id}).
		Suffix("RETURNING end_time")

	// Non-succeeded completed builds have no useful container state to
	// hijack into (especially on K8s where pods terminate), so mark them
	// non-interceptible immediately so the container collector can GC
	// their pods without waiting for the build collector's grace-period
	// logic.
	if status != BuildStatusSucceeded {
		updateBuilder = updateBuilder.Set("interceptible", false)
	}

	if lost != nil {
		// The record says, beside what was lost, the two things that keep
		// anything from being run in the build's place: a lost run that may
		// be alive, and a job that turned repeats off. A job's build reads
		// them here for its own rerun; a Run's build keeps them for its Run
		// (runInterruption).
		//
		// A lost run may be alive on an answer only. Pods that could not be
		// asked about, and a child run that was not seen to stop, are
		// recorded as what they are: they keep a job's build from its rerun
		// and say nothing of a lost run.
		lost.Interruption.LostRunMayBeAlive = lost.CommandMayBeAlive || lost.EarlierPodMayBeAlive != ""
		lost.Interruption.EarlierPodsUnanswered = lost.EarlierPodsUnanswered != ""
		lost.Interruption.StoppedChildRunNotSeenToEnd = lost.StoppedChildRun != ""
		lost.Interruption.RepeatOff = lost.optedOut || lost.unreadable != nil || lost.jobGone
		recorded, err := json.Marshal(lost.Interruption)
		if err != nil {
			return err
		}
		updateBuilder = updateBuilder.Set("interruption", recorded)
		// The word is the build's whatever it ends as (NoteLostRunMayBeAlive);
		// a build ended by the interruption says it here too.
		if lost.Interruption.LostRunMayBeAlive {
			updateBuilder = updateBuilder.Set("lost_run_may_be_alive", true)
		}
	}

	err = updateBuilder.RunWith(tx).
		QueryRow().
		Scan(&endTime)
	if err != nil {
		return err
	}

	// The rerun, or why there is none, is said before the status event: the
	// status event is the last a reader of the build's events waits for.
	if lost != nil {
		if err = b.rerunInterrupted(tx, lost); err != nil {
			return err
		}
	}

	err = b.saveEvent(tx, event.Status{
		Status: atc.BuildStatus(status),
		Time:   endTime.Unix(),
	})
	if err != nil {
		return err
	}

	if b.jobID != 0 && status == BuildStatusSucceeded {
		_, err = psql.Delete("build_image_resource_caches").
			Where(sq.And{
				sq.Eq{
					"job_id": b.jobID,
				},
				sq.Lt{
					"build_id": b.id,
				},
			}).
			RunWith(tx).
			Exec()
		if err != nil {
			return err
		}

		rows, err := psql.Select("o.resource_id", "o.version_digest").
			From("build_resource_config_version_outputs o").
			Where(sq.Eq{
				"o.build_id": b.id,
			}).
			RunWith(tx).
			Query()
		if err != nil {
			return err
		}

		defer Close(rows)

		uniqueVersions := map[AlgorithmVersion]bool{}
		outputVersions := map[string][]string{}
		for rows.Next() {
			var resourceID int
			var version string

			err = rows.Scan(&resourceID, &version)
			if err != nil {
				return err
			}

			resourceVersion := AlgorithmVersion{
				ResourceID: resourceID,
				Version:    ResourceVersion(version),
			}

			if !uniqueVersions[resourceVersion] {
				resID := strconv.Itoa(resourceID)
				outputVersions[resID] = append(outputVersions[resID], version)

				uniqueVersions[resourceVersion] = true
			}
		}

		rows, err = psql.Select("i.resource_id", "i.version_digest").
			From("build_resource_config_version_inputs i").
			Where(sq.Eq{
				"i.build_id": b.id,
			}).
			RunWith(tx).
			Query()
		if err != nil {
			return err
		}

		defer Close(rows)

		for rows.Next() {
			var resourceID int
			var version string

			err = rows.Scan(&resourceID, &version)
			if err != nil {
				return err
			}

			resourceVersion := AlgorithmVersion{
				ResourceID: resourceID,
				Version:    ResourceVersion(version),
			}

			if !uniqueVersions[resourceVersion] {
				resID := strconv.Itoa(resourceID)
				outputVersions[resID] = append(outputVersions[resID], version)

				uniqueVersions[resourceVersion] = true
			}
		}

		outputsJSON, err := json.Marshal(outputVersions)
		if err != nil {
			return err
		}

		var rerunOf sql.NullInt64
		if b.rerunOf != 0 {
			rerunOf = sql.NullInt64{Int64: int64(b.rerunOf), Valid: true}
		}

		_, err = psql.Insert("successful_build_outputs").
			Columns("build_id", "job_id", "rerun_of", "outputs").
			Values(b.id, b.jobID, rerunOf, outputsJSON).
			RunWith(tx).
			Exec()
		if err != nil {
			return err
		}

		// recursively archive any child pipelines. This is likely the most common case for
		// automatic archiving so it's worth it to make the feedback more instantenous rather
		// than relying on GC
		pipelineRows, err := pipelinesQuery.
			Prefix(`
WITH RECURSIVE pipelines_to_archive AS (
	SELECT id from pipelines where archived = false AND parent_job_id = $1 AND parent_build_id < $2
	UNION
	SELECT p.id from pipelines p join jobs j on p.parent_job_id = j.id join pipelines_to_archive on j.pipeline_id = pipelines_to_archive.id
)`,
				b.jobID, b.id,
			).
			Where("EXISTS(SELECT 1 FROM pipelines_to_archive pa WHERE pa.id = p.id)").
			RunWith(tx).
			Query()

		if err != nil {
			return err
		}
		defer pipelineRows.Close()

		err = archivePipelines(tx, b.conn, b.lockFactory, pipelineRows)
		if err != nil {
			return err
		}
	}

	if b.jobID != 0 {
		err = requestScheduleOnDownstreamJobs(tx, b.jobID)
		if err != nil {
			return err
		}

		err = updateTransitionBuildForJob(tx, b.jobID, b.id, status, b.rerunOf)
		if err != nil {
			return err
		}

		latestNonRerunID, err := latestCompletedNonRerunBuild(tx, b.jobID)
		if err != nil {
			return err
		}

		err = updateLatestCompletedBuildForJob(tx, b.jobID, latestNonRerunID)
		if err != nil {
			return err
		}

		err = updateNextBuildForJob(tx, b.jobID, latestNonRerunID)
		if err != nil {
			return err
		}
	}
	completedRun := false
	if runID.Valid {
		if completedRun, err = attemptRunCompletion(tx, int(runID.Int64)); err != nil {
			return err
		}
	}
	if cancellation != nil {
		if err := cancellation.check(ctx, tx); err != nil {
			return err
		}
	}

	err = tx.Commit()
	if err != nil {
		return err
	}
	if completedRun {
		announceRunCompletion(b.conn.Bus())
	}
	if cancellation != nil {
		b.conn.Bus().Notify(buildAbortChannel(b.id))
	}

	err = b.conn.Bus().Notify(buildEventsChannel(b.id))
	if err != nil {
		return err
	}

	b.conn.Bus().Notify(atc.ComponentBuildReaper)
	b.conn.Bus().Notify(atc.ComponentCollectorBuilds)
	b.conn.Bus().Notify(atc.ComponentCollectorResourceCacheUses)
	b.conn.Bus().Notify(atc.ComponentCollectorResourceCaches)
	b.conn.Bus().Notify(atc.ComponentCollectorChecks)
	b.conn.Bus().Notify(atc.ComponentCollectorContainers)
	b.conn.Bus().Notify(atc.ComponentK8sWorkerReaper)

	return nil
}

// Variables creates variables for this build. If the build is a one-off build, it
// just uses the global secrets manager. If it belongs to a pipeline, it combines
// the global secrets manager with the pipeline's var_sources.
func (b *build) Variables(logger lager.Logger, globalSecrets creds.Secrets, varSourcePool creds.VarSourcePool) (vars.Variables, error) {
	params := creds.SecretLookupParams{
		Team:         b.teamName,
		Pipeline:     b.pipelineName,
		InstanceVars: b.pipelineInstanceVars,
		Job:          b.jobName,
	}

	// "fly execute" generated build will have no pipeline.
	if b.pipelineID == 0 {
		return creds.NewVariables(globalSecrets, params, false), nil
	}
	pipeline, found, err := b.Pipeline()
	if err != nil {
		return nil, fmt.Errorf("failed to find pipeline: %w", err)
	}
	if !found {
		return nil, errors.New("pipeline not found")
	}

	return pipeline.Variables(logger, globalSecrets, varSourcePool, params)
}

func (b *build) Delete() (bool, error) {
	rows, err := psql.Delete("builds").
		Where(sq.Eq{
			"id": b.id,
		}).
		RunWith(b.conn).
		Exec()
	if err != nil {
		return false, err
	}

	affected, err := rows.RowsAffected()
	if err != nil {
		return false, err
	}

	if affected == 0 {
		return false, errBuildDisappeared
	}

	return true, nil
}

// MarkAsAborted sets the build's aborted flag and sends a notification on the
// build abort channel. The aborted flag ensures that AbortSignal listeners
// detect the abort even if they miss the initial notification.
// Setting aborted also makes Start() return false if the build hasn't started yet.
func (b *build) MarkAsAborted() error {
	tx, err := b.conn.Begin()
	if err != nil {
		return err
	}

	defer Rollback(tx)

	var cancelling bool
	if b.pipelineRunID != 0 {
		run, err := lockPipelineRun(tx, b.pipelineRunID)
		if err != nil {
			return err
		}
		cancelling = run.CancellationRequested()
	}

	_, err = psql.Update("builds").
		Set("aborted", true).
		Where(sq.Eq{"id": b.id}).
		RunWith(tx).
		Exec()
	if err != nil {
		return err
	}

	if b.status == BuildStatusPending && !cancelling {
		err = requestSchedule(tx, b.jobID)
		if err != nil {
			return err
		}
	}

	err = tx.Commit()
	if err != nil {
		return err
	}

	return b.conn.Bus().Notify(buildAbortChannel(b.id))
}

// IsAbortedInDB reads the build's aborted flag straight from the database.
//
// It is the read a signal watcher wants: unlike Reload it writes nothing back
// to the build, so it is safe to call repeatedly while another goroutine is
// reading the same build, and unlike IsAborted it does not answer from a row
// loaded before the abort happened.
func (b *build) IsAbortedInDB() (bool, error) {
	var aborted bool
	err := psql.Select("aborted").
		From("builds").
		Where(sq.Eq{"id": b.id}).
		RunWith(b.conn).
		QueryRow().
		Scan(&aborted)
	if err != nil {
		return false, err
	}

	return aborted, nil
}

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

// AbortSignal returns a NotifySignal that fires when the build is marked as
// aborted. The caller should check IsAbortedInDB() after each signal to
// confirm the abort, since signals may be spurious, and once before waiting,
// since the signal only carries aborts that arrive after it was registered.
// The returned unlisten function must be called when done to clean up the
// listener.
func (b *build) AbortSignal() (*NotifySignal, func(), error) {
	channel := buildAbortChannel(b.id)
	signal, err := b.conn.Bus().ListenSignal(channel)
	if err != nil {
		return nil, nil, err
	}
	unlisten := func() {
		_ = b.conn.Bus().UnlistenSignal(channel, signal)
	}
	return signal, unlisten, nil
}

func (b *build) SaveImageResourceVersion(rc ResourceCache) error {
	var jobID sql.NullInt64
	if b.jobID != 0 {
		jobID = newNullInt64(b.jobID)
	}

	_, err := psql.Insert("build_image_resource_caches").
		Columns("resource_cache_id", "build_id", "job_id").
		Values(rc.ID(), b.id, jobID).
		RunWith(b.conn).
		Exec()
	if err != nil {
		if pgErr, ok := err.(*pgconn.PgError); ok && pgErr.Code == pgerrcode.UniqueViolation {
			return nil
		}

		return err
	}

	return nil
}

func (b *build) AcquireTrackingLock(logger lager.Logger, interval time.Duration) (lock.Lock, bool, error) {
	lock, acquired, err := b.lockFactory.Acquire(
		logger.Session("lock", lager.Data{
			"build_id": b.id,
		}),
		lock.NewBuildTrackingLockID(b.id),
	)
	if err != nil {
		return nil, false, err
	}

	if !acquired {
		return nil, false, nil
	}

	return lock, true, nil
}

func (b *build) refreshEventIdSeq(runner sq.Runner) error {
	var currentEventId sql.NullInt64
	err := psql.Select("max(event_id)").
		From(b.eventsTable()).
		Where(sq.Eq{"build_id": b.id}).
		RunWith(runner).
		QueryRow().
		Scan(&currentEventId)
	if err != nil {
		return err
	}

	seqIdInit := 0
	if currentEventId.Valid {
		seqIdInit = int(currentEventId.Int64) + 1
	}
	b.eventIdSeq = util.NewSequenceGenerator(seqIdInit)
	return nil
}

func (b *build) Preparation() (BuildPreparation, bool, error) {
	if b.jobID == 0 || b.status != BuildStatusPending {
		return BuildPreparation{
			BuildID:             b.id,
			PausedPipeline:      BuildPreparationStatusNotBlocking,
			PausedJob:           BuildPreparationStatusNotBlocking,
			MaxRunningBuilds:    BuildPreparationStatusNotBlocking,
			Inputs:              map[string]BuildPreparationStatus{},
			InputsSatisfied:     BuildPreparationStatusNotBlocking,
			MissingInputReasons: MissingInputReasons{},
		}, true, nil
	}

	var (
		pausedPipeline     bool
		pausedJob          bool
		maxInFlightReached bool
		pipelineID         int
		jobName            string
	)
	err := psql.Select("p.paused, j.paused, j.max_in_flight_reached, j.pipeline_id, j.name").
		From("builds b").
		Join("jobs j ON b.job_id = j.id").
		Join("pipelines p ON j.pipeline_id = p.id").
		Where(sq.Eq{"b.id": b.id}).
		RunWith(b.conn).
		QueryRow().
		Scan(&pausedPipeline, &pausedJob, &maxInFlightReached, &pipelineID, &jobName)
	if err != nil {
		if err == sql.ErrNoRows {
			return BuildPreparation{}, false, nil
		}
		return BuildPreparation{}, false, err
	}

	pausedPipelineStatus := BuildPreparationStatusNotBlocking
	if pausedPipeline {
		pausedPipelineStatus = BuildPreparationStatusBlocking
	}

	pausedJobStatus := BuildPreparationStatusNotBlocking
	if pausedJob {
		pausedJobStatus = BuildPreparationStatusBlocking
	}

	maxInFlightReachedStatus := BuildPreparationStatusNotBlocking
	if maxInFlightReached {
		maxInFlightReachedStatus = BuildPreparationStatusBlocking
	}

	tf := NewTeamFactory(b.conn, b.lockFactory)
	t, found, err := tf.FindTeam(b.teamName)
	if err != nil {
		return BuildPreparation{}, false, err
	}

	if !found {
		return BuildPreparation{}, false, nil
	}

	pipeline, found, err := t.Pipeline(b.PipelineRef())
	if err != nil {
		return BuildPreparation{}, false, err
	}

	if !found {
		return BuildPreparation{}, false, nil
	}

	job, found, err := pipeline.Job(jobName)
	if err != nil {
		return BuildPreparation{}, false, err
	}

	if !found {
		return BuildPreparation{}, false, nil
	}

	config, err := job.Config()
	if err != nil {
		return BuildPreparation{}, false, err
	}

	configInputs := config.Inputs()

	buildInputs, err := job.GetNextBuildInputs()
	if err != nil {
		return BuildPreparation{}, false, err
	}

	resolved := true
	for _, input := range buildInputs {
		if input.ResolveError != "" {
			resolved = false
			break
		}
	}

	inputsSatisfiedStatus := BuildPreparationStatusNotBlocking
	inputs := map[string]BuildPreparationStatus{}
	missingInputReasons := MissingInputReasons{}

	for _, configInput := range configInputs {
		buildInput := BuildInput{}
		found := false
		for _, b := range buildInputs {
			if b.Name == configInput.Name {
				found = true
				buildInput = b
				break
			}
		}

		if found {
			if buildInput.ResolveError == "" {
				if b.IsManuallyTriggered() {
					resource, _, err := pipeline.ResourceByID(buildInput.ResourceID)
					if err != nil {
						return BuildPreparation{}, false, err
					}

					// input is blocking if its last check time is before build create time
					if b.isNewerThanLastCheckOf(resource) {
						inputs[buildInput.Name] = BuildPreparationStatusBlocking
						missingInputReasons.RegisterNoResourceCheckFinished(buildInput.Name)
						inputsSatisfiedStatus = BuildPreparationStatusBlocking
					} else {
						inputs[buildInput.Name] = BuildPreparationStatusNotBlocking
					}
				} else {
					inputs[buildInput.Name] = BuildPreparationStatusNotBlocking
				}
			} else {
				inputs[configInput.Name] = BuildPreparationStatusBlocking
				missingInputReasons.RegisterResolveError(configInput.Name, buildInput.ResolveError)
				inputsSatisfiedStatus = BuildPreparationStatusBlocking
			}
		} else {
			if resolved {
				inputs[configInput.Name] = BuildPreparationStatusBlocking
				missingInputReasons.RegisterMissingInput(configInput.Name)
				inputsSatisfiedStatus = BuildPreparationStatusBlocking
			}
		}
	}

	buildPreparation := BuildPreparation{
		BuildID:             b.id,
		PausedPipeline:      pausedPipelineStatus,
		PausedJob:           pausedJobStatus,
		MaxRunningBuilds:    maxInFlightReachedStatus,
		Inputs:              inputs,
		InputsSatisfied:     inputsSatisfiedStatus,
		MissingInputReasons: missingInputReasons,
	}

	return buildPreparation, true, nil
}

func (b *build) Events(from uint) (EventSource, error) {
	return newBuildEventSource(
		b.id,
		b.eventsTable(),
		b.conn,
		from,
		func(tx Tx, buildID int) (bool, error) {
			completed := false
			err := psql.Select("completed").
				From("builds").
				Where(sq.Eq{"id": buildID}).
				RunWith(tx).
				QueryRow().
				Scan(&completed)
			if err != nil {
				return false, err
			}
			return completed, nil
		},
	)
}

func (b *build) SaveEvent(event atc.Event) error {
	tx, err := b.conn.Begin()
	if err != nil {
		return err
	}

	defer Rollback(tx)

	err = b.saveEvent(tx, event)
	if err != nil {
		return err
	}

	err = tx.Commit()
	if err != nil {
		return err
	}

	return b.conn.Bus().Notify(buildEventsChannel(b.id))
}

func (b *build) Artifact(artifactID int) (WorkerArtifact, error) {

	artifact := artifact{
		conn: b.conn,
	}

	err := psql.Select("id", "name", "created_at").
		From("worker_artifacts").
		Where(sq.Eq{
			"id": artifactID,
		}).
		RunWith(b.conn).
		Scan(&artifact.id, &artifact.name, &artifact.createdAt)

	return &artifact, err
}

func (b *build) Artifacts() ([]WorkerArtifact, error) {
	artifacts := []WorkerArtifact{}

	rows, err := psql.Select("id", "name", "created_at").
		From("worker_artifacts").
		Where(sq.Eq{
			"build_id": b.id,
		}).
		RunWith(b.conn).
		Query()
	if err != nil {
		return nil, err
	}

	defer Close(rows)

	for rows.Next() {
		wa := artifact{
			conn:    b.conn,
			buildID: b.id,
		}

		err = rows.Scan(&wa.id, &wa.name, &wa.createdAt)
		if err != nil {
			return nil, err
		}

		artifacts = append(artifacts, &wa)
	}

	return artifacts, nil
}

func (b *build) SaveOutput(
	resourceType string,
	imageResourceCache ResourceCache,
	source atc.Source,
	version atc.Version,
	metadata ResourceConfigMetadataFields,
	outputName string,
	resourceName string,
) error {
	// We should never save outputs for builds without a Pipeline ID because
	// One-off Builds will never have Put steps. This shouldn't happen, but
	// its best to return an error just in case
	if b.pipelineID == 0 {
		return ErrBuildHasNoPipeline
	}

	pipeline, found, err := b.Pipeline()
	if err != nil {
		return err
	}

	if !found {
		return ErrBuildHasNoPipeline
	}

	theResource, found, err := pipeline.Resource(resourceName)
	if err != nil {
		return err
	}

	if !found {
		return ResourceNotFoundInPipeline{resourceName, b.pipelineName}
	}

	tx, err := b.conn.Begin()
	if err != nil {
		return err
	}

	defer Rollback(tx)

	rc := &resourceConfig{
		lockFactory: b.lockFactory,
		conn:        b.conn,
	}

	err = findOrCreateResourceConfig(tx, rc, resourceType, source, imageResourceCache, false)
	if err != nil {
		return err
	}

	// A put that moves its resource to another scope locks the resource and
	// then both scopes in id order, as a check's move does (see lockScopes),
	// before finding or creating the new scope takes that one alone. The
	// resource row is taken FOR NO KEY UPDATE, the strength of the UPDATE that
	// moves it: a foreign key on the resource (the scheduler's next build
	// inputs, which it inserts while holding a job this put then schedules)
	// takes it FOR KEY SHARE and must not wait for the put.
	var currentConfigID, currentScopeID sql.NullInt64
	err = tx.QueryRow(`
		SELECT resource_config_id, resource_config_scope_id FROM resources WHERE id = $1 FOR NO KEY UPDATE
	`, theResource.ID()).Scan(&currentConfigID, &currentScopeID)
	if err != nil {
		return err
	}

	if currentScopeID.Valid && (!currentConfigID.Valid || int(currentConfigID.Int64) != rc.ID()) {
		_, err = tx.Exec(`
			SELECT id FROM resource_config_scopes
			WHERE id = $1
			OR (resource_config_id = $2 AND team_id = $4 AND deprecated_at IS NULL AND (resource_id IS NULL OR resource_id = $3))
			ORDER BY id
			FOR UPDATE
		`, currentScopeID.Int64, rc.ID(), theResource.ID(), theResource.TeamID())
		if err != nil {
			return err
		}
	}

	resourceConfigScope, err := findOrCreateResourceConfigScope(tx, b.conn, b.lockFactory, rc, theResource.TeamID(), NewIntPtr(theResource.ID()))
	if err != nil {
		return err
	}

	newVersion, err := saveResourceVersion(tx, resourceConfigScope.ID(), version, metadata, nil)
	if err != nil {
		return err
	}

	versionBytes, err := json.Marshal(version)
	if err != nil {
		return err
	}

	versionJSON := string(versionBytes)

	if newVersion {
		err = incrementCheckOrder(tx, resourceConfigScope.ID(), versionJSON)
		if err != nil {
			return err
		}
	}

	_, err = setResourceConfigScopeForResource(tx, resourceConfigScope, sq.Eq{
		"id": theResource.ID(),
	})
	if err != nil {
		return err
	}

	_, err = psql.Insert("build_resource_config_version_outputs").
		Columns("resource_id", "build_id", "version_digest", "name").
		Values(theResource.ID(), strconv.Itoa(b.id), sq.Expr("encode(digest(?, 'sha256'), 'hex')", versionJSON), outputName).
		Suffix("ON CONFLICT DO NOTHING").
		RunWith(tx).
		Exec()
	if err != nil {
		return err
	}

	if newVersion {
		err = requestScheduleForJobsUsingResourceConfigScope(tx, resourceConfigScope.ID())
		if err != nil {
			return err
		}
	}

	err = tx.Commit()
	if err != nil {
		return err
	}

	return nil
}

func (b *build) AdoptInputsAndPipes() ([]BuildInput, bool, error) {
	tx, err := b.conn.Begin()
	if err != nil {
		return nil, false, err
	}

	defer tx.Rollback()

	var determined bool
	err = psql.Select("inputs_determined").
		From("jobs").
		Where(sq.Eq{
			"id": b.jobID,
		}).
		RunWith(tx).
		QueryRow().
		Scan(&determined)
	if err != nil {
		return nil, false, err
	}

	if !determined {
		return nil, false, nil
	}

	_, err = psql.Delete("build_resource_config_version_inputs").
		Where(sq.Eq{"build_id": b.id}).
		RunWith(tx).
		Exec()
	if err != nil {
		return nil, false, err
	}

	rows, err := psql.Insert("build_resource_config_version_inputs").
		Columns("resource_id", "version_digest", "name", "first_occurrence", "build_id").
		Select(psql.Select("i.resource_id", "i.version_digest", "i.input_name", "i.first_occurrence").
			Column("?", b.id).
			From("next_build_inputs i").
			Where(sq.Eq{"i.job_id": b.jobID})).
		Suffix("ON CONFLICT (build_id, resource_id, version_digest, name) DO UPDATE SET first_occurrence = EXCLUDED.first_occurrence").
		Suffix("RETURNING name, resource_id, version_digest, first_occurrence").
		RunWith(tx).
		Query()
	if err != nil {
		return nil, false, err
	}

	inputs := InputMapping{}
	for rows.Next() {
		var (
			inputName       string
			firstOccurrence bool
			versionSHA256   string
			resourceID      int
		)

		err := rows.Scan(&inputName, &resourceID, &versionSHA256, &firstOccurrence)
		if err != nil {
			return nil, false, err
		}

		inputs[inputName] = InputResult{
			Input: &AlgorithmInput{
				AlgorithmVersion: AlgorithmVersion{
					ResourceID: resourceID,
					Version:    ResourceVersion(versionSHA256),
				},
				FirstOccurrence: firstOccurrence,
			},
		}
	}

	buildInputs := []BuildInput{}

	for inputName, input := range inputs {
		var versionBlob string

		versionDigestColumn := "v.version_sha256"
		if len(input.Input.Version) < sha256.Size*2 {
			versionDigestColumn = "v.version_md5"
		}

		err = psql.Select("v.version").
			From("resource_config_versions v").
			Join("resources r ON r.resource_config_scope_id = v.resource_config_scope_id").
			Where(sq.Eq{
				"r.id":              input.Input.ResourceID,
				versionDigestColumn: input.Input.Version,
			}).
			RunWith(tx).
			QueryRow().
			Scan(&versionBlob)
		if err != nil {
			if err == sql.ErrNoRows {
				tx.Rollback()

				_, err = psql.Update("next_build_inputs").
					Set("resolve_error", fmt.Sprintf("chosen version of input %s not available", inputName)).
					Where(sq.Eq{
						"job_id":     b.jobID,
						"input_name": inputName,
					}).
					RunWith(b.conn).
					Exec()
			}

			return nil, false, err
		}

		var version atc.Version
		err = json.Unmarshal([]byte(versionBlob), &version)
		if err != nil {
			return nil, false, err
		}

		buildInputs = append(buildInputs, BuildInput{
			Name:            inputName,
			ResourceID:      input.Input.ResourceID,
			Version:         version,
			FirstOccurrence: input.Input.FirstOccurrence,
		})
	}

	_, err = psql.Delete("build_pipes").
		Where(sq.Eq{"to_build_id": b.id}).
		RunWith(tx).
		Exec()
	if err != nil {
		return nil, false, err
	}

	_, err = psql.Insert("build_pipes").
		Columns("from_build_id", "to_build_id").
		Select(psql.Select("nbp.from_build_id").
			Column("?", b.id).
			From("next_build_pipes nbp").
			Where(sq.Eq{"nbp.to_job_id": b.jobID})).
		Suffix("ON CONFLICT DO NOTHING").
		RunWith(tx).
		Exec()
	if err != nil {
		return nil, false, err
	}

	_, err = psql.Update("builds").
		Set("inputs_ready", true).
		Where(sq.Eq{
			"id": b.id,
		}).
		RunWith(tx).
		Exec()
	if err != nil {
		return nil, false, err
	}

	err = tx.Commit()
	if err != nil {
		return nil, false, err
	}

	return buildInputs, true, nil
}

func (b *build) AdoptRerunInputsAndPipes() ([]BuildInput, bool, error) {
	tx, err := b.conn.Begin()
	if err != nil {
		return nil, false, err
	}

	defer tx.Rollback()

	var ready bool
	err = psql.Select("inputs_ready").
		From("builds").
		Where(sq.Eq{
			"id": b.rerunOf,
		}).
		RunWith(tx).
		QueryRow().
		Scan(&ready)
	if err != nil {
		return nil, false, err
	}

	if !ready {
		return nil, false, nil
	}

	_, err = psql.Delete("build_resource_config_version_inputs").
		Where(sq.Eq{"build_id": b.id}).
		RunWith(tx).
		Exec()
	if err != nil {
		return nil, false, err
	}

	rows, err := psql.Insert("build_resource_config_version_inputs").
		Columns("resource_id", "version_digest", "name", "first_occurrence", "build_id").
		Select(psql.Select("i.resource_id", "i.version_digest", "i.name", "false").
			Column("?", b.id).
			From("build_resource_config_version_inputs i").
			Where(sq.Eq{"i.build_id": b.rerunOf})).
		Suffix("ON CONFLICT (build_id, resource_id, version_digest, name) DO NOTHING").
		Suffix("RETURNING name, resource_id, version_digest, first_occurrence").
		RunWith(tx).
		Query()
	if err != nil {
		return nil, false, err
	}

	inputs := InputMapping{}
	for rows.Next() {
		var (
			inputName       string
			firstOccurrence bool
			versionSHA256   string
			resourceID      int
		)

		err := rows.Scan(&inputName, &resourceID, &versionSHA256, &firstOccurrence)
		if err != nil {
			return nil, false, err
		}

		inputs[inputName] = InputResult{
			Input: &AlgorithmInput{
				AlgorithmVersion: AlgorithmVersion{
					ResourceID: resourceID,
					Version:    ResourceVersion(versionSHA256),
				},
				FirstOccurrence: firstOccurrence,
			},
		}
	}

	buildInputs := []BuildInput{}
	for inputName, input := range inputs {
		var versionBlob string

		versionDigestColumn := "v.version_sha256"
		if len(input.Input.Version) < sha256.Size*2 {
			versionDigestColumn = "v.version_md5"
		}
		err = psql.Select("v.version").
			From("resource_config_versions v").
			Join("resources r ON r.resource_config_scope_id = v.resource_config_scope_id").
			Where(sq.Eq{
				"r.id":              input.Input.ResourceID,
				versionDigestColumn: input.Input.Version,
			}).
			RunWith(tx).
			QueryRow().
			Scan(&versionBlob)
		if err != nil {
			if err == sql.ErrNoRows {
				tx.Rollback()

				_, err = psql.Update("next_build_inputs").
					Set("resolve_error", fmt.Sprintf("chosen version of input %s not available", inputName)).
					Where(sq.Eq{
						"job_id":     b.jobID,
						"input_name": inputName,
					}).
					RunWith(b.conn).
					Exec()
				if err != nil {
					return nil, false, err
				}

				err = b.MarkAsAborted()
				if err != nil {
					return nil, false, err
				}
			}

			return nil, false, err
		}

		var version atc.Version
		err = json.Unmarshal([]byte(versionBlob), &version)
		if err != nil {
			return nil, false, err
		}

		buildInputs = append(buildInputs, BuildInput{
			Name:            inputName,
			ResourceID:      input.Input.ResourceID,
			Version:         version,
			FirstOccurrence: input.Input.FirstOccurrence,
		})
	}

	_, err = psql.Delete("build_pipes").
		Where(sq.Eq{"to_build_id": b.id}).
		RunWith(tx).
		Exec()
	if err != nil {
		return nil, false, err
	}

	_, err = psql.Insert("build_pipes").
		Columns("from_build_id", "to_build_id").
		Select(psql.Select("bp.from_build_id").
			Column("?", b.id).
			From("build_pipes bp").
			Where(sq.Eq{"bp.to_build_id": b.rerunOf})).
		Suffix("ON CONFLICT DO NOTHING").
		RunWith(tx).
		Exec()
	if err != nil {
		return nil, false, err
	}

	_, err = psql.Update("builds").
		Set("inputs_ready", true).
		Where(sq.Eq{
			"id": b.id,
		}).
		RunWith(tx).
		Exec()
	if err != nil {
		return nil, false, err
	}

	err = tx.Commit()
	if err != nil {
		return nil, false, err
	}

	return buildInputs, true, nil
}

func (b *build) Resources() ([]BuildInput, []BuildOutput, error) {
	inputs := []BuildInput{}
	outputs := []BuildOutput{}

	tx, err := b.conn.Begin()
	if err != nil {
		return nil, nil, err
	}

	defer Rollback(tx)

	rows, err := psql.Select("inputs.name", "resources.id", "versions.version", `COALESCE(inputs.first_occurrence, NOT EXISTS (
			SELECT 1
			FROM build_resource_config_version_inputs i, builds b
			WHERE i.version_digest IN (versions.version_md5, versions.version_sha256)
			AND resources.resource_config_scope_id = versions.resource_config_scope_id
			AND resources.id = i.resource_id
			AND b.job_id = builds.job_id
			AND i.build_id = b.id
			AND i.build_id < builds.id
		))`).
		From("resource_config_versions versions, build_resource_config_version_inputs inputs, builds, resources").
		Where(sq.Eq{"builds.id": b.id}).
		Where(sq.Expr("inputs.build_id = builds.id")).
		Where(sq.Expr("inputs.version_digest IN (versions.version_md5, versions.version_sha256)")).
		Where(sq.Expr("resources.resource_config_scope_id = versions.resource_config_scope_id")).
		Where(sq.Expr("resources.id = inputs.resource_id")).
		Where(sq.Expr(`NOT EXISTS (
			SELECT 1
			FROM build_resource_config_version_outputs outputs
			WHERE outputs.version_digest IN (versions.version_md5, versions.version_sha256)
			AND versions.resource_config_scope_id = resources.resource_config_scope_id
			AND outputs.resource_id = resources.id
			AND outputs.build_id = inputs.build_id
		)`)).
		RunWith(tx).
		Query()
	if err != nil {
		return nil, nil, err
	}

	defer Close(rows)

	for rows.Next() {
		var (
			inputName   string
			firstOcc    bool
			versionBlob string
			version     atc.Version
			resourceID  int
		)

		err = rows.Scan(&inputName, &resourceID, &versionBlob, &firstOcc)
		if err != nil {
			return nil, nil, err
		}

		err = json.Unmarshal([]byte(versionBlob), &version)
		if err != nil {
			return nil, nil, err
		}

		inputs = append(inputs, BuildInput{
			Name:            inputName,
			Version:         version,
			ResourceID:      resourceID,
			FirstOccurrence: firstOcc,
		})
	}

	rows, err = psql.Select("outputs.name", "versions.version").
		From("resource_config_versions versions, build_resource_config_version_outputs outputs, builds, resources").
		Where(sq.Eq{"builds.id": b.id}).
		Where(sq.Expr("outputs.build_id = builds.id")).
		Where(sq.Expr("outputs.version_digest IN (versions.version_md5, versions.version_sha256)")).
		Where(sq.Expr("outputs.resource_id = resources.id")).
		Where(sq.Expr("resources.resource_config_scope_id = versions.resource_config_scope_id")).
		RunWith(tx).
		Query()

	if err != nil {
		return nil, nil, err
	}

	defer Close(rows)

	for rows.Next() {
		var (
			outputName  string
			versionBlob string
			version     atc.Version
		)

		err := rows.Scan(&outputName, &versionBlob)
		if err != nil {
			return nil, nil, err
		}

		err = json.Unmarshal([]byte(versionBlob), &version)
		if err != nil {
			return nil, nil, err
		}

		outputs = append(outputs, BuildOutput{
			Name:    outputName,
			Version: version,
		})
	}

	err = tx.Commit()
	if err != nil {
		return nil, nil, err
	}

	return inputs, outputs, nil
}

func (b *build) SpanContext() propagation.TextMapCarrier {
	return b.spanContext
}

func (b *build) SavePipeline(
	pipelineRef atc.PipelineRef,
	teamID int,
	config atc.Config,
	from ConfigVersion,
	initiallyPaused bool,
) (Pipeline, bool, error) {
	tx, err := b.conn.Begin()
	if err != nil {
		return nil, false, err
	}

	defer Rollback(tx)

	jobID := newNullInt64(b.jobID)
	buildID := newNullInt64(b.id)
	pipelineID, isNewPipeline, err := savePipeline(tx, pipelineRef, config, from, initiallyPaused, teamID, jobID, buildID)
	if err != nil {
		return nil, false, err
	}

	pipeline := newPipeline(b.conn, b.lockFactory)
	err = scanPipeline(
		pipeline,
		pipelinesQuery.
			Where(sq.Eq{"p.id": pipelineID}).
			RunWith(tx).
			QueryRow(),
	)
	if err != nil {
		return nil, false, err
	}

	err = tx.Commit()
	if err != nil {
		return nil, false, err
	}

	return pipeline, isNewPipeline, nil
}

func (b *build) ResourceCacheUser() ResourceCacheUser {
	return ForBuild(b.ID())
}

func (b *build) ContainerOwner(planId atc.PlanID) ContainerOwner {
	return NewBuildStepContainerOwner(b.ID(), planId, b.TeamID())
}

// OnCheckBuildStart is a hook point called after a worker is selected. For DB
// build, there is nothing to in at this point.
func (b *build) OnCheckBuildStart() error {
	return nil
}

func newNullInt64(i int) sql.NullInt64 {
	return sql.NullInt64{
		Valid: true,
		Int64: int64(i),
	}
}

func scanBuild(b *build, row scannable, encryptionStrategy encryption.Strategy) error {
	var (
		jobID, resourceID, resourceTypeID, pipelineID, rerunOf, rerunNumber               sql.NullInt64
		schema, privatePlan, jobName, resourceName, pipelineName, publicPlan, rerunOfName sql.NullString
		createTime, startTime, endTime, reapTime                                          sql.NullTime
		nonce, spanContext, createdBy                                                     sql.NullString
		aborted, completed                                                                bool
		status                                                                            string
		pipelineInstanceVars, comment, templatePipelineName, runJobName, runJobKey        sql.NullString
		templateCacheScope                                                                sql.NullString
		templatePipelineID, buildPipelineRunID, payloadPipelineRunID                      sql.NullInt64
		interruption                                                                      sql.NullString
		interruptedBuildID                                                                sql.NullInt64
	)

	err := row.Scan(
		&b.id,
		&b.name,
		&jobID,
		&resourceID,
		&resourceTypeID,
		&b.teamID,
		&status,
		&b.isManuallyTriggered,
		&createdBy,
		&b.scheduled,
		&schema,
		&privatePlan,
		&publicPlan,
		&createTime,
		&startTime,
		&endTime,
		&reapTime,
		&jobName,
		&resourceName,
		&pipelineID,
		&pipelineName,
		&pipelineInstanceVars,
		&templatePipelineID,
		&templatePipelineName,
		&templateCacheScope,
		&buildPipelineRunID,
		&payloadPipelineRunID,
		&runJobName,
		&runJobKey,
		&b.teamName,
		&nonce,
		&aborted,
		&completed,
		&b.inputsReady,
		&rerunOf,
		&rerunOfName,
		&rerunNumber,
		&spanContext,
		&comment,
		&interruption,
		&interruptedBuildID,
	)
	if err != nil {
		return err
	}

	b.interruption = nil
	if interruption.Valid {
		b.interruption = new(atc.BuildInterruption)
		if err = json.Unmarshal([]byte(interruption.String), b.interruption); err != nil {
			return err
		}
	}
	b.interruptedBuildID = int(interruptedBuildID.Int64)

	b.status = BuildStatus(status)
	b.jobID = int(jobID.Int64)
	b.jobName = jobName.String
	b.resourceID = int(resourceID.Int64)
	b.resourceName = resourceName.String
	b.resourceTypeID = int(resourceTypeID.Int64)
	b.pipelineID = int(pipelineID.Int64)
	b.pipelineName = pipelineName.String
	b.pipelineRunID = 0
	b.templatePipelineID = int(templatePipelineID.Int64)
	b.templatePipelineName = templatePipelineName.String
	b.templateCacheScope = templateCacheScope.String
	if buildPipelineRunID.Valid {
		b.pipelineRunID = int(buildPipelineRunID.Int64)
	}
	b.payloadPipelineRunID = int(payloadPipelineRunID.Int64)
	b.runJobName = runJobName.String
	b.runJobKey = runJobKey.String
	b.schema = schema.String
	b.createTime = createTime.Time
	b.startTime = startTime.Time
	b.endTime = endTime.Time
	b.reapTime = reapTime.Time
	b.aborted = aborted
	b.completed = completed
	b.rerunOf = int(rerunOf.Int64)
	b.rerunOfName = rerunOfName.String
	b.rerunNumber = int(rerunNumber.Int64)
	b.comment = comment.String

	var (
		noncense      *string
		decryptedPlan []byte
	)

	if nonce.Valid {
		noncense = &nonce.String
		decryptedPlan, err = encryptionStrategy.Decrypt(string(privatePlan.String), noncense)
		if err != nil {
			return err
		}
	} else {
		decryptedPlan = []byte(privatePlan.String)
	}

	if len(decryptedPlan) > 0 {
		err = json.Unmarshal(decryptedPlan, &b.privatePlan)
		if err != nil {
			return err
		}
	}

	if publicPlan.Valid {
		err = json.Unmarshal([]byte(publicPlan.String), &b.publicPlan)
		if err != nil {
			return err
		}
	}

	if spanContext.Valid {
		err = json.Unmarshal([]byte(spanContext.String), &b.spanContext)
		if err != nil {
			return err
		}
	}

	if pipelineInstanceVars.Valid {
		err = json.Unmarshal([]byte(pipelineInstanceVars.String), &b.pipelineInstanceVars)
		if err != nil {
			return err
		}
	}

	if createdBy.Valid {
		b.createdBy = &createdBy.String
	}

	return nil
}

func (b *build) saveEvent(tx Tx, event atc.Event) error {
	payload, err := json.Marshal(event)
	if err != nil {
		return err
	}

	if b.eventIdSeq == nil {
		err = b.refreshEventIdSeq(tx)
		if err != nil {
			return err
		}
	}

	_, err = psql.Insert(b.eventsTable()).
		Columns("event_id", "build_id", "type", "version", "payload").
		Values(b.eventIdSeq.Next(), b.id, string(event.EventType()), string(event.Version()), payload).
		RunWith(tx).
		Exec()
	return err
}

// isForCheck must survive reclamation, which clears a Run check's resource
// links but keeps its build. The Run identity says it is a check just as well:
// a build owned by a Run with no run job name is one of that Run's checks.
func (b *build) isForCheck() bool {
	return b.resourceTypeID != 0 || b.resourceID != 0 || (b.pipelineRunID != 0 && b.runJobName == "")
}

func (b *build) eventsTable() string {
	if b.isForCheck() {
		return "check_build_events"
	}
	// A run payload has no pipeline_build_events partition of its own, so any
	// build living in one belongs in the team partition.
	if b.pipelineRunID != 0 || b.payloadPipelineRunID != 0 {
		return fmt.Sprintf("team_build_events_%d", b.teamID)
	}
	if b.pipelineID != 0 {
		return fmt.Sprintf("pipeline_build_events_%d", b.pipelineID)
	}
	return fmt.Sprintf("team_build_events_%d", b.teamID)
}

func createBuild(tx Tx, build *build, vals map[string]any) error {
	var buildID int

	err := psql.Insert("builds").
		SetMap(vals).
		Suffix("RETURNING id").
		RunWith(tx).
		QueryRow().
		Scan(&buildID)
	if err != nil {
		return err
	}

	return scanBuild(build, buildsQuery.
		Where(sq.Eq{"b.id": buildID}).
		RunWith(tx).
		QueryRow(),
		build.conn.EncryptionStrategy(),
	)
}

type startedBuildArgs struct {
	Name              string
	PipelineID        int
	TeamID            int
	Plan              atc.Plan
	ManuallyTriggered bool
	SpanContext       SpanContext
	ExtraValues       map[string]any
}

func createStartedBuild(tx Tx, build *build, args startedBuildArgs) error {
	runID, err := admitRunCheck(tx, args.PipelineID)
	if err != nil {
		return err
	}

	spanContext, err := json.Marshal(args.SpanContext)
	if err != nil {
		return err
	}

	plan, err := json.Marshal(args.Plan)
	if err != nil {
		return err
	}

	encryptedPlan, nonce, err := build.conn.EncryptionStrategy().Encrypt(plan)
	if err != nil {
		return err
	}

	buildVals := make(map[string]any)
	buildVals["name"] = args.Name
	buildVals["pipeline_id"] = args.PipelineID
	if runID != 0 {
		buildVals["pipeline_run_id"] = runID
	}
	buildVals["team_id"] = args.TeamID
	buildVals["manually_triggered"] = args.ManuallyTriggered
	buildVals["private_plan"] = encryptedPlan
	buildVals["public_plan"] = args.Plan.Public()
	buildVals["nonce"] = nonce
	buildVals["span_context"] = string(spanContext)

	buildVals["status"] = BuildStatusStarted
	buildVals["start_time"] = sq.Expr("now()")
	buildVals["schema"] = schema
	buildVals["needs_v6_migration"] = false

	maps.Copy(buildVals, args.ExtraValues)

	err = createBuild(tx, build, buildVals)
	if err != nil {
		return err
	}

	return build.saveEvent(tx, event.Status{
		Status: atc.StatusStarted,
		Time:   build.StartTime().Unix(),
	})
}

func buildStartedChannel() string {
	return atc.ComponentBuildTracker
}

const buildEventChannelPrefix = "build_events_"

func buildEventsChannel(buildID int) string {
	return fmt.Sprintf("%s%d", buildEventChannelPrefix, buildID)
}

func buildAbortChannel(buildID int) string {
	return fmt.Sprintf("build_abort_%d", buildID)
}

func latestCompletedNonRerunBuild(tx Tx, jobID int) (int, error) {
	var latestNonRerunId int
	err := latestCompletedBuildQuery.
		Where(sq.Eq{"job_id": jobID}).
		Where(sq.And{
			sq.Eq{"rerun_of": nil},
			sq.Eq{"rerun_of_old": nil},
		}).
		RunWith(tx).
		QueryRow().
		Scan(&latestNonRerunId)
	if err != nil && err == sql.ErrNoRows {
		return 0, nil
	}

	return latestNonRerunId, nil
}

func updateNextBuildForJob(tx Tx, jobID int, latestNonRerunId int) error {
	_, err := tx.Exec(`
		UPDATE jobs AS j
		SET next_build_id = (
			SELECT min(b.id)
			FROM builds b
			INNER JOIN jobs j ON j.id = b.job_id
			WHERE b.job_id = $1
			AND b.status IN ('pending', 'started')
			AND (
				(b.rerun_of IS NULL AND b.rerun_of_old IS NULL) OR
				(b.rerun_of = $2 OR b.rerun_of_old = $2)
			)
		)
		WHERE j.id = $1
	`, jobID, latestNonRerunId)
	if err != nil {
		return err
	}
	return nil
}

func updateLatestCompletedBuildForJob(tx Tx, jobID int, latestNonRerunId int) error {
	if latestNonRerunId == 0 {
		// Only reruns have completed: a rerun can finish while the build it
		// reruns is still settling, as an aborted Run build does under its
		// build closure. The latest completed build is then the latest
		// completed rerun, ordered as a rerun sorts next to its original.
		_, err := tx.Exec(`
			UPDATE jobs AS j
			SET latest_completed_build_id = (
				SELECT b.id FROM builds b
				WHERE b.job_id = $1 AND b.status NOT IN ('pending', 'started')
				ORDER BY COALESCE(b.rerun_of, b.rerun_of_old, b.id) DESC, b.id DESC
				LIMIT 1
			)
			WHERE j.id = $1
		`, jobID)
		return err
	}

	var latestRerunId sql.NullString

	var rerunOfCheck any
	if latestNonRerunId > math.MaxInt32 {
		rerunOfCheck = sq.Eq{"rerun_of": latestNonRerunId}
	} else {
		rerunOfCheck = sq.Or{
			sq.Eq{"rerun_of": latestNonRerunId},
			sq.Eq{"rerun_of_old": latestNonRerunId},
		}
	}

	err := latestCompletedBuildQuery.
		Where(sq.Eq{"job_id": jobID}).
		Where(rerunOfCheck).
		RunWith(tx).
		QueryRow().
		Scan(&latestRerunId)
	if err != nil {
		return err
	}

	var id int
	if latestRerunId.Valid {
		id, err = strconv.Atoi(latestRerunId.String)
		if err != nil {
			return err
		}
	} else {
		id = latestNonRerunId
	}

	_, err = tx.Exec(`
		UPDATE jobs AS j
		SET latest_completed_build_id = $1
		WHERE j.id = $2
	`, id, jobID)
	if err != nil {
		return err
	}

	return nil
}

func updateTransitionBuildForJob(tx Tx, jobID int, buildID int, buildStatus BuildStatus, rerunID int) error {
	var shouldUpdateTransition bool

	var latestID int
	var latestStatus BuildStatus
	err := psql.Select("b.id", "b.status").
		From("builds b").
		JoinClause("INNER JOIN jobs j ON j.latest_completed_build_id = b.id").
		Where(sq.Eq{"j.id": jobID}).
		RunWith(tx).
		QueryRow().
		Scan(&latestID, &latestStatus)
	if err != nil {
		if err == sql.ErrNoRows {
			// this is the first completed build; initiate transition
			shouldUpdateTransition = true
		} else {
			return err
		}
	}

	if buildID < latestID {
		// latest completed build is actually after this one, so this build
		// has no influence on the job's overall state
		//
		// this can happen when multiple builds are running at a time and the
		// later-queued ones finish earlier
		return nil
	}

	if latestStatus != buildStatus && (isNotRerunBuild(rerunID) || rerunID == latestID) {
		// status has changed; transitioned!
		shouldUpdateTransition = true
	}

	if shouldUpdateTransition {
		_, err := psql.Update("jobs").
			Set("transition_build_id", buildID).
			Where(sq.Eq{"id": jobID}).
			RunWith(tx).
			Exec()
		if err != nil {
			return err
		}
	}

	return nil
}

func isNotRerunBuild(rerunID int) bool {
	return rerunID == 0
}
