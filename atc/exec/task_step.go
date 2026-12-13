package exec

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"strings"
	"time"

	"code.cloudfoundry.org/lager/v3"
	"code.cloudfoundry.org/lager/v3/lagerctx"
	"github.com/concourse/concourse/atc"
	"github.com/concourse/concourse/atc/db"
	"github.com/concourse/concourse/atc/exec/build"
	"github.com/concourse/concourse/atc/imageresolver"
	"github.com/concourse/concourse/atc/metric"
	"github.com/concourse/concourse/atc/runtime"
	"github.com/concourse/concourse/atc/worker"
	"github.com/concourse/concourse/tracing"
	"github.com/concourse/concourse/vars"
	oteltrace "go.opentelemetry.io/otel/trace"
)

const taskProcessID = "task"

// MissingInputsError is returned when any of the task's required inputs are
// missing.
type MissingInputsError struct {
	Inputs []string
}

// Error prints a human-friendly message listing the inputs that were missing.
func (err MissingInputsError) Error() string {
	return fmt.Sprintf("missing inputs: %s", strings.Join(err.Inputs, ", "))
}

type MissingTaskImageSourceError struct {
	SourceName string
}

func (err MissingTaskImageSourceError) Error() string {
	return fmt.Sprintf(`missing image artifact source: %s

make sure there's a corresponding 'get' step, or a task that produces it as an output`, err.SourceName)
}

type TaskDelegateFactory interface {
	TaskDelegate(state RunState) TaskDelegate
}

type TaskDelegate interface {
	StartSpan(context.Context, string, tracing.Attrs) (context.Context, oteltrace.Span)

	FetchImage(context.Context, atc.ImageResource, atc.ResourceTypes, bool, atc.Tags, bool) (runtime.ImageSpec, error)

	Stdout() io.Writer
	Stderr() io.Writer

	SetTaskConfig(config atc.TaskConfig)
	EmitSidecarPlans(lager.Logger, []atc.SidecarConfig)
	SidecarWriter(sidecarName string) io.Writer

	Initializing(lager.Logger)
	Starting(lager.Logger)
	Finished(lager.Logger, ExitStatus)
	Errored(lager.Logger, string)

	BeforeSelectWorker(lager.Logger) error
	WaitingForWorker(lager.Logger)
	SelectedWorker(lager.Logger, string)
	BuildStartTime() time.Time
}

// RunTaskPreparer resolves a retained task before worker selection.
// TaskSealed reports a producer whose result was already sealed, which is not
// run again.
type RunTaskPreparer interface {
	TaskSealed(context.Context, int, atc.TaskPlan) (bool, error)
	PrepareTask(context.Context, int, atc.TaskPlan, runtime.ContainerSpec) (runtime.ContainerSpec, error)
}

func WithRunTaskPreparer(p RunTaskPreparer) TaskStepOption {
	return func(s *TaskStep) { s.runTaskPreparer = p }
}

// TaskStepOption configures optional fields on a TaskStep.
type TaskStepOption func(*TaskStep)

// WithImageResolver sets an image resolver for sidecar digest pinning.
func WithImageResolver(r imageresolver.Resolver) TaskStepOption {
	return func(s *TaskStep) {
		s.imageResolver = r
	}
}

// TaskStep executes a TaskConfig, whose inputs will be fetched from the
// artifact.Repository and outputs will be added to the artifact.Repository.
type TaskStep struct {
	planID             atc.PlanID
	plan               atc.TaskPlan
	defaultLimits      atc.ContainerLimits
	defaultRequests    atc.ContainerLimits
	metadata           StepMetadata
	containerMetadata  db.ContainerMetadata
	workerPool         Pool
	streamer           Streamer
	delegateFactory    TaskDelegateFactory
	defaultTaskTimeout time.Duration
	imageResolver      imageresolver.Resolver
	runTaskPreparer    RunTaskPreparer
}

