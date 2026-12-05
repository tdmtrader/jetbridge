package engine

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"strings"
	"time"

	"code.cloudfoundry.org/clock"
	"code.cloudfoundry.org/lager/v3"
	"github.com/concourse/concourse/atc"
	"github.com/concourse/concourse/atc/creds"
	"github.com/concourse/concourse/atc/db"
	"github.com/concourse/concourse/atc/event"
	"github.com/concourse/concourse/atc/exec"
	"github.com/concourse/concourse/atc/exec/build"
	"github.com/concourse/concourse/atc/imageresolver"
	"github.com/concourse/concourse/atc/runtime"
	"github.com/concourse/concourse/tracing"
	"github.com/concourse/concourse/vars"
	"go.opentelemetry.io/otel/trace"
	"sigs.k8s.io/yaml"
)

type buildStepDelegate struct {
	build                db.Build
	planID               atc.PlanID
	clock                clock.Clock
	state                exec.RunState
	stderr               io.Writer
	stdout               io.Writer
	disableRedactSecrets bool

	// Optional factories for metadata-only FetchImage.
	// When set, FetchImage resolves custom type images from cached DB
	// versions instead of spawning check+get pods.
	resourceConfigFactory db.ResourceConfigFactory
	resourceCacheFactory  db.ResourceCacheFactory

	// Optional resolver for on-demand image digest resolution.
	// When set and no cached version exists, resolves digests via
	// native OCI registry API calls instead of falling back to pods.
	imageResolver imageresolver.Resolver
}

// DelegateOption configures a build step delegate beyond its constructor
// arguments.
type DelegateOption func(*buildStepDelegate)

// WithResourceFactories gives the delegate the factories it resolves type
// images with: the metadata-only FetchImage and the pinned image of an image:
// resource type.
func WithResourceFactories(
	resourceConfigFactory db.ResourceConfigFactory,
	resourceCacheFactory db.ResourceCacheFactory,
	resolver imageresolver.Resolver,
) DelegateOption {
	return func(d *buildStepDelegate) {
		d.resourceConfigFactory = resourceConfigFactory
		d.resourceCacheFactory = resourceCacheFactory
		d.imageResolver = resolver
	}
}

func NewBuildStepDelegate(
	build db.Build,
	planID atc.PlanID,
	state exec.RunState,
	clock clock.Clock,
	disableRedactSecrets bool,
	opts ...DelegateOption,
) *buildStepDelegate {
	d := &buildStepDelegate{
		build:                build,
		planID:               planID,
		clock:                clock,
		state:                state,
		stdout:               nil,
		stderr:               nil,
		disableRedactSecrets: disableRedactSecrets,
	}
	for _, opt := range opts {
		opt(d)
	}
	return d
}

// PinnedImage is the image of a resource type declared with a direct image:.
// Nothing is fetched: kubelet pulls the reference. The returned resource cache
// is the parent every resource config and resource cache of the type is
// created under (db.PinnedImage), so the type's identity is the image it is
// pinned to and never its name alone.
func (delegate *buildStepDelegate) PinnedImage(
	ctx context.Context,
	imageRef string,
	privileged bool,
) (runtime.ImageSpec, db.ResourceCache, error) {
	resourceType, source, version := db.PinnedImage(imageRef)

	if delegate.resourceCacheFactory == nil {
		return runtime.ImageSpec{}, nil, errors.New("pinned image needs a resource cache factory")
	}

	cache, err := delegate.resourceCacheFactory.FindOrCreateResourceCache(
		delegate.build.ResourceCacheUser(),
		resourceType,
		version,
		source,
		nil,
		nil,
	)
	if err != nil {
		return runtime.ImageSpec{}, nil, fmt.Errorf("create pinned image resource cache: %w", err)
	}

	return runtime.ImageSpec{
		ImageURL:   imageRef,
		Privileged: privileged,
	}, cache, nil
}

func (delegate *buildStepDelegate) StartSpan(
	ctx context.Context,
	component string,
	extraAttrs tracing.Attrs,
) (context.Context, trace.Span) {
	attrs := delegate.build.TracingAttrs()
	maps.Copy(attrs, extraAttrs)

	return tracing.StartSpan(ctx, component, attrs)
}

