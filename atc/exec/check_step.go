package exec

import (
	"context"
	"fmt"
	"time"

	"code.cloudfoundry.org/lager/v3"
	"code.cloudfoundry.org/lager/v3/lagerctx"
	"github.com/concourse/concourse/atc"
	"github.com/concourse/concourse/atc/creds"
	"github.com/concourse/concourse/atc/db"
	"github.com/concourse/concourse/atc/db/lock"
	"github.com/concourse/concourse/atc/imageresolver"
	"github.com/concourse/concourse/atc/metric"
	"github.com/concourse/concourse/atc/resource"
	"github.com/concourse/concourse/atc/runtime"
	"github.com/concourse/concourse/atc/worker"
	"github.com/concourse/concourse/tracing"
	oteltrace "go.opentelemetry.io/otel/trace"
)

type CheckStep struct {
	planID                atc.PlanID
	plan                  atc.CheckPlan
	metadata              StepMetadata
	containerMetadata     db.ContainerMetadata
	resourceConfigFactory db.ResourceConfigFactory
	delegateFactory       CheckDelegateFactory
	workerPool            Pool
	defaultCheckTimeout   time.Duration
	resolver              imageresolver.Resolver
}

// CheckStepOption configures optional fields on a CheckStep.
type CheckStepOption func(*CheckStep)

// WithCheckResolver sets an image resolver for native registry-image check
// resolution, bypassing the need to spawn a check container.
func WithCheckResolver(r imageresolver.Resolver) CheckStepOption {
	return func(s *CheckStep) {
		s.resolver = r
	}
}

type CheckDelegateFactory interface {
	CheckDelegate(state RunState) CheckDelegate
}

type CheckDelegate interface {
	BuildStepDelegate

	FindOrCreateScope(db.ResourceConfig) (db.ResourceConfigScope, error)
	WaitToRun(context.Context, db.ResourceConfigScope) (lock.Lock, bool, error)
	PointToCheckedConfig(db.ResourceConfigScope) error
	UpdateScopeLastCheckStartTime(db.ResourceConfigScope, bool) (bool, int, error)
	UpdateScopeLastCheckEndTime(db.ResourceConfigScope, bool) (bool, error)
}

func NewCheckStep(
	planID atc.PlanID,
	plan atc.CheckPlan,
	metadata StepMetadata,
	resourceConfigFactory db.ResourceConfigFactory,
	containerMetadata db.ContainerMetadata,
	pool Pool,
	delegateFactory CheckDelegateFactory,
	defaultCheckTimeout time.Duration,
	opts ...CheckStepOption,
) Step {
	s := &CheckStep{
		planID:                planID,
		plan:                  plan,
		metadata:              metadata,
		resourceConfigFactory: resourceConfigFactory,
		containerMetadata:     containerMetadata,
		workerPool:            pool,
		delegateFactory:       delegateFactory,
		defaultCheckTimeout:   defaultCheckTimeout,
	}
	for _, o := range opts {
		o(s)
	}
	return s
}

func (step *CheckStep) Run(ctx context.Context, state RunState) (bool, error) {
	start := time.Now()
	defer func() { metric.RecordStepDuration(ctx, "check", step.plan.Name, time.Since(start)) }()

	attrs := tracing.Attrs{
		"name": step.plan.Name,
	}

	if step.plan.Resource != "" {
		attrs["resource"] = step.plan.Resource
	}

	if step.plan.ResourceType != "" {
		attrs["resource_type"] = step.plan.ResourceType
	}

	delegate := step.delegateFactory.CheckDelegate(state)
	ctx, span := delegate.StartSpan(ctx, "check", attrs)

	ok, err := step.run(ctx, state, delegate)
	tracing.End(span, err)

	return ok, err
}

