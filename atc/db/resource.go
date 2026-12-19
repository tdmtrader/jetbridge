package db

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"time"

	sq "github.com/Masterminds/squirrel"

	"github.com/concourse/concourse/atc"
	"github.com/concourse/concourse/atc/db/lock"
	"github.com/concourse/concourse/atc/util"
)

var (
	ErrPinnedThroughConfig = errors.New("resource is pinned through config")
)

type ResourceHasNoScopeErr struct {
	Name string
}

func (e ResourceHasNoScopeErr) Error() string {
	return fmt.Sprintf("resource/resource-type %s has no scope", e.Name)
}

const CheckBuildName = "check"

type Resource interface {
	PipelineRef

	ID() int
	Name() string
	Public() bool
	TeamID() int
	TeamName() string
	Type() string
	Source() atc.Source
	CheckEvery() *atc.CheckEvery
	CheckTimeout() string
	LastCheckStartTime() time.Time
	LastCheckEndTime() time.Time
	Tags() atc.Tags
	WebhookToken() string
	Config() atc.ResourceConfig
	ConfigPinnedVersion() atc.Version
	APIPinnedVersion() atc.Version
	PinComment() string
	SetPinComment(string) error
	ResourceConfigID() int
	ResourceConfigScopeID() int
	Icon() string

	HasWebhook() bool

	CurrentPinnedVersion() atc.Version

	BuildSummary() *atc.BuildSummary

	ClearVersions() (int64, error)
	Versions(page Page, versionFilter atc.Version) ([]atc.ResourceVersion, Pagination, bool, error)
	FindVersion(filter atc.Version) (ResourceConfigVersion, bool, error) // Only used in tests!!
	UpdateMetadata(atc.Version, ResourceConfigMetadataFields) (bool, error)

	EnableVersion(rcvID int) error
	DisableVersion(rcvID int) error

	PinVersion(rcvID int) (bool, error)
	UnpinVersion() error

	SetResourceConfigScope(ResourceConfigScope) error

	CheckPlan(planFactory atc.PlanFactory, imagePlanner atc.ImagePlanner, from atc.Version, interval atc.CheckEvery, sourceDefaults atc.Source, skipInterval bool, skipIntervalRecursively bool) atc.Plan
	CreateBuild(context.Context, bool, atc.Plan) (Build, bool, error)
	CreateInMemoryBuild(context.Context, atc.Plan, util.SequenceGenerator) (Build, error)

	NotifyScan() error

	ClearResourceCache(atc.Version) (int64, error)

	SharedResourcesAndTypes() (atc.ResourcesAndTypes, error)

	DeprecatedScopes() ([]DeprecatedScope, error)
	CopyVersionsFromScope(fromScopeID int) (int, error)

	Reload() (bool, error)
}

// DeprecatedScope is a version history this resource used before: a scope
// deprecated when the resource left it (a unique history's config change, a
// type-image carry), or a live shared scope of the resource's team that the
// resource was the last to leave. DeprecatedAt is zero for a live one.
type DeprecatedScope struct {
	ID           int
	DeprecatedAt time.Time
	ConfigID     int
	Versions     int
	LastCheckEnd time.Time
}

var (
	resourcesQuery = psql.Select(
		"r.id",
		"r.name",
		"r.type",
		"r.config",
		"rs.last_check_start_time",
		"rs.last_check_end_time",
		"rs.last_check_build_id",
		"rs.last_check_succeeded",
		"rs.last_check_build_plan",
		"r.pipeline_id",
		"r.nonce",
		"r.resource_config_id",
		"r.resource_config_scope_id",
		"p.name",
		"p.instance_vars",
		"p.pipeline_run_id",
		"t.id",
		"t.name",
		"rp.version",
		"rp.comment_text",
		"rp.config",
		"r.in_memory_build_id",
		"r.in_memory_build_start_time",
		"r.in_memory_build_plan",
		"r.in_memory_build_status",
	).
		From("resources r").
		Join("pipelines p ON p.id = r.pipeline_id").
		Join("teams t ON t.id = p.team_id").
		LeftJoin("resource_config_scopes rs ON r.resource_config_scope_id = rs.id").
		LeftJoin("resource_pins rp ON rp.resource_id = r.id").
		Where(sq.Eq{"r.active": true})
)