func NewTaskStep(
	planID atc.PlanID,
	plan atc.TaskPlan,
	defaultLimits atc.ContainerLimits,
	defaultRequests atc.ContainerLimits,
	metadata StepMetadata,
	containerMetadata db.ContainerMetadata,
	workerPool Pool,
	streamer Streamer,
	delegateFactory TaskDelegateFactory,
	defaultTaskTimeout time.Duration,
	opts ...TaskStepOption,
) Step {
	s := &TaskStep{
		planID:             planID,
		plan:               plan,
		defaultLimits:      defaultLimits,
		defaultRequests:    defaultRequests,
		metadata:           metadata,
		containerMetadata:  containerMetadata,
		workerPool:         workerPool,
		streamer:           streamer,
		delegateFactory:    delegateFactory,
		defaultTaskTimeout: defaultTaskTimeout,
	}
	for _, opt := range opts {
		opt(s)
	}
	return s
}

// Run will first select the worker based on the TaskConfig's platform and the
// TaskStep's tags, and prioritize it by availability of volumes for the TaskConfig's
// inputs. Inputs that did not have volumes available on the worker will be streamed
// in to the container.
//
// If any inputs are not available in the artifact.Repository, MissingInputsError
// is returned.
//
// Once all the inputs are satisfied, the task's script will be executed. If
// the task is canceled via the context, the script will be interrupted.
//
// If the script exits successfully, the outputs specified in the TaskConfig
// are registered with the artifact.Repository. If no outputs are specified, the
// task's entire working directory is registered as an StreamableArtifactSource under the
// name of the task.
func (step *TaskStep) Run(ctx context.Context, state RunState) (bool, error) {
	start := time.Now()
	defer func() { metric.RecordStepDuration(ctx, "task", step.plan.Name, time.Since(start)) }()

	delegate := step.delegateFactory.TaskDelegate(state)
	ctx, span := delegate.StartSpan(ctx, "task", tracing.Attrs{
		"name": step.plan.Name,
	})

	ok, err := step.run(ctx, state, delegate)
	tracing.End(span, err)

	return ok, err
}

// finishSealed finishes a producer a re-driven build reached after its result
// was sealed: it exited successfully and later steps read that result from
// Hangar. Nothing of it is started again; that would be a second execution of
// one capture.
func (step *TaskStep) finishSealed(logger lager.Logger, delegate TaskDelegate) (bool, error) {
	fmt.Fprintln(delegate.Stdout(), "this task's result was sealed before the build was resumed; not running it again")
	delegate.Finished(logger, ExitStatus(0))
	return true, nil
}

// finishRecorded ends a task that is run again by the outcome its Run already
// recorded for it, when the node it ran on can no longer be asked: a failed
// command is a failed task, whatever became of its node since. Only a failed
// outcome arrives here as an error that is no interruption
// (runtime.RecordedOutcomeError); any other error is handed back.
func (step *TaskStep) finishRecorded(logger lager.Logger, delegate TaskDelegate, err error) (bool, error) {
	recorded, ok := runtime.RecordedOutcomeOf(err)
	if _, interrupted := runtime.InterruptionOf(err); !ok || interrupted || recorded.ExitStatus == 0 {
		return false, err
	}
	fmt.Fprintf(delegate.Stderr(), "this task ended with exit status %d before the build was resumed, and node %s it ran on can no longer be asked; not running it again\n",
		recorded.ExitStatus, recorded.Node)
	delegate.Finished(logger, ExitStatus(recorded.ExitStatus))
	return false, nil
}

