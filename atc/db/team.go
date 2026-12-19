package db

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"code.cloudfoundry.org/lager/v3"

	sq "github.com/Masterminds/squirrel"

	"github.com/concourse/concourse/atc"
	"github.com/concourse/concourse/atc/db/lock"
	"github.com/concourse/concourse/atc/event"

	_ "github.com/jackc/pgx/v5/stdlib"
)

var ErrConfigPreconditionFailed = errors.New("pipeline config version precondition failed")

var ErrConfigComparisonFailed = errors.New("comparison with existing config failed during save")

type ErrPipelineNotFound atc.PipelineRef

func (e ErrPipelineNotFound) Error() string {
	return fmt.Sprintf("pipeline '%s' not found", atc.PipelineRef(e))
}

type Team interface {
	ID() int
	Name() string
	Admin() bool

	Auth() atc.TeamAuth

	Delete() error
	Rename(string) error

	SavePipeline(
		pipelineRef atc.PipelineRef,
		config atc.Config,
		from ConfigVersion,
		initiallyPaused bool,
	) (Pipeline, bool, error)
	SavePipelineConditional(atc.PipelineRef, atc.Config, ConfigVersion, bool) (Pipeline, bool, error)
	RenamePipeline(oldName string, newName string) (bool, error)

	Pipeline(pipelineRef atc.PipelineRef) (Pipeline, bool, error)

	// PipelineInTx is Pipeline read through a transaction the caller already
	// holds a connection for. See TeamFactory.GetTeamsInTx for why a caller
	// inside a transaction must not read on the pool.
	PipelineInTx(tx Tx, pipelineRef atc.PipelineRef) (Pipeline, bool, error)

	Pipelines() ([]Pipeline, error)
	PublicPipelines() ([]Pipeline, error)
	OrderPipelines([]string) error
	OrderPipelinesWithinGroup(string, []atc.InstanceVars) error

	CreateOneOffBuild() (Build, error)
	// CreateStartedBuild creates a one-off build that is already started.
	// createdBy is the display name of whoever asked for it.
	CreateStartedBuild(plan atc.Plan, createdBy string) (Build, error)

	PrivateAndPublicBuilds(Page) ([]BuildForAPI, Pagination, error)
	Builds(page Page) ([]BuildForAPI, Pagination, error)
	BuildsWithTime(page Page) ([]BuildForAPI, Pagination, error)

	SaveWorker(atcWorker atc.Worker, ttl time.Duration) (Worker, error)
	Workers() ([]Worker, error)
	FindVolumeForWorkerArtifact(int) (CreatedVolume, bool, error)

	Containers() ([]Container, error)
	IsCheckContainer(string) (bool, error)
	IsContainerWithinTeam(string, bool) (bool, error)

	FindContainerByHandle(string) (Container, bool, error)
	FindCheckContainers(lager.Logger, atc.PipelineRef, string) ([]Container, map[int]time.Time, error)
	FindContainersByMetadata(ContainerMetadata) ([]Container, error)
	FindCreatedContainerByHandle(string) (CreatedContainer, bool, error)
	FindWorkerForContainer(handle string) (Worker, bool, error)
	FindWorkerForVolume(handle string) (Worker, bool, error)
	FindWorkersForResourceCache(rcId int, shouldBeValidBefore time.Time) ([]Worker, error)

	UpdateProviderAuth(auth atc.TeamAuth) error
}

type team struct {
	id          int
	conn        DbConn
	lockFactory lock.LockFactory

	name  string
	admin bool

	auth atc.TeamAuth
}

func (t *team) ID() int      { return t.id }
func (t *team) Name() string { return t.name }
func (t *team) Admin() bool  { return t.admin }

func (t *team) Auth() atc.TeamAuth { return t.auth }

