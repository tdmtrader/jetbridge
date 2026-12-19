package db

import (
	"database/sql"
	"encoding/json"
	"errors"
	"path"
	"strconv"
	"strings"

	sq "github.com/Masterminds/squirrel"
	"github.com/gobwas/glob"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/concourse/concourse/atc"
	"github.com/concourse/concourse/atc/db/encryption"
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

type UpdateName struct {
	OldName string
	NewName string
}

func updateJobsName(tx Tx, jobs []atc.JobConfig, pipelineID int) error {
	jobsToUpdate := []UpdateName{}

	for _, job := range jobs {
		if job.OldName == "" || job.OldName == job.Name {
			continue
		}
		var count int
		err := psql.Select("COUNT(*) as count").
			From("jobs").
			Where(sq.Eq{
				"name":        job.OldName,
				"pipeline_id": pipelineID}).
			RunWith(tx).
			QueryRow().
			Scan(&count)
		if err != nil {
			return err
		}

		if count != 0 {
			jobsToUpdate = append(jobsToUpdate, UpdateName{
				OldName: job.OldName,
				NewName: job.Name,
			})
		}
	}

	newMap := make(map[int]bool)
	for _, updateNames := range jobsToUpdate {
		isCyclic := checkCyclic(jobsToUpdate, updateNames.OldName, newMap)
		if isCyclic {
			return errors.New("job name swapping is not supported at this time")
		}
	}

	jobsToUpdate = sortUpdateNames(jobsToUpdate)

	for _, updateName := range jobsToUpdate {
		_, err := psql.Delete("jobs").
			Where(sq.Eq{
				"name":        updateName.NewName,
				"pipeline_id": pipelineID,
				"active":      false}).
			RunWith(tx).
			Exec()
		if err != nil {
			return err
		}

		_, err = psql.Update("jobs").
			Set("name", updateName.NewName).
			Where(sq.Eq{"name": updateName.OldName, "pipeline_id": pipelineID}).
			RunWith(tx).
			Exec()
		if err != nil {
			return err
		}
	}

	return nil
}

func updateResourcesName(tx Tx, resources []atc.ResourceConfig, pipelineID int) error {
	resourcesToUpdate := []UpdateName{}

	for _, res := range resources {
		if res.OldName == "" || res.OldName == res.Name {
			continue
		}
		var count int
		err := psql.Select("COUNT(*) as count").
			From("resources").
			Where(sq.Eq{
				"name":        res.OldName,
				"pipeline_id": pipelineID}).
			RunWith(tx).
			QueryRow().
			Scan(&count)
		if err != nil {
			return err
		}

		if count != 0 {
			resourcesToUpdate = append(resourcesToUpdate, UpdateName{
				OldName: res.OldName,
				NewName: res.Name,
			})
		}
	}

	newMap := make(map[int]bool)
	for _, updateNames := range resourcesToUpdate {
		isCyclic := checkCyclic(resourcesToUpdate, updateNames.OldName, newMap)
		if isCyclic {
			return errors.New("resource name swapping is not supported at this time")
		}
	}

	resourcesToUpdate = sortUpdateNames(resourcesToUpdate)

	for _, updateName := range resourcesToUpdate {
		_, err := psql.Delete("resources").
			Where(sq.Eq{
				"name":        updateName.NewName,
				"pipeline_id": pipelineID}).
			RunWith(tx).
			Exec()
		if err != nil {
			return err
		}

		_, err = psql.Update("resources").
			Set("name", updateName.NewName).
			Where(sq.Eq{"name": updateName.OldName, "pipeline_id": pipelineID}).
			RunWith(tx).
			Exec()
		if err != nil {
			return err
		}
	}

	return nil
}

func checkCyclic(updateNames []UpdateName, curr string, visited map[int]bool) bool {
	for i, updateName := range updateNames {
		if updateName.NewName == curr && !visited[i] {
			visited[i] = true
			checkCyclic(updateNames, updateName.OldName, visited)
		} else if updateName.NewName == curr && visited[i] && curr != updateName.OldName {
			return true
		}
	}

	return false
}

func sortUpdateNames(updateNames []UpdateName) []UpdateName {
	newMap := make(map[string]int)
	for i, updateName := range updateNames {
		newMap[updateName.NewName] = i + 1

		if newMap[updateName.OldName] != 0 {
			index := newMap[updateName.OldName] - 1

			tempName := updateNames[index]
			updateNames[index] = updateName
			updateNames[i] = tempName

			return sortUpdateNames(updateNames)
		}
	}

	return updateNames
}

func saveJob(tx Tx, job atc.JobConfig, pipelineID int, groups []string, runMetadata *runJobMetadata) (int, error) {
	configPayload, err := json.Marshal(job)
	if err != nil {
		return 0, err
	}

	es := tx.EncryptionStrategy()
	encryptedPayload, nonce, err := es.Encrypt(configPayload)
	if err != nil {
		return 0, err
	}

	columns := []string{"name", "pipeline_id", "config", "public", "max_in_flight", "disable_manual_trigger", "interruptible", "active", "nonce", "tags"}
	values := []any{job.Name, pipelineID, encryptedPayload, job.Public, job.MaxInFlight(), job.DisableManualTrigger, job.Interruptible, true, nonce, groups}
	if runMetadata != nil {
		columns = append(columns, "run_expected", "run_job_key")
		values = append(values, runMetadata.expected, runMetadata.runJobKey)
	}
	query := psql.Insert("jobs").Columns(columns...).Values(values...)
	var jobID int
	err = query.Suffix("ON CONFLICT (name, pipeline_id) DO UPDATE SET config = EXCLUDED.config, public = EXCLUDED.public, max_in_flight = EXCLUDED.max_in_flight, disable_manual_trigger = EXCLUDED.disable_manual_trigger, interruptible = EXCLUDED.interruptible, active = EXCLUDED.active, nonce = EXCLUDED.nonce, tags = EXCLUDED.tags").
		Suffix("RETURNING id").RunWith(tx).QueryRow().Scan(&jobID)
	if err != nil {
		return 0, err
	}

	return jobID, nil
}

func registerSerialGroup(tx Tx, serialGroup string, jobID int) error {
	_, err := psql.Insert("jobs_serial_groups").
		Columns("serial_group", "job_id").
		Values(serialGroup, jobID).
		RunWith(tx).
		Exec()
	return err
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

func saveResources(tx Tx, resources atc.ResourceConfigs, pipelineID int) (map[string]int, error) {
	if len(resources) == 0 {
		return nil, nil
	}
	insertQuery := psql.Insert("resources").
		Columns("name", "pipeline_id", "config", "active", "nonce", "type", "resource_config_id", "resource_config_scope_id").
		Suffix("ON CONFLICT (name, pipeline_id) DO UPDATE SET config = EXCLUDED.config, active = EXCLUDED.active, nonce = EXCLUDED.nonce, type = EXCLUDED.type, resource_config_id = EXCLUDED.resource_config_id, resource_config_scope_id = EXCLUDED.resource_config_scope_id").
		Suffix("RETURNING name, id")
	resourcesToPin := map[string][]byte{}
	detached := map[string]existingResource{}

	existingResources, err := existingResources(tx, pipelineID)
	if err != nil {
		return nil, nil
	}

	for _, resource := range resources {
		configPayload, err := json.Marshal(resource)
		if err != nil {
			return nil, err
		}

		es := tx.EncryptionStrategy()
		encryptedPayload, nonce, err := es.Encrypt(configPayload)
		if err != nil {
			return nil, err
		}
		values := []any{resource.Name, pipelineID, encryptedPayload, true, nonce, resource.Type}

		existing, exists := existingResources[resource.Name]

		if !exists {
			values = append(values, nil, nil)
		} else {
			configsDiffer, err := configsDifferent(resource, encryptedPayload, existing, es)
			if err != nil {
				return nil, err
			}
			if configsDiffer || resource.Type != existing.Type {
				values = append(values, nil, nil)
				detached[resource.Name] = existing
			} else {
				values = append(values, existing.ResourceConfigID, existing.ResourceConfigScopeID)
			}
		}

		if resource.Version != nil {
			version, err := json.Marshal(resource.Version)
			if err != nil {
				return nil, err
			}
			resourcesToPin[resource.Name] = version
		}

		insertQuery = insertQuery.Values(values...)
	}

	resourceNameToID := make(map[string]int)
	resourceIDs := []int{}

	rows, err := insertQuery.RunWith(tx).Query()
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var (
			name string
			id   int
		)
		err = rows.Scan(&name, &id)
		if err != nil {
			return nil, err
		}
		resourceNameToID[name] = id
		resourceIDs = append(resourceIDs, id)
	}

	err = stampDetachedResources(tx, pipelineID, detached, resourceNameToID)
	if err != nil {
		return nil, err
	}

	err = resetResourcePins(tx, resourceIDs, resourcesToPin, resourceNameToID)
	if err != nil {
		return nil, err
	}
	return resourceNameToID, nil
}

// stampDetachedResources records the resources a save detached from their
// version histories (their source or type changed, or their pipeline was
// archived and is set again) as having left them, without waiting on any
// scope or config row (see stampLeftHistories): the save holds its
// pipeline's job rows, and a mover holds scopes while it schedules them.
func stampDetachedResources(tx Tx, pipelineID int, detached map[string]existingResource, resourceNameToID map[string]int) error {
	leaves := []leftHistory{}
	for name, existing := range detached {
		leave := leftHistory{resourceID: resourceNameToID[name]}
		if id, ok := existing.ResourceConfigID.(int64); ok {
			leave.configID = int(id)
		}
		if id, ok := existing.ResourceConfigScopeID.(int64); ok {
			leave.scopeID = int(id)
		}
		if leave.resourceID != 0 && (leave.configID != 0 || leave.scopeID != 0) {
			leaves = append(leaves, leave)
		}
	}
	if len(leaves) == 0 {
		return nil
	}

	var teamID int
	err := tx.QueryRow(`SELECT team_id FROM pipelines WHERE id = $1`, pipelineID).Scan(&teamID)
	if err != nil {
		return err
	}

	return stampLeftHistories(tx, teamID, leaves)
}

type existingResource struct {
	Type                  string
	ConfigBlob            string
	Nonce                 *string
	ResourceConfigID      any
	ResourceConfigScopeID any
}

func existingResources(tx Tx, pipelineID int) (map[string]existingResource, error) {
	rows, err := psql.Select("name", "config", "type", "nonce", "resource_config_id", "resource_config_scope_id").
		From("resources").
		Where(sq.Eq{"pipeline_id": pipelineID}).
		RunWith(tx).
		Query()
	if err != nil {
		return nil, err
	}
	defer Close(rows)

	resources := map[string]existingResource{}

	for rows.Next() {
		var configBlob, nonce sql.NullString
		var rcID, rcScopeID sql.NullInt64
		var name string
		r := &existingResource{}
		err = rows.Scan(&name, &configBlob, &r.Type, &nonce, &rcID, &rcScopeID)
		if err != nil {
			return nil, err
		}

		if nonce.Valid {
			r.Nonce = &nonce.String
		}

		if configBlob.Valid {
			r.ConfigBlob = configBlob.String
		}

		r.ResourceConfigID, _ = rcID.Value()
		r.ResourceConfigScopeID, _ = rcScopeID.Value()
		resources[name] = *r
	}

	return resources, nil
}

func configsDifferent(resourceConfig atc.ResourceConfig, encryptedBlob string, existing existingResource, es encryption.Strategy) (bool, error) {
	if encryptedBlob == existing.ConfigBlob {
		return false, nil
	}

	// Archived pipelines may have a NULL existing config
	if existing.ConfigBlob == "" {
		return true, nil
	}

	decryptedConfig, err := es.Decrypt(existing.ConfigBlob, existing.Nonce)
	if err != nil {
		return false, err
	}

	existingConfig := atc.ResourceConfig{}
	if string(decryptedConfig) != "" {
		err = json.Unmarshal(decryptedConfig, &existingConfig)
		if err != nil {
			return false, err
		}
	}

	return mapHash(resourceConfig.Source) != mapHash(existingConfig.Source), nil
}

func resetResourcePins(tx Tx, resourceIDs []int, resourcesToPin map[string][]byte, resourceNameToID map[string]int) error {
	ids := []string{}
	for _, resourceID := range resourceIDs {
		ids = append(ids, strconv.Itoa(resourceID))
	}
	_, err := psql.Delete("resource_pins").
		Where(sq.Eq{"config": true}).
		Where(sq.Expr(`resource_id IN (` + strings.Join(ids, ",") + `)`)).
		RunWith(tx).
		Exec()
	if err != nil {
		return err
	}
	if len(resourcesToPin) > 0 {
		pinQuery := psql.Insert("resource_pins").
			Columns("resource_id", "version", "comment_text", "config").
			Suffix("ON CONFLICT (resource_id) DO UPDATE SET version = EXCLUDED.version, comment_text = EXCLUDED.comment_text, config = true")

		for resource, version := range resourcesToPin {
			pinQuery = pinQuery.Values(resourceNameToID[resource], version, "", true)
		}

		_, err = pinQuery.RunWith(tx).Exec()
		return err
	}
	return nil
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

func saveJobsAndSerialGroups(tx Tx, jobs atc.JobConfigs, groups atc.GroupConfigs, pipelineID int, runJobs map[string]runJobMetadata) (map[string]int, error) {
	jobGroups := make(map[string][]string)
	for _, group := range groups {
		for _, jobGlob := range group.Jobs {
			for _, job := range jobs {
				if g, err := glob.Compile(jobGlob); err == nil && g.Match(job.Name) {
					jobGroups[job.Name] = append(jobGroups[job.Name], group.Name)
				}
			}
		}
	}

	jobNameToID := make(map[string]int)
	for _, job := range jobs {
		metadata, hasMetadata := runJobs[job.Name]
		if !hasMetadata {
			metadata = runJobMetadata{}
		}
		var metadataPtr *runJobMetadata
		if hasMetadata {
			metadataPtr = &metadata
		}
		jobID, err := saveJob(tx, job, pipelineID, jobGroups[job.Name], metadataPtr)
		if err != nil {
			return nil, err
		}

		jobNameToID[job.Name] = jobID

		if len(job.SerialGroups) != 0 {
			for _, sg := range job.SerialGroups {
				err = registerSerialGroup(tx, sg, jobID)
				if err != nil {
					return nil, err
				}
			}
		} else {
			if job.Serial || job.RawMaxInFlight > 0 {
				err = registerSerialGroup(tx, job.Name, jobID)
				if err != nil {
					return nil, err
				}
			}
		}
	}

	return jobNameToID, nil
}

func insertJobPipes(tx Tx, jobConfigs atc.JobConfigs, resourceNameToID map[string]int, jobNameToID map[string]int, pipelineID int) error {
	_, err := psql.Delete("job_inputs").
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

	_, err = psql.Delete("job_outputs").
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

	for _, jobConfig := range jobConfigs {
		err := jobConfig.StepConfig().Visit(atc.StepRecursor{
			OnGet: func(step *atc.GetStep) error {
				return insertJobInput(tx, step, jobConfig.Name, resourceNameToID, jobNameToID)
			},
			OnPut: func(step *atc.PutStep) error {
				return insertJobOutput(tx, step, jobConfig.Name, resourceNameToID, jobNameToID)
			},
		})
		if err != nil {
			return err
		}
	}

	return nil
}

func insertJobInput(tx Tx, step *atc.GetStep, jobName string, resourceNameToID map[string]int, jobNameToID map[string]int) error {
	if len(step.Passed) != 0 {
		for _, passedJobGlob := range step.Passed {
			for job, jobID := range jobNameToID {
				matched, _ := path.Match(passedJobGlob, job)

				if !matched {
					continue
				}
				var version sql.NullString
				if step.Version != nil {
					versionJSON, err := step.Version.MarshalJSON()
					if err != nil {
						return err
					}

					version = sql.NullString{Valid: true, String: string(versionJSON)}
				}

				_, err := psql.Insert("job_inputs").
					Columns("name", "job_id", "resource_id", "passed_job_id", "trigger", "version").
					Values(step.Name, jobNameToID[jobName], resourceNameToID[step.ResourceName()], jobID, step.Trigger, version).
					RunWith(tx).
					Exec()
				if err != nil {
					return err
				}
			}
		}
	} else {
		var version sql.NullString
		if step.Version != nil {
			versionJSON, err := step.Version.MarshalJSON()
			if err != nil {
				return err
			}

			version = sql.NullString{Valid: true, String: string(versionJSON)}
		}

		_, err := psql.Insert("job_inputs").
			Columns("name", "job_id", "resource_id", "trigger", "version").
			Values(step.Name, jobNameToID[jobName], resourceNameToID[step.ResourceName()], step.Trigger, version).
			RunWith(tx).
			Exec()
		if err != nil {
			return err
		}
	}

	return nil
}

func insertJobOutput(tx Tx, step *atc.PutStep, jobName string, resourceNameToID map[string]int, jobNameToID map[string]int) error {
	_, err := psql.Insert("job_outputs").
		Columns("name", "job_id", "resource_id").
		Values(step.Name, jobNameToID[jobName], resourceNameToID[step.ResourceName()]).
		RunWith(tx).
		Exec()
	if err != nil {
		return err
	}

	return nil
}
