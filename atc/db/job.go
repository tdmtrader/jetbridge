package db

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgtype"

	"code.cloudfoundry.org/lager/v3"
	sq "github.com/Masterminds/squirrel"
	"github.com/concourse/concourse/atc"
	"github.com/concourse/concourse/atc/db/lock"
	"github.com/concourse/concourse/tracing"
	"github.com/concourse/concourse/vars"
)

type InputConfigs []InputConfig

type InputConfig struct {
	Name            string
	Trigger         bool
	Passed          JobSet
	UseEveryVersion bool
	PinnedVersion   atc.Version
	ResourceID      int
	JobID           int
}

func (cfgs InputConfigs) String() string {
	if !tracing.Configured {
		return ""
	}

	names := make([]string, len(cfgs))
	for i, cfg := range cfgs {
		names[i] = cfg.Name
	}

	return strings.Join(names, ",")
}

type inputVersionEmptyError struct {
	InputName string
}

func (e inputVersionEmptyError) Error() string {
	return fmt.Sprintf("input '%s' has successfully resolved but contains missing version information", e.InputName)
}

type Job interface {
	PipelineRef

	ID() int
	Name() string
	FirstLoggedBuildID() int
	TeamID() int
	TeamName() string
	Tags() []string
	Public() bool
	ScheduleRequestedTime() time.Time
	MaxInFlight() int
	DisableManualTrigger() bool
	RunExpected() bool
	RunJobKey() string
	TaskCacheIdentity() (atc.TaskCacheIdentity, error)

	Config() (atc.JobConfig, error)
	Inputs() ([]atc.JobInput, error)
	Outputs() ([]atc.JobOutput, error)
	AlgorithmInputs() (InputConfigs, error)

	Reload() (bool, error)

	Paused() bool
	PausedBy() string
	PausedAt() time.Time
	Pause(pausedBy string) error
	Unpause() error

	ScheduleBuild(Build) (bool, error)
	CreateBuild(createdBy string) (Build, error)
	RerunBuild(build Build, createdBy string) (Build, error)

	RequestSchedule() error
	ConsumeScheduleRequest(time.Time) error

	ChronoBuilds(page Page) ([]BuildForAPI, Pagination, error)
	Builds(page Page) ([]BuildForAPI, Pagination, error)
	BuildsWithTime(page Page) ([]BuildForAPI, Pagination, error)
	Build(name string) (Build, bool, error)
	FinishedAndNextBuild() (Build, Build, error)
	UpdateFirstLoggedBuildID(newFirstLoggedBuildID int) error
	EnsurePendingBuildExists(context.Context) error
	GetPendingBuilds() ([]Build, error)
	LatestCompletedBuildId() (int, error)

	GetNextBuildInputs() ([]BuildInput, error)
	GetFullNextBuildInputs() ([]BuildInput, bool, error)
	SaveNextInputMapping(inputMapping InputMapping, inputsDetermined bool) error

	ClearTaskCache(string, string) (int64, error)

	AcquireSchedulingLock(lager.Logger) (lock.Lock, bool, error)

	SetHasNewInputs(bool) error
	HasNewInputs() bool
}

var jobsQuery = psql.Select(
	"j.id",
	"j.name",
	"j.config",
	"j.paused",
	"j.public",
	"j.first_logged_build_id",
	"j.pipeline_id",
	"p.name",
	"p.instance_vars",
	"p.team_id",
	"t.name",
	"j.nonce",
	"j.tags",
	"j.has_new_inputs",
	"j.schedule_requested",
	"j.max_in_flight",
	"j.disable_manual_trigger",
	"j.paused_by",
	"j.paused_at",
	"j.run_expected",
	"j.run_job_key",
	"p.pipeline_run_id").
	From("jobs j").
	LeftJoin("pipelines p ON j.pipeline_id = p.id").
	LeftJoin("teams t ON p.team_id = t.id")

type FirstLoggedBuildIDDecreasedError struct {
	Job   string
	OldID int
	NewID int
}

type TaskCacheIdentityConflictError struct {
	JobName string
}