type resource struct {
	pipelineRef

	id                    int
	name                  string
	teamID                int
	teamName              string
	type_                 string
	lastCheckStartTime    time.Time
	lastCheckEndTime      time.Time
	config                atc.ResourceConfig
	configPinnedVersion   atc.Version
	apiPinnedVersion      atc.Version
	pinComment            string
	resourceConfigID      int
	resourceConfigScopeID int
	buildSummary          *atc.BuildSummary
}

func newEmptyResource(conn DbConn, lockFactory lock.LockFactory) *resource {
	return &resource{pipelineRef: pipelineRef{conn: conn, lockFactory: lockFactory}}
}

type Resources []Resource

func (resources Resources) Lookup(name string) (Resource, bool) {
	for _, resource := range resources {
		if resource.Name() == name {
			return resource, true
		}
	}

	return nil, false
}

func (resources Resources) Configs() atc.ResourceConfigs {
	var configs atc.ResourceConfigs
	for _, r := range resources {
		configs = append(configs, r.Config())
	}
	return configs
}

func (r *resource) ID() int                          { return r.id }
func (r *resource) Name() string                     { return r.name }
func (r *resource) Public() bool                     { return r.config.Public }
func (r *resource) TeamID() int                      { return r.teamID }
func (r *resource) TeamName() string                 { return r.teamName }
func (r *resource) Type() string                     { return r.type_ }
func (r *resource) Source() atc.Source               { return r.config.Source }
func (r *resource) CheckEvery() *atc.CheckEvery      { return r.config.CheckEvery }
func (r *resource) CheckTimeout() string             { return r.config.CheckTimeout }
func (r *resource) LastCheckStartTime() time.Time    { return r.lastCheckStartTime }
func (r *resource) LastCheckEndTime() time.Time      { return r.lastCheckEndTime }
func (r *resource) Tags() atc.Tags                   { return r.config.Tags }
func (r *resource) WebhookToken() string             { return r.config.WebhookToken }
func (r *resource) Config() atc.ResourceConfig       { return r.config }
func (r *resource) ConfigPinnedVersion() atc.Version { return r.configPinnedVersion }
func (r *resource) APIPinnedVersion() atc.Version    { return r.apiPinnedVersion }
func (r *resource) PinComment() string               { return r.pinComment }
func (r *resource) ResourceConfigID() int            { return r.resourceConfigID }
func (r *resource) ResourceConfigScopeID() int       { return r.resourceConfigScopeID }
func (r *resource) Icon() string                     { return r.config.Icon }

func (r *resource) HasWebhook() bool { return r.WebhookToken() != "" }

func (r *resource) Reload() (bool, error) {
	row := resourcesQuery.Where(sq.Eq{"r.id": r.id}).
		RunWith(r.conn).
		QueryRow()

	err := scanResource(r, row)
	if err != nil {
		if err == sql.ErrNoRows {
			return false, nil
		}
		return false, err
	}

	return true, nil
}

func (r *resource) CheckPlan(planFactory atc.PlanFactory, imagePlanner atc.ImagePlanner, from atc.Version, interval atc.CheckEvery, sourceDefaults atc.Source, skipInterval bool, skipIntervalRecursively bool) atc.Plan {
	plan := planFactory.NewPlan(atc.CheckPlan{
		Name:    r.name,
		Type:    r.type_,
		Source:  sourceDefaults.Merge(r.config.Source),
		Tags:    r.config.Tags,
		Timeout: r.config.CheckTimeout,

		FromVersion: from,
		Interval:    interval,

		SkipInterval: skipInterval,

		Resource: r.name,
	})

	plan.Check.TypeImage = imagePlanner.ImageForType(plan.ID, r.type_, r.config.Tags, skipInterval && skipIntervalRecursively)
	return plan
}

