package engine

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"path/filepath"
	"time"

	"github.com/concourse/concourse/atc"
	"github.com/concourse/concourse/atc/db"
	"github.com/concourse/concourse/atc/db/lock"
	"github.com/concourse/concourse/atc/exec"
	"github.com/concourse/concourse/atc/imageresolver"
	"github.com/concourse/concourse/atc/resource"
	"github.com/concourse/concourse/atc/worker"
)

type coreStepFactory struct {
	pool                  worker.Pool
	streamer              worker.Streamer
	lockFactory           lock.LockFactory
	teamFactory           db.TeamFactory
	buildFactory          db.BuildFactory
	resourceCacheFactory  db.ResourceCacheFactory
	resourceConfigFactory db.ResourceConfigFactory
	defaultLimits         atc.ContainerLimits
	defaultRequests       atc.ContainerLimits
	defaultCheckTimeout   time.Duration
	defaultGetTimeout     time.Duration
	defaultPutTimeout     time.Duration
	defaultTaskTimeout    time.Duration
	imageResolver         imageresolver.Resolver
	childRunAdmitter      exec.ChildRunAdmitter
	runTaskPreparer       exec.RunTaskPreparer
}

// CoreStepFactoryOption configures optional fields on coreStepFactory.
type CoreStepFactoryOption func(*coreStepFactory)

// WithCoreImageResolver sets the image resolver for sidecar digest pinning.
func WithCoreImageResolver(r imageresolver.Resolver) CoreStepFactoryOption {
	return func(f *coreStepFactory) {
		f.imageResolver = r
	}
}

// WithChildRunAdmitter supplies the port the run_pipeline step admits through.
// Only the composition root passes it, because only the composition root may
// name the implementation; see atc/atccmd/child_run_admitter.go.
func WithChildRunAdmitter(admitter exec.ChildRunAdmitter) CoreStepFactoryOption {
	return func(f *coreStepFactory) {
		f.childRunAdmitter = admitter
	}
}

func WithCoreRunTaskPreparer(p exec.RunTaskPreparer) CoreStepFactoryOption {
	return func(f *coreStepFactory) { f.runTaskPreparer = p }
}

func NewCoreStepFactory(
	pool worker.Pool,
	streamer worker.Streamer,
	lockFactory lock.LockFactory,
	teamFactory db.TeamFactory,
	buildFactory db.BuildFactory,
	resourceCacheFactory db.ResourceCacheFactory,
	resourceConfigFactory db.ResourceConfigFactory,
	defaultLimits atc.ContainerLimits,
	defaultRequests atc.ContainerLimits,
	defaultCheckTimeout time.Duration,
	defaultGetTimeout time.Duration,
	defaultPutTimeout time.Duration,
	defaultTaskTimeout time.Duration,
	opts ...CoreStepFactoryOption,
) CoreStepFactory {
	f := &coreStepFactory{
		pool:                  pool,
		streamer:              streamer,
		lockFactory:           lockFactory,
		teamFactory:           teamFactory,
		buildFactory:          buildFactory,
		resourceCacheFactory:  resourceCacheFactory,
		resourceConfigFactory: resourceConfigFactory,
		defaultLimits:         defaultLimits,
		defaultRequests:       defaultRequests,
		defaultCheckTimeout:   defaultCheckTimeout,
		defaultGetTimeout:     defaultGetTimeout,
		defaultPutTimeout:     defaultPutTimeout,
		defaultTaskTimeout:    defaultTaskTimeout,
	}
	for _, opt := range opts {
		opt(f)
	}
	return f
}

func (factory *coreStepFactory) GetStep(
	plan atc.Plan,
	stepMetadata exec.StepMetadata,
	containerMetadata db.ContainerMetadata,
	delegateFactory DelegateFactory,
) exec.Step {
	containerMetadata.WorkingDirectory = resource.ResourcesDir("get")

	getStep := exec.NewGetStep(
		plan.ID,
		*plan.Get,
		stepMetadata,
		containerMetadata,
		factory.lockFactory,
		factory.resourceCacheFactory,
		delegateFactory,
		factory.pool,
		factory.defaultGetTimeout,
	)

	return exec.LogError(factory.repeatInterrupted(getStep, db.ContainerTypeGet, plan.Get.NoRepeatOnNodeLoss, delegateFactory), delegateFactory)
}