func (step *CheckStep) run(ctx context.Context, state RunState, delegate CheckDelegate) (bool, error) {
	logger := lagerctx.FromContext(ctx)
	logger = tracing.LoggerWithSpan(ctx, logger)
	logger = logger.Session("check-step", lager.Data{
		"step-name": step.plan.Name,
	})

	// A repeat ctx carries is that of the step this check runs inside (a
	// task checking its image). The check's own is set around its command.
	ctx = runtime.WithoutRepeat(ctx)

	oteltrace.SpanFromContext(ctx).AddEvent("step.initializing")
	delegate.Initializing(logger)

	source, err := creds.NewSource(state, step.plan.Source).Evaluate()
	if err != nil {
		return false, fmt.Errorf("resource config creds evaluation: %w", err)
	}

	var imageSpec runtime.ImageSpec
	var imageResourceCache db.ResourceCache
	if step.plan.TypeImage.ImageRef != "" {
		var err error
		imageSpec, imageResourceCache, err = delegate.PinnedImage(ctx, step.plan.TypeImage.ImageRef, step.plan.TypeImage.Privileged)
		if err != nil {
			return false, err
		}
	} else if step.plan.TypeImage.GetPlan != nil {
		var err error
		imageSpec, imageResourceCache, err = delegate.FetchImage(ctx, *step.plan.TypeImage.GetPlan, step.plan.TypeImage.CheckPlan, step.plan.TypeImage.Privileged)
		if err != nil {
			return false, err
		}
	} else {
		imageSpec.ResourceType = step.plan.TypeImage.BaseType
	}

	resourceConfig, err := step.resourceConfigFactory.FindOrCreateResourceConfig(step.plan.Type, source, imageResourceCache)
	if err != nil {
		return false, fmt.Errorf("create resource config: %w", err)
	}

	// XXX(check-refactor): we should remove scopes as soon as it's safe to do
	// so, i.e. global resources is on by default. i think this can be done when
	// time resource becomes time var source (resolving thundering herd problem)
	// and IAM is handled by var sources (resolving unintentionally
	// shared history problem)
	scope, err := delegate.FindOrCreateScope(resourceConfig)
	if err != nil {
		return false, fmt.Errorf("create resource config scope: %w", err)
	}

	// Point scope to resource before check runs. Because a resource's check build
	// summary is associated with scope, only after pointing to scope, check status
	// can be fetched.
	err = delegate.PointToCheckedConfig(scope)
	if err != nil {
		if db.IsForeignKeyViolation(err) {
			logger.Info("scope-deleted-before-check", lager.Data{"scope": scope.ID()})
			delegate.Finished(logger, false)
			return false, nil
		}
		return false, fmt.Errorf("update resource config scope: %w", err)
	}

	lock, run, err := delegate.WaitToRun(ctx, scope)
	if err != nil {
		return false, fmt.Errorf("wait: %w", err)
	}

	logger.Debug("after-wait-to-run", lager.Data{"run": run, "scope": scope.ID()})

	if run {
		defer func() {
			err := lock.Release()
			if err != nil {
				logger.Error("failed-to-release-lock", err)
			}
		}()

		fromVersion := step.plan.FromVersion
		if fromVersion == nil {
			latestVersion, found, err := scope.LatestVersion()
			if err != nil {
				return false, fmt.Errorf("get latest version: %w", err)
			}

			if found {
				fromVersion = atc.Version(latestVersion.Version())
			}
		}

		metric.Metrics.ChecksStarted.Inc()

		_, buildId, err := delegate.UpdateScopeLastCheckStartTime(scope, !step.plan.IsResourceCheck())
		if err != nil {
			return false, fmt.Errorf("update check start time: %w", err)
		}

		if buildId != 0 {
			// Update build id in logger as in-memory build's id is only generated when starts to run check.
			logger = logger.WithData(lager.Data{"build": buildId})
			ctx = lagerctx.NewContext(ctx, logger)
		}

		var versions []atc.Version
		var runErr error

		// Native resolution for registry-image — resolve digest via OCI
		// registry API without spawning a check container. Uses
		// google.Keychain for Workload Identity / ADC on GCP. A source that
		// sets a field the native resolve does not implement runs the
		// registry-image resource's own check, which honours it.
		if step.resolver != nil && step.plan.Type == "registry-image" && imageresolver.ResolvesNatively(source) {
			versions, runErr = step.resolveNatively(ctx, logger, source)
		} else {
			// A check whose pod is lost is run again here, inside the step,
			// not by a step around it: under the lock this step holds and
			// past the interval gate it already passed. The scope is told
			// the check ended once, below, by whichever run ends the step.
			// Run again from the top, the step would find a check that
			// "just ended" and not run at all.
			var processResult runtime.ProcessResult
			_, runErr = repeatInterruptedRuns(ctx, string(db.ContainerTypeCheck),
				func(logger lager.Logger, interruption runtime.Interruption, repeat int) {
					delegate.RepeatingInterrupted(logger, interruption, repeat, InterruptionRepeats)
				},
				func(ctx context.Context) (bool, error) {
					var err error
					versions, processResult, err = step.runCheck(ctx, logger, delegate, imageSpec, resourceConfig, source, fromVersion)
					return err == nil, err
				},
			)
			if processResult.ExitStatus != 0 {
				metric.Metrics.ChecksFinishedWithError.Inc()

				if _, err := delegate.UpdateScopeLastCheckEndTime(scope, false); err != nil {
					return false, fmt.Errorf("update check end time: %w", err)
				}

				oteltrace.SpanFromContext(ctx).AddEvent("step.finished")
				delegate.Finished(logger, false)
				return false, nil
			}
		}

		if runErr != nil {
			metric.Metrics.ChecksFinishedWithError.Inc()

			if _, err := delegate.UpdateScopeLastCheckEndTime(scope, false); err != nil {
				return false, fmt.Errorf("update check end time: %w", err)
			}

			if isStepTimeout(runErr) {
				noteLostRunNotShownDead(ctx, runErr)
				oteltrace.SpanFromContext(ctx).AddEvent("step.errored")
				delegate.Errored(logger, TimeoutLogMessage)
				return false, nil
			}

			return false, fmt.Errorf("run check: %w", runErr)
		}

		metric.Metrics.ChecksFinishedWithSuccess.Inc()

		err = scope.SaveVersions(db.NewSpanContext(ctx), versions)
		if err != nil {
			if db.IsForeignKeyViolation(err) {
				logger.Info("scope-deleted-during-check", lager.Data{"scope": scope.ID()})
				delegate.Finished(logger, false)
				return false, nil
			}
			return false, fmt.Errorf("save versions: %w", err)
		}

		if len(versions) > 0 {
			state.StoreResult(step.planID, versions[len(versions)-1])
		}

		_, err = delegate.UpdateScopeLastCheckEndTime(scope, true)
		if err != nil {
			return false, fmt.Errorf("update check end time: %w", err)
		}
	} else {
		latestVersion, found, err := scope.LatestVersion()
		if err != nil {
			return false, fmt.Errorf("get latest version: %w", err)
		}

		if found {
			state.StoreResult(step.planID, atc.Version(latestVersion.Version()))
		}
	}

	oteltrace.SpanFromContext(ctx).AddEvent("step.finished")
	delegate.Finished(logger, true)

	return true, nil
}