func (e TaskCacheIdentityConflictError) Error() string {
	return fmt.Sprintf("task cache for interpolated template job %q must be cleared from a live run job", e.JobName)
}

func (e FirstLoggedBuildIDDecreasedError) Error() string {
	return fmt.Sprintf("first logged build id for job '%s' decreased from %d to %d", e.Job, e.OldID, e.NewID)
}

type job struct {
	pipelineRef

	id                    int
	name                  string
	paused                bool
	pausedBy              string
	pausedAt              time.Time
	public                bool
	firstLoggedBuildID    int
	teamID                int
	teamName              string
	tags                  []string
	hasNewInputs          bool
	scheduleRequestedTime time.Time
	maxInFlight           int
	disableManualTrigger  bool
	runExpected           bool
	runJobKey             string

	config    *atc.JobConfig
	rawConfig *string
	nonce     *string
}

func newEmptyJob(conn DbConn, lockFactory lock.LockFactory) *job {
	return &job{pipelineRef: pipelineRef{conn: conn, lockFactory: lockFactory}}
}

func (j *job) SetHasNewInputs(hasNewInputs bool) error {
	result, err := psql.Update("jobs").
		Set("has_new_inputs", hasNewInputs).
		Where(sq.Eq{"id": j.id}).
		RunWith(j.conn).
		Exec()
	if err != nil {
		return err
	}

	rowsAffected, err := result.RowsAffected()
	if err != nil {
		return err
	}

	if rowsAffected != 1 {
		return NonOneRowAffectedError{rowsAffected}
	}

	return nil
}

type Jobs []Job

func (jobs Jobs) Configs() (atc.JobConfigs, error) {
	var configs atc.JobConfigs

	for _, j := range jobs {
		config, err := j.Config()
		if err != nil {
			return nil, err
		}

		configs = append(configs, config)
	}

	return configs, nil
}

func (j *job) ID() int                          { return j.id }
func (j *job) Name() string                     { return j.name }
func (j *job) Paused() bool                     { return j.paused }
func (j *job) PausedAt() time.Time              { return j.pausedAt }
func (j *job) PausedBy() string                 { return j.pausedBy }
func (j *job) Public() bool                     { return j.public }
func (j *job) FirstLoggedBuildID() int          { return j.firstLoggedBuildID }
func (j *job) TeamID() int                      { return j.teamID }
func (j *job) TeamName() string                 { return j.teamName }
func (j *job) Tags() []string                   { return j.tags }
func (j *job) HasNewInputs() bool               { return j.hasNewInputs }
func (j *job) ScheduleRequestedTime() time.Time { return j.scheduleRequestedTime }
func (j *job) MaxInFlight() int                 { return j.maxInFlight }
func (j *job) DisableManualTrigger() bool       { return j.disableManualTrigger }
func (j *job) RunExpected() bool                { return j.runExpected }
func (j *job) RunJobKey() string                { return j.runJobKey }

// TaskCacheIdentity resolves the template lazily rather than carrying it
// inline on jobsQuery. The only caller is ClearTaskCache (fly
// clear-task-cache), which is cold, and the two remaining branches already
// loaded the pipeline anyway -- so keeping two LEFT JOINs on the scheduler's
// hottest query to serve it was the wrong trade.
func (j *job) TaskCacheIdentity() (atc.TaskCacheIdentity, error) {
	pipeline, found, err := j.Pipeline()
	if err != nil {
		return atc.TaskCacheIdentity{}, err
	}
	if found {
		if templatePipelineID := pipeline.TemplatePipelineID(); templatePipelineID != 0 {
			return atc.TaskCacheIdentity{TeamID: j.teamID, TemplatePipelineID: templatePipelineID, RunJobName: j.name}, nil
		}
		if pipeline.Template() {
			if len(vars.NewTemplate([]byte(j.name)).ExtraVarNames()) != 0 {
				return atc.TaskCacheIdentity{}, TaskCacheIdentityConflictError{JobName: j.name}
			}
			return atc.TaskCacheIdentity{TeamID: j.teamID, TemplatePipelineID: j.pipelineID, RunJobName: j.name}, nil
		}
	}

	return atc.TaskCacheIdentity{JobID: j.id}, nil
}