// repeatInterrupted makes a task, a get or a put one that is run again in
// place when an interruption takes its pod
// (exec.RepeatInterruptedStep).
//
// It goes directly around the step and inside LogError, and so inside each
// attempt of `attempts:`. Inside LogError, because an interrupted run that is
// repeated is not an error of the build: the step logs a line and goes on, and
// only the error the step ends with is logged as one. Inside an attempt,
// because the repeats are a budget of their own: an attempt whose pod was
// lost and whose repeat then succeeded, failed or errored is one attempt with
// that one result, never an attempt spent on the interruption.
//
// off is the step's NoRepeatOnNodeLoss, set on the plan of a job that says
// `repeat_on_node_loss: false`: the step is then made so that an interruption
// ends it, and ends any step it runs inside itself. A build with no job (a
// one-off, a check) has no such plan and always repeats.
//
// Nothing of a Run's build is wrapped: its steps are exact executions, and
// one lost with its node keeps the outcome its node recorded, or stays
// unresolved, for the Run to repeat (ADR-0015, ADR-0018).
// The runtime refuses to repeat an exact execution as well
// (runtime.ErrNeverRepeated), for a Run's check, whose build names no run job.
func (factory *coreStepFactory) repeatInterrupted(step exec.Step, kind db.ContainerType, off bool, delegateFactory DelegateFactory) exec.Step {
	if off {
		return exec.WithoutInterruptionRepeats(step)
	}
	if delegateFactory.build != nil && delegateFactory.build.RunJobName() != "" {
		return step
	}
	return exec.RepeatInterrupted(step, string(kind), delegateFactory)
}

func (factory *coreStepFactory) PutStep(
	plan atc.Plan,
	stepMetadata exec.StepMetadata,
	containerMetadata db.ContainerMetadata,
	delegateFactory DelegateFactory,
) exec.Step {
	containerMetadata.WorkingDirectory = resource.ResourcesDir("put")

	putStep := exec.NewPutStep(
		plan.ID,
		*plan.Put,
		stepMetadata,
		containerMetadata,
		factory.pool,
		delegateFactory,
		factory.defaultPutTimeout,
	)

	return exec.LogError(factory.repeatInterrupted(putStep, db.ContainerTypePut, plan.Put.NoRepeatOnNodeLoss, delegateFactory), delegateFactory)
}

func (factory *coreStepFactory) CheckStep(
	plan atc.Plan,
	stepMetadata exec.StepMetadata,
	containerMetadata db.ContainerMetadata,
	delegateFactory DelegateFactory,
) exec.Step {
	containerMetadata.WorkingDirectory = resource.ResourcesDir("check")

	var checkOpts []exec.CheckStepOption
	if factory.imageResolver != nil {
		checkOpts = append(checkOpts, exec.WithCheckResolver(factory.imageResolver))
	}

	checkStep := exec.NewCheckStep(
		plan.ID,
		*plan.Check,
		stepMetadata,
		factory.resourceConfigFactory,
		containerMetadata,
		factory.pool,
		delegateFactory,
		factory.defaultCheckTimeout,
		checkOpts...,
	)

	// A check runs its own command again after an interruption
	// (exec.CheckStep), so it is not wrapped. In a Run's build it is told
	// not to.
	if delegateFactory.build != nil && delegateFactory.build.RunJobName() != "" {
		return exec.LogError(exec.WithoutInterruptionRepeats(checkStep), delegateFactory)
	}
	return exec.LogError(checkStep, delegateFactory)
}

func (factory *coreStepFactory) TaskStep(
	plan atc.Plan,
	stepMetadata exec.StepMetadata,
	containerMetadata db.ContainerMetadata,
	delegateFactory DelegateFactory,
) exec.Step {
	sum := sha256.Sum256([]byte(plan.Task.Name))
	containerMetadata.WorkingDirectory = filepath.Join("/tmp", "build", fmt.Sprintf("%x", sum[:4]))

	var taskOpts []exec.TaskStepOption
	if factory.runTaskPreparer != nil {
		taskOpts = append(taskOpts, exec.WithRunTaskPreparer(factory.runTaskPreparer))
	}
	if factory.imageResolver != nil {
		taskOpts = append(taskOpts, exec.WithImageResolver(factory.imageResolver))
	}

	taskStep := exec.NewTaskStep(
		plan.ID,
		*plan.Task,
		factory.defaultLimits,
		factory.defaultRequests,
		stepMetadata,
		containerMetadata,
		factory.pool,
		factory.streamer,
		delegateFactory,
		factory.defaultTaskTimeout,
		taskOpts...,
	)

	runTask := plan.Task.TaskID != "" || plan.Task.RunResult != nil || len(plan.Task.RunInputs) > 0
	if runTask {
		// A Run task is never run again in place, whatever build carries it.
		return exec.LogError(taskStep, delegateFactory)
	}
	return exec.LogError(factory.repeatInterrupted(taskStep, db.ContainerTypeTask, plan.Task.NoRepeatOnNodeLoss, delegateFactory), delegateFactory)
}