func (delegate *buildStepDelegate) Stdout() io.Writer {
	if delegate.stdout != nil {
		return delegate.stdout
	}
	delegate.stdout = delegate.logWriter(event.Origin{
		Source: event.OriginSourceStdout,
		ID:     event.OriginID(delegate.planID),
	})
	return delegate.stdout
}

func (delegate *buildStepDelegate) Stderr() io.Writer {
	if delegate.stderr != nil {
		return delegate.stderr
	}
	delegate.stderr = delegate.logWriter(event.Origin{
		Source: event.OriginSourceStderr,
		ID:     event.OriginID(delegate.planID),
	})
	return delegate.stderr
}

// logWriter is a writer of the step's build output under origin. Every
// stream of a step's output is redacted on the same terms, so each one is
// made here.
func (delegate *buildStepDelegate) logWriter(origin event.Origin) io.WriteCloser {
	return newDBEventWriter(
		delegate.build,
		origin,
		delegate.clock,
		delegate.buildOutputFilter,
		delegate.disableRedactSecrets,
	)
}

func (delegate *buildStepDelegate) Initializing(logger lager.Logger) {
	err := delegate.build.SaveEvent(event.Initialize{
		Origin: event.Origin{
			ID: event.OriginID(delegate.planID),
		},
		Time: time.Now().Unix(),
	})
	if err != nil {
		logger.Error("failed-to-save-initialize-event", err)
		return
	}

	logger.Info("initializing")
}

func (delegate *buildStepDelegate) Starting(logger lager.Logger) {
	err := delegate.build.SaveEvent(event.Start{
		Origin: event.Origin{
			ID: event.OriginID(delegate.planID),
		},
		Time: time.Now().Unix(),
	})
	if err != nil {
		logger.Error("failed-to-save-start-event", err)
		return
	}

	logger.Debug("starting")
}

func (delegate *buildStepDelegate) Finished(logger lager.Logger, succeeded bool) {
	// PR#4398: close to flush stdout and stderr
	delegate.Stdout().(io.Closer).Close()
	delegate.Stderr().(io.Closer).Close()

	err := delegate.build.SaveEvent(event.Finish{
		Origin: event.Origin{
			ID: event.OriginID(delegate.planID),
		},
		Time:      time.Now().Unix(),
		Succeeded: succeeded,
	})
	if err != nil {
		logger.Error("failed-to-save-finish-event", err)
		return
	}

	logger.Info("finished")
}

func (delegate *buildStepDelegate) BuildStartTime() time.Time {
	return delegate.build.StartTime()
}

func (delegate *buildStepDelegate) BeforeSelectWorker(logger lager.Logger) error {
	if delegate.build.ResourceID() != 0 {
		// For check builds, once a check build needs to select a worker, then
		// we consider it needs to do run a real check. If it runs a real check,
		// then we want to log it, so we call OnCheckBuildStart here to ensure
		// the build can be logged. Note that, OnCheckBuildStart can be safely
		// called multiple times.
		err := delegate.build.OnCheckBuildStart()
		if err != nil {
			logger.Error("failed-to-call-on-check-build-start", err)
			return err
		}
	}
	return nil
}

func (delegate *buildStepDelegate) WaitingForWorker(logger lager.Logger) {
	err := delegate.build.SaveEvent(event.WaitingForWorker{
		Time: time.Now().Unix(),
		Origin: event.Origin{
			ID: event.OriginID(delegate.planID),
		},
	})
	if err != nil {
		logger.Error("failed-to-save-waiting-for-worker-event", err)
		return
	}
}

func (delegate *buildStepDelegate) SelectedWorker(logger lager.Logger, worker string) {
	err := delegate.build.SaveEvent(event.SelectedWorker{
		Time: time.Now().Unix(),
		Origin: event.Origin{
			ID: event.OriginID(delegate.planID),
		},
		WorkerName: worker,
	})

	if err != nil {
		logger.Error("failed-to-save-selected-worker-event", err)
		return
	}
}

// Errored saves the step's error event. Its message is build output like the
// step's logs, since a failure can echo a value the step interpolated, so it
// is redacted on the same terms.
func (delegate *buildStepDelegate) Errored(logger lager.Logger, message string) {
	delegate.saveErrorEvent(logger, message, nil)
}

// Interrupted saves the error event of a step whose pod was lost with its
// node. The event records what was lost beside the message.
func (delegate *buildStepDelegate) Interrupted(logger lager.Logger, interruption runtime.Interruption, message string) {
	delegate.saveErrorEvent(logger, message, interruptionEvent(interruption))
}

