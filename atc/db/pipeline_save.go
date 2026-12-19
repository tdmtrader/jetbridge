package db

import (
	"database/sql"
	"encoding/json"
	"errors"

	sq "github.com/Masterminds/squirrel"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/concourse/concourse/atc"
)

func savePipeline(
	tx Tx,
	pipelineRef atc.PipelineRef,
	config atc.Config,
	from ConfigVersion,
	initiallyPaused bool,
	teamID int,
	jobID sql.NullInt64,
	buildID sql.NullInt64,
) (int, bool, error) {
	return savePipelineWithOptions(tx, pipelineRef, config, from, initiallyPaused, teamID, jobID, buildID, pipelineSaveOptions{persistTemplateMetadata: true})
}

type pipelineSaveOptions struct {
	strictPrecondition      bool
	persistTemplateMetadata bool
	pipelineRunID           sql.NullInt64
	runJobs                 map[string]runJobMetadata
}

type runJobMetadata struct {
	expected  bool
	runJobKey string
}

func savePipelineWithOptions(
	tx Tx,
	pipelineRef atc.PipelineRef,
	config atc.Config,
	from ConfigVersion,
	initiallyPaused bool,
	teamID int,
	jobID sql.NullInt64,
	buildID sql.NullInt64,
	options pipelineSaveOptions,
) (int, bool, error) {
	declarations, err := atc.RunTaskDeclarations(config)
	if err != nil {
		return 0, false, err
	}
	if len(declarations) > 0 && !config.Template && !options.pipelineRunID.Valid {
		return 0, false, errors.New("task_id and run_result are only valid on templates")
	}

	var instanceVars sql.NullString
	if pipelineRef.InstanceVars != nil {
		bytes, _ := json.Marshal(pipelineRef.InstanceVars)
		instanceVars = sql.NullString{
			String: string(bytes),
			Valid:  true,
		}
	}

	pipelineRefWhereClause := sq.Eq{
		"team_id":       teamID,
		"name":          pipelineRef.Name,
		"instance_vars": instanceVars,
	}

	var existingConfig bool
	if options.strictPrecondition {
		var current ConfigVersion
		err = psql.Select("version").From("pipelines").Where(pipelineRefWhereClause).Suffix("FOR UPDATE").RunWith(tx).QueryRow().Scan(&current)
		switch err {
		case nil:
			existingConfig = true
			if from <= 0 || from != current {
				return 0, false, ErrConfigPreconditionFailed
			}
		case sql.ErrNoRows:
			if from != 0 {
				return 0, false, ErrConfigPreconditionFailed
			}
		default:
			return 0, false, err
		}
	} else {
		err = psql.Select("1").From("pipelines").Where(pipelineRefWhereClause).Prefix("SELECT EXISTS (").Suffix(")").RunWith(tx).QueryRow().Scan(&existingConfig)
		if err != nil {
			return 0, false, err
		}
	}
	if existingConfig {
		var existingRunID sql.NullInt64
		err = psql.Select("pipeline_run_id").From("pipelines").Where(pipelineRefWhereClause).RunWith(tx).QueryRow().Scan(&existingRunID)
		if err != nil {
			return 0, false, err
		}
		if existingRunID.Valid {
			return 0, false, ErrPipelineRunPayloadMutation
		}
	}

	params := config.Params
	if params == nil {
		params = []atc.ParamSchema{}
	}
	paramsPayload, err := json.Marshal(params)
	if err != nil {
		return 0, false, err
	}
	var keepLast, ttlDays any
	if config.RunRetention != nil {
		keepLast = config.RunRetention.KeepLast
		ttlDays = config.RunRetention.TTLDays
	}
	var cacheScope any
	if config.CacheScope != "" {
		cacheScope = config.CacheScope
	}

	if existingConfig {
		var template, hasRuns, hasOrdinaryJobState bool
		err = psql.Select(
			"template",
			"EXISTS (SELECT 1 FROM pipeline_runs WHERE template_pipeline_id = pipelines.id)",
			`EXISTS (
				SELECT 1 FROM builds b
				WHERE b.pipeline_id = pipelines.id AND b.job_id IS NOT NULL
				UNION ALL
				SELECT 1 FROM task_caches tc
				JOIN jobs j ON j.id = tc.job_id
				WHERE j.pipeline_id = pipelines.id AND tc.job_id IS NOT NULL
			)`,
		).
			From("pipelines").Where(pipelineRefWhereClause).Suffix("FOR UPDATE").RunWith(tx).QueryRow().Scan(&template, &hasRuns, &hasOrdinaryJobState)
		if err != nil {
			return 0, false, err
		}
		if template && !config.Template && hasRuns {
			return 0, false, ErrPipelineTemplateHasRuns
		}
		if !template && config.Template && hasOrdinaryJobState {
			return 0, false, ErrPipelineTemplateHasOrdinaryJobState
		}
	}

	groupsPayload, err := json.Marshal(config.Groups)
	if err != nil {
		return 0, false, err
	}

	varSourcesPayload, err := json.Marshal(config.VarSources)
	if err != nil {
		return 0, false, err
	}

	encryptedVarSourcesPayload, nonce, err := tx.EncryptionStrategy().Encrypt(varSourcesPayload)
	if err != nil {
		return 0, false, err
	}

	displayPayload, err := json.Marshal(config.Display)
	if err != nil {
		return 0, false, err
	}

	var pipelineID int
	if !existingConfig {
		values := map[string]any{
			"name":            pipelineRef.Name,
			"groups":          groupsPayload,
			"var_sources":     encryptedVarSourcesPayload,
			"display":         displayPayload,
			"nonce":           nonce,
			"version":         sq.Expr("nextval('config_version_seq')"),
			"paused":          initiallyPaused,
			"last_updated":    sq.Expr("now()"),
			"team_id":         teamID,
			"parent_job_id":   jobID,
			"parent_build_id": buildID,
			"instance_vars":   instanceVars,
		}
		if options.persistTemplateMetadata {
			values["template"] = config.Template
			values["params"] = paramsPayload
			values["run_retention_keep_last"] = keepLast
			values["run_retention_ttl_days"] = ttlDays
			values["cache_scope"] = cacheScope
		}
		if options.pipelineRunID.Valid {
			values["pipeline_run_id"] = options.pipelineRunID
		}
		var ordering sql.NullInt64
		var secondaryOrdering sql.NullInt64
		err := psql.Select("max(ordering), max(secondary_ordering)").
			From("pipelines").
			Where(sq.Eq{
				"team_id": teamID,
				"name":    pipelineRef.Name,
			}).
			RunWith(tx).
			QueryRow().
			Scan(&ordering, &secondaryOrdering)
		if err != nil {
			return 0, false, err
		}
		if ordering.Valid {
			values["ordering"] = ordering.Int64
			values["secondary_ordering"] = secondaryOrdering.Int64 + 1
		} else {
			values["ordering"] = sq.Expr("currval('pipelines_id_seq')")
			values["secondary_ordering"] = 1
		}
		err = psql.Insert("pipelines").
			SetMap(values).
			Suffix("RETURNING id").
			RunWith(tx).
			QueryRow().Scan(&pipelineID)
		if err != nil {
			var pgErr *pgconn.PgError
			if options.strictPrecondition && errors.As(err, &pgErr) && pgErr.Code == "23505" && (pgErr.ConstraintName == "pipelines_name_team_id" || pgErr.ConstraintName == "pipelines_name_team_id_instance_vars") {
				return 0, false, ErrConfigPreconditionFailed
			}
			return 0, false, err
		}

	} else {
		q := psql.Update("pipelines").
			Set("archived", false).
			Set("groups", groupsPayload).
			Set("var_sources", encryptedVarSourcesPayload).
			Set("display", displayPayload).
			Set("nonce", nonce).
			Set("version", sq.Expr("nextval('config_version_seq')")).
			Set("last_updated", sq.Expr("now()")).
			Set("parent_job_id", jobID).
			Set("parent_build_id", buildID).
			Where(sq.And{
				pipelineRefWhereClause,
				sq.Eq{"version": from},
			})
		if options.persistTemplateMetadata {
			q = q.Set("template", config.Template).
				Set("params", paramsPayload).
				Set("run_retention_keep_last", keepLast).
				Set("run_retention_ttl_days", ttlDays).
				Set("cache_scope", cacheScope)
		}

		if !initiallyPaused {
			// The set_pipeline step creates pipelines that aren't initially
			// paused (unlike `fly set-pipeline`). In this case, we should keep
			// previously paused pipelines as paused, but we should unpause any
			// formerly archived pipelines.
			q = q.Set("paused", sq.Expr("paused AND NOT archived"))
		}
		if buildID.Valid {
			q = q.Where(sq.Or{sq.Lt{"parent_build_id": buildID}, sq.Eq{"parent_build_id": nil}})
		}

		err := q.Suffix("RETURNING id").
			RunWith(tx).
			QueryRow().
			Scan(&pipelineID)
		if err != nil {
			if err == sql.ErrNoRows {
				if options.strictPrecondition {
					return 0, false, ErrConfigPreconditionFailed
				}
				var currentParentBuildID sql.NullInt64
				err := psql.Select("parent_build_id").
					From("pipelines").
					Where(pipelineRefWhereClause).
					RunWith(tx).
					QueryRow().
					Scan(&currentParentBuildID)
				if err != nil {
					return 0, false, err
				}
				if currentParentBuildID.Valid && int(buildID.Int64) < int(currentParentBuildID.Int64) {
					return 0, false, ErrSetByNewerBuild
				}
				return 0, false, ErrConfigComparisonFailed
			}

			return 0, false, err
		}

		err = resetDependentTableStates(tx, pipelineID)
		if err != nil {
			return 0, false, err
		}
	}

	err = updateResourcesName(tx, config.Resources, pipelineID)
	if err != nil {
		return 0, false, err
	}

	resourceNameToID, err := saveResources(tx, config.Resources, pipelineID)
	if err != nil {
		return 0, false, err
	}

	err = saveResourceTypes(tx, config.ResourceTypes, pipelineID)
	if err != nil {
		return 0, false, err
	}

	if config.Template {
		if err := saveRunTaskIdentities(tx, pipelineID, declarations); err != nil {
			return 0, false, err
		}
	}

	err = updateJobsName(tx, config.Jobs, pipelineID)
	if err != nil {
		return 0, false, err
	}

	jobNameToID, err := saveJobsAndSerialGroups(tx, config.Jobs, config.Groups, pipelineID, options.runJobs)
	if err != nil {
		return 0, false, err
	}

	err = removeUnusedWorkerTaskCaches(tx, pipelineID, config.Jobs)
	if err != nil {
		return 0, false, err
	}

	err = insertJobPipes(tx, config.Jobs, resourceNameToID, jobNameToID, pipelineID)
	if err != nil {
		return 0, false, err
	}

	err = requestScheduleForJobsInPipeline(tx, pipelineID)
	if err != nil {
		return 0, false, err
	}

	return pipelineID, !existingConfig, nil
}

