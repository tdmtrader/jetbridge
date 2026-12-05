package worker

import (
	"code.cloudfoundry.org/lager/v3"
	"github.com/concourse/concourse/atc/db"
	"github.com/concourse/concourse/atc/runtime"
	"github.com/concourse/concourse/atc/worker/jetbridge"
	"k8s.io/client-go/kubernetes"
)

type Factory interface {
	NewWorker(lager.Logger, db.Worker) runtime.Worker
}

type DefaultFactory struct {
	DB DB

	Streamer Streamer

	// K8sClientset is the Kubernetes client used to create K8s-backed workers.
	// If nil, K8s workers cannot be created.
	K8sClientset kubernetes.Interface
	// K8sConfig holds the Kubernetes runtime configuration. If nil, K8s
	// workers cannot be created.
	K8sConfig *jetbridge.Config
	// K8sExecutor is the web's exec transport, which the exec step runtime
	// runs every step through. Nil on a web on the job step runtime, which
	// holds none and runs every step as a step Job.
	K8sExecutor jetbridge.PodExecutor

	// K8sArtifactLocator tracks artifact → node mapping for DaemonSet mode
	// scheduling affinity. Shared across all workers and the reaper.
	K8sArtifactLocator *jetbridge.ArtifactLocator

	// K8sDaemonClient is the DaemonClient used for probing daemon pods for
	// cached resources. Shared across all workers.
	K8sDaemonClient *jetbridge.DaemonClient

	// K8sOutputControls resolves the output plane's control API for the node
	// an execution landed on. Nil unless the output plane is configured, and
	// nil is the ordinary path: a worker with no resolver hands every
	// container a nil one, and nothing in the exact-execution path is
	// reachable without an ExecutionControl on the spec.
	K8sOutputControls    jetbridge.OutputControlResolver
	K8sExecutionPreparer jetbridge.ExecutionPreparer

	// K8sStepPodBuilds is how a worker's containers find the build that owns
	// them, to resolve their step pod grant.
	K8sStepPodBuilds jetbridge.StepPodBuilds
	// K8sStepPodPipelines is how a check container finds its pipeline, for
	// check eligibility under --kubernetes-step-privilege=granted.
	K8sStepPodPipelines jetbridge.StepPodPipelines
	// K8sStepEnvelopes is the job step runtime's envelope store, shared with
	// the web's step envelope handler.
	K8sStepEnvelopes *jetbridge.StepEnvelopes
	// K8sStepJobListing is the process's memory of a Role that cannot list
	// step Jobs, shared by every worker it builds.
	K8sStepJobListing *jetbridge.StepJobListing
}

func (f DefaultFactory) NewWorker(logger lager.Logger, dbWorker db.Worker) runtime.Worker {
	return f.newK8sWorker(dbWorker)
}

func (f DefaultFactory) newK8sWorker(dbWorker db.Worker) *jetbridge.Worker {
	return jetbridge.NewWorker(dbWorker, f.K8sClientset, *f.K8sConfig, jetbridge.WorkerDeps{
		Executor:          f.K8sExecutor,
		VolumeRepo:        f.DB.VolumeRepo,
		ArtifactLocator:   f.K8sArtifactLocator,
		DaemonClient:      f.K8sDaemonClient,
		OutputControls:    f.K8sOutputControls,
		ExecutionPreparer: f.K8sExecutionPreparer,
		StepPodBuilds:     f.K8sStepPodBuilds,
		StepPodPipelines:  f.K8sStepPodPipelines,
		StepEnvelopes:     f.K8sStepEnvelopes,
		TaskCaches:        f.DB.TaskCacheFactory,
		StepJobListing:    f.K8sStepJobListing,
	})
}