func (step *TaskStep) run(ctx context.Context, state RunState, delegate TaskDelegate) (bool, error) {
	// A Run declaration requires the owning domain's retained-task admission.
	runTask := step.plan.TaskID != "" || step.plan.RunResult != nil || len(step.plan.RunInputs) > 0
	if runTask && step.runTaskPreparer == nil {
		return false, atc.ErrRunResultsUnavailable
	}
	logger := lagerctx.FromContext(ctx)
	logger = tracing.LoggerWithSpan(ctx, logger)
	logger = logger.Session("task-step", lager.Data{
		"step-name": step.plan.Name,
		"job-id":    step.metadata.JobID,
	})

	if step.plan.RunResult != nil && step.plan.TaskID != "" {
		sealed, err := step.runTaskPreparer.TaskSealed(ctx, step.metadata.BuildID, step.plan)
		if err != nil {
			return false, err
		}
		if sealed {
			// Nothing of it is fetched or resolved either.
			return step.finishSealed(logger, delegate)
		}
	}

	taskConfigSource := step.configSource(state)

	repository := state.ArtifactRepository()

	config, err := taskConfigSource.FetchConfig(ctx, logger, repository)

	for _, warning := range taskConfigSource.Warnings() {
		fmt.Fprintln(delegate.Stderr(), "[WARNING]", warning)
	}

	if err != nil {
		return false, err
	}

	step.applyDefaultResources(&config)

	oteltrace.SpanFromContext(ctx).AddEvent("step.initializing")
	delegate.Initializing(logger)

	imageSpec, err := step.imageSpec(ctx, logger, state, delegate, config)
	if err != nil {
		return false, err
	}

	if config.Run.Path == "" {
		path, args, err := step.getOciEntrypoint(ctx, imageSpec)
		if err != nil {
			return false, err
		}

		config.Run.Path = path
		// Append any args defined in the Task config to those from the
		// container image
		config.Run.Args = append(args, config.Run.Args...)
	}

	if config.Run.Path == "" {
		return false, errors.New("No executable defined for task. Specify an executable to run in either the task config (run.path) or as an ENTRYPOINT/CMD in the container image.")
	}

	delegate.SetTaskConfig(config)

	containerSpec, err := step.containerSpec(logger, state, imageSpec, config, step.containerMetadata)
	if err != nil {
		return false, err
	}

	containerSpec.Sidecars, err = step.loadSidecars(ctx, logger, state.ArtifactRepository())
	if err != nil {
		return false, err
	}

	err = step.resolveSidecarImages(ctx, logger, state, containerSpec.Sidecars)
	if err != nil {
		return false, err
	}

	// Emit sidecar plan events so the UI can render nested sidecar steps.
	if len(containerSpec.Sidecars) > 0 {
		delegate.EmitSidecarPlans(logger, containerSpec.Sidecars)
	}

	if runTask {
		containerSpec, err = step.runTaskPreparer.PrepareTask(ctx, step.metadata.BuildID, step.plan, containerSpec)
		if err != nil {
			// The producer may have sealed while this step was resolving: its
			// Pod exited and its capture moved past pending, so its capture
			// start refuses it. Any other refusal stands.
			if step.plan.RunResult != nil && step.plan.TaskID != "" {
				if sealed, sealedErr := step.runTaskPreparer.TaskSealed(ctx, step.metadata.BuildID, step.plan); sealedErr == nil && sealed {
					return step.finishSealed(logger, delegate)
				}
			}
			return step.finishRecorded(logger, delegate, err)
		}
	}

	tracing.Inject(ctx, &containerSpec)

	// A task run again after an interruption says so to the runtime, which
	// replaces what the lost run left and keeps the new pod off the lost
	// nodes (RepeatInterruptedStep).
	containerSpec.Repeat = runtime.RepeatFrom(ctx)

	owner := db.NewBuildStepContainerOwner(step.metadata.BuildID, step.planID, step.metadata.TeamID)

	err = delegate.BeforeSelectWorker(logger)
	if err != nil {
		return false, err
	}

	worker, err := step.workerPool.FindOrSelectWorker(
		ctx,
		owner,
		containerSpec,
		step.workerSpec(config),
	)
	if err != nil {
		return false, err
	}

	ctx, cancel, err := MaybeTimeout(ctx, step.plan.Timeout, step.defaultTaskTimeout)
	if err != nil {
		return false, err
	}
	defer cancel()

	ctx = lagerctx.NewContext(ctx, logger)

	delegate.SelectedWorker(logger, worker.Name())

	container, volumeMounts, err := worker.FindOrCreateContainer(ctx, owner, step.containerMetadata, containerSpec, delegate)
	if err != nil {
		return step.finishRecorded(logger, delegate, err)
	}

	oteltrace.SpanFromContext(ctx).AddEvent("step.starting")
	delegate.Starting(logger)
	process, err := runtime.AttachOrRun(
		ctx,
		container,
		runtime.ProcessSpec{
			ID:   taskProcessID,
			Path: config.Run.Path,
			Args: config.Run.Args,
			Dir:  resolvePath(step.containerMetadata.WorkingDirectory, config.Run.Dir),
			User: config.Run.User,
			// Guardian sets the default TTY window size to width: 80, height: 24,
			// which creates ANSI control sequences that do not work with other window sizes
			TTY: &runtime.TTYSpec{
				WindowSize: runtime.WindowSize{
					Columns: 500,
					Rows:    500,
				},
			},
		},
		step.buildProcessIO(delegate, containerSpec.Sidecars),
	)
	if err != nil {
		return false, err
	}

	result, runErr := process.Wait(ctx)

	// A run that was interrupted leaves nothing behind it: its outputs and
	// caches are part of a pod that is gone, and the step may be run again
	// (RepeatInterruptedStep) against this same state. Registering them
	// would put the lost run's output in place of an input of the same
	// name, and the repeat would read that instead of what the task was
	// given.
	if _, interrupted := runtime.InterruptionOf(runErr); interrupted {
		return false, runErr
	}

	// A Run producer's outputs reach later steps only as its published
	// result, through an in-Run result input; none is a build artifact.
	if step.plan.RunResult == nil {
		step.registerOutputs(logger, repository, worker, config, volumeMounts, step.containerMetadata)
	}

	// Do not initialize caches for checks or one-off builds.
	if step.metadata.TaskCacheIdentity != nil {
		if err := step.registerCaches(ctx, repository, config, volumeMounts, step.containerMetadata); err != nil {
			return false, err
		}
	}

	if runErr != nil {
		if stepTimedOut(ctx) {
			noteLostRunNotShownDead(ctx, runErr)
			oteltrace.SpanFromContext(ctx).AddEvent("step.errored")
			delegate.Errored(logger, TimeoutLogMessage)
			return false, nil
		}

		return false, runErr
	}

	oteltrace.SpanFromContext(ctx).AddEvent("step.finished")
	delegate.Finished(logger, ExitStatus(result.ExitStatus))
	return result.ExitStatus == 0, nil
}