// CreateBuild tries to create a check build for this resource. A new build
// will only be created if there isn't an existing running check build for this
// resource, or if the build is manuallyTriggered (in which case a new build
// will always be created).
func (r *resource) CreateBuild(ctx context.Context, manuallyTriggered bool, plan atc.Plan) (Build, bool, error) {
	tx, err := r.conn.Begin()
	if err != nil {
		return nil, false, err
	}

	defer Rollback(tx)

	if !manuallyTriggered {
		var numRunningBuilds int
		err = psql.Select("COUNT(1)").
			From("builds").
			Where(sq.Eq{"resource_id": r.id, "completed": false}).
			RunWith(tx).
			QueryRow().
			Scan(&numRunningBuilds)
		if err != nil {
			return nil, false, err
		}

		if numRunningBuilds > 0 {
			// a build is already running; leave it be
			return nil, false, nil
		}
	}

	build := newEmptyBuild(r.conn, r.lockFactory)
	err = createStartedBuild(tx, build, startedBuildArgs{
		Name:              CheckBuildName,
		PipelineID:        r.pipelineID,
		TeamID:            r.teamID,
		Plan:              plan,
		ManuallyTriggered: manuallyTriggered,
		SpanContext:       NewSpanContext(ctx),
		ExtraValues: map[string]any{
			"resource_id": r.id,
		},
	})
	if err != nil {
		return nil, false, err
	}

	err = tx.Commit()
	if err != nil {
		return nil, false, err
	}

	err = r.conn.Bus().Notify(atc.ComponentBuildTracker)
	if err != nil {
		return nil, false, err
	}

	_, err = build.Reload()
	if err != nil {
		return nil, false, err
	}

	return build, true, nil
}

func (r *resource) CreateInMemoryBuild(ctx context.Context, plan atc.Plan, seqGen util.SequenceGenerator) (Build, error) {
	durable, err := durableRunChecks(ctx, r.conn, r)
	if err != nil {
		return nil, err
	}
	if durable {
		build, _, err := r.CreateBuild(ctx, true, plan)
		return build, err
	}

	return newRunningInMemoryCheckBuild(r.conn, r.lockFactory, r, plan, NewSpanContext(ctx), seqGen)
}

func (r *resource) UpdateMetadata(version atc.Version, metadata ResourceConfigMetadataFields) (bool, error) {
	versionJSON, err := json.Marshal(version)
	if err != nil {
		return false, err
	}

	metadataJSON, err := json.Marshal(metadata)
	if err != nil {
		return false, err
	}

	_, err = psql.Update("resource_config_versions").
		Set("metadata", string(metadataJSON)).
		Where(sq.Eq{
			"resource_config_scope_id": r.ResourceConfigScopeID(),
		}).
		Where(sq.Expr(
			"version_sha256 = encode(digest(?, 'sha256'), 'hex')", versionJSON,
		)).
		RunWith(r.conn).
		Exec()

	if err != nil {
		if err == sql.ErrNoRows {
			return false, nil
		}
		return false, err
	}
	return true, nil
}

// FindVersion looks up a specific version of this resource's config scope.
// Used by scheduler algorithm resolvers (group_resolver, pinned_resolver).
func (r *resource) FindVersion(v atc.Version) (ResourceConfigVersion, bool, error) {
	if r.resourceConfigScopeID == 0 {
		return nil, false, nil
	}

	ver := &resourceConfigVersion{
		conn: r.conn,
	}

	versionByte, err := json.Marshal(v)
	if err != nil {
		return nil, false, err
	}

	row := resourceConfigVersionQuery.
		Where(sq.Eq{
			"v.resource_config_scope_id": r.resourceConfigScopeID,
		}).
		Where(sq.Expr("v.version_sha256 = encode(digest(?, 'sha256'), 'hex')", versionByte)).
		RunWith(r.conn).
		QueryRow()

	err = scanResourceConfigVersion(ver, row)
	if err != nil {
		if err == sql.ErrNoRows {
			return nil, false, nil
		}
		return nil, false, err
	}

	return ver, true, nil
}