// PreparingRepeat writes one line to the step's log: what was lost, and that
// a repeat is being prepared. It does not say the step is running again: the
// runtime has not set the repeat up yet, and may refuse it.
func (delegate *buildStepDelegate) PreparingRepeat(logger lager.Logger, interruption runtime.Interruption, repeat, budget int) {
	_, err := fmt.Fprintf(delegate.Stderr(), "%s; preparing to run the step again (repeat %d of %d)\n",
		interruption.String(), repeat, budget)
	if err != nil {
		logger.Error("failed-to-log-interruption", err)
	}
}

// RepeatingInterrupted writes one line to the step's log: that the step is
// being run again in place. The runtime has set the repeat up.
func (delegate *buildStepDelegate) RepeatingInterrupted(logger lager.Logger, repeat, budget int) {
	_, err := fmt.Fprintf(delegate.Stderr(), "running the step again on another node (repeat %d of %d)\n", repeat, budget)
	if err != nil {
		logger.Error("failed-to-log-interruption-repeat", err)
	}
}

// interruptionEvent is an interruption as an error event records it.
func interruptionEvent(interruption runtime.Interruption) *event.Interruption {
	return &event.Interruption{
		Reason:         string(interruption.Reason),
		Pod:            interruption.Pod,
		Node:           interruption.Node,
		CommandStarted: interruption.CommandStarted,
	}
}

func (delegate *buildStepDelegate) saveErrorEvent(logger lager.Logger, message string, interruption *event.Interruption) {
	if !delegate.disableRedactSecrets {
		message = delegate.buildOutputFilter(message)
	}

	err := delegate.build.SaveEvent(event.Error{
		Message: message,
		Origin: event.Origin{
			ID: event.OriginID(delegate.planID),
		},
		Time:         delegate.clock.Now().Unix(),
		Interruption: interruption,
	})
	if err != nil {
		logger.Error("failed-to-save-error-event", err)
	}
}

func (delegate *buildStepDelegate) FetchImage(
	ctx context.Context,
	getPlan atc.Plan,
	checkPlan *atc.Plan,
	privileged bool,
) (runtime.ImageSpec, db.ResourceCache, error) {
	// Try metadata-only path when resource factories are available.
	// This resolves type images from cached DB versions (populated by lidar)
	// instead of spawning check+get pods.
	if delegate.resourceConfigFactory != nil && delegate.resourceCacheFactory != nil {
		spec, cache, err := delegate.metadataFetchImage(ctx, getPlan, privileged)
		if err == nil {
			return spec, cache, nil
		}
		// When a resolver is available and the type is registry-image,
		// metadata-fetch errors are fatal (a real failure like no cached
		// version). For custom resource types (non-registry-image), fall
		// through to plan-based fetch which handles type chain resolution.
		if delegate.imageResolver != nil && getPlan.Get.Type == "registry-image" && !errors.Is(err, imageresolver.ErrSourceNotResolvedNatively) {
			return runtime.ImageSpec{}, nil, err
		}
		// Fall through to plan-based fetch for custom types, for a source
		// the native resolve does not wholly implement, or when no resolver
		// is configured.
	}

	fetchState := delegate.state.NewLocalScope()

	if checkPlan != nil {
		ok, err := fetchState.Run(ctx, *checkPlan)
		if err != nil {
			return runtime.ImageSpec{}, nil, err
		}

		if !ok {
			return runtime.ImageSpec{}, nil, errors.New("image check failed")
		}
	}

	ok, err := fetchState.Run(ctx, getPlan)
	if err != nil {
		return runtime.ImageSpec{}, nil, err
	}

	if !ok {
		return runtime.ImageSpec{}, nil, errors.New("image fetching failed")
	}

	var result exec.GetResult
	if !fetchState.Result(getPlan.ID, &result) {
		return runtime.ImageSpec{}, nil, errors.New("get did not return a result")
	}

	if result.ResourceCache != nil {
		err = delegate.build.SaveImageResourceVersion(result.ResourceCache)
		if err != nil {
			return runtime.ImageSpec{}, nil, fmt.Errorf("save image version: %w", err)
		}
	}

	artifact, _, found := fetchState.ArtifactRepository().ArtifactFor(build.ArtifactName(result.Name))
	if !found {
		return runtime.ImageSpec{}, nil, errors.New("fetched artifact not found")
	}

	var version atc.Version
	if result.ResourceCache != nil {
		version = result.ResourceCache.Version()
	}
	// A registry-image URL is built from the evaluated source, as the
	// metadata path's is: a repository of ((registry))/thing must reach
	// kubelet as the registry. Other types yield no URL, so their source is
	// not evaluated again here.
	var imageURL string
	if getPlan.Get.Type == "registry-image" {
		source, err := creds.NewSource(delegate.state, getPlan.Get.Source).Evaluate()
		if err != nil {
			return runtime.ImageSpec{}, nil, fmt.Errorf("evaluate source: %w", err)
		}
		imageURL = imageURLFromSource(getPlan.Get.Type, source, version)
	}

	spec := runtime.ImageSpec{
		ImageArtifact: artifact,
		ImageURL:      imageURL,
		Privileged:    privileged,
	}
	// No registry reference: the get produced a rootfs artifact, which a
	// JetBridge step pod cannot run. The custom type's name goes on as
	// ResourceType only so an operator's base resource type mapping can name
	// an image for it, and FetchedImageType says which type produced the
	// artifact, so that the runtime refuses the step when nothing maps the
	// name, instead of pulling the name as an image.
	if imageURL == "" {
		spec.ResourceType = getPlan.Get.Name
		spec.FetchedImageType = getPlan.Get.Type
	}

	return spec, result.ResourceCache, nil
}

