package db

import (
	"context"
	"fmt"
	"sync"
	"time"

	"code.cloudfoundry.org/lager/v3/lagerctx"
	sq "github.com/Masterminds/squirrel"
	"github.com/concourse/concourse/atc"
	"github.com/concourse/concourse/atc/db/lock"
	"github.com/concourse/concourse/atc/util"
)

type Checkable interface {
	PipelineRef

	Name() string
	TeamID() int
	ResourceConfigScopeID() int
	TeamName() string
	Type() string
	Source() atc.Source
	Tags() atc.Tags
	CheckEvery() *atc.CheckEvery
	CheckTimeout() string
	LastCheckEndTime() time.Time
	CurrentPinnedVersion() atc.Version

	HasWebhook() bool

	CheckPlan(planFactory atc.PlanFactory, imagePlanner atc.ImagePlanner, from atc.Version, interval atc.CheckEvery, sourceDefaults atc.Source, skipInterval bool, skipIntervalRecursively bool) atc.Plan
	CreateBuild(context.Context, bool, atc.Plan) (Build, bool, error)
	CreateInMemoryBuild(context.Context, atc.Plan, util.SequenceGenerator) (Build, error)
}

type CheckFactory interface {
	TryCreateCheck(context.Context, Checkable, ResourceTypes, atc.Version, bool, bool, bool) (Build, bool, error)
	Resources() ([]Resource, error)
	ResourceTypesByPipeline() (map[int]ResourceTypes, error)
	Drain()
}

type checkFactory struct {
	conn        DbConn
	lockFactory lock.LockFactory

	planFactory atc.PlanFactory

	checkBuildChan    chan<- Build
	sequenceGenerator util.SequenceGenerator

	// inFlightChecks tracks in-flight in-memory check builds by
	// ResourceConfigScopeID. Prevents duplicate check pods for the same
	// resource when a check takes longer than the scanner interval.
	inFlightChecks sync.Map
}

func NewCheckFactory(
	conn DbConn,
	lockFactory lock.LockFactory,
	checkBuildChan chan<- Build,
	sequenceGenerator util.SequenceGenerator,
) CheckFactory {
	return &checkFactory{
		conn:        conn,
		lockFactory: lockFactory,

		planFactory: atc.NewPlanFactory(time.Now().Unix()),

		checkBuildChan:    checkBuildChan,
		sequenceGenerator: sequenceGenerator,
	}
}

func (c *checkFactory) TryCreateCheck(ctx context.Context, checkable Checkable, resourceTypes ResourceTypes, from atc.Version, manuallyTriggered bool, skipIntervalRecursively bool, toDB bool) (Build, bool, error) {
	logger := lagerctx.FromContext(ctx)

	sourceDefaults := atc.Source{}
	parentType, found := resourceTypes.Parent(checkable)
	if found {
		sourceDefaults = parentType.Defaults()
	} else {
		defaults, found := atc.FindBaseResourceTypeDefaults(checkable.Type())
		if found {
			sourceDefaults = defaults
		}
	}

	interval := atc.CheckEvery{
		Interval: atc.DefaultCheckInterval,
	}

	if checkable.HasWebhook() {
		interval.Interval = atc.DefaultWebhookInterval
	}

	if checkable.CheckEvery() != nil {
		interval = *checkable.CheckEvery()
	}

	if _, ok := checkable.(ResourceType); ok && checkable.CheckEvery() == nil {
		interval.Interval = atc.DefaultResourceTypeInterval
	}

	skipInterval := manuallyTriggered
	if !skipInterval && time.Now().Before(checkable.LastCheckEndTime().Add(interval.Interval)) {
		// skip creating the check if its interval hasn't elapsed yet
		return nil, false, nil
	}

	deserializedResourceTypes := resourceTypes.Filter(checkable).Deserialize()
	plan := checkable.CheckPlan(c.planFactory, deserializedResourceTypes, from, interval, sourceDefaults, skipInterval, skipIntervalRecursively)

	// A Run check belongs to the restart-safe build tracker. Routing it here
	// also prevents enqueueing the same durable build on the in-memory channel.
	if !toDB {
		durable, err := durableRunChecks(ctx, c.conn, checkable)
		if err != nil {
			return nil, false, err
		}
		toDB = durable
	}
	if toDB {
		build, created, err := checkable.CreateBuild(ctx, manuallyTriggered, plan)
		if err != nil {
			return nil, false, fmt.Errorf("create check build: %w", err)
		}

		if !created {
			return nil, false, nil
		}

		logger.Debug("created-check-build", build.LagerData())

		return build, true, nil
	}

	scopeID := checkable.ResourceConfigScopeID()
	tracked := false
	if !manuallyTriggered && scopeID != 0 {
		if _, loaded := c.inFlightChecks.LoadOrStore(scopeID, struct{}{}); loaded {
			logger.Debug("skipped-in-memory-check-already-in-flight")
			return nil, false, nil
		}
		tracked = true
	}

	build, err := checkable.CreateInMemoryBuild(ctx, plan, c.sequenceGenerator)
	if err != nil {
		if tracked {
			c.inFlightChecks.Delete(scopeID)
		}
		return nil, false, err
	}

	logger.Debug("created-in-memory-check-build", build.LagerData())

	var toSend Build = build
	if tracked {
		toSend = &onFinishBuild{
			Build: build,
			onFinish: func() {
				c.inFlightChecks.Delete(scopeID)
			},
		}
	}
	c.checkBuildChan <- toSend

	return toSend, true, nil
}

