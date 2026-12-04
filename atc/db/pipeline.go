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
	"github.com/concourse/concourse/atc/creds"
	"github.com/concourse/concourse/atc/db/lock"
	"github.com/concourse/concourse/atc/event"
	"github.com/concourse/concourse/vars"
)

// pipelineObjectTables contains a list of tables that are objects within a
// pipeline. These objects have their configs cleared when the pipeline is
// archived, and are marked as inactive when they are removed from the
// pipeline config.
//
// Each of these tables must have the following columns:
// * pipeline_id
// * active
// * config
// * nonce
//
// config must be encrypted, and thus must be added to atc/db/migration/encryption.go
var pipelineObjectTables = []string{
	"jobs",
	"resources",
	"resource_types",
}

type Pipeline interface {
	ID() int
	Name() string
	TeamID() int
	TeamName() string
	InstanceVars() atc.InstanceVars
	ParentJobID() int
	ParentBuildID() int
	Groups() atc.GroupConfigs
	VarSources() atc.VarSourceConfigs
	Display() *atc.DisplayConfig
	ConfigVersion() ConfigVersion
	Config() (atc.Config, error)
	Public() bool
	Archived() bool
	Template() bool
	Params() []atc.ParamSchema
	RunRetention() *atc.RunRetentionConfig
	CacheScope() string
	LastRunNumber() int
	LastUpdated() time.Time
	PipelineRef() atc.PipelineRef
	PipelineRunID() (int, bool)
	RunNumber() (int, bool)
	TemplatePipelineID() int
	TemplatePipelineRef() (atc.PipelineRef, bool)

	CheckPaused() (bool, error)
	Reload() (bool, error)

	ResourceVersion(resourceID, resourceConfigVersionID int) (atc.ResourceVersion, bool, error)

	GetBuildsWithVersionAsInput(int, int) ([]Build, error)
	GetBuildsWithVersionAsOutput(int, int) ([]Build, error)

	CreateOneOffBuild() (Build, error)
	// CreateStartedBuild creates a one-off build that is already started.
	// createdBy is the display name of whoever asked for it.
	CreateStartedBuild(plan atc.Plan, createdBy string) (Build, error)

	BuildsFiltered(job string, status atc.BuildStatus, page Page) ([]BuildForAPI, Pagination, error)
	Builds(page Page) ([]BuildForAPI, Pagination, error)
	BuildsWithTime(page Page) ([]BuildForAPI, Pagination, error)
	ChronoRunBuilds(runJobKey string, page Page) ([]BuildForAPI, Pagination, error)

	DeleteBuildEventsByBuildIDs(buildIDs []int) error
	DeleteRunBuildEventsByBuildIDs(buildIDs []int) error

	Resource(name string) (Resource, bool, error)
	ResourceID(name string) (int, bool, error)
	ResourceByID(id int) (Resource, bool, error)
	Resources() (Resources, error)

	ResourceTypes() (ResourceTypes, error)
	ResourceType(name string) (ResourceType, bool, error)

	SetResourceConfigScopeForResource(name string, scope ResourceConfigScope) error
	SetResourceConfigScopeForResourceType(name string, scope ResourceConfigScope) error

	Job(name string) (Job, bool, error)
	Jobs() (Jobs, error)
	Dashboard() ([]atc.JobSummary, error)

	Expose() error
	Hide() error

	Paused() bool
	PausedBy() string
	PausedAt() time.Time
	Pause(pausedBy string) error
	Unpause() error

	Archive() error

	Destroy() error
	DestroyWithRunHistory() (int, error)

	Variables(lager.Logger, creds.Secrets, creds.VarSourcePool, creds.SecretLookupParams) (vars.Variables, error)

	SetParentIDs(jobID, buildID int) error
}

type pipeline struct {
	id                   int
	name                 string
	teamID               int
	teamName             string
	instanceVars         atc.InstanceVars
	parentJobID          int
	parentBuildID        int
	groups               atc.GroupConfigs
	varSources           atc.VarSourceConfigs
	display              *atc.DisplayConfig
	configVersion        ConfigVersion
	paused               bool
	pausedBy             string
	pausedAt             time.Time
	public               bool
	archived             bool
	template             bool
	params               []atc.ParamSchema
	runRetention         *atc.RunRetentionConfig
	cacheScope           string
	lastRunNumber        int
	lastUpdated          time.Time
	pipelineRunID        int
	runNumber            int
	templatePipelineID   int
	templatePipelineName string

	conn        DbConn
	lockFactory lock.LockFactory
}