func (j *job) LatestCompletedBuildId() (int, error) {
	var id int
	err := psql.Select("latest_completed_build_id").
		Where(sq.Eq{"id": j.id}).
		From("jobs").
		RunWith(j.conn).
		QueryRow().
		Scan(&id)

	return id, err
}

func (j *job) Config() (atc.JobConfig, error) {
	if j.config != nil {
		return *j.config, nil
	}

	es := j.conn.EncryptionStrategy()

	if j.rawConfig == nil {
		return atc.JobConfig{}, nil
	}

	decryptedConfig, err := es.Decrypt(*j.rawConfig, j.nonce)
	if err != nil {
		return atc.JobConfig{}, err
	}

	var config atc.JobConfig
	err = json.Unmarshal(decryptedConfig, &config)
	if err != nil {
		return atc.JobConfig{}, err
	}

	j.config = &config
	return config, nil
}

func (j *job) AlgorithmInputs() (InputConfigs, error) {
	rows, err := psql.Select("ji.name", "ji.resource_id", "array_remove(array_agg(ji.passed_job_id), NULL)", "ji.version", "rp.version", "ji.trigger").
		From("job_inputs ji").
		LeftJoin("resource_pins rp ON rp.resource_id = ji.resource_id").
		Where(sq.Eq{
			"ji.job_id": j.id,
		}).
		GroupBy("ji.name, ji.job_id, ji.resource_id, ji.version, rp.version, ji.trigger").
		RunWith(j.conn).
		Query()
	if err != nil {
		return nil, err
	}

	var inputs InputConfigs
	m := pgtype.NewMap()
	for rows.Next() {
		var passedJobs []int64
		var configVersionString, pinnedVersionString sql.NullString
		var inputName string
		var resourceID int
		var trigger bool

		err = rows.Scan(&inputName, &resourceID, m.SQLScanner(&passedJobs), &configVersionString, &pinnedVersionString, &trigger)
		if err != nil {
			return nil, err
		}

		inputConfig := InputConfig{
			Name:       inputName,
			ResourceID: resourceID,
			JobID:      j.id,
			Trigger:    trigger,
		}

		if pinnedVersionString.Valid {
			err = json.Unmarshal([]byte(pinnedVersionString.String), &inputConfig.PinnedVersion)
			if err != nil {
				return nil, err
			}
		}

		var version *atc.VersionConfig
		if configVersionString.Valid {
			version = &atc.VersionConfig{}
			err = version.UnmarshalJSON([]byte(configVersionString.String))
			if err != nil {
				return nil, err
			}

			inputConfig.UseEveryVersion = version.Every

			if version.Pinned != nil {
				inputConfig.PinnedVersion = version.Pinned
			}
		}

		passed := make(JobSet)
		for _, s := range passedJobs {
			passed[int(s)] = true
		}

		if len(passed) > 0 {
			inputConfig.Passed = passed
		}

		inputs = append(inputs, inputConfig)
	}

	return inputs, nil
}

func (j *job) Inputs() ([]atc.JobInput, error) {
	rows, err := psql.Select("ji.name", "r.name", "array_remove(array_agg(p.name ORDER BY p.id), NULL)", "ji.trigger", "ji.version").
		From("job_inputs ji").
		Join("resources r ON r.id = ji.resource_id").
		LeftJoin("jobs p ON p.id = ji.passed_job_id").
		Where(sq.Eq{
			"ji.job_id": j.id,
		}).
		GroupBy("ji.name, ji.job_id, r.name, ji.trigger, ji.version").
		RunWith(j.conn).
		Query()
	if err != nil {
		return nil, err
	}

	var inputs []atc.JobInput
	m := pgtype.NewMap()
	for rows.Next() {
		var passed []string
		var versionString sql.NullString
		var inputName, resourceName string
		var trigger bool

		err = rows.Scan(&inputName, &resourceName, m.SQLScanner(&passed), &trigger, &versionString)
		if err != nil {
			return nil, err
		}

		var version *atc.VersionConfig
		if versionString.Valid {
			version = &atc.VersionConfig{}
			err = version.UnmarshalJSON([]byte(versionString.String))
			if err != nil {
				return nil, err
			}
		}

		if len(passed) == 0 {
			passed = nil
		}

		inputs = append(inputs, atc.JobInput{
			Name:     inputName,
			Resource: resourceName,
			Trigger:  trigger,
			Version:  version,
			Passed:   passed,
		})
	}

	sort.Slice(inputs, func(p, q int) bool {
		return inputs[p].Name < inputs[q].Name
	})

	return inputs, nil
}