func (c *checkFactory) Resources() ([]Resource, error) {
	var resources []Resource

	rows, err := resourcesQuery.
		LeftJoin("(select DISTINCT(resource_id) FROM job_inputs) ji ON ji.resource_id = r.id").
		LeftJoin("(select DISTINCT(resource_id) FROM job_outputs) jo ON jo.resource_id = r.id").
		Where(sq.And{
			sq.Eq{"p.paused": false},
			sq.Eq{"p.template": false},
		}).
		Where(sq.Or{
			sq.And{
				// find all resources that are inputs to jobs
				sq.NotEq{"ji.resource_id": nil},
			},
			sq.And{
				// find put-only resources that have errored
				sq.Or{
					sq.Eq{"rs.last_check_build_id": nil},
					sq.Eq{"rs.last_check_succeeded": false},
				},
				sq.Eq{"ji.resource_id": nil},
			},
		}).
		OrderBy("r.id ASC").
		RunWith(c.conn).
		Query()

	if err != nil {
		return nil, err
	}

	defer Close(rows)

	for rows.Next() {
		r := newEmptyResource(c.conn, c.lockFactory)
		err = scanResource(r, rows)
		if err != nil {
			return nil, err
		}

		resources = append(resources, r)
	}

	return resources, nil
}

func (c *checkFactory) ResourceTypesByPipeline() (map[int]ResourceTypes, error) {
	resourceTypes := make(map[int]ResourceTypes)

	rows, err := resourceTypesQuery.
		Where(sq.And{
			sq.Eq{"p.paused": false},
			sq.Eq{"p.template": false},
		}).
		OrderBy("r.id ASC").
		RunWith(c.conn).
		Query()

	if err != nil {
		return nil, err
	}

	defer Close(rows)

	for rows.Next() {
		r := newEmptyResourceType(c.conn, c.lockFactory)
		err = scanResourceType(r, rows)
		if err != nil {
			return nil, err
		}

		resourceTypes[r.pipelineID] = append(resourceTypes[r.pipelineID], r)
	}

	return resourceTypes, nil
}

func (c *checkFactory) Drain() {
	close(c.checkBuildChan)
}

// onFinishBuild wraps a Build to call a cleanup function when Finish is
// invoked. Used to clear in-flight tracking when an in-memory check build
// completes.
type onFinishBuild struct {
	Build
	onFinish func()
}

func (b *onFinishBuild) Finish(status BuildStatus) error {
	defer b.onFinish()
	return b.Build.Finish(status)
}

func (b *onFinishBuild) FinishInterrupted(interruption atc.BuildInterruption) (InterruptionRerun, error) {
	defer b.onFinish()
	return b.Build.FinishInterrupted(interruption)
}

// Discard clears the in-flight tracking of a check that will never run.
func (b *onFinishBuild) Discard() {
	b.onFinish()
}

// A DiscardableBuild holds state that is released only when it finishes. A
// tracker that declines to run one must Discard it instead, or that state is
// never released.
type DiscardableBuild interface {
	Build
	Discard()
}