func (r *resource) SetPinComment(comment string) error {
	_, err := psql.Update("resource_pins").
		Set("comment_text", comment).
		Where(sq.Eq{"resource_id": r.ID()}).
		RunWith(r.conn).
		Exec()

	return err
}

func (r *resource) CurrentPinnedVersion() atc.Version {
	if r.configPinnedVersion != nil {
		return r.configPinnedVersion
	}
	if r.apiPinnedVersion != nil {
		return r.apiPinnedVersion
	}
	return nil
}

func (r *resource) BuildSummary() *atc.BuildSummary {
	return r.buildSummary
}

// DeprecatedScopes returns the version histories this resource used before,
// most recently deprecated first, then the live ones by their last check:
// the scopes of the resource's own team that name this resource as the one
// that left them (deprecated_from_resource_id). A deprecated scope is one the
// resource's config change or a type-image carry retired, listed as in 0.4.6.
// A live shared scope is one the resource left and nothing has deprecated,
// kept for the deprecated-scope grace period after it was left
// (CleanUnreferencedConfigs); it is listed while it holds versions and is
// not the resource's current scope (the resource came back to it). A
// resource that left a shared scope before another resource did is not named
// on it: only the last to leave is.
func (r *resource) DeprecatedScopes() ([]DeprecatedScope, error) {
	rows, err := r.conn.Query(`
		SELECT s.id, s.deprecated_at, s.resource_config_id, s.last_check_end_time,
			(SELECT count(*) FROM resource_config_versions v WHERE v.resource_config_scope_id = s.id)
		FROM resource_config_scopes s
		JOIN resources r ON r.id = s.deprecated_from_resource_id
		JOIN pipelines p ON p.id = r.pipeline_id
		WHERE r.id = $1
		AND s.team_id = p.team_id
		AND (
			s.deprecated_at IS NOT NULL
			OR (
				s.resource_id IS NULL
				AND s.id IS DISTINCT FROM r.resource_config_scope_id
				AND EXISTS (SELECT 1 FROM resource_config_versions v WHERE v.resource_config_scope_id = s.id)
			)
		)
		ORDER BY s.deprecated_at DESC NULLS LAST, s.last_check_end_time DESC, s.id DESC
	`, r.id)
	if err != nil {
		return nil, err
	}
	defer Close(rows)

	var scopes []DeprecatedScope
	for rows.Next() {
		var s DeprecatedScope
		var deprecatedAt sql.NullTime
		err := rows.Scan(&s.ID, &deprecatedAt, &s.ConfigID, &s.LastCheckEnd, &s.Versions)
		if err != nil {
			return nil, err
		}
		if deprecatedAt.Valid {
			s.DeprecatedAt = deprecatedAt.Time
		}
		scopes = append(scopes, s)
	}

	return scopes, rows.Err()
}

func (r *resource) NotifyScan() error {
	return r.conn.Bus().Notify(fmt.Sprintf("resource_scan_%d", r.id))
}