// ConfigVersion is a sequence identifier used for compare-and-swap.
type ConfigVersion int

var pipelinesQuery = psql.Select(`
		p.id,
		p.name,
		p.groups,
		p.var_sources,
		p.display,
		p.nonce,
		p.version,
		p.team_id,
		t.name,
		p.paused,
		p.public,
		p.archived,
		p.last_updated,
		p.parent_job_id,
		p.parent_build_id,
		p.instance_vars,
		p.paused_by,
		p.paused_at,
		p.template,
		p.params,
		p.run_retention_keep_last,
		p.run_retention_ttl_days,
		p.cache_scope,
		p.last_run_number,
		p.pipeline_run_id,
		pr.template_pipeline_id,
		pr.number,
		tpl.name`).
	From("pipelines p").
	LeftJoin("teams t ON p.team_id = t.id").
	LeftJoin("pipeline_runs pr ON p.pipeline_run_id = pr.id").
	LeftJoin("(SELECT id, name FROM pipelines) tpl ON pr.template_pipeline_id = tpl.id")

func newPipeline(conn DbConn, lockFactory lock.LockFactory) *pipeline {
	return &pipeline{
		conn:        conn,
		lockFactory: lockFactory,
	}
}

func (p *pipeline) ID() int                               { return p.id }
func (p *pipeline) Name() string                          { return p.name }
func (p *pipeline) TeamID() int                           { return p.teamID }
func (p *pipeline) TeamName() string                      { return p.teamName }
func (p *pipeline) ParentJobID() int                      { return p.parentJobID }
func (p *pipeline) ParentBuildID() int                    { return p.parentBuildID }
func (p *pipeline) InstanceVars() atc.InstanceVars        { return p.instanceVars }
func (p *pipeline) Groups() atc.GroupConfigs              { return p.groups }
func (p *pipeline) VarSources() atc.VarSourceConfigs      { return p.varSources }
func (p *pipeline) Display() *atc.DisplayConfig           { return p.display }
func (p *pipeline) ConfigVersion() ConfigVersion          { return p.configVersion }
func (p *pipeline) Public() bool                          { return p.public }
func (p *pipeline) Paused() bool                          { return p.paused }
func (p *pipeline) PausedAt() time.Time                   { return p.pausedAt }
func (p *pipeline) PausedBy() string                      { return p.pausedBy }
func (p *pipeline) Archived() bool                        { return p.archived }
func (p *pipeline) Template() bool                        { return p.template }
func (p *pipeline) Params() []atc.ParamSchema             { return p.params }
func (p *pipeline) RunRetention() *atc.RunRetentionConfig { return p.runRetention }
func (p *pipeline) CacheScope() string                    { return p.cacheScope }
func (p *pipeline) LastRunNumber() int                    { return p.lastRunNumber }
func (p *pipeline) LastUpdated() time.Time                { return p.lastUpdated }
func (p *pipeline) PipelineRef() atc.PipelineRef {
	return atc.PipelineRef{Name: p.name, InstanceVars: p.instanceVars}
}
func (p *pipeline) PipelineRunID() (int, bool) { return p.pipelineRunID, p.pipelineRunID != 0 }
func (p *pipeline) RunNumber() (int, bool)     { return p.runNumber, p.pipelineRunID != 0 }
func (p *pipeline) TemplatePipelineID() int    { return p.templatePipelineID }
func (p *pipeline) TemplatePipelineRef() (atc.PipelineRef, bool) {
	if p.templatePipelineID == 0 {
		return atc.PipelineRef{}, false
	}
	return atc.PipelineRef{Name: p.templatePipelineName}, true
}

func (p *pipeline) CheckPaused() (bool, error) {
	var paused bool

	err := psql.Select("paused").
		From("pipelines").
		Where(sq.Eq{"id": p.id}).
		RunWith(p.conn).
		QueryRow().
		Scan(&paused)

	if err != nil {
		return false, err
	}

	return paused, nil
}
func (p *pipeline) Reload() (bool, error) {
	row := pipelinesQuery.Where(sq.Eq{"p.id": p.id}).
		RunWith(p.conn).
		QueryRow()

	err := scanPipeline(p, row)
	if err != nil {
		if err == sql.ErrNoRows {
			return false, nil
		}
		return false, err
	}

	return true, nil
}

