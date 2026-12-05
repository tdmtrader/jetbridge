package exec

import (
	"context"
	"io"
	"time"

	"code.cloudfoundry.org/lager/v3"
	"code.cloudfoundry.org/lager/v3/lagerctx"
	"github.com/concourse/concourse/atc"
	"github.com/concourse/concourse/atc/creds"
	"github.com/concourse/concourse/atc/db"
	"github.com/concourse/concourse/atc/metric"
	"github.com/concourse/concourse/atc/resource"
	"github.com/concourse/concourse/atc/runtime"
	"github.com/concourse/concourse/atc/worker"
	"github.com/concourse/concourse/tracing"
	"go.opentelemetry.io/otel/trace"
)

type PutDelegateFactory interface {
	PutDelegate(state RunState) PutDelegate
}

type PutDelegate interface {
	StartSpan(context.Context, string, tracing.Attrs) (context.Context, trace.Span)

	FetchImage(context.Context, atc.Plan, *atc.Plan, bool) (runtime.ImageSpec, db.ResourceCache, error)
	PinnedImage(context.Context, string, bool) (runtime.ImageSpec, db.ResourceCache, error)

	Stdout() io.Writer
	Stderr() io.Writer

	Initializing(lager.Logger)
	Starting(lager.Logger)
	Finished(lager.Logger, ExitStatus, resource.VersionResult)
	Errored(lager.Logger, string)

	BeforeSelectWorker(lager.Logger) error
	WaitingForWorker(lager.Logger)
	SelectedWorker(lager.Logger, string)
	BuildStartTime() time.Time

	SaveOutput(lager.Logger, atc.PutPlan, atc.Source, db.ResourceCache, resource.VersionResult)
}

// PutStep produces a resource version using preconfigured params and any data
// available in the worker.ArtifactRepository.
type PutStep struct {
	planID            atc.PlanID
	plan              atc.PutPlan
	metadata          StepMetadata
	containerMetadata db.ContainerMetadata
	workerPool        Pool
	delegateFactory   PutDelegateFactory
	defaultPutTimeout time.Duration
}

func NewPutStep(
	planID atc.PlanID,
	plan atc.PutPlan,
	metadata StepMetadata,
	containerMetadata db.ContainerMetadata,
	workerPool Pool,
	delegateFactory PutDelegateFactory,
	defaultPutTimeout time.Duration,
) Step {
	return &PutStep{
		planID:            planID,
		plan:              plan,
		metadata:          metadata,
		containerMetadata: containerMetadata,
		workerPool:        workerPool,
		delegateFactory:   delegateFactory,
		defaultPutTimeout: defaultPutTimeout,
	}
}

// Run chooses a worker that supports the step's resource type and creates a
// container.
//
// All worker.ArtifactSources present in the worker.ArtifactRepository are then brought into
// the container, using volumes if possible, and streaming content over if not.
//
// The resource's put script is then invoked. If the context is canceled, the
// script will be interrupted.
func (step *PutStep) Run(ctx context.Context, state RunState) (bool, error) {
	start := time.Now()
	defer func() { metric.RecordStepDuration(ctx, "put", step.plan.Name, time.Since(start)) }()

	delegate := step.delegateFactory.PutDelegate(state)
	ctx, span := delegate.StartSpan(ctx, "put", tracing.Attrs{
		"name":     step.plan.Name,
		"resource": step.plan.Resource,
	})

	ok, err := step.run(ctx, state, delegate)
	tracing.End(span, err)

	return ok, err
}