func (r *resource) ClearResourceCache(version atc.Version) (int64, error) {
	tx, err := r.conn.Begin()
	if err != nil {
		return 0, err
	}

	defer Rollback(tx)

	selectStatement := psql.Select("id").
		From("resource_caches").
		Where(sq.Eq{
			"resource_config_id": r.resourceConfigID,
		})

	if version != nil {
		versionJson, err := json.Marshal(version)
		if err != nil {
			return 0, err
		}

		selectStatement = selectStatement.Where(
			sq.Expr("version_digest = encode(digest(?, 'sha256'), 'hex')", versionJson),
		)
	}

	sqlStatement, args, err := selectStatement.ToSql()
	if err != nil {
		return 0, err
	}

	results, err := tx.Exec(`DELETE FROM worker_resource_caches WHERE resource_cache_id IN (`+sqlStatement+`)`, args...)

	if err != nil {
		return 0, err
	}

	rowsDeleted, err := results.RowsAffected()
	if err != nil {
		return 0, err
	}

	return rowsDeleted, tx.Commit()
}

func (r *resource) SharedResourcesAndTypes() (atc.ResourcesAndTypes, error) {
	return sharedResourcesAndTypes(r.conn, r.resourceConfigScopeID, r.name)
}

func sharedResourcesAndTypes(conn DbConn, resourceConfigScopeID int, name string) (atc.ResourcesAndTypes, error) {
	if resourceConfigScopeID == 0 {
		return atc.ResourcesAndTypes{}, ResourceHasNoScopeErr{name}
	}

	rows, err := psql.Select("r.name", "p.name", "t.name").
		From("resources r").
		Join("pipelines p ON p.id = r.pipeline_id").
		Join("teams t ON t.id = p.team_id").
		Where(sq.Eq{
			"r.resource_config_scope_id": resourceConfigScopeID,
		}).
		RunWith(conn).
		Query()
	if err != nil {
		return atc.ResourcesAndTypes{}, err
	}

	var shared atc.ResourcesAndTypes
	for rows.Next() {
		var resourceName, pipelineName, teamName string
		err = rows.Scan(&resourceName, &pipelineName, &teamName)
		if err != nil {
			return atc.ResourcesAndTypes{}, err
		}

		shared.Resources = append(shared.Resources, atc.ResourceIdentifier{
			Name:         resourceName,
			PipelineName: pipelineName,
			TeamName:     teamName,
		})
	}

	rows, err = psql.Select("rt.name", "p.name", "t.name").
		From("resource_types rt").
		Join("pipelines p ON p.id = rt.pipeline_id").
		Join("teams t ON t.id = p.team_id").
		Join("resource_config_scopes rs ON rs.resource_config_id = rt.resource_config_id AND rs.team_id = p.team_id AND rs.resource_id IS NULL AND rs.deprecated_at IS NULL").
		Where(sq.Eq{
			"rs.id": resourceConfigScopeID,
		}).
		RunWith(conn).
		Query()
	if err != nil {
		return atc.ResourcesAndTypes{}, err
	}

	for rows.Next() {
		var resourceTypeName, pipelineName, teamName string
		err = rows.Scan(&resourceTypeName, &pipelineName, &teamName)
		if err != nil {
			return atc.ResourcesAndTypes{}, err
		}

		shared.ResourceTypes = append(shared.ResourceTypes, atc.ResourceIdentifier{
			Name:         resourceTypeName,
			PipelineName: pipelineName,
			TeamName:     teamName,
		})
	}

	return shared, nil
}