// configSource is the chain the task's config is fetched through: read from
// file or taken from the plan, given base resource type defaults and the
// plan's limits and params, interpolated, then validated.
func (step *TaskStep) configSource(state RunState) TaskConfigSource {
	var taskConfigSource TaskConfigSource

	if step.plan.ConfigPath != "" {
		// external task - construct a source which reads it from file, and apply base resource type defaults.
		taskConfigSource = FileConfigSource{ConfigPath: step.plan.ConfigPath, Streamer: step.streamer}

		// for interpolation - use 'vars' from the pipeline, and then fill remaining with cred variables.
		// this 2-phase strategy allows to interpolate 'vars' by cred variables.
		if len(step.plan.Vars) > 0 {
			taskConfigSource = InterpolateTemplateConfigSource{
				ConfigSource:  taskConfigSource,
				Vars:          []vars.Variables{vars.StaticVariables(step.plan.Vars)},
				ExpectAllKeys: false,
			}
		}
	} else {
		// embedded task - first we take it
		taskConfigSource = StaticConfigSource{Config: step.plan.Config}
	}

	taskConfigSource = BaseResourceTypeDefaultsApplySource{
		ConfigSource:  taskConfigSource,
		ResourceTypes: step.plan.ResourceTypes,
	}

	taskConfigSource = &OverrideContainerLimitsSource{ConfigSource: taskConfigSource, Limits: step.plan.Limits, Requests: step.plan.Requests}

	taskConfigSource = &OverrideParamsConfigSource{ConfigSource: taskConfigSource, Params: step.plan.Params}

	// interpolate template vars: whatever the pipeline's 'vars' left, from cred variables
	taskConfigSource = InterpolateTemplateConfigSource{
		ConfigSource:  taskConfigSource,
		Vars:          []vars.Variables{state},
		ExpectAllKeys: true,
	}

	// validate
	return ValidatingConfigSource{ConfigSource: taskConfigSource}
}