func (j *job) Outputs() ([]atc.JobOutput, error) {
	rows, err := psql.Select("jo.name", "r.name").
		From("job_outputs jo").
		Join("resources r ON r.id = jo.resource_id").
		Where(sq.Eq{
			"jo.job_id": j.id,
		}).
		RunWith(j.conn).
		Query()
	if err != nil {
		return nil, err
	}

	var outputs []atc.JobOutput
	for rows.Next() {
		var output atc.JobOutput
		err = rows.Scan(&output.Name, &output.Resource)
		if err != nil {
			return nil, err
		}

		outputs = append(outputs, output)
	}

	sort.Slice(outputs, func(p, q int) bool {
		return outputs[p].Name < outputs[q].Name
	})

	return outputs, nil
}

func (j *job) Reload() (bool, error) {
	row := jobsQuery.Where(sq.Eq{"j.id": j.id}).
		RunWith(j.conn).
		QueryRow()

	err := scanJob(j, row)
	if err != nil {
		if err == sql.ErrNoRows {
			return false, nil
		}
		return false, err
	}

	return true, nil
}

func (j *job) Pause(pausedBy string) error {
	if j.pipelineRunID != 0 {
		tx, err := j.conn.Begin()
		if err != nil {
			return err
		}
		defer Rollback(tx)
		// Pausing admits no build, so it takes the run lock directly rather
		// than through the build-admission seam, whose running-status
		// assertion would refuse a benign pause once the run terminalises.
		if _, _, err = lockPipelineRunForPayload(tx, j.pipelineID, j.pipelineRunID); err != nil {
			return err
		}
		if _, err = psql.Update("jobs").
			Set("paused", true).
			Set("paused_at", sq.Expr("now()")).
			Set("paused_by", pausedBy).
			Where(sq.Eq{"id": j.id, "paused": false}).
			RunWith(tx).
			Exec(); err != nil {
			return err
		}
		completedRun, err := attemptRunCompletion(tx, j.pipelineRunID)
		if err != nil {
			return err
		}
		if err = tx.Commit(); err != nil {
			return err
		}
		if completedRun {
			announceRunCompletion(j.conn.Bus())
		}
		return nil
	}

	_, err := psql.Update("jobs").
		Set("paused", true).
		Set("paused_at", sq.Expr("now()")).
		Set("paused_by", pausedBy).
		Where(sq.Eq{"id": j.id, "paused": false}).
		RunWith(j.conn).
		Exec()

	if err != nil {
		return err
	}

	return nil
}

func (j *job) Unpause() error {
	result, err := psql.Update("jobs").
		Set("paused", false).
		Set("paused_by", nil).
		Set("paused_at", nil).
		Where(sq.Eq{"id": j.id, "paused": true}).
		RunWith(j.conn).
		Exec()
	if err != nil {
		return err
	}

	rowsAffected, err := result.RowsAffected()
	if err != nil {
		return err
	}

	if rowsAffected == 1 {
		err = j.RequestSchedule()
		if err != nil {
			return err
		}
	}

	return nil
}

func (j *job) FinishedAndNextBuild() (Build, Build, error) {
	tx, err := j.conn.Begin()
	if err != nil {
		return nil, nil, err
	}

	defer Rollback(tx)

	next, err := j.nextBuild(tx)
	if err != nil {
		return nil, nil, err
	}

	finished, err := j.finishedBuild(tx)
	if err != nil {
		return nil, nil, err
	}

	// query next build again if the build state changed between the two queries
	if next != nil && finished != nil && next.ID() == finished.ID() {
		next = nil

		next, err = j.nextBuild(tx)
		if err != nil {
			return nil, nil, err
		}
	}

	err = tx.Commit()
	if err != nil {
		return nil, nil, err
	}

	return finished, next, nil
}