func scanResource(r *resource, row scannable) error {
	var (
		configBlob                                        sql.NullString
		nonce, rcID, rcScopeID, pinnedVersion, pinComment sql.NullString
		pinnedThroughConfig                               sql.NullBool
		pipelineInstanceVars                              sql.NullString
		pipelineRunID                                     sql.NullInt64
		buildData                                         buildData
	)

	err := row.Scan(&r.id, &r.name, &r.type_, &configBlob, &buildData.lastCheckStartTime,
		&buildData.lastCheckEndTime, &buildData.lastCheckBuildId, &buildData.lastCheckSucceeded, &buildData.lastCheckBuildPlan,
		&r.pipelineID, &nonce, &rcID, &rcScopeID,
		&r.pipelineName, &pipelineInstanceVars, &pipelineRunID, &r.teamID, &r.teamName,
		&pinnedVersion, &pinComment, &pinnedThroughConfig,
		&buildData.inMemoryBuildId, &buildData.inMemoryBuildStartTime, &buildData.inMemoryBuildPlan, &buildData.inMemoryBuildStatus)
	if err != nil {
		return err
	}

	es := r.conn.EncryptionStrategy()

	var noncense *string
	if nonce.Valid {
		noncense = &nonce.String
	}

	if configBlob.Valid {
		decryptedConfig, err := es.Decrypt(configBlob.String, noncense)
		if err != nil {
			return err
		}

		err = json.Unmarshal(decryptedConfig, &r.config)
		if err != nil {
			return err
		}
	} else {
		r.config = atc.ResourceConfig{}
	}

	if pinnedVersion.Valid {
		var version atc.Version
		err = json.Unmarshal([]byte(pinnedVersion.String), &version)
		if err != nil {
			return err
		}

		if pinnedThroughConfig.Valid && pinnedThroughConfig.Bool {
			r.configPinnedVersion = version
			r.apiPinnedVersion = nil
		} else {
			r.configPinnedVersion = nil
			r.apiPinnedVersion = version
		}
	} else {
		r.apiPinnedVersion = nil
		r.configPinnedVersion = nil
	}

	if pinComment.Valid {
		r.pinComment = pinComment.String
	} else {
		r.pinComment = ""
	}

	if rcID.Valid {
		r.resourceConfigID, err = strconv.Atoi(rcID.String)
		if err != nil {
			return err
		}
	}

	if rcScopeID.Valid {
		r.resourceConfigScopeID, err = strconv.Atoi(rcScopeID.String)
		if err != nil {
			return err
		}
	}

	if pipelineInstanceVars.Valid {
		err = json.Unmarshal([]byte(pipelineInstanceVars.String), &r.pipelineInstanceVars)
		if err != nil {
			return err
		}
	}
	r.pipelineRunID = int(pipelineRunID.Int64)

	if buildData.lastCheckBuildId.Valid || (buildData.inMemoryBuildId.Valid && !buildData.resolvedNativelySince()) {
		r.buildSummary = &atc.BuildSummary{
			Name: CheckBuildName,

			TeamName: r.teamName,

			PipelineID:           r.pipelineID,
			PipelineName:         r.pipelineName,
			PipelineInstanceVars: r.pipelineInstanceVars,
		}

		err := buildData.populate(r.buildSummary, &r.lastCheckStartTime, &r.lastCheckEndTime)
		if err != nil {
			return err
		}
	} else {
		// A natively resolved resource has no check build newer than its
		// last resolve, but its scope still records when it last resolved;
		// the check interval is measured from that.
		r.lastCheckStartTime = buildData.lastCheckStartTime.Time
		r.lastCheckEndTime = buildData.lastCheckEndTime.Time
	}

	return nil
}

// resolvedNativelySince reports whether the scope's last check ended after the
// resource's in-memory check build started and names no check build, as a
// native resolve does. The resource's in-memory build id is never cleared, so
// otherwise one check build that errored before it reached the scope (a
// fallback check, a manual check) would hide every later native resolve's end
// time, and the check interval would never apply again.
func (d buildData) resolvedNativelySince() bool {
	return !d.lastCheckBuildId.Valid &&
		d.lastCheckEndTime.Valid &&
		d.lastCheckEndTime.Time.After(d.inMemoryBuildStartTime.Time)
}

type buildData struct {
	inMemoryBuildId        sql.NullInt64
	inMemoryBuildStartTime sql.NullTime
	inMemoryBuildPlan      sql.NullString
	inMemoryBuildStatus    sql.NullString

	lastCheckBuildId   sql.NullInt64
	lastCheckStartTime sql.NullTime
	lastCheckEndTime   sql.NullTime
	lastCheckSucceeded sql.NullBool
	lastCheckBuildPlan sql.NullString
}

