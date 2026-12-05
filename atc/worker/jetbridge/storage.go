package jetbridge

import (
	"context"

	"github.com/concourse/concourse/atc"
	"github.com/concourse/concourse/atc/db"
	"github.com/concourse/concourse/atc/runtime"
	corev1 "k8s.io/api/core/v1"
)

// StorageBackend encapsulates all storage-specific decisions for artifact
// lifecycle: how step volumes are created, how artifacts are fetched into
// containers, how outputs are recorded, and how scheduling affinity is
// determined.
//
// When nil, container orchestration falls back to emptyDir volumes with no
// init containers, no affinity, and no output recording. Only a test's worker
// has a nil backend: validateK8sRuntime (atc/atccmd/run_flags.go) refuses a
// web whose K8s runtime has no artifact daemon host path.
type StorageBackend interface {
	// StepVolume, BuildFetchInitContainers and BuildCleanupInitContainer are
	// given the name of the run's step directory under steps/: the
	// container's handle, or a repeat's own directory
	// (Container.stepDirectory).
	StepVolume(name, stepDirectory, subdir string) corev1.Volume

	// CaptureStepVolume is the volume for a capture-selected output.
	//
	// reservedDir is the capture's step directory, relative to the managed
	// steps root, derived from the capture key exactly as the daemon derives
	// it. It is a
	// separate method from StepVolume because it takes a different key: a step
	// volume is derived from a handle this runtime chose, and this one is
	// derived from nothing -- it repeats an answer. A backend that composed it
	// from a handle would put the producer's bytes back in the sibling
	// directory no hold protects, which is the defect this method exists to
	// close.
	CaptureStepVolume(name, reservedDir string) corev1.Volume
	// CacheVolume is the node directory of one task cache. taskCacheID is its
	// task_caches row, or 0 for none (stableCacheKey).
	CacheVolume(name string, identity atc.TaskCacheIdentity, stepName, cachePath string, taskCacheID int) corev1.Volume
	ArtifactStoreVolume(containerType db.ContainerType) *corev1.Volume
	BuildFetchInitContainers(stepDirectory string, inputs []runtime.Input, podVolumes []corev1.Volume, mainMounts []corev1.VolumeMount) ([]corev1.Container, error)
	BuildCleanupInitContainer(stepDirectory string, containerType db.ContainerType, reused bool) (*corev1.Container, error)
	BuildAffinity(inputs []runtime.Input, control *runtime.ExecutionControl) *corev1.Affinity
	// RecordOutputs files the outputs a run left in steps/<stepDirectory> on
	// nodeName, under the container handle the Reaper is later handed.
	RecordOutputs(ctx context.Context, handle, stepDirectory, nodeName string, volumes []*Volume, spec runtime.ContainerSpec)
	WrapVolumeForArtifact(key, handle, workerName string, dbVolume db.CreatedVolume) runtime.Volume
	WrapVolumeForLookup(ctx context.Context, key, handle, workerName string, dbVolume db.CreatedVolume) runtime.Volume

	// RegisterResourceCache registers a resource cache alias on the daemon,
	// mapping the cache key to the physical disk path of the get step output.
	// This makes the cache discoverable via HEAD /resource-caches/{key} on
	// subsequent runs.
	RegisterResourceCache(ctx context.Context, cacheKey, volumeHandle, nodeName string) error

	// FindResourceCache returns a volume bound to a daemon holding the cache,
	// or (nil, false).
	//
	// It never returns an error. Every failure — endpoint discovery, transport,
	// an unreachable daemon — is a miss, because the caller's next move is to
	// re-run the get step either way. The error is absent from the signature
	// so that no future caller can turn a cold cache into a red build.
	FindResourceCache(ctx context.Context, cacheKey, workerName string) (runtime.Volume, bool)
}

func emptyDirVolume(name string) corev1.Volume {
	return corev1.Volume{
		Name: name,
		VolumeSource: corev1.VolumeSource{
			EmptyDir: &corev1.EmptyDirVolumeSource{},
		},
	}
}