func (j *job) UpdateFirstLoggedBuildID(newFirstLoggedBuildID int) error {
	if j.firstLoggedBuildID > newFirstLoggedBuildID {
		return FirstLoggedBuildIDDecreasedError{
			Job:   j.name,
			OldID: j.firstLoggedBuildID,
			NewID: newFirstLoggedBuildID,
		}
	}

	result, err := psql.Update("jobs").
		Set("first_logged_build_id", newFirstLoggedBuildID).
		Where(sq.Eq{"id": j.id}).
		RunWith(j.conn).
		Exec()
	if err != nil {
		return err
	}

	rowsAffected, err := result.RowsAffected()
	if err != nil {
		return err
	}

	if rowsAffected != 1 {
		return NonOneRowAffectedError{rowsAffected}
	}

	return nil
}

func (j *job) BuildsWithTime(page Page) ([]BuildForAPI, Pagination, error) {
	newBuildsQuery := buildsQuery.Where(sq.Eq{"j.id": j.id})
	return getBuildsWithDates(newBuildsQuery, page, j.conn, j.lockFactory)
}

func (j *job) Builds(page Page) ([]BuildForAPI, Pagination, error) {
	newBuildsQuery := buildsQuery.Where(sq.Eq{"j.id": j.id})
	return getBuildsWithPagination(newBuildsQuery, page, j.conn, j.lockFactory, false)
}

func (j *job) ChronoBuilds(page Page) ([]BuildForAPI, Pagination, error) {
	newBuildsQuery := buildsQuery.Where(sq.Eq{"j.id": j.id})
	return getBuildsWithPagination(newBuildsQuery, page, j.conn, j.lockFactory, true)
}

func (j *job) Build(name string) (Build, bool, error) {
	var query sq.SelectBuilder

	if name == "latest" {
		query = buildsQuery.
			Where(sq.Eq{"b.job_id": j.id}).
			OrderBy("b.id DESC").
			Limit(1)
	} else {
		query = buildsQuery.Where(sq.Eq{
			"b.job_id": j.id,
			"b.name":   name,
		})
	}

	row := query.RunWith(j.conn).QueryRow()

	build := newEmptyBuild(j.conn, j.lockFactory)

	err := scanBuild(build, row, j.conn.EncryptionStrategy())
	if err != nil {
		if err == sql.ErrNoRows {
			return nil, false, nil
		}
		return nil, false, err
	}

	return build, true, nil
}

func (j *job) EnsurePendingBuildExists(ctx context.Context) error {
	defer tracing.FromContext(ctx).End()
	spanContextJSON, err := json.Marshal(NewSpanContext(ctx))
	if err != nil {
		return err
	}

	tx, err := j.conn.Begin()
	if err != nil {
		return err
	}

	defer Rollback(tx)

	build := newEmptyBuild(j.conn, j.lockFactory)
	created, err := createJobBuild(tx, build, j.id, jobBuildArgs{
		NextBuildName:   true,
		OnlyIfNoPending: true,
		ObservedRunID:   j.pipelineRunID,
		Values: map[string]any{
			"status": BuildStatusPending, "needs_v6_migration": false, "span_context": string(spanContextJSON),
		},
	})
	if err != nil {
		return err
	}

	if created {
		latestNonRerunID, err := latestCompletedNonRerunBuild(tx, j.id)
		if err != nil {
			return err
		}

		err = updateNextBuildForJob(tx, j.id, latestNonRerunID)
		if err != nil {
			return err
		}

		return tx.Commit()
	}

	return nil
}

func (j *job) GetPendingBuilds() ([]Build, error) {
	builds := []Build{}

	rows, err := buildsQuery.
		Where(sq.Eq{
			"b.job_id": j.id,
			"b.status": BuildStatusPending,
		}).
		OrderBy("COALESCE(b.rerun_of, b.rerun_of_old, b.id) ASC, b.id ASC").
		RunWith(j.conn).
		Query()
	if err != nil {
		return nil, err
	}

	defer Close(rows)

	for rows.Next() {
		build := newEmptyBuild(j.conn, j.lockFactory)
		err = scanBuild(build, rows, j.conn.EncryptionStrategy())
		if err != nil {
			return nil, err
		}

		builds = append(builds, build)
	}

	return builds, nil
}