// applyDefaultResources fills in the limits, and the requests when any
// default request is set, that the task's config leaves unset.
func (step *TaskStep) applyDefaultResources(config *atc.TaskConfig) {
	if config.Limits == nil {
		config.Limits = &atc.ContainerLimits{}
	}
	if config.Limits.CPU == nil {
		config.Limits.CPU = step.defaultLimits.CPU
	}
	if config.Limits.Memory == nil {
		config.Limits.Memory = step.defaultLimits.Memory
	}

	if step.defaultRequests.CPU != nil || step.defaultRequests.Memory != nil {
		if config.Requests == nil {
			config.Requests = &atc.ContainerLimits{}
		}
		if config.Requests.CPU == nil {
			config.Requests.CPU = step.defaultRequests.CPU
		}
		if config.Requests.Memory == nil {
			config.Requests.Memory = step.defaultRequests.Memory
		}
	}
}

func (step *TaskStep) imageSpec(ctx context.Context, logger lager.Logger, state RunState, delegate TaskDelegate, config atc.TaskConfig) (runtime.ImageSpec, error) {
	imageSpec := runtime.ImageSpec{
		Privileged: bool(step.plan.Privileged),
	}

	// Determine the source of the container image
	// a reference to an artifact (get step, task output) ?
	if step.plan.ImageArtifactName != "" {
		artifact, _, found := state.ArtifactRepository().ArtifactFor(build.ArtifactName(step.plan.ImageArtifactName))
		if !found {
			return runtime.ImageSpec{}, MissingTaskImageSourceError{step.plan.ImageArtifactName}
		}
		if imageRef, ok := state.ArtifactRepository().ImageRefFor(build.ArtifactName(step.plan.ImageArtifactName)); ok {
			// Prefer the image ref URL when available — JetBridge's
			// container runtime pulls images natively via the URL.
			// The artifact volume (if present) is still available as
			// a build input for steps that need the OCI content.
			imageSpec.ImageURL = imageRef
		} else if artifact != nil {
			imageSpec.ImageArtifact = artifact
		}

		//an image_resource
	} else if config.ImageResource != nil {
		imageSpec, err := delegate.FetchImage(
			ctx,
			*config.ImageResource,
			step.plan.ResourceTypes,
			step.plan.Privileged,
			step.plan.Tags,
			step.plan.CheckSkipInterval,
		)
		return imageSpec, err

		// a rootfs_uri
	} else if config.RootfsURI != "" {
		imageSpec.ImageURL = config.RootfsURI
	}

	return imageSpec, nil
}

func (step *TaskStep) containerInputs(logger lager.Logger, repository *build.Repository, config atc.TaskConfig, metadata db.ContainerMetadata) ([]runtime.Input, error) {
	var inputs []runtime.Input

	var missingRequiredInputs []string

	routes := make(map[string]string, len(step.plan.RunInputs))
	for _, route := range step.plan.RunInputs {
		if _, duplicate := routes[route.Input]; duplicate {
			return nil, atc.ErrInvalidRunInputs
		}
		routes[route.Input] = route.Name
	}
	for _, input := range config.Inputs {
		if name, named := routes[input.Name]; named {
			inputs = append(inputs, runtime.Input{RunInput: name, DestinationPath: artifactPath(metadata.WorkingDirectory, input.Name, input.Path)})
			continue
		}
		inputName := input.Name
		if sourceName, ok := step.plan.InputMapping[inputName]; ok {
			inputName = sourceName
		}

		artifact, fromCache, found := repository.ArtifactFor(build.ArtifactName(inputName))
		if !found {
			if !input.Optional {
				missingRequiredInputs = append(missingRequiredInputs, inputName)
			}
			continue
		}
		inputs = append(inputs, runtime.Input{
			Artifact:        artifact,
			DestinationPath: artifactPath(metadata.WorkingDirectory, input.Name, input.Path),
			FromCache:       fromCache,
		})
	}

	if len(missingRequiredInputs) > 0 {
		return nil, MissingInputsError{missingRequiredInputs}
	}

	return inputs, nil
}