// imageURLFromSource constructs a Docker image URL from a resource type's
// source config and fetched version. Kubelet uses this URL to pull the image
// natively instead of downloading it into an artifact volume.
func imageURLFromSource(resourceType string, source atc.Source, version atc.Version) string {
	if resourceType != "registry-image" {
		return ""
	}

	repo, ok := source["repository"].(string)
	if !ok || repo == "" {
		return ""
	}

	ref := repo

	if digest, ok := version["digest"]; ok && digest != "" {
		ref += "@" + digest
	} else if tag, ok := source["tag"].(string); ok && tag != "" {
		ref += ":" + tag
	}

	return "docker:///" + ref
}

// pinnedImageVersion reports the version pinned on a get plan when that
// version identifies the image exactly, i.e. it carries a digest.
//
// A registry-image version is by convention {"digest": "sha256:..."} — that is
// what lidar, check_step, and the on-demand resolver all produce. A pin
// without a digest cannot be turned into an unambiguous image reference, so it
// is not treated as pinned here and the caller resolves as usual. Note that
// atc.FetchImagePlan pins a non-nil but *empty* version whenever the image
// resource carries one (e.g. a tag-based reference), so a nil check alone is
// not enough.
func pinnedImageVersion(getPlan atc.Plan) (atc.Version, bool) {
	if getPlan.Get == nil || getPlan.Get.Version == nil {
		return nil, false
	}

	version := *getPlan.Get.Version
	if digest, ok := version["digest"]; !ok || digest == "" {
		return nil, false
	}

	return version, true
}