func (p *pipeline) Config() (atc.Config, error) {
	jobs, err := p.Jobs()
	if err != nil {
		return atc.Config{}, fmt.Errorf("failed to get jobs: %w", err)
	}

	resources, err := p.Resources()
	if err != nil {
		return atc.Config{}, fmt.Errorf("failed to get resources: %w", err)
	}

	resourceTypes, err := p.ResourceTypes()
	if err != nil {
		return atc.Config{}, fmt.Errorf("failed to get resources-types: %w", err)
	}

	jobConfigs, err := jobs.Configs()
	if err != nil {
		return atc.Config{}, fmt.Errorf("failed to get job configs: %w", err)
	}

	config := atc.Config{
		Groups:        p.Groups(),
		VarSources:    p.VarSources(),
		Resources:     resources.Configs(),
		ResourceTypes: resourceTypes.Configs(),
		Jobs:          jobConfigs,
		Display:       p.Display(),
		Template:      p.Template(),
		Params:        p.Params(),
		RunRetention:  p.RunRetention(),
		CacheScope:    p.CacheScope(),
	}

	return config, nil
}

func (p *pipeline) CreateJobBuild(jobName string) (Build, error) {
	tx, err := p.conn.Begin()
	if err != nil {
		return nil, err
	}

	defer Rollback(tx)
	if p.pipelineRunID != 0 {
		if _, _, err = lockPipelineRunForPayload(tx, p.id, p.pipelineRunID); err != nil {
			return nil, err
		}
	}

	var jobID int
	if err = tx.QueryRow("SELECT id FROM jobs WHERE name = $1 AND pipeline_id = $2", jobName, p.id).Scan(&jobID); err != nil {
		return nil, err
	}

	build := newEmptyBuild(p.conn, p.lockFactory)
	_, err = createJobBuild(tx, build, jobID, jobBuildArgs{
		NextBuildName: true,
		ObservedRunID: p.pipelineRunID,
		Values: map[string]any{
			"status": BuildStatusPending, "manually_triggered": true,
		},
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

// ResourceVersion is given a resource and a resource config version id and
// returns the resource version struct, if the id names a version of the
// resource's own history. This method is used by the API call
// GetResourceVersion to get all the attributes for that version of the
// resource.
func (p *pipeline) ResourceVersion(resourceID, resourceConfigVersionID int) (atc.ResourceVersion, bool, error) {
	rv := atc.ResourceVersion{}
	var (
		versionBytes  string
		metadataBytes string
	)

	enabled := `
		NOT EXISTS (
			SELECT 1
			FROM resource_disabled_versions d, resources r
			WHERE d.version_digest IN (v.version_md5, v.version_sha256)
			AND r.resource_config_scope_id = v.resource_config_scope_id
			AND r.id = d.resource_id
		)`

	err := psql.Select("v.id", "v.version", "v.metadata", enabled).
		From("resource_config_versions v").
		Join("resources own ON own.resource_config_scope_id = v.resource_config_scope_id").
		Where(sq.Eq{
			"v.id":            resourceConfigVersionID,
			"own.id":          resourceID,
			"own.pipeline_id": p.id,
		}).
		RunWith(p.conn).
		QueryRow().
		Scan(&rv.ID, &versionBytes, &metadataBytes, &rv.Enabled)
	if err != nil {
		if err == sql.ErrNoRows {
			return atc.ResourceVersion{}, false, nil
		}

		return atc.ResourceVersion{}, false, err
	}

	err = json.Unmarshal([]byte(versionBytes), &rv.Version)
	if err != nil {
		return atc.ResourceVersion{}, false, err
	}

	err = json.Unmarshal([]byte(metadataBytes), &rv.Metadata)
	if err != nil {
		return atc.ResourceVersion{}, false, err
	}

	return rv, true, nil
}

func (p *pipeline) GetBuildsWithVersionAsInput(resourceID, resourceConfigVersionID int) ([]Build, error) {
	rows, err := buildsQuery.
		Join("build_resource_config_version_inputs bi ON bi.build_id = b.id").
		Join("resource_config_versions rcv ON (rcv.version_md5 = bi.version_digest OR rcv.version_sha256 = bi.version_digest)").
		Where(sq.Eq{
			"rcv.id":         resourceConfigVersionID,
			"bi.resource_id": resourceID,
		}).
		Where(sq.Expr("rcv.resource_config_scope_id = (SELECT resource_config_scope_id FROM resources WHERE id = ?)", resourceID)).
		RunWith(p.conn).
		Query()
	if err != nil {
		return nil, err
	}
	defer Close(rows)

	builds := []Build{}
	for rows.Next() {
		build := newEmptyBuild(p.conn, p.lockFactory)
		err = scanBuild(build, rows, p.conn.EncryptionStrategy())
		if err != nil {
			return nil, err
		}
		builds = append(builds, build)
	}

	return builds, err
}

func (p *pipeline) GetBuildsWithVersionAsOutput(resourceID, resourceConfigVersionID int) ([]Build, error) {
	rows, err := buildsQuery.
		Join("build_resource_config_version_outputs bo ON bo.build_id = b.id").
		Join("resource_config_versions rcv ON (rcv.version_md5 = bo.version_digest OR rcv.version_sha256 = bo.version_digest)").
		Where(sq.Eq{
			"rcv.id":         resourceConfigVersionID,
			"bo.resource_id": resourceID,
		}).
		Where(sq.Expr("rcv.resource_config_scope_id = (SELECT resource_config_scope_id FROM resources WHERE id = ?)", resourceID)).
		RunWith(p.conn).
		Query()
	if err != nil {
		return nil, err
	}
	defer Close(rows)

	builds := []Build{}
	for rows.Next() {
		build := newEmptyBuild(p.conn, p.lockFactory)
		err = scanBuild(build, rows, p.conn.EncryptionStrategy())
		if err != nil {
			return nil, err
		}

		builds = append(builds, build)
	}

	return builds, err
}

func (p *pipeline) Resource(name string) (Resource, bool, error) {
	return p.resource(sq.Eq{
		"r.pipeline_id": p.id,
		"r.name":        name,
	})
}

func (p *pipeline) ResourceID(name string) (int, bool, error) {
	var id int
	err := psql.Select("r.id").
		From("resources r").
		Where(sq.Eq{
			"r.pipeline_id": p.id,
			"r.name":        name,
			"r.active":      true,
		}).
		RunWith(p.conn).
		QueryRow().
		Scan(&id)
	if err != nil {
		if err == sql.ErrNoRows {
			return 0, false, nil
		}
		return 0, false, err
	}

	return id, true, nil
}

func (p *pipeline) ResourceByID(id int) (Resource, bool, error) {
	return p.resource(sq.Eq{
		"r.pipeline_id": p.id,
		"r.id":          id,
	})
}

func (p *pipeline) resource(where map[string]any) (Resource, bool, error) {
	row := resourcesQuery.
		Where(where).
		RunWith(p.conn).
		QueryRow()

	resource := newEmptyResource(p.conn, p.lockFactory)
	err := scanResource(resource, row)
	if err != nil {
		if err == sql.ErrNoRows {
			return nil, false, nil
		}

		return nil, false, err
	}

	return resource, true, nil
}

func (p *pipeline) Builds(page Page) ([]BuildForAPI, Pagination, error) {
	return getBuildsWithPagination(
		buildsQuery.Where(sq.Eq{"b.pipeline_id": p.id}), page, p.conn, p.lockFactory, false)
}

// BuildsFiltered uses this exact pipeline authority even when a job filter is
// supplied. Newest build ID ordering includes recent reruns in their real place.
func (p *pipeline) BuildsFiltered(job string, status atc.BuildStatus, page Page) ([]BuildForAPI, Pagination, error) {
	if page.Limit < 1 || page.Limit > 100 {
		return nil, Pagination{}, errors.New("invalid build page limit")
	}
	q := buildsQuery.Where(sq.Eq{"b.pipeline_id": p.id})
	if job != "" {
		q = q.Where(sq.Expr("COALESCE(j.name,b.run_job_name) = ?", job))
	}
	if status != "" {
		q = q.Where(sq.Eq{"b.status": string(status)})
	}
	return getBuildsWithPagination(q, page, p.conn, p.lockFactory, true)
}

func (p *pipeline) BuildsWithTime(page Page) ([]BuildForAPI, Pagination, error) {
	return getBuildsWithDates(
		buildsQuery.Where(sq.Eq{"b.pipeline_id": p.id}), page, p.conn, p.lockFactory)
}

func (p *pipeline) Resources() (Resources, error) {
	return resources(p.id, p.conn, p.lockFactory)
}

func (p *pipeline) ResourceTypes() (ResourceTypes, error) {
	rows, err := resourceTypesQuery.
		Where(sq.Eq{"r.pipeline_id": p.id}).
		OrderBy("r.name").
		RunWith(p.conn).
		Query()
	if err != nil {
		return nil, err
	}
	defer Close(rows)

	resourceTypes := []ResourceType{}

	for rows.Next() {
		resourceType := newEmptyResourceType(p.conn, p.lockFactory)
		err := scanResourceType(resourceType, rows)
		if err != nil {
			return nil, err
		}

		resourceTypes = append(resourceTypes, resourceType)
	}

	return resourceTypes, nil
}

func (p *pipeline) ResourceType(name string) (ResourceType, bool, error) {
	return p.resourceType(sq.Eq{
		"r.pipeline_id": p.id,
		"r.name":        name,
	})
}

func (p *pipeline) resourceType(where map[string]any) (ResourceType, bool, error) {
	row := resourceTypesQuery.
		Where(where).
		RunWith(p.conn).
		QueryRow()

	resourceType := newEmptyResourceType(p.conn, p.lockFactory)
	err := scanResourceType(resourceType, row)
	if err != nil {
		if err == sql.ErrNoRows {
			return nil, false, nil
		}

		return nil, false, err
	}

	return resourceType, true, nil
}

func (p *pipeline) Job(name string) (Job, bool, error) {
	row := jobsQuery.Where(sq.Eq{
		"j.name":        name,
		"j.active":      true,
		"j.pipeline_id": p.id,
	}).RunWith(p.conn).QueryRow()

	job := newEmptyJob(p.conn, p.lockFactory)
	err := scanJob(job, row)

	if err != nil {
		if err == sql.ErrNoRows {
			return nil, false, nil
		}

		return nil, false, err
	}

	return job, true, nil
}

func (p *pipeline) Jobs() (Jobs, error) {
	rows, err := jobsQuery.
		Where(sq.Eq{
			"j.pipeline_id": p.id,
			"active":        true,
		}).
		OrderBy("j.id ASC").
		RunWith(p.conn).
		Query()
	if err != nil {
		return nil, err
	}

	return scanJobs(p.conn, p.lockFactory, rows)
}

func (p *pipeline) Dashboard() ([]atc.JobSummary, error) {
	tx, err := p.conn.Begin()
	if err != nil {
		return nil, err
	}

	defer Rollback(tx)

	dashboardFactory := newDashboardFactory(tx, sq.Eq{
		"j.pipeline_id": p.id,
	})

	dashboard, err := dashboardFactory.buildDashboard()
	if err != nil {
		return nil, err
	}

	err = tx.Commit()
	if err != nil {
		return nil, err
	}

	return dashboard, nil
}

func (p *pipeline) Pause(pausedBy string) error {
	pause := psql.Update("pipelines").
		Set("paused", true).
		Set("paused_at", sq.Expr("now()")).
		Set("paused_by", pausedBy).
		Where(sq.Eq{"id": p.id, "paused": false})

	if p.pipelineRunID == 0 {
		if _, err := pause.RunWith(p.conn).Exec(); err != nil {
			return err
		}
		p.conn.Bus().Notify(atc.ComponentCollectorTaskCaches)
		return nil
	}

	tx, err := p.conn.Begin()
	if err != nil {
		return err
	}
	defer Rollback(tx)
	if _, _, err = lockPipelineRunForPayload(tx, p.id, p.pipelineRunID); err != nil {
		return err
	}
	if _, err = pause.RunWith(tx).Exec(); err != nil {
		return err
	}
	completedRun, err := attemptRunCompletion(tx, p.pipelineRunID)
	if err != nil {
		return err
	}
	if err = tx.Commit(); err != nil {
		return err
	}
	if completedRun {
		announceRunCompletion(p.conn.Bus())
	}
	p.conn.Bus().Notify(atc.ComponentCollectorTaskCaches)
	return nil
}

func (p *pipeline) Unpause() error {
	tx, err := p.conn.Begin()
	if err != nil {
		return err
	}

	defer Rollback(tx)
	run, isPayload, err := lockPipelineRunForPayload(tx, p.id, p.pipelineRunID)
	if err != nil {
		return err
	}
	if isPayload && run.CancellationRequested() {
		return ErrPipelineRunCancelling
	}
	if isPayload && run.Status() != atc.RunStatusRunning {
		return ErrPipelineRunNotRunning
	}

	_, err = psql.Update("pipelines").
		Set("paused", false).
		Set("paused_by", nil).
		Set("paused_at", nil).
		Where(sq.Eq{"id": p.id, "paused": true}).
		RunWith(tx).
		Exec()

	if err != nil {
		return err
	}

	err = requestScheduleForJobsInPipeline(tx, p.id)
	if err != nil {
		return err
	}

	return tx.Commit()
}

func (p *pipeline) Archive() error {
	tx, err := p.conn.Begin()
	if err != nil {
		return err
	}

	defer Rollback(tx)
	if err = rejectPipelineRunPayloadMutation(tx, p.id, p.pipelineRunID); err != nil {
		return err
	}
	err = p.archive(tx)
	if err != nil {
		return err
	}

	err = tx.Commit()
	if err != nil {
		return err
	}

	p.conn.Bus().Notify(atc.ComponentCollectorPipelines)
	p.conn.Bus().Notify(atc.ComponentCollectorTaskCaches)

	return nil
}

func (p *pipeline) archive(tx Tx) error {
	_, err := psql.Update("pipelines").
		Set("archived", true).
		Set("last_updated", sq.Expr("now()")).
		Set("paused", true).
		Set("paused_by", "automatic-pipeline-archiver").
		Set("paused_at", sq.Expr("now()")).
		Set("version", 0).
		Where(sq.Eq{"id": p.id}).
		RunWith(tx).
		Exec()

	if err != nil {
		return err
	}

	for _, table := range pipelineObjectTables {
		err = clearConfigForPipelineObject(tx, p.id, table)
		if err != nil {
			return err
		}
	}

	return nil
}

func (p *pipeline) Hide() error {
	return p.setPublic(false)
}

func (p *pipeline) Expose() error {
	return p.setPublic(true)
}

func (p *pipeline) setPublic(public bool) error {
	tx, err := p.conn.Begin()
	if err != nil {
		return err
	}
	defer Rollback(tx)
	if err = rejectPipelineRunPayloadMutation(tx, p.id, p.pipelineRunID); err != nil {
		return err
	}
	if _, err = psql.Update("pipelines").Set("public", public).Where(sq.Eq{"id": p.id}).RunWith(tx).Exec(); err != nil {
		return err
	}
	return tx.Commit()
}

func (p *pipeline) Destroy() error {
	_, err := p.destroy(false)
	return err
}

// DestroyWithRunHistory destroys the pipeline as Destroy does, except that a
// template with durable Run history is destroyed together with every one of
// its Runs: their builds and logs, payloads, task caches, input uploads and
// all their Run evidence, releasing the Runs' Hangar claims. It refuses while
// any Run of the template is active (ErrPipelineTemplateHasActiveRun) or an
// unsettled landing queue entry depends on one
// (ErrPipelineTemplateHasPendingLanding), and reports how many Runs it
// purged; a pipeline with no Runs purges none. A settled landing entry keeps
// its outcome but loses its link to the purged Runs.
func (p *pipeline) DestroyWithRunHistory() (int, error) {
	return p.destroy(true)
}

func (p *pipeline) destroy(purgeRunHistory bool) (int, error) {
	tx, err := p.conn.Begin()
	if err != nil {
		return 0, err
	}
	defer Rollback(tx)
	if purgeRunHistory {
		// The team comes first, as on every Run path (team FOR SHARE, then
		// the template, then its Runs). The team stays; SHARE keeps it from
		// being purged under us without excluding the team's other Runs.
		if err = tx.QueryRow(`SELECT id FROM teams WHERE id = $1 FOR SHARE`, p.teamID).Scan(new(int)); err != nil {
			return 0, err
		}
	}
	if err = rejectPipelineRunPayloadMutation(tx, p.id, p.pipelineRunID); err != nil {
		return 0, err
	}
	var template, hasRuns bool
	err = tx.QueryRow(`
		SELECT template, EXISTS (SELECT 1 FROM pipeline_runs WHERE template_pipeline_id = pipelines.id)
		FROM pipelines WHERE id = $1 FOR UPDATE
	`, p.id).Scan(&template, &hasRuns)
	if err != nil {
		return 0, err
	}
	purged := 0
	if template && hasRuns {
		if !purgeRunHistory {
			return 0, ErrPipelineTemplateHasRunHistory
		}
		if purged, err = purgeTemplateRuns(context.Background(), tx, p.id, p.teamID); err != nil {
			return 0, err
		}
	}
	if _, err = psql.Delete("pipelines").Where(sq.Eq{"id": p.id}).RunWith(tx).Exec(); err != nil {
		return 0, err
	}
	if err = tx.Commit(); err != nil {
		return 0, err
	}

	p.conn.Bus().Notify(atc.ComponentCollectorPipelines)

	return purged, nil
}

func (p *pipeline) DeleteBuildEventsByBuildIDs(buildIDs []int) error {
	if len(buildIDs) == 0 {
		return nil
	}

	tx, err := p.conn.Begin()
	if err != nil {
		return err
	}

	defer Rollback(tx)

	_, err = tx.Exec(`
   DELETE FROM `+p.eventsTable()+`
	 WHERE build_id = ANY($1)
	 `, buildIDs)
	if err != nil {
		return err
	}

	_, err = tx.Exec(`
		UPDATE builds
		SET reap_time = now()
		WHERE id = ANY($1)
	`, buildIDs)
	if err != nil {
		return err
	}

	return tx.Commit()
}

func (p *pipeline) eventsTable() string {
	return fmt.Sprintf("pipeline_build_events_%d", p.id)
}

func (p *pipeline) CreateOneOffBuild() (Build, error) {
	tx, err := p.conn.Begin()
	if err != nil {
		return nil, err
	}

	defer Rollback(tx)
	if _, isPayload, err := lockPipelineRunForPayload(tx, p.id, p.pipelineRunID); err != nil {
		return nil, err
	} else if isPayload {
		return nil, ErrPipelineRunOneOffBuild
	}
	var template bool
	if err = tx.QueryRow("SELECT template FROM pipelines WHERE id = $1 FOR UPDATE", p.id).Scan(&template); err != nil {
		return nil, err
	}
	if template {
		return nil, ErrPipelineTemplateBuild
	}

	build := newEmptyBuild(p.conn, p.lockFactory)
	err = createBuild(tx, build, map[string]any{
		"name":        sq.Expr("nextval('one_off_name')"),
		"pipeline_id": p.id,
		"team_id":     p.teamID,
		"status":      BuildStatusPending,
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

func (p *pipeline) CreateStartedBuild(plan atc.Plan, createdBy string) (Build, error) {
	tx, err := p.conn.Begin()
	if err != nil {
		return nil, err
	}

	defer Rollback(tx)
	if _, isPayload, err := lockPipelineRunForPayload(tx, p.id, p.pipelineRunID); err != nil {
		return nil, err
	} else if isPayload {
		return nil, ErrPipelineRunOneOffBuild
	}
	var template bool
	if err = tx.QueryRow("SELECT template FROM pipelines WHERE id = $1 FOR UPDATE", p.id).Scan(&template); err != nil {
		return nil, err
	}
	if template {
		return nil, ErrPipelineTemplateBuild
	}

	metadata, err := json.Marshal(plan)
	if err != nil {
		return nil, err
	}

	encryptedPlan, nonce, err := p.conn.EncryptionStrategy().Encrypt(metadata)
	if err != nil {
		return nil, err
	}

	build := newEmptyBuild(p.conn, p.lockFactory)
	vals := map[string]any{
		"name":         sq.Expr("nextval('one_off_name')"),
		"pipeline_id":  p.id,
		"team_id":      p.teamID,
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

	if err = p.conn.Bus().Notify(buildStartedChannel()); err != nil {
		return nil, err
	}

	if err = p.conn.Bus().Notify(buildEventsChannel(build.id)); err != nil {
		return nil, err
	}

	return build, nil
}

// Variables creates variables for this pipeline. If this pipeline has its own
// var_sources, a vars.MultiVars containing all pipeline specific var_sources
// plug the global variables, otherwise just return the global variables.
func (p *pipeline) Variables(logger lager.Logger, globalSecrets creds.Secrets, varSourcePool creds.VarSourcePool, secretLookupParams creds.SecretLookupParams) (vars.Variables, error) {
	globalVars := creds.NewVariables(globalSecrets, secretLookupParams, false)
	namedVarsMap := vars.NamedVariables{}

	// It's safe to add NamedVariables to allVars via an array here, because
	// a map is passed by reference.
	allVars := vars.NewMultiVars([]vars.Variables{namedVarsMap, globalVars})

	orderedVarSources, err := p.varSources.OrderByDependency()
	if err != nil {
		return nil, err
	}

	for _, cm := range orderedVarSources {
		factory := creds.ManagerFactories()[cm.Type]
		if factory == nil {
			return nil, fmt.Errorf("unknown credential manager type: %s", cm.Type)
		}

		// Interpolate variables in pipeline credential manager's config
		newConfig, err := creds.NewParams(allVars, atc.Params{"config": cm.Config}).Evaluate()
		if err != nil {
			return nil, fmt.Errorf("evaluate var_source '%s' error: %w", cm.Name, err)
		}

		config, ok := newConfig["config"].(map[string]any)
		if !ok {
			return nil, fmt.Errorf("var_source '%s' invalid config", cm.Name)
		}
		secrets, err := varSourcePool.FindOrCreate(logger, config, factory)
		if err != nil {
			return nil, fmt.Errorf("create var_source '%s' error: %w", cm.Name, err)
		}
		namedVarsMap[cm.Name] = creds.NewVariables(secrets, secretLookupParams, true)

	}

	// If there is no var_source from the pipeline, then just return the global
	// vars.
	if len(namedVarsMap) == 0 {
		return globalVars, nil
	}

	return allVars, nil
}

func (p *pipeline) SetParentIDs(jobID, buildID int) error {
	if jobID <= 0 || buildID <= 0 {
		return errors.New("job and build id cannot be negative or zero-value")
	}

	tx, err := p.conn.Begin()
	if err != nil {
		return err
	}

	defer Rollback(tx)
	if err = rejectPipelineRunPayloadMutation(tx, p.id, p.pipelineRunID); err != nil {
		return err
	}

	result, err := psql.Update("pipelines").
		Set("parent_job_id", jobID).
		Set("parent_build_id", buildID).
		Where(sq.Eq{
			"id": p.id,
		}).
		Where(sq.Or{sq.Lt{"parent_build_id": buildID}, sq.Eq{"parent_build_id": nil}}).
		RunWith(tx).
		Exec()

	if err != nil {
		return err
	}

	rows, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if rows == 0 {
		return ErrSetByNewerBuild
	}

	return tx.Commit()
}

func resources(pipelineID int, conn DbConn, lockFactory lock.LockFactory) (Resources, error) {
	rows, err := resourcesQuery.
		Where(sq.Eq{"r.pipeline_id": pipelineID}).
		OrderBy("r.name").
		RunWith(conn).
		Query()
	if err != nil {
		return nil, err
	}
	defer Close(rows)

	var resources Resources

	for rows.Next() {
		newResource := newEmptyResource(conn, lockFactory)
		err := scanResource(newResource, rows)
		if err != nil {
			return nil, err
		}

		resources = append(resources, newResource)
	}

	return resources, nil
}

func (p *pipeline) SetResourceConfigScopeForResource(name string, scope ResourceConfigScope) error {
	tx, err := p.conn.Begin()
	if err != nil {
		return err
	}

	defer Rollback(tx)

	_, err = setResourceConfigScopeForResource(tx, scope, sq.Eq{
		"pipeline_id": p.id,
		"name":        name,
	})
	if err != nil {
		return err
	}

	err = tx.Commit()
	if err != nil {
		return err
	}

	return nil
}

func (p *pipeline) SetResourceConfigScopeForResourceType(name string, scope ResourceConfigScope) error {
	_, err := setResourceConfigScopeForResourceType(p.conn, scope, sq.Eq{
		"pipeline_id": p.id,
		"name":        name,
	})
	return err
}

// The SELECT query orders the jobs for updating to prevent deadlocking.
// Updating multiple rows using a SELECT subquery does not preserve the same
// order for the updates, which can lead to deadlocking.
func requestScheduleForJobsInPipeline(tx Tx, pipelineID int) error {
	rows, err := psql.Select("id").
		From("jobs").
		Where(sq.Eq{
			"pipeline_id": pipelineID,
		}).
		OrderBy("id DESC").
		RunWith(tx).
		Query()
	if err != nil {
		return err
	}

	var jobIDs []int
	for rows.Next() {
		var id int
		err = rows.Scan(&id)
		if err != nil {
			return err
		}

		jobIDs = append(jobIDs, id)
	}

	if err := rows.Err(); err != nil {
		Close(rows)
		return err
	}
	Close(rows)
	return requestScheduleJobs(tx, jobIDs, false)
}

func clearConfigForPipelineObject(tx Tx, pipelineID int, tableName string) error {
	_, err := psql.Update(tableName).
		Set("config", nil).
		Set("nonce", nil).
		Where(sq.Eq{
			"pipeline_id": pipelineID,
		}).
		RunWith(tx).
		Exec()
	return err
}