func (step *TaskStep) containerSpec(logger lager.Logger, state RunState, imageSpec runtime.ImageSpec, config atc.TaskConfig, metadata db.ContainerMetadata) (runtime.ContainerSpec, error) {
	// The step's own env is what the web generates; the task's params travel
	// apart from it, so the runtime can keep them out of the pod spec.
	containerSpec := runtime.ContainerSpec{
		TeamID:            step.metadata.TeamID,
		TeamName:          step.metadata.TeamName,
		TaskCacheIdentity: step.metadata.TaskCacheIdentity,
		StepName:          step.plan.Name,

		ImageSpec: imageSpec,
		Env:       step.metadata.TaskEnv(),
		Params:    runtime.ParamsFrom(config.Params),
		Type:      metadata.Type,

		Dir:      metadata.WorkingDirectory,
		Hermetic: step.plan.Hermetic,
	}

	var err error
	containerSpec.Inputs, err = step.containerInputs(logger, state.ArtifactRepository(), config, metadata)
	if err != nil {
		return runtime.ContainerSpec{}, err
	}

	containerSpec.Caches = make([]string, len(config.Caches))
	for i, cache := range config.Caches {
		containerSpec.Caches[i] = cache.Path
	}

	containerSpec.ScratchPaths = make([]string, len(config.ScratchPaths))
	for i, scratch := range config.ScratchPaths {
		containerSpec.ScratchPaths[i] = scratch.Path
	}

	containerSpec.Outputs = make(runtime.OutputPaths, len(config.Outputs))
	for _, output := range config.Outputs {
		containerSpec.Outputs[output.Name] = ensureTrailingSlash(artifactPath(metadata.WorkingDirectory, output.Name, output.Path))
	}

	if config.Limits != nil {
		containerSpec.Limits.CPU = (*uint64)(config.Limits.CPU)
		containerSpec.Limits.Memory = (*uint64)(config.Limits.Memory)
		containerSpec.Limits.EphemeralStorage = (*uint64)(config.Limits.EphemeralStorage)
	}
	if config.Requests != nil {
		containerSpec.Limits.CPURequest = (*uint64)(config.Requests.CPU)
		containerSpec.Limits.MemoryRequest = (*uint64)(config.Requests.Memory)
		containerSpec.Limits.EphemeralStorageRequest = (*uint64)(config.Requests.EphemeralStorage)
	}

	return containerSpec, nil
}

// buildProcessIO constructs a ProcessIO with per-sidecar writers when sidecars
// are present. Sidecar writers emit Log events with the sidecar's own plan ID
// as origin, enabling the UI to show per-sidecar log streams.
func (step *TaskStep) buildProcessIO(delegate TaskDelegate, sidecars []atc.SidecarConfig) runtime.ProcessIO {
	pio := runtime.ProcessIO{
		Stdout: delegate.Stdout(),
		Stderr: delegate.Stderr(),
	}
	if len(sidecars) > 0 {
		pio.SidecarWriters = make(map[string]io.Writer, len(sidecars))
		for _, sc := range sidecars {
			pio.SidecarWriters[sc.Name] = delegate.SidecarWriter(sc.Name)
		}
	}
	return pio
}