// metadataFetchImage resolves a type image without running check+get plans.
// This is used on K8s where kubelet handles image pulls natively and we only
// need the image reference URL.
//
// A version pinned on the get plan is authoritative and is used directly. When
// nothing is pinned, it looks up the latest version for the image's resource
// config (populated by lidar's periodic checks), falling back to an on-demand
// registry resolve. Either way it constructs an ImageURL + ResourceCache.
// Returns an error if the metadata path can't be used (no cached version,
// unsupported type, etc.), signaling the caller to fall back to plan-based fetch.
func (delegate *buildStepDelegate) metadataFetchImage(
	ctx context.Context,
	getPlan atc.Plan,
	privileged bool,
) (runtime.ImageSpec, db.ResourceCache, error) {
	// Only registry-image types support metadata-only resolution.
	// The source must follow registry-image conventions (repository field).
	if getPlan.Get.Type != "registry-image" {
		return runtime.ImageSpec{}, nil, fmt.Errorf("metadata-only fetch not supported for type %q", getPlan.Get.Type)
	}

	// Evaluate source credentials
	source, err := creds.NewSource(delegate.state, getPlan.Get.Source).Evaluate()
	if err != nil {
		return runtime.ImageSpec{}, nil, fmt.Errorf("evaluate source: %w", err)
	}

	// A source that sets a field the native resolve does not implement
	// (ca_certs, tag_regex, …) is fetched by its check and get plans, as a
	// resolver-less web fetches every image: its version comes from the
	// registry-image resource's own check, which honours the field, never
	// from the native resolve nor a scope lidar left to that check.
	if fields := imageresolver.SourceFieldsNotResolvedNatively(source); len(fields) > 0 {
		return runtime.ImageSpec{}, nil, fmt.Errorf("%w: %s", imageresolver.ErrSourceNotResolvedNatively, strings.Join(fields, ", "))
	}

	var version atc.Version

	if pinned, isPinned := pinnedImageVersion(getPlan); isPinned {
		// A pinned digest is already the exact answer any resolution would
		// compute, so use it as-is. Consulting the DB scope or calling the
		// registry to confirm it defeats the point of pinning, and fails
		// closed when the registry is unreachable (e.g. a TLS failure).
		//
		// The pinned version is deliberately NOT written back to the resource
		// config scope: it is one caller's explicit choice, not lidar's view
		// of the latest version for this source, and publishing it as the
		// scope's latest would silently redirect unpinned users to it.
		version = pinned
	} else {
		// Find the resource config for this type+source (same config lidar uses)
		resourceConfig, err := delegate.resourceConfigFactory.FindOrCreateResourceConfig(
			getPlan.Get.Type,
			source,
			nil, // base type, no parent cache
		)
		if err != nil {
			return runtime.ImageSpec{}, nil, fmt.Errorf("find resource config: %w", err)
		}

		// The build's team's scope (no resource ID: type images aren't
		// scoped to a pipeline resource).
		scope, err := resourceConfig.FindOrCreateScope(delegate.build.TeamID(), nil)
		if err != nil {
			return runtime.ImageSpec{}, nil, fmt.Errorf("find scope: %w", err)
		}

		// Get latest version from DB (populated by lidar's periodic checks)
		latestVersion, found, err := scope.LatestVersion()
		if err != nil {
			return runtime.ImageSpec{}, nil, fmt.Errorf("get latest version: %w", err)
		}

		if found {
			version = atc.Version(latestVersion.Version())
		} else if delegate.imageResolver != nil {
			// On-demand resolution: resolve digest via native OCI registry API
			// call instead of falling back to check+get pods.
			ref, err := imageresolver.ReferenceFromSource(source)
			if err != nil {
				return runtime.ImageSpec{}, nil, fmt.Errorf("on-demand image resolve: %w", err)
			}

			digest, resolveErr := ref.Resolve(ctx, delegate.imageResolver)
			if resolveErr != nil {
				return runtime.ImageSpec{}, nil, fmt.Errorf("on-demand image resolve for %q: %w", ref.Repository, resolveErr)
			}

			version = atc.Version{"digest": digest}

			// Save the resolved version to DB so subsequent builds can use cached path
			if saveErr := scope.SaveVersions(db.SpanContext{}, []atc.Version{version}); saveErr != nil {
				return runtime.ImageSpec{}, nil, fmt.Errorf("save resolved version: %w", saveErr)
			}
		} else {
			return runtime.ImageSpec{}, nil, fmt.Errorf("no cached version for type %q", getPlan.Get.Type)
		}
	}

	// Construct image URL (e.g. docker:///repo@sha256:abc123)
	imageURL := imageURLFromSource(getPlan.Get.Type, source, version)
	if imageURL == "" {
		return runtime.ImageSpec{}, nil, fmt.Errorf("cannot construct image URL for type %q", getPlan.Get.Type)
	}

	// Evaluate params for resource cache key
	params, err := creds.NewParams(delegate.state, getPlan.Get.Params).Evaluate()
	if err != nil {
		return runtime.ImageSpec{}, nil, fmt.Errorf("evaluate params: %w", err)
	}

	// Create/find resource cache for the type image version.
	// This cache is needed by calling steps (check_step, get_step, etc.)
	// to build the resource config chain for custom resource types.
	resourceCache, err := delegate.resourceCacheFactory.FindOrCreateResourceCache(
		db.ForBuild(delegate.build.ID()),
		getPlan.Get.Type,
		version,
		source,
		params,
		nil, // base type
	)
	if err != nil {
		return runtime.ImageSpec{}, nil, fmt.Errorf("create resource cache: %w", err)
	}

	// Save image resource version for build tracking
	err = delegate.build.SaveImageResourceVersion(resourceCache)
	if err != nil {
		return runtime.ImageSpec{}, nil, fmt.Errorf("save image version: %w", err)
	}

	return runtime.ImageSpec{
		ImageURL:   imageURL,
		Privileged: privileged,
	}, resourceCache, nil
}