func (factory *coreStepFactory) SetPipelineStep(
	plan atc.Plan,
	stepMetadata exec.StepMetadata,
	delegateFactory DelegateFactory,
) exec.Step {
	spStep := exec.NewSetPipelineStep(
		plan.ID,
		*plan.SetPipeline,
		stepMetadata,
		delegateFactory,
		factory.teamFactory,
		factory.buildFactory,
		factory.streamer,
	)

	spStep = exec.LogError(spStep, delegateFactory)
	return spStep
}

func (factory *coreStepFactory) RunPipelineStep(
	plan atc.Plan,
	stepMetadata exec.StepMetadata,
	delegateFactory DelegateFactory,
) exec.Step {
	rpStep := exec.NewRunPipelineStep(
		plan.ID,
		*plan.RunPipeline,
		stepMetadata,
		delegateFactory,
		factory.admitterOrFallback(),
	)

	rpStep = exec.LogError(rpStep, delegateFactory)
	return rpStep
}

// admitterOrFallback is the admitter the run_pipeline step is built over, or
// a stand-in that refuses.
//
// The option is optional, and deliberately so: every test that builds a core
// factory, and the brine harness that builds one to drive real plans through
// the real engine, construct it without an admitter because they have no
// composition root to get one from. Handing those a nil interface would turn
// the first run_pipeline plan any of them ever carries into a nil dereference
// inside the step, which reports the wiring gap as a panic rather than as an
// errored step with a reason. So the fallback is a value, and it says what is
// actually wrong.
func (factory *coreStepFactory) admitterOrFallback() exec.ChildRunAdmitter {
	if factory.childRunAdmitter == nil {
		return unwiredChildRunAdmitter{}
	}

	return factory.childRunAdmitter
}

// unwiredChildRunAdmitter refuses every admission, observation and
// cancellation on a web node where the
// run_pipeline port was never supplied.
//
// Its error is deliberately a plain one, which runs.IsRefusal classifies as a
// fault, and that classification is the whole of the design here. A refusal is
// a fact about what the pipeline's author asked for -- the wrong team, no such
// template, a paused one -- and the author is the one who can act on it, which
// is why exec prints a refusal on the build's stderr and fails the step. A
// missing port is nothing of the kind: the config is fine, the same plan will
// admit a run the moment the web node is wired correctly, and the person who
// has to know is the operator, not whoever pushed the pipeline. So it travels
// the engine's error path, where LogError can see it and where it does not
// land in a build log that is world-readable on a public pipeline.
//
// unwired_child_run_admitter_test.go pins the classification, so the code and
// this comment cannot drift apart again.
type unwiredChildRunAdmitter struct{}

var errChildRunAdmitterUnwired = errors.New("run_pipeline is not wired on this web node")

func (unwiredChildRunAdmitter) AdmitChildRun(context.Context, exec.ChildRunRequest) (exec.ChildRun, error) {
	return exec.ChildRun{}, errChildRunAdmitterUnwired
}

func (unwiredChildRunAdmitter) ObserveChildRun(context.Context, exec.ChildRunObservation) (exec.ChildRunStatus, error) {
	return exec.ChildRunStatus{}, errChildRunAdmitterUnwired
}

func (unwiredChildRunAdmitter) CancelChildRun(context.Context, exec.ChildRunCancellation) error {
	return errChildRunAdmitterUnwired
}

func (factory *coreStepFactory) LoadVarStep(
	plan atc.Plan,
	stepMetadata exec.StepMetadata,
	delegateFactory DelegateFactory,
) exec.Step {
	loadVarStep := exec.NewLoadVarStep(
		plan.ID,
		*plan.LoadVar,
		stepMetadata,
		delegateFactory,
		factory.streamer,
	)

	loadVarStep = exec.LogError(loadVarStep, delegateFactory)
	return loadVarStep
}

func (factory *coreStepFactory) ArtifactInputStep(
	plan atc.Plan,
	build db.Build,
) exec.Step {
	return exec.NewArtifactInputStep(plan, build, factory.pool)
}

func (factory *coreStepFactory) ArtifactOutputStep(
	plan atc.Plan,
	build db.Build,
) exec.Step {
	return exec.NewArtifactOutputStep(plan, build, factory.pool)
}