func (t *team) Delete() error {
	tx, err := t.conn.Begin()
	if err != nil {
		return err
	}
	defer Rollback(tx)

	// The team comes first, as on every Run path (team FOR SHARE, then the
	// Run). NO KEY UPDATE, not UPDATE: run creation inserts a payload under
	// its template lock, and that insert's team foreign key takes KEY SHARE.
	var id int
	if err = tx.QueryRow(`SELECT id FROM teams WHERE id = $1 FOR NO KEY UPDATE`, t.id).Scan(&id); err != nil {
		return err
	}
	if err = lockTeamPipelineRuns(tx, t.id); err != nil {
		return err
	}
	if _, err = tx.Exec(runEvidencePurgeMarker); err != nil {
		return err
	}
	if err = purgeRunEvidence(context.Background(), tx, teamRunPurge, t.id); err != nil {
		return err
	}
	if _, err = tx.Exec(`DELETE FROM builds WHERE pipeline_run_id IN (`+teamRunPurge.runIDs+`)`, t.id); err != nil {
		return err
	}
	if _, err = tx.Exec(`
		DELETE FROM task_caches
		WHERE template_pipeline_id IN (SELECT id FROM pipelines WHERE team_id = $1)
	`, t.id); err != nil {
		return err
	}
	if _, err = tx.Exec(`
		DELETE FROM pipelines payload
		USING pipeline_runs run, pipelines template
		WHERE payload.pipeline_run_id = run.id
		  AND template.id = run.template_pipeline_id
		  AND template.team_id = $1
	`, t.id); err != nil {
		return err
	}
	if _, err = tx.Exec(`
		DELETE FROM pipeline_runs run
		USING pipelines template
		WHERE template.id = run.template_pipeline_id AND template.team_id = $1
	`, t.id); err != nil {
		return err
	}
	if _, err = psql.Delete("teams").Where(sq.Eq{"id": t.id}).RunWith(tx).Exec(); err != nil {
		return err
	}
	return tx.Commit()
}

func lockTeamPipelineRuns(tx Tx, teamID int) error {
	for _, query := range []string{
		`SELECT id FROM pipelines WHERE team_id = $1 AND template ORDER BY id FOR UPDATE`,
		`SELECT run.id
		 FROM pipeline_runs run
		 JOIN pipelines template ON template.id = run.template_pipeline_id
		 WHERE template.team_id = $1
		 ORDER BY run.id
		 FOR UPDATE OF run`,
	} {
		rows, err := tx.Query(query, teamID)
		if err != nil {
			return err
		}
		for rows.Next() {
			var id int
			if err = rows.Scan(&id); err != nil {
				Close(rows)
				return err
			}
		}
		err = rows.Err()
		Close(rows)
		if err != nil {
			return err
		}
	}
	return nil
}

func (t *team) Rename(name string) error {
	_, err := psql.Update("teams").
		Set("name", name).
		Where(sq.Eq{
			"id": t.id,
		}).
		RunWith(t.conn).
		Exec()

	return err
}

func (t *team) Workers() ([]Worker, error) {
	return getWorkers(t.conn, workersQuery.Where(sq.Or{
		sq.Eq{"t.id": t.id},
		sq.Eq{"w.team_id": nil},
	}))
}

func (t *team) FindVolumeForWorkerArtifact(artifactID int) (CreatedVolume, bool, error) {
	tx, err := t.conn.Begin()
	if err != nil {
		return nil, false, err
	}

	defer Rollback(tx)

	artifact, found, err := getWorkerArtifact(tx, t.conn, artifactID)
	if err != nil {
		return nil, false, err
	}

	err = tx.Commit()
	if err != nil {
		return nil, false, err
	}

	if !found {
		return nil, false, nil
	}

	return artifact.Volume(t.ID())
}

func (t *team) FindWorkerForContainer(handle string) (Worker, bool, error) {
	return getWorker(t.conn, workersQuery.Join("containers c ON c.worker_name = w.name").Where(sq.And{
		sq.Eq{"c.handle": handle},
	}))
}

func (t *team) FindWorkerForVolume(handle string) (Worker, bool, error) {
	return getWorker(t.conn, workersQuery.Join("volumes v ON v.worker_name = w.name").Where(sq.And{
		sq.Eq{"v.handle": handle},
	}))
}