// resolveSidecarImages points each sidecar's image_artifact at the image ref
// the build registered under that name, then pins every sidecar image to a
// digest when an image resolver is configured. It edits sidecars in place.
func (step *TaskStep) resolveSidecarImages(ctx context.Context, logger lager.Logger, state RunState, sidecars []atc.SidecarConfig) error {
	// Resolve sidecar image artifact references from the build repository
	for i, sc := range sidecars {
		if sc.ImageArtifact == "" {
			continue
		}
		imageRef, found := state.ArtifactRepository().ImageRefFor(build.ArtifactName(sc.ImageArtifact))
		if !found {
			return fmt.Errorf("sidecar %q: image_artifact %q not found in artifact repository", sc.Name, sc.ImageArtifact)
		}
		sidecars[i].Image = imageRef
		sidecars[i].ImageArtifact = "" // resolved
	}

	// Pin sidecar images to digests via OCI registry resolution (best-effort).
	// If resolution fails (e.g. auth not available for private registries),
	// fall through to the original tag-based reference and let the kubelet
	// pull it using pod-level imagePullSecrets.
	if step.imageResolver != nil {
		for i, sc := range sidecars {
			if sc.Image == "" || sc.ImageArtifact != "" {
				continue // skip artifact refs (already resolved) or empty
			}
			pinned, err := imageresolver.Pin(ctx, step.imageResolver, sc.Image)
			if err != nil {
				logger.Info("sidecar-image-resolve-skipped", lager.Data{
					"sidecar": sc.Name,
					"image":   sc.Image,
					"reason":  err.Error(),
				})
				continue
			}
			sidecars[i].Image = pinned
		}
	}

	return nil
}

// loadSidecars reads sidecar definition files from the build's artifacts
// and returns the parsed SidecarConfig entries. Each path follows the same
// "SOURCE/FILE" convention as the task config file.
func (step *TaskStep) loadSidecars(ctx context.Context, logger lager.Logger, repo *build.Repository) ([]atc.SidecarConfig, error) {
	if len(step.plan.Sidecars) == 0 {
		return nil, nil
	}

	var all []atc.SidecarConfig
	seen := make(map[string]bool)

	for _, src := range step.plan.Sidecars {
		if src.Config != nil {
			// Inline sidecar config — validate and add directly
			sc := *src.Config
			if err := sc.Validate(); err != nil {
				return nil, fmt.Errorf("inline sidecar: %w", err)
			}
			if atc.IsReservedContainerName(sc.Name) {
				return nil, fmt.Errorf("inline sidecar: reserved container name %q", sc.Name)
			}
			if seen[sc.Name] {
				return nil, fmt.Errorf("inline sidecar: duplicate sidecar name %q", sc.Name)
			}
			seen[sc.Name] = true
			all = append(all, sc)
			continue
		}

		sidecarPath := src.File
		segs := strings.SplitN(sidecarPath, "/", 2)
		if len(segs) != 2 {
			return nil, fmt.Errorf("sidecar path '%s' must be in the format SOURCE/FILE", sidecarPath)
		}

		sourceName := build.ArtifactName(segs[0])
		filePath := segs[1]

		artifact, _, found := repo.ArtifactFor(sourceName)
		if !found {
			return nil, fmt.Errorf("sidecar file '%s': unknown artifact source '%s'", sidecarPath, sourceName)
		}

		stream, err := step.streamer.StreamFile(lagerctx.NewContext(ctx, logger), artifact, filePath)
		if err != nil {
			return nil, fmt.Errorf("sidecar file '%s': %w", sidecarPath, err)
		}
		defer stream.Close()

		data, err := io.ReadAll(stream)
		if err != nil {
			return nil, fmt.Errorf("sidecar file '%s': %w", sidecarPath, err)
		}

		configs, err := atc.ParseSidecarConfigs(data)
		if err != nil {
			return nil, fmt.Errorf("sidecar file '%s': %w", sidecarPath, err)
		}

		for _, sc := range configs {
			if seen[sc.Name] {
				return nil, fmt.Errorf("sidecar file '%s': duplicate sidecar name %q", sidecarPath, sc.Name)
			}
			seen[sc.Name] = true
		}

		all = append(all, configs...)
	}

	return all, nil
}

func (step *TaskStep) workerSpec(config atc.TaskConfig) worker.Spec {
	return worker.Spec{
		TeamID: step.metadata.TeamID,
	}
}