func (d buildData) populate(buildSummary *atc.BuildSummary, lastCheckStart *time.Time, lastCheckEnd *time.Time) error {
	if d.inMemoryBuildId.Valid && d.lastCheckBuildId.Valid {
		// If both ids are valid, and they are same, then we should use info
		// from resource_config_scope; otherwise we use build start time to
		// determine which one is newer.
		if d.inMemoryBuildId.Int64 == d.lastCheckBuildId.Int64 {
			return d.useLastCheckBuild(buildSummary, lastCheckStart, lastCheckEnd)
		}
		if d.inMemoryBuildStartTime.Time.Before(d.lastCheckStartTime.Time) {
			return d.useLastCheckBuild(buildSummary, lastCheckStart, lastCheckEnd)
		}
		return d.useInMemoryBuild(buildSummary, lastCheckStart)
	}
	if d.lastCheckBuildId.Valid {
		return d.useLastCheckBuild(buildSummary, lastCheckStart, lastCheckEnd)
	}
	if d.inMemoryBuildId.Valid {
		return d.useInMemoryBuild(buildSummary, lastCheckStart)
	}
	return errors.New("no build info available")
}

func (d buildData) useInMemoryBuild(buildSummary *atc.BuildSummary, lastCheckStart *time.Time) error {
	buildSummary.ID = int(d.inMemoryBuildId.Int64)
	buildSummary.StartTime = d.inMemoryBuildStartTime.Time.Unix()
	buildSummary.Status = atc.BuildStatus(d.inMemoryBuildStatus.String)
	*lastCheckStart = d.inMemoryBuildStartTime.Time
	if d.inMemoryBuildPlan.Valid {
		err := json.Unmarshal([]byte(d.inMemoryBuildPlan.String), &buildSummary.PublicPlan)
		if err != nil {
			return err
		}
	}
	return nil
}

func (d buildData) useLastCheckBuild(buildSummary *atc.BuildSummary, lastCheckStart *time.Time, lastCheckEnd *time.Time) error {
	buildSummary.ID = int(d.lastCheckBuildId.Int64)
	buildSummary.StartTime = d.lastCheckStartTime.Time.Unix()
	*lastCheckStart = d.lastCheckStartTime.Time
	if d.lastCheckEndTime.Valid && d.lastCheckStartTime.Time.Before(d.lastCheckEndTime.Time) {
		buildSummary.EndTime = d.lastCheckEndTime.Time.Unix()
		*lastCheckEnd = d.lastCheckEndTime.Time
		if d.lastCheckSucceeded.Valid && d.lastCheckSucceeded.Bool {
			buildSummary.Status = atc.StatusSucceeded
		} else {
			buildSummary.Status = atc.StatusFailed
		}
	} else {
		buildSummary.Status = atc.StatusStarted
	}

	if d.lastCheckBuildPlan.Valid {
		err := json.Unmarshal([]byte(d.lastCheckBuildPlan.String), &buildSummary.PublicPlan)
		if err != nil {
			return err
		}
	}
	return nil
}

// The SELECT query orders the jobs for updating to prevent deadlocking.
// Updating multiple rows using a SELECT subquery does not preserve the same
// order for the updates, which can lead to deadlocking.
func requestScheduleForJobsUsingResource(tx Tx, resourceID int) error {
	rows, err := psql.Select("DISTINCT job_id").
		From("job_inputs").
		Where(sq.Eq{
			"resource_id": resourceID,
		}).
		OrderBy("job_id DESC").
		RunWith(tx).
		Query()
	if err != nil {
		return err
	}

	var jobs []int
	for rows.Next() {
		var jid int
		err = rows.Scan(&jid)
		if err != nil {
			return err
		}

		jobs = append(jobs, jid)
	}

	if err := rows.Err(); err != nil {
		Close(rows)
		return err
	}
	Close(rows)
	return requestScheduleJobs(tx, jobs, false)
}