// FindWorkersForResourceCache returns workers that contain valid resource caches.
// A valid resource cache's worker_base_resource_type_id is not nil. If an invalidated
// worker resource cache is only got invalidated after shouldBeValidBefore, then it can
// also be returned, where shouldBeValidBefore is usually a build start time, meaning
// that, if a worker resource cache is invalidated after a build is started, then the
// build can still use the cache.
func (t *team) FindWorkersForResourceCache(rcId int, shouldBeValidBefore time.Time) ([]Worker, error) {
	return getWorkers(
		t.conn, workersQuery.
			Join("worker_resource_caches wrc ON w.name = wrc.worker_name").
			Where(sq.And{
				sq.Eq{"wrc.resource_cache_id": rcId},
				sq.Or{
					sq.NotEq{"wrc.worker_base_resource_type_id": nil},
					sq.Expr("wrc.invalid_since > to_timestamp(?)", shouldBeValidBefore.Unix()),
				},
				sq.Eq{"w.state": WorkerStateRunning},
			}))
}

func (t *team) SavePipeline(
	pipelineRef atc.PipelineRef,
	config atc.Config,
	from ConfigVersion,
	initiallyPaused bool,
) (Pipeline, bool, error) {
	return t.savePipeline(pipelineRef, config, from, initiallyPaused, false)
}

// SavePipelineConditional preserves the receipt captured in the committing
// transaction. A zero precondition creates only, including for archived rows.
func (t *team) SavePipelineConditional(ref atc.PipelineRef, config atc.Config, from ConfigVersion, paused bool) (Pipeline, bool, error) {
	return t.savePipeline(ref, config, from, paused, true)
}

func (t *team) savePipeline(pipelineRef atc.PipelineRef, config atc.Config, from ConfigVersion, initiallyPaused, strict bool) (Pipeline, bool, error) {
	tx, err := t.conn.Begin()
	if err != nil {
		return nil, false, err
	}

	defer Rollback(tx)

	nullID := sql.NullInt64{Valid: false}
	pipelineID, isNewPipeline, err := savePipelineWithOptions(tx, pipelineRef, config, from, initiallyPaused, t.id, nullID, nullID, pipelineSaveOptions{persistTemplateMetadata: true, strictPrecondition: strict})
	if err != nil {
		return nil, false, err
	}

	pipeline := newPipeline(t.conn, t.lockFactory)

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
	t.conn.Bus().Notify(atc.ComponentReclaimerPipelineRuns)

	return pipeline, isNewPipeline, nil
}

func (t *team) RenamePipeline(oldName, newName string) (bool, error) {
	tx, err := t.conn.Begin()
	if err != nil {
		return false, err
	}
	defer Rollback(tx)
	result, err := psql.Update("pipelines").
		Set("name", newName).
		Where(sq.Eq{
			"team_id":         t.id,
			"name":            oldName,
			"pipeline_run_id": nil,
		}).
		RunWith(tx).
		Exec()
	if err != nil {
		return false, err
	}
	rowsAffected, err := result.RowsAffected()
	if err != nil {
		return false, err
	}
	if rowsAffected == 0 {
		var payloadExists bool
		err = tx.QueryRow(`SELECT EXISTS (SELECT 1 FROM pipelines WHERE team_id = $1 AND name = $2 AND pipeline_run_id IS NOT NULL)`, t.id, oldName).Scan(&payloadExists)
		if err != nil {
			return false, err
		}
		if payloadExists {
			return false, ErrPipelineRunPayloadMutation
		}
	}
	if err = tx.Commit(); err != nil {
		return false, err
	}
	return rowsAffected > 0, nil
}

func (t *team) Pipeline(pipelineRef atc.PipelineRef) (Pipeline, bool, error) {
	return t.pipeline(t.conn, pipelineRef)
}

func (t *team) PipelineInTx(tx Tx, pipelineRef atc.PipelineRef) (Pipeline, bool, error) {
	return t.pipeline(tx, pipelineRef)
}

// pipeline is the one declaration of the read, over whichever runner the caller
// has. The Pipeline it builds still carries the team's conn, because that is
// what the model's own later methods use; nothing in this read touches it.
func (t *team) pipeline(runner sq.Runner, pipelineRef atc.PipelineRef) (Pipeline, bool, error) {
	pipeline := newPipeline(t.conn, t.lockFactory)

	var instanceVars sql.NullString
	if pipelineRef.InstanceVars != nil {
		bytes, _ := json.Marshal(pipelineRef.InstanceVars)
		instanceVars = sql.NullString{
			String: string(bytes),
			Valid:  true,
		}
	}

	err := scanPipeline(
		pipeline,
		pipelinesQuery.
			Where(sq.Eq{
				"p.team_id":       t.id,
				"p.name":          pipelineRef.Name,
				"p.instance_vars": instanceVars,
			}).
			RunWith(runner).
			QueryRow(),
	)

	if err != nil {
		if err == sql.ErrNoRows {
			return nil, false, nil
		}
		return nil, false, err
	}

	return pipeline, true, nil
}