func (step *TaskStep) registerOutputs(logger lager.Logger, repository *build.Repository, worker runtime.Worker, config atc.TaskConfig, volumeMounts []runtime.VolumeMount, metadata db.ContainerMetadata) {
	logger.Debug("registering-outputs", lager.Data{"outputs": config.Outputs})

	for _, output := range config.Outputs {
		outputName := output.Name
		if destinationName, ok := step.plan.OutputMapping[output.Name]; ok {
			outputName = destinationName
		}

		outputPath := artifactPath(metadata.WorkingDirectory, output.Name, output.Path)

		for _, mount := range volumeMounts {
			if filepath.Clean(mount.MountPath) != filepath.Clean(outputPath) {
				continue
			}
			// Wrap the container-mount volume as a DaemonSet-backed
			// Artifact reference before handing it to the repository.
			// Without this wrap, downstream consumers would exec into
			// the producing pod for StreamOut, which breaks once the
			// reaper deletes the pod.
			artifact := worker.ArtifactFromVolume(mount.Volume)
			repository.RegisterArtifact(build.ArtifactName(outputName), artifact, false)
		}
	}
}

func (step *TaskStep) registerCaches(ctx context.Context, repository *build.Repository, config atc.TaskConfig, volumeMounts []runtime.VolumeMount, metadata db.ContainerMetadata) error {
	logger := lagerctx.FromContext(ctx)
	for _, cacheConfig := range config.Caches {
		for _, volumeMount := range volumeMounts {
			mountPath := resolvePath(metadata.WorkingDirectory, cacheConfig.Path)
			if filepath.Clean(volumeMount.MountPath) == mountPath {
				logger.Debug("initializing-cache", lager.Data{
					"cache": cacheConfig.Path,
				})
				err := volumeMount.Volume.InitializeTaskCache(
					ctx,
					*step.metadata.TaskCacheIdentity,
					step.plan.Name,
					cacheConfig.Path,
					step.plan.Privileged,
				)
				if err != nil {
					return err
				}

				break
			}
		}
	}

	return nil
}

type ociRunConfig struct {
	Cmd        []string `json:"cmd"`
	EntryPoint []string `json:"entrypoint"`
}

// Try and use OCI image Entrypoint and/or CMD. This relies on the
// registry-image resource providing this information when it converts OCI
// images into our rootfs format.
func (step *TaskStep) getOciEntrypoint(ctx context.Context, imageSpec runtime.ImageSpec) (string, []string, error) {
	path := ""
	args := []string{}

	if imageSpec.ImageArtifact == nil {
		// there's no image artifact for Windows and Darwin tasks
		return path, args, nil
	}

	metadataStream, err := step.streamer.StreamFile(ctx, imageSpec.ImageArtifact, "metadata.json")
	if err != nil {
		if err == runtime.ErrFileNotFound {
			return path, args, FileNotFoundError{
				Name:     imageSpec.ImageArtifact.Handle(),
				FilePath: "metadata.json",
			}
		}
		return path, args, err
	}

	defer metadataStream.Close()

	imageMetadata, err := io.ReadAll(metadataStream)
	if err != nil {
		return path, args, err
	}

	imgCmd := ociRunConfig{}
	err = json.Unmarshal(imageMetadata, &imgCmd)
	if err != nil {
		return path, args, fmt.Errorf("error parsing metadata.json from rootfs: %s", err.Error())
	}

	if len(imgCmd.EntryPoint) >= 1 {
		path = imgCmd.EntryPoint[0]
	}

	if len(imgCmd.EntryPoint) > 1 {
		args = append(args, imgCmd.EntryPoint[1:]...)
	}

	if path == "" && len(imgCmd.Cmd) >= 1 {
		path = imgCmd.Cmd[0]
		if len(imgCmd.Cmd) > 1 {
			args = append(args, imgCmd.Cmd[1:]...)
		}
	} else {
		args = append(args, imgCmd.Cmd...)
	}

	return path, args, err
}

func artifactPath(workingDir string, name string, path string) string {
	subdir := path
	if path == "" {
		subdir = name
	}

	return resolvePath(workingDir, subdir)
}

func resolvePath(workingDir string, path string) string {
	if filepath.IsAbs(path) {
		return path
	}
	path = strings.ReplaceAll(path, "..", "")
	return filepath.Join(workingDir, path)
}

func ensureTrailingSlash(path string) string {
	if strings.HasSuffix(path, "/") {
		return path
	}
	return path + "/"
}