func saveResourceType(tx Tx, resourceType atc.ResourceType, pipelineID int) error {
	configPayload, err := json.Marshal(resourceType)
	if err != nil {
		return err
	}

	es := tx.EncryptionStrategy()
	encryptedPayload, nonce, err := es.Encrypt(configPayload)
	if err != nil {
		return err
	}

	_, err = psql.Insert("resource_types").
		Columns("name", "pipeline_id", "config", "active", "nonce", "type").
		Values(resourceType.Name, pipelineID, encryptedPayload, true, nonce, resourceType.Type).
		Suffix("ON CONFLICT (name, pipeline_id) DO UPDATE SET config = EXCLUDED.config, active = EXCLUDED.active, nonce = EXCLUDED.nonce, type = EXCLUDED.type").
		RunWith(tx).
		Exec()

	return err
}

func resetDependentTableStates(tx Tx, pipelineID int) error {
	_, err := psql.Delete("jobs_serial_groups").
		Where(sq.Expr(`job_id in (
        SELECT j.id
        FROM jobs j
        WHERE j.pipeline_id = $1
      )`, pipelineID)).
		RunWith(tx).
		Exec()
	if err != nil {
		return err
	}

	for _, table := range pipelineObjectTables {
		err = inactivateTableForPipeline(tx, pipelineID, table)
		if err != nil {
			return err
		}
	}
	return err
}

func inactivateTableForPipeline(tx Tx, pipelineID int, tableName string) error {
	_, err := psql.Update(tableName).
		Set("active", false).
		Where(sq.Eq{
			"pipeline_id": pipelineID,
		}).
		RunWith(tx).
		Exec()
	return err
}

func saveResourceTypes(tx Tx, resourceTypes atc.ResourceTypes, pipelineID int) error {
	for _, resourceType := range resourceTypes {
		err := saveResourceType(tx, resourceType, pipelineID)
		if err != nil {
			return err
		}
	}

	return nil
}