func (t *team) Pipelines() ([]Pipeline, error) {
	rows, err := pipelinesQuery.
		Where(sq.Eq{
			"p.team_id":         t.id,
			"p.pipeline_run_id": nil,
		}).
		OrderBy("p.ordering", "p.secondary_ordering").
		RunWith(t.conn).
		Query()
	if err != nil {
		return nil, err
	}

	pipelines, err := scanPipelines(t.conn, t.lockFactory, rows)
	if err != nil {
		return nil, err
	}

	return pipelines, nil
}

func (t *team) PublicPipelines() ([]Pipeline, error) {
	rows, err := pipelinesQuery.
		Where(sq.Eq{
			"p.team_id":         t.id,
			"public":            true,
			"p.pipeline_run_id": nil,
		}).
		OrderBy("p.ordering ASC", "p.secondary_ordering ASC").
		RunWith(t.conn).
		Query()
	if err != nil {
		return nil, err
	}

	pipelines, err := scanPipelines(t.conn, t.lockFactory, rows)
	if err != nil {
		return nil, err
	}

	return pipelines, nil
}

func (t *team) OrderPipelines(names []string) error {
	tx, err := t.conn.Begin()
	if err != nil {
		return err
	}

	defer Rollback(tx)

	for i, name := range names {
		pipelineUpdate, err := psql.Update("pipelines").
			Set("ordering", i).
			Where(sq.Eq{
				"team_id": t.id,
				"name":    name,
			}).
			RunWith(tx).
			Exec()
		if err != nil {
			return err
		}
		updatedPipelines, err := pipelineUpdate.RowsAffected()
		if err != nil {
			return err
		}
		if updatedPipelines == 0 {
			return ErrPipelineNotFound{Name: name}
		}
	}

	return tx.Commit()
}

func (t *team) OrderPipelinesWithinGroup(groupName string, instanceVars []atc.InstanceVars) error {

	tx, err := t.conn.Begin()
	if err != nil {
		return err
	}

	defer Rollback(tx)

	for i, vars := range instanceVars {
		filter := sq.Eq{
			"team_id": t.id,
			"name":    groupName,
		}

		if len(vars) == 0 {
			filter["instance_vars"] = nil
		} else {
			varsJson, err := json.Marshal(vars)
			if err != nil {
				return err
			}
			filter["instance_vars"] = varsJson
		}

		pipelineUpdate, err := psql.Update("pipelines").
			Set("secondary_ordering", i+1).
			Where(filter).
			RunWith(tx).
			Exec()
		if err != nil {
			return err
		}
		updatedPipelines, err := pipelineUpdate.RowsAffected()
		if err != nil {
			return err
		}
		if updatedPipelines == 0 {
			return ErrPipelineNotFound{Name: groupName, InstanceVars: vars}
		}
	}

	return tx.Commit()
}

// CreateOneOffBuild creates a build not associated with any job (one-off builds).
// Used by tests and the fly execute command.
func (t *team) CreateOneOffBuild() (Build, error) {
	tx, err := t.conn.Begin()
	if err != nil {
		return nil, err
	}

	defer Rollback(tx)

	build := newEmptyBuild(t.conn, t.lockFactory)
	err = createBuild(tx, build, map[string]any{
		"name":    sq.Expr("nextval('one_off_name')"),
		"team_id": t.id,
		"status":  BuildStatusPending,
	})
	if err != nil {
		return nil, err
	}

	err = tx.Commit()
	if err != nil {
		return nil, err
	}

	return build, nil
}