func (delegate *buildStepDelegate) ConstructAcrossSubsteps(templateBytes []byte, acrossVars []atc.AcrossVar, valueCombinations [][]any) ([]atc.VarScopedPlan, error) {
	template := vars.NewTemplate(templateBytes)
	substeps := make([]atc.VarScopedPlan, len(valueCombinations))
	substepsPublic := make([]*json.RawMessage, len(substeps))
	for i, values := range valueCombinations {
		localVars := vars.StaticVariables{}
		for j, v := range acrossVars {
			localVars[v.Var] = values[j]
		}
		interpolatedBytes, err := template.Evaluate(vars.NamedVariables{".": localVars}, vars.EvaluateOpts{})
		if err != nil {
			return nil, fmt.Errorf("failed to interpolate template: %w", err)
		}
		var subPlan atc.Plan
		// This must use sigs.k8s.io/yaml, since gopkg.in/yaml.v2 doesn't
		// convert from YAML -> JSON first.
		if err := yaml.Unmarshal(interpolatedBytes, &subPlan); err != nil {
			return nil, fmt.Errorf("invalid template bytes: %w", err)
		}

		// Maps from the original subplan ID generated by the planner to the
		// translated ID unique to the substep iteration.
		mappedSubplanIDs := map[atc.PlanID]atc.PlanID{}
		planIDCounter := 0
		subPlan.Each(func(p *atc.Plan) {
			mappedID := atc.PlanID(fmt.Sprintf("%s/%d/%d", delegate.planID, i, planIDCounter))
			mappedSubplanIDs[p.ID] = mappedID
			p.ID = mappedID
			planIDCounter++
		})

		subPlan.Each(func(p *atc.Plan) {
			// Ensure VersionFrom is mapped to the correct subplan within the
			// substep. Note that the VersionFrom plan ID can theoretically
			// reside outside of the substep, in which case no mapping is
			// necessary.
			if p.Get != nil && p.Get.VersionFrom != nil {
				if mappedID, ok := mappedSubplanIDs[*p.Get.VersionFrom]; ok {
					p.Get.VersionFrom = &mappedID
				}
			}

			// The same holds for a run_pipeline input's From: a call inside
			// the substep binds the call of its own iteration, and a call
			// outside the across keeps its ID.
			if p.RunPipeline != nil {
				for name, input := range p.RunPipeline.Inputs {
					if mappedID, ok := mappedSubplanIDs[input.From]; ok {
						input.From = mappedID
						p.RunPipeline.Inputs[name] = input
					}
				}
			}
		})
		substeps[i] = atc.VarScopedPlan{
			Step:   subPlan,
			Values: values,
		}
		substepsPublic[i] = substeps[i].Public()
	}

	err := delegate.build.SaveEvent(event.AcrossSubsteps{
		Time: delegate.clock.Now().Unix(),
		Origin: event.Origin{
			ID: event.OriginID(delegate.planID),
		},
		Substeps: substepsPublic,
	})
	if err != nil {
		return nil, fmt.Errorf("save across substeps event: %w", err)
	}

	return substeps, nil
}

func (delegate *buildStepDelegate) buildOutputFilter(str string) string {
	return redactCreds(delegate.state, str)
}

// redactCreds replaces in str every credential value state has interpolated.
func redactCreds(state exec.RunState, str string) string {
	it := &credVarsIterator{line: str}
	state.IterateInterpolatedCreds(it)
	return it.line
}

func (delegate *buildStepDelegate) ContainerOwner(planId atc.PlanID) db.ContainerOwner {
	return delegate.build.ContainerOwner(planId)
}

type credVarsIterator struct {
	line string
}

func (it *credVarsIterator) YieldCred(name, value string) {
	for lineValue := range strings.SplitSeq(value, "\n") {
		lineValue = strings.TrimSpace(lineValue)
		// Don't consider a single char as a secret.
		if len(lineValue) > 1 {
			it.line = strings.ReplaceAll(it.line, lineValue, "((redacted))")
		}
	}
}