func (j *job) CreateBuild(createdBy string) (_ Build, err error) {
	_, span := tracing.StartSpan(context.Background(), "db.build.create", tracing.Attrs{
		"db.job_name": j.name,
	})
	defer func() { tracing.End(span, err) }()

	tx, err := j.conn.Begin()
	if err != nil {
		return nil, err
	}

	defer Rollback(tx)

	build := newEmptyBuild(j.conn, j.lockFactory)
	_, err = createJobBuild(tx, build, j.id, jobBuildArgs{
		NextBuildName: true,
		ObservedRunID: j.pipelineRunID,
		Values: map[string]any{
			"status": BuildStatusPending, "manually_triggered": true, "created_by": createdBy,
		},
	})
	if err != nil {
		return nil, err
	}

	latestNonRerunID, err := latestCompletedNonRerunBuild(tx, j.id)
	if err != nil {
		return nil, err
	}

	err = updateNextBuildForJob(tx, j.id, latestNonRerunID)
	if err != nil {
		return nil, err
	}

	err = requestSchedule(tx, j.id)
	if err != nil {
		return nil, err
	}

	err = tx.Commit()
	if err != nil {
		return nil, err
	}

	return build, nil
}

func (j *job) ClearTaskCache(stepName string, cachePath string) (int64, error) {
	identity, err := j.TaskCacheIdentity()
	if err != nil {
		return 0, err
	}
	tx, err := j.conn.Begin()
	if err != nil {
		return 0, err
	}

	defer Rollback(tx)

	var sqlBuilder = psql.Delete("task_caches").Where(sq.Eq{"step_name": stepName})
	if identity.JobID != 0 {
		sqlBuilder = sqlBuilder.Where(sq.Eq{"job_id": identity.JobID})
	} else {
		sqlBuilder = sqlBuilder.Where(sq.Eq{"template_pipeline_id": identity.TemplatePipelineID, "run_job_name": identity.RunJobName})
	}

	if len(cachePath) > 0 {
		sqlBuilder = sqlBuilder.Where(sq.Eq{"path": cachePath})
	}

	sqlResult, err := sqlBuilder.
		RunWith(tx).
		Exec()

	if err != nil {
		return 0, err
	}

	rowsDeleted, err := sqlResult.RowsAffected()

	if err != nil {
		return 0, err
	}

	return rowsDeleted, tx.Commit()
}

func (j *job) ConsumeScheduleRequest(observed time.Time) error {
	tx, err := j.conn.Begin()
	if err != nil {
		return err
	}
	defer Rollback(tx)

	var runID sql.NullInt64
	err = tx.QueryRow(`
		SELECT p.pipeline_run_id
		FROM jobs j
		JOIN pipelines p ON p.id = j.pipeline_id
		WHERE j.id = $1
	`, j.id).Scan(&runID)
	if err != nil {
		return err
	}
	if runID.Valid {
		if _, err = lockPipelineRun(tx, int(runID.Int64)); err != nil {
			return err
		}
	}

	_, err = psql.Update("jobs").
		Set("last_scheduled", sq.Expr("GREATEST(last_scheduled, ?)", observed)).
		Where(sq.Eq{"id": j.id}).
		RunWith(tx).
		Exec()
	if err != nil {
		return err
	}
	// Completion is deliberately NOT gated on "this pass created no build".
	// That hint was false whenever the pass's own build was finished DURING the
	// pass — the abort path finishes a pending build in-pass, and Build.Finish's
	// own completion attempt is blocked at that instant by this job's
	// still-outstanding schedule debt. Gating here cleared the debt with nobody
	// left to notice quiescence, and the run stayed 'running' forever, so the
	// scheduler no longer computes the hint at all.
	//
	// attemptRunCompletion is a stateless predicate that no-ops unless the run
	// is genuinely quiescent, so running it on every consumed request for a
	// run job is both correct and cheap: the run row is already locked above.
	completedRun := false
	if runID.Valid {
		if completedRun, err = attemptRunCompletion(tx, int(runID.Int64)); err != nil {
			return err
		}
	}
	if err = tx.Commit(); err != nil {
		return err
	}
	if completedRun {
		announceRunCompletion(j.conn.Bus())
	}
	return nil
}