func (t *team) CreateStartedBuild(plan atc.Plan, createdBy string) (Build, error) {
	tx, err := t.conn.Begin()
	if err != nil {
		return nil, err
	}

	defer Rollback(tx)

	metadata, err := json.Marshal(plan)
	if err != nil {
		return nil, err
	}

	encryptedPlan, nonce, err := t.conn.EncryptionStrategy().Encrypt(metadata)
	if err != nil {
		return nil, err
	}

	build := newEmptyBuild(t.conn, t.lockFactory)
	vals := map[string]any{
		"name":         sq.Expr("nextval('one_off_name')"),
		"team_id":      t.id,
		"status":       BuildStatusStarted,
		"start_time":   sq.Expr("now()"),
		"schema":       schema,
		"private_plan": encryptedPlan,
		"public_plan":  plan.Public(),
		"nonce":        nonce,
	}
	if createdBy != "" {
		vals["created_by"] = createdBy
	}
	err = createBuild(tx, build, vals)
	if err != nil {
		return nil, err
	}

	err = build.saveEvent(tx, event.Status{
		Status: atc.StatusStarted,
		Time:   build.StartTime().Unix(),
	})
	if err != nil {
		return nil, err
	}

	err = tx.Commit()
	if err != nil {
		return nil, err
	}

	if err = t.conn.Bus().Notify(buildStartedChannel()); err != nil {
		return nil, err
	}

	if err = t.conn.Bus().Notify(buildEventsChannel(build.id)); err != nil {
		return nil, err
	}

	return build, nil
}

func (t *team) PrivateAndPublicBuilds(page Page) ([]BuildForAPI, Pagination, error) {
	newBuildsQuery := buildsQuery.
		Where(sq.Or{sq.Eq{"p.public": true}, sq.Eq{"t.id": t.id}})

	return getBuildsWithPagination(newBuildsQuery, page, t.conn, t.lockFactory, false)
}

func (t *team) BuildsWithTime(page Page) ([]BuildForAPI, Pagination, error) {
	return getBuildsWithDates(buildsQuery.Where(sq.Eq{"t.id": t.id}), page, t.conn, t.lockFactory)
}

func (t *team) Builds(page Page) ([]BuildForAPI, Pagination, error) {
	return getBuildsWithPagination(buildsQuery.Where(sq.Eq{"t.id": t.id}), page, t.conn, t.lockFactory, false)
}

func (t *team) SaveWorker(atcWorker atc.Worker, ttl time.Duration) (Worker, error) {
	tx, err := t.conn.Begin()
	if err != nil {
		return nil, err
	}

	defer Rollback(tx)

	savedWorker, err := saveWorker(tx, atcWorker, &t.id, ttl, t.conn)
	if err != nil {
		return nil, err
	}

	err = tx.Commit()
	if err != nil {
		return nil, err
	}

	return savedWorker, nil
}

func (t *team) UpdateProviderAuth(auth atc.TeamAuth) error {
	tx, err := t.conn.Begin()
	if err != nil {
		return err
	}
	defer Rollback(tx)

	jsonEncodedProviderAuth, err := json.Marshal(auth)
	if err != nil {
		return err
	}

	query := `
		UPDATE teams
		SET auth = $1, legacy_auth = NULL, nonce = NULL
		WHERE id = $2
		RETURNING id, name, admin, auth, nonce
	`
	err = t.queryTeam(tx, query, jsonEncodedProviderAuth, t.id)
	if err != nil {
		return err
	}

	return tx.Commit()
}

func checkIfRowsUpdated(tx Tx, query string, params ...any) (bool, error) {
	result, err := tx.Exec(query, params...)
	if err != nil {
		return false, err
	}

	rows, err := result.RowsAffected()
	if err != nil {
		return false, err
	}

	if rows == 0 {
		return false, nil
	}

	return true, nil
}