func (step *PutStep) run(ctx context.Context, state RunState, delegate PutDelegate) (bool, error) {
	logger := lagerctx.FromContext(ctx)
	logger = tracing.LoggerWithSpan(ctx, logger)
	logger = logger.Session("put-step", lager.Data{
		"step-name": step.plan.Name,
		"job-id":    step.metadata.JobID,
	})

	trace.SpanFromContext(ctx).AddEvent("step.initializing")
	delegate.Initializing(logger)

	source, err := creds.NewSource(state, step.plan.Source).Evaluate()
	if err != nil {
		return false, err
	}

	params, err := creds.NewParams(state, step.plan.Params).Evaluate()
	if err != nil {
		return false, err
	}

	var putInputs PutInputs
	if step.plan.Inputs == nil {
		// Put step defaults to detect inputs if not specified
		putInputs = NewDetectInputs(step.plan.Params)
	} else if step.plan.Inputs.All {
		putInputs = newAllInputs()
	} else if step.plan.Inputs.Detect {
		putInputs = NewDetectInputs(step.plan.Params)
	} else {
		// Covers both cases where inputs are specified and when there are no
		// inputs specified and "all" field is given a false boolean, which will
		// result in no inputs attached
		putInputs = NewSpecificInputs(step.plan.Inputs.Specified)
	}

	containerInputs, err := putInputs.FindAll(state.ArtifactRepository())
	if err != nil {
		return false, err
	}

	workerSpec := worker.Spec{
		TeamID: step.metadata.TeamID,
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
		imageSpec, imageResourceCache, err = delegate.FetchImage(ctx, *step.plan.TypeImage.GetPlan, step.plan.TypeImage.CheckPlan, step.plan.TypeImage.Privileged)
		if err != nil {
			return false, err
		}
	} else {
		imageSpec.ResourceType = step.plan.TypeImage.BaseType
	}

	containerSpec := runtime.ContainerSpec{
		Repeat:    runtime.RepeatFrom(ctx),
		TeamID:    step.metadata.TeamID,
		TeamName:  step.metadata.TeamName,
		ImageSpec: imageSpec,

		Env:              step.metadata.Env(),
		Type:             db.ContainerTypePut,
		StepResourceType: step.plan.Type,

		Dir: step.containerMetadata.WorkingDirectory,

		Inputs: containerInputs,

		CertsBindMount: true,
	}
	tracing.Inject(ctx, &containerSpec)

	owner := db.NewBuildStepContainerOwner(step.metadata.BuildID, step.planID, step.metadata.TeamID)

	err = delegate.BeforeSelectWorker(logger)
	if err != nil {
		return false, err
	}

	worker, err := step.workerPool.FindOrSelectWorker(ctx, owner, containerSpec, workerSpec)
	if err != nil {
		return false, err
	}

	delegate.SelectedWorker(logger, worker.Name())

	ctx, cancel, err := MaybeTimeout(ctx, step.plan.Timeout, step.defaultPutTimeout)
	if err != nil {
		return false, err
	}
	ctx = lagerctx.NewContext(ctx, logger)

	defer cancel()

	container, _, err := worker.FindOrCreateContainer(ctx, owner, step.containerMetadata, containerSpec, delegate)
	if err != nil {
		return false, err
	}

	trace.SpanFromContext(ctx).AddEvent("step.starting")
	delegate.Starting(logger)
	versionResult, processResult, err := resource.Resource{
		Source: source,
		Params: params,
	}.Put(ctx, container, delegate.Stderr())
	if err != nil {
		if stepTimedOut(ctx) {
			noteLostRunNotShownDead(ctx, err)
			trace.SpanFromContext(ctx).AddEvent("step.errored")
			delegate.Errored(logger, TimeoutLogMessage)
			return false, nil
		}

		return false, err
	}

	if processResult.ExitStatus != 0 {
		trace.SpanFromContext(ctx).AddEvent("step.finished")
		delegate.Finished(logger, ExitStatus(processResult.ExitStatus), resource.VersionResult{})
		return false, nil
	}

	// step.plan.Resource maps to an actual resource that may have been used outside of a pipeline context.
	// Hence, if it was used outside the pipeline context, we don't want to save the output.
	if step.plan.Resource != "" {
		delegate.SaveOutput(logger, step.plan, source, imageResourceCache, versionResult)
	}

	state.StoreResult(step.planID, versionResult.Version)

	trace.SpanFromContext(ctx).AddEvent("step.finished")
	delegate.Finished(logger, 0, versionResult)

	return true, nil
}