func (step *CheckStep) runCheck(
	ctx context.Context,
	logger lager.Logger,
	delegate CheckDelegate,
	imageSpec runtime.ImageSpec,
	resourceConfig db.ResourceConfig,
	source atc.Source,
	fromVersion atc.Version,
) ([]atc.Version, runtime.ProcessResult, error) {
	workerSpec := worker.Spec{
		TeamID: step.metadata.TeamID,
	}

	containerSpec := runtime.ContainerSpec{
		TeamID:    step.metadata.TeamID,
		TeamName:  step.metadata.TeamName,
		ImageSpec: imageSpec,
		Env:       step.metadata.Env(),
		Type:      db.ContainerTypeCheck,
		// The type whose image runs: the runtime's check eligibility owns
		// the pod by it.
		StepResourceType: step.plan.Type,

		CertsBindMount: true,

		// Set when the check is run again after an interruption.
		Repeat: runtime.RepeatFrom(ctx),
	}
	tracing.Inject(ctx, &containerSpec)

	containerOwner := step.containerOwner(delegate, resourceConfig)

	err := delegate.BeforeSelectWorker(logger)
	if err != nil {
		return nil, runtime.ProcessResult{}, err
	}

	worker, err := step.workerPool.FindOrSelectWorker(ctx, containerOwner, containerSpec, workerSpec)
	if err != nil {
		return nil, runtime.ProcessResult{}, err
	}

	delegate.SelectedWorker(logger, worker.Name())

	ctx, cancel, err := MaybeTimeout(ctx, step.plan.Timeout, step.defaultCheckTimeout)
	if err != nil {
		return nil, runtime.ProcessResult{}, err
	}

	defer cancel()

	container, _, err := worker.FindOrCreateContainer(ctx, containerOwner, step.containerMetadata, containerSpec, delegate)
	if err != nil {
		return nil, runtime.ProcessResult{}, attributeStepTimeout(ctx, err)
	}

	oteltrace.SpanFromContext(ctx).AddEvent("step.starting")
	delegate.Starting(logger)
	versions, result, err := resource.Resource{
		Source:  source,
		Version: fromVersion,
	}.Check(ctx, container, delegate.Stderr())
	// The caller holds a wider context than the one carrying the timeout, so
	// the attribution is made here, where the timeout is.
	return versions, result, attributeStepTimeout(ctx, err)
}

// resolveNatively resolves a registry-image resource's digest via the OCI
// registry API without spawning a check container. The source has already
// been through credential evaluation so ((var)) placeholders are resolved.
//
// The resolve runs under the check timeout, as a check container does: the
// caller holds the resource checking lock throughout, and an in-memory check
// build has no abort, so a registry that accepts the connection and never
// answers would otherwise hold the lock until the web restarts.
func (step *CheckStep) resolveNatively(ctx context.Context, logger lager.Logger, source atc.Source) ([]atc.Version, error) {
	ctx, cancel, err := MaybeTimeout(ctx, step.plan.Timeout, step.defaultCheckTimeout)
	if err != nil {
		return nil, err
	}
	defer cancel()

	ref, err := imageresolver.ReferenceFromSource(source)
	if err != nil {
		return nil, fmt.Errorf("native check: %w", err)
	}

	digest, err := ref.Resolve(ctx, step.resolver)
	if err != nil {
		return nil, attributeStepTimeout(ctx, fmt.Errorf("native check: resolving digest for %s: %w", ref.Repository, err))
	}

	logger.Info("native-check-resolved", lager.Data{"repository": ref.Repository, "digest": digest})

	return []atc.Version{{"digest": digest}}, nil
}

func (step *CheckStep) containerOwner(delegate CheckDelegate, resourceConfig db.ResourceConfig) db.ContainerOwner {
	// Every check gets its own container scoped to the build + plan.
	// The old resourceConfigCheckSessionContainerOwner reused containers
	// across check builds for the same resource config, which was an
	// optimization for Garden (long-lived containers). In K8s, pods are
	// ephemeral and the reaper aggressively deletes pods with exit-status
	// annotations, creating a race where a reused container's pod is
	// terminated between checks.
	return delegate.ContainerOwner(step.planID)
}