func (j *job) nextBuild(tx Tx) (Build, error) {
	var next Build

	row := buildsQuery.
		Where(sq.Eq{"j.id": j.id}).
		Where(sq.Expr("b.id = j.next_build_id")).
		RunWith(tx).
		QueryRow()

	nextBuild := newEmptyBuild(j.conn, j.lockFactory)
	err := scanBuild(nextBuild, row, j.conn.EncryptionStrategy())
	if err == nil {
		next = nextBuild
	} else if err != sql.ErrNoRows {
		return nil, err
	}

	return next, nil
}

func (j *job) finishedBuild(tx Tx) (Build, error) {
	var finished Build

	row := buildsQuery.
		Where(sq.Eq{"j.id": j.id}).
		Where(sq.Expr("b.id = j.latest_completed_build_id")).
		RunWith(tx).
		QueryRow()

	finishedBuild := newEmptyBuild(j.conn, j.lockFactory)
	err := scanBuild(finishedBuild, row, j.conn.EncryptionStrategy())
	if err == nil {
		finished = finishedBuild
	} else if err != sql.ErrNoRows {
		return nil, err
	}

	return finished, nil
}

func (j *job) isPipelineOrJobPaused(tx Tx) (bool, error) {
	if j.paused {
		return true, nil
	}

	var paused bool
	err := psql.Select("paused").
		From("pipelines").
		Where(sq.Eq{"id": j.pipelineID}).
		RunWith(tx).
		QueryRow().
		Scan(&paused)
	if err != nil {
		return false, err
	}

	return paused, nil
}

func scanJob(j *job, row scannable) error {
	var (
		config               sql.NullString
		nonce                sql.NullString
		pipelineInstanceVars sql.NullString
		pausedBy             sql.NullString
		pausedAt             sql.NullTime
		runJobKey            sql.NullString
		pipelineRunID        sql.NullInt64
	)

	m := pgtype.NewMap()
	err := row.Scan(&j.id, &j.name, &config, &j.paused, &j.public, &j.firstLoggedBuildID, &j.pipelineID, &j.pipelineName, &pipelineInstanceVars, &j.teamID, &j.teamName, &nonce, m.SQLScanner(&j.tags), &j.hasNewInputs, &j.scheduleRequestedTime, &j.maxInFlight, &j.disableManualTrigger, &pausedBy, &pausedAt, &j.runExpected, &runJobKey, &pipelineRunID)
	if err != nil {
		return err
	}

	if nonce.Valid {
		j.nonce = &nonce.String
	}

	if config.Valid {
		j.rawConfig = &config.String
	}

	if pipelineInstanceVars.Valid {
		err = json.Unmarshal([]byte(pipelineInstanceVars.String), &j.pipelineInstanceVars)
		if err != nil {
			return err
		}
	}

	if pausedBy.Valid {
		j.pausedBy = pausedBy.String
	}

	if pausedAt.Valid {
		j.pausedAt = pausedAt.Time
	}
	j.runJobKey = runJobKey.String
	j.pipelineRunID = int(pipelineRunID.Int64)

	return nil
}

func scanJobs(conn DbConn, lockFactory lock.LockFactory, rows *sql.Rows) (Jobs, error) {
	defer Close(rows)

	jobs := Jobs{}

	for rows.Next() {
		job := newEmptyJob(conn, lockFactory)
		err := scanJob(job, rows)
		if err != nil {
			return nil, err
		}

		jobs = append(jobs, job)
	}

	return jobs, nil
}

// intsToCSV converts a slice of ints to a comma-separated string,
// e.g. []int{1, 2, 3} → "1,2,3". Used for NOTIFY payloads.
func intsToCSV(ids []int) string {
	s := make([]string, len(ids))
	for i, id := range ids {
		s[i] = strconv.Itoa(id)
	}
	return strings.Join(s, ",")
}