func scanPipeline(p *pipeline, scan scannable) error {
	// scanPipeline also refreshes existing objects through Reload, so nullable
	// template metadata must not survive a later NULL value.
	p.params = nil
	p.runRetention = nil
	p.runNumber = 0
	var (
		groups               sql.NullString
		varSources           sql.NullString
		display              sql.NullString
		nonce                sql.NullString
		nonceStr             *string
		lastUpdated          sql.NullTime
		parentJobID          sql.NullInt64
		parentBuildID        sql.NullInt64
		instanceVars         sql.NullString
		pausedBy             sql.NullString
		pausedAt             sql.NullTime
		params               sql.NullString
		keepLast             sql.NullInt64
		ttlDays              sql.NullInt64
		cacheScope           sql.NullString
		pipelineRunID        sql.NullInt64
		templatePipelineID   sql.NullInt64
		runNumber            sql.NullInt64
		templatePipelineName sql.NullString
	)
	err := scan.Scan(&p.id, &p.name, &groups, &varSources, &display, &nonce, &p.configVersion, &p.teamID, &p.teamName, &p.paused, &p.public, &p.archived, &lastUpdated, &parentJobID, &parentBuildID, &instanceVars, &pausedBy, &pausedAt, &p.template, &params, &keepLast, &ttlDays, &cacheScope, &p.lastRunNumber, &pipelineRunID, &templatePipelineID, &runNumber, &templatePipelineName)
	if err != nil {
		return err
	}

	p.lastUpdated = lastUpdated.Time
	p.parentJobID = int(parentJobID.Int64)
	p.parentBuildID = int(parentBuildID.Int64)
	p.pipelineRunID = int(pipelineRunID.Int64)
	p.templatePipelineID = int(templatePipelineID.Int64)
	p.runNumber = int(runNumber.Int64)
	p.templatePipelineName = templatePipelineName.String
	p.cacheScope = cacheScope.String
	if params.Valid {
		if err := json.Unmarshal([]byte(params.String), &p.params); err != nil {
			return err
		}
		if len(p.params) == 0 {
			p.params = nil
		}
	}
	if keepLast.Valid || ttlDays.Valid {
		p.runRetention = &atc.RunRetentionConfig{}
		if keepLast.Valid {
			value := int(keepLast.Int64)
			p.runRetention.KeepLast = &value
		}
		if ttlDays.Valid {
			value := int(ttlDays.Int64)
			p.runRetention.TTLDays = &value
		}
	}

	if groups.Valid {
		var pipelineGroups atc.GroupConfigs
		err = json.Unmarshal([]byte(groups.String), &pipelineGroups)
		if err != nil {
			return err
		}

		p.groups = pipelineGroups
	}

	if nonce.Valid {
		nonceStr = &nonce.String
	}

	if display.Valid {
		var displayConfig *atc.DisplayConfig
		err = json.Unmarshal([]byte(display.String), &displayConfig)
		if err != nil {
			return err
		}

		p.display = displayConfig
	}

	if varSources.Valid {
		var pipelineVarSources atc.VarSourceConfigs
		decryptedVarSource, err := p.conn.EncryptionStrategy().Decrypt(varSources.String, nonceStr)
		if err != nil {
			return err
		}
		err = json.Unmarshal([]byte(decryptedVarSource), &pipelineVarSources)
		if err != nil {
			return err
		}

		p.varSources = pipelineVarSources
	}

	if instanceVars.Valid {
		err = json.Unmarshal([]byte(instanceVars.String), &p.instanceVars)
		if err != nil {
			return err
		}
	}

	if pausedBy.Valid {
		p.pausedBy = pausedBy.String
	}

	if pausedAt.Valid {
		p.pausedAt = pausedAt.Time
	}

	return nil
}

func scanPipelines(conn DbConn, lockFactory lock.LockFactory, rows *sql.Rows) ([]Pipeline, error) {
	defer Close(rows)

	pipelines := []Pipeline{}

	for rows.Next() {
		pipeline := newPipeline(conn, lockFactory)

		err := scanPipeline(pipeline, rows)
		if err != nil {
			return nil, err
		}

		pipelines = append(pipelines, pipeline)
	}

	return pipelines, rows.Err()
}

func (t *team) queryTeam(tx Tx, query string, params ...any) error {
	var providerAuth, nonce sql.NullString

	err := tx.QueryRow(query, params...).Scan(
		&t.id,
		&t.name,
		&t.admin,
		&providerAuth,
		&nonce,
	)
	if err != nil {
		return err
	}

	if providerAuth.Valid {
		var auth atc.TeamAuth
		err = json.Unmarshal([]byte(providerAuth.String), &auth)
		if err != nil {
			return err
		}
		t.auth = auth
	}

	return nil
}
