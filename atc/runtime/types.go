package runtime

import (
	"context"
	"errors"
	"io"
	"sort"
	"strings"
	"time"

	"github.com/concourse/concourse/atc"
	"github.com/concourse/concourse/atc/compression"
	"github.com/concourse/concourse/atc/db"
	"github.com/concourse/concourse/hangar"
	"github.com/concourse/concourse/hangar/output"
	"go.opentelemetry.io/otel/propagation"
)

// ErrFileNotFound is returned when a file cannot be found in a volume.
var ErrFileNotFound = errors.New("file not found")

// InterruptionReason identifies a Kubernetes lifecycle event that destroyed
// an execution environment independently of the command it was running.
// Recovery policy is deliberately outside this runtime contract.
type InterruptionReason string

const (
	InterruptionPodDeleted InterruptionReason = "pod_deleted"
	InterruptionEvicted    InterruptionReason = "evicted"
	InterruptionNodeLost   InterruptionReason = "node_lost"
	InterruptionPreempted  InterruptionReason = "preempted"
)

// Interruption is what the runtime knows about an execution environment that
// was lost independently of the command it was running: why, which pod, on
// which node, and whether the command had started.
type Interruption struct {
	Reason InterruptionReason `json:"reason"`
	// Pod and Node name what was lost. Either may be empty when the runtime
	// never learned it (a pod that was never scheduled has no node).
	Pod  string `json:"pod,omitempty"`
	Node string `json:"node,omitempty"`
	// CommandStarted is false only when the runtime has evidence that nothing
	// of the step's command ran. A command that may have run is started: it
	// may have had effects, so only a policy that knows the step can decide
	// to run it again.
	CommandStarted bool `json:"command_started"`
}

// String states the interruption in one plain sentence for the build log.
func (i Interruption) String() string {
	pod := "the step's pod"
	if i.Pod != "" {
		pod += " " + i.Pod
	}
	node := func(preposition string) string {
		if i.Node == "" {
			return ""
		}
		return " " + preposition + " node " + i.Node
	}
	var what string
	switch i.Reason {
	case InterruptionPreempted:
		what = "it was preempted" + node("on")
	case InterruptionEvicted:
		what = "it was evicted" + node("from")
	case InterruptionNodeLost:
		what = "its node was lost"
		if i.Node != "" {
			what = "node " + i.Node + " was lost"
		}
	case InterruptionPodDeleted:
		what = "it was deleted" + node("on")
	default:
		what = "it was interrupted (" + string(i.Reason) + ")" + node("on")
	}
	started := "its command had not started"
	if i.CommandStarted {
		started = "its command had started"
	}
	return pod + " was lost: " + what + "; " + started
}

// InterruptionError is the typed cause of a step that ended because its
// execution environment was lost. It preserves the underlying Kubernetes
// observation for diagnostics. It says what happened, never what to do about
// it: IsRetryable reports only that nothing of the command ran.
type InterruptionError interface {
	error
	InterruptionReason() InterruptionReason
	Interruption() Interruption
	RetryableError
}

type interruptionError struct {
	interruption Interruption
	cause        error
}

func NewInterruptionError(interruption Interruption, cause error) InterruptionError {
	return &interruptionError{interruption: interruption, cause: cause}
}

// InterruptionOf reads the interruption out of an error chain.
func InterruptionOf(err error) (Interruption, bool) {
	var interruption InterruptionError
	if !errors.As(err, &interruption) {
		return Interruption{}, false
	}
	return interruption.Interruption(), true
}

func (e *interruptionError) Error() string {
	if e.cause == nil {
		return e.interruption.String()
	}
	return e.interruption.String() + " (" + e.cause.Error() + ")"
}

func (e *interruptionError) Unwrap() error { return e.cause }

func (e *interruptionError) InterruptionReason() InterruptionReason { return e.interruption.Reason }

func (e *interruptionError) Interruption() Interruption { return e.interruption }

func (e *interruptionError) IsRetryable() bool { return !e.interruption.CommandStarted }

// RetryableError is implemented by errors from runtime backends that represent
// transient failures (e.g. API server unavailable, rate limiting). Nothing
// reads it today: no step is retried on it.
type RetryableError interface {
	error
	IsRetryable() bool
}

// Worker represents an entity that aggregates Containers and Volumes, and
// provides a way to construct new/lookup existing Containers and Volumes.
// Depending on the runtime implementation, a Worker may be a single VM, or may
// be a Kubernetes/Nomad cluster, etc.
type Worker interface {
	// Name gives the name of the Worker. The Name is used to uniquely identify
	// a Worker, so no two Workers may share a Name.
	Name() string

	// FindOrCreateContainer looks for a Container specified by the provided
	// db.ContainerOwner, and if none exists, creates one. This also includes
	// finding/creating the associated Volumes and properly mounting them to
	// the Container.
	//
	// It can be thought of as declaratively saying "I want a container
	// matching these specifications" - and the Worker implementation will
	// "make it so", regardless of what Containers/Volumes already exist.
	FindOrCreateContainer(context.Context, db.ContainerOwner, db.ContainerMetadata, ContainerSpec, BuildStepDelegate) (Container, []VolumeMount, error)
	// CreateVolumeForArtifact creates a new empty Volume to be used as a
	// WorkerArtifact. This is used for uploading local inputs to a worker via
	// `fly execute -i ...`.
	CreateVolumeForArtifact(ctx context.Context, teamID int) (Volume, db.WorkerArtifact, error)

	// LookupContainer finds the Container on the Worker by its handle, if it
	// exists.
	LookupContainer(ctx context.Context, handle string) (Container, bool, error)
	// LookupVolume finds the Volume on the Worker by its handle, if it exists.
	LookupVolume(ctx context.Context, handle string) (Volume, bool, error)

	// SkipResourceCache returns true if resource caching should be bypassed
	// for this worker (e.g., when the artifact backend cannot serve cached
	// volumes). When false, the get step will check for cached resource
	// versions before running the resource's get script.
	SkipResourceCache() bool

	// RegisterResourceCache registers the given volume as a cached resource
	// on the artifact backend, so future get steps for the same resource
	// cache can skip the fetch. Implementations that do not support
	// daemon-based caching should return nil.
	//
	// Takes the cache rather than its id because the id names only a row.
	// Promoting a cache to storage that outlives the row needs its content
	// key, which only the cache itself carries.
	RegisterResourceCache(ctx context.Context, cache db.ResourceCache, volume Volume) error

	// FindDaemonResourceCache checks the artifact backend for an existing
	// cached resource. Returns a Volume with the
	// cache key as its handle (resolvable by the daemon's /resolve-batch
	// endpoint) and the node name where it was found. Returns (nil, false,
	// nil) when no cached version exists.
	FindDaemonResourceCache(ctx context.Context, cache db.ResourceCache) (Volume, bool, error)

	// ArtifactFromVolume wraps a step-local volume as an Artifact reference
	// suitable for registration in a build's artifact repository. The wrapped
	// reference must be safe to stream from after the producing container's
	// pod has been reaped — e.g. by resolving through a node-local artifact
	// cache rather than exec-ing into the producer pod.
	//
	// Producer steps (get / task / put) MUST call this before handing a
	// volume to build.Repository.RegisterArtifact. Implementations that
	// cannot decouple the artifact from the producer's process may return
	// the volume unchanged; in that case downstream reads remain coupled to
	// the producer pod's lifecycle.
	ArtifactFromVolume(vol Volume) Artifact
}

// Container represents an entity that can execute Processes. It need not
// represent a "true" container - e.g. a Container may represent a Kubernetes
// Pod, or a Nomad Job (or Task?), etc.
type Container interface {
	// Run starts a Process on the Container. If the executable (defined in
	// ProcessSpec) does not exist, an ExecutableNotFound error must be
	// returned.
	//
	// The passed in Context only applies to the request to start the Process,
	// so cancelling the Context should not cancel the Process. To cancel the
	// Process, use the Context passed into Process.Wait.
	Run(context.Context, ProcessSpec, ProcessIO) (Process, error)
	// Attach attempts to attach to an existing process by its ID. An error
	// indicates either the ID doesn't correspond to a running process, or that
	// something unexpected went wrong.
	//
	// The passed in Context only applies to the request to attach to the
	// Process, so cancelling the Context should not cancel the Process. To
	// cancel the Process, use the Context passed into Process.Wait.
	Attach(context.Context, string, ProcessIO) (Process, error)

	// Properties gives the key/value pairs that were ascribed to the
	// Container, either via SetProperty() or at creation time.
	Properties() (map[string]string, error)
	// SetProperty adds a new key/value pair to the Container's Properties.
	SetProperty(name string, value string) error

	// InterceptRefusal is why the runtime takes no intercept into this
	// Container, an InterceptRefusedError, or nil when it takes one. It is
	// the runtime's configuration speaking, so it is known without starting
	// anything, and a caller serving an intercept asks it before it opens a
	// session. Run on a Container found for an intercept refuses the same way.
	// An error of any other type means the runtime could not tell.
	InterceptRefusal() error

	DBContainer() db.CreatedContainer
}

// AttachOrRun attaches to the Process named by the spec's ID, and starts it
// when no such Process is there to attach to.
func AttachOrRun(ctx context.Context, container Container, spec ProcessSpec, io ProcessIO) (Process, error) {
	process, err := container.Attach(ctx, spec.ID, io)
	if err == nil {
		return process, nil
	}

	return container.Run(ctx, spec, io)
}

// ContainerSpec defines how to construct a container.
type ContainerSpec struct {
	// RunTaskID is populated only by retained Run task preparation.
	RunTaskID string
	// TeamID identifies the team to which the Container belongs.
	TeamID int
	// TeamName is the name of the team to which the Container belongs.
	TeamName string
	// TaskCacheIdentity identifies the task cache scope when this container
	// belongs to a job build. It is absent for checks and one-off builds.
	TaskCacheIdentity *atc.TaskCacheIdentity
	// StepName is the name of the task step, used for identifying task caches.
	// If the Container is not for a task step, this may be left empty.
	StepName string

	// ImageSpec defines where the container image should come from.
	ImageSpec ImageSpec
	// Env is a list of environment variables (of the form "NAME=VALUE") to use
	// for running Processes. These are in addition to, but take precedence
	// over, those defined in the container image's metdata file.
	Env []string
	// Params are a task's params, in name order: environment variables whose
	// values come from the task's config, and so may hold whatever a
	// credential manager or a var resolved. They are set after Env, so a
	// param of the same name wins, and only a task step has any. Env holds
	// only the values the web itself generates; a runtime that keeps the two
	// apart can store Params where a reader of the container's spec does not
	// see them.
	Params []Param
	// Type is the type of step the Container is for (e.g. task, get, etc.).
	Type db.ContainerType
	// StepResourceType is, for a check, get or put, the resource type the
	// step's plan runs: the type whose image the container runs. The engine
	// sets it from the plan; JetBridge's check eligibility owns a check pod
	// by it.
	StepResourceType string

	// Dir is the working directory for processes run in the container. Must be
	// an absolute path.
	Dir string

	// Inputs defines the inputs to provide to the container. The Artifact
	// pointed to in these inputs may be on another worker, in which case they
	// must be streamed.
	Inputs []Input

	// Caches is a list of container paths to cache after execution and
	// re-mount to the volume. If the cached volume doesn't yet exist, an empty
	// volume should be mounted.
	//
	// Paths may be relative (to Dir) or absolute.
	Caches []string

	// ScratchPaths is a list of container paths that receive ephemeral
	// emptyDir volumes. Unlike Caches, scratch paths are never saved,
	// restored, or exported — they exist only for the lifetime of the pod.
	//
	// Paths may be relative (to Dir) or absolute.
	ScratchPaths []string

	// Outputs defines a mapping of output names to paths within the container
	// for which volumes should be created and mounted.
	Outputs OutputPaths

	// ExecutionControl is the optional envelope that opts this execution into
	// exact control, and through it into the optional durable-output-capture
	// extension. Nil is the ordinary path and stays byte-identical: a runtime
	// that sees nil builds exactly the pod it built before this field existed.
	ExecutionControl *ExecutionControl

	// Limits specifies resource limits to be set on the container.
	Limits ContainerLimits

	// CertsBindMount indicates whether or not to mount the worker's Certs
	// volume onto the container.
	CertsBindMount bool

	// Hermetic indicates whether or not the container has external network access.
	Hermetic bool

	// Sidecars defines service containers to run alongside the main container.
	Sidecars []atc.SidecarConfig

	// Repeat is set when the step is being run again in place after an
	// interruption (repeat.go). Nil for a step's first run.
	Repeat *Repeat
}

// Param is one of a task's params: the environment variable Name set to Value.
type Param struct {
	Name  string
	Value string
}

// ParamsFrom is a task's params in name order.
func ParamsFrom(env atc.TaskEnv) []Param {
	if len(env) == 0 {
		return nil
	}
	params := make([]Param, 0, len(env))
	for name, value := range env {
		params = append(params, Param{Name: name, Value: value})
	}
	sort.Slice(params, func(i, j int) bool { return params[i].Name < params[j].Name })
	return params
}

type BuildStepDelegate interface {
	BuildStartTime() time.Time
}

// ContainerSpec must implement propagation.TextMapCarrier so that it can be
// used to pass tracing metadata to the containers via env vars (specifically,
// the TRACEPARENT var)
var _ propagation.TextMapCarrier = new(ContainerSpec)

func (cs *ContainerSpec) Get(key string) string {
	for _, env := range cs.Env {
		assignment := strings.SplitN(env, "=", 2)
		if assignment[0] == strings.ToUpper(key) {
			return assignment[1]
		}
	}
	return ""
}

func (cs *ContainerSpec) Set(key string, value string) {
	varName := strings.ToUpper(key)
	envVar := varName + "=" + value
	for i, env := range cs.Env {
		if strings.SplitN(env, "=", 2)[0] == varName {
			cs.Env[i] = envVar
			return
		}
	}
	cs.Env = append(cs.Env, envVar)
}

// Keys returns all environment variable names, implementing
// propagation.TextMapCarrier for OpenTelemetry trace context injection.
func (cs *ContainerSpec) Keys() []string {
	keys := make([]string, len(cs.Env))
	for i, env := range cs.Env {
		keys[i] = strings.ToLower(strings.SplitN(env, "=", 2)[0])
	}
	return keys
}

// ProcessSpec defines how a process should be run in the Container.
type ProcessSpec struct {
	// ID is optional - if set, the process can be Attach'd to using this ID.
	// If unset, an ID will be generated, and can be retrieved using
	// Process.ID().
	ID string

	// Path is the executable to run (i.e. $0)
	Path string
	// Args is the list of command-line arguments to provide to the executable
	// (i.e. $1-$x)
	Args []string
	// Env is a list of environment variables (of the form "NAME=VALUE") to
	// provide to the running process. These are in addition to, but take
	// precedence over, those set in ContainerSpec.Env.
	Env []string
	// Dir is the working directory in which to run the process. This takes
	// precedence over ContainerSpec.Dir.
	Dir string
	// User is the username to run the process as. If unset, defaults to the
	// user specified by the container image's metadata.
	User string
	// TTY defines the TTY allocated to the process.
	TTY *TTYSpec
}

// TTYSpec defines the TTY allocated to a Process. It may be set when starting
// the Process via the ProcessSpec, or at runtime using Process.SetTTY().
type TTYSpec struct {
	WindowSize WindowSize
}

// WindowSize represents the size of the TTY allocated to the Process, measured
// in characters.
type WindowSize struct {
	Columns uint16
	Rows    uint16
}

type ProcessIO struct {
	Stdin  io.Reader
	Stdout io.Writer
	Stderr io.Writer

	// SidecarWriters maps sidecar container names to their dedicated log
	// writers, one per declared sidecar. Sidecar logs go nowhere else: a
	// step with a Stdout and a declared sidecar missing here is refused.
	// A writer that is an io.Closer is closed once its sidecar's log stream
	// ends.
	SidecarWriters map[string]io.Writer
}

// Process represents a running process in a Container. Containers may have
// multiple Processes running simultaneously, but typically just have one (task
// script, resource script, etc.). Hijacking is run as a separate Process.
type Process interface {
	// ID gives an identifier for the process that can be used in Container.Attach().
	ID() string
	// Wait waits for the process to exit and returns the result. A failed
	// script does not return an error - only a non-zero ExitStatus in the
	// ProcessResult.
	Wait(context.Context) (ProcessResult, error)
	// SetTTY updates the TTY of the Process dynamically, e.g. to resize the
	// terminal.
	SetTTY(tty TTYSpec) error
}

// ProcessResult is the result of executing a Process.
type ProcessResult struct {
	ExitStatus int
}

// Input represents a Volume (typically from a build artifact) to mount to the
// container.
type Input struct {
	// RunInput names a retained Run binding selected by the owning task's
	// declaration. It must receive managed read authority before pod creation.
	RunInput string
	// Artifact is the artifact to mount. This artifact may need to be
	// streamed (if it is not a Volume on the target worker).
	Artifact Artifact
	// HangarTree is the exact tree a Run input binds. Exactly one of Artifact
	// and HangarTree is set.
	HangarTree *hangar.TreeRef
	// HangarRead is the managed read the web admitted for this pod: the
	// transient lease under which the output plane materializes HangarTree.
	// A HangarTree input always carries it, and its Ref equals *HangarTree.
	// It never contains a provider credential and is not retained with the
	// Run definition.
	HangarRead *output.ManagedReadRequest
	// DestinationPath is the path in the container to mount the input.
	//
	// May be absolute or relative to ContainerSpec.Dir.
	DestinationPath string
	// FromCache indicates if the artifact is found from cache or not.
	// If an artifact is found from cache, then if it should not be considered
	// by volume-locality strategy.
	FromCache bool
}

// OutputPaths is a mapping from output name to its path in the container.
type OutputPaths map[string]string

// ImageSpec defines where the container image should come from. For
// containerized platforms, only one of ImageVolume, ImageURL, or ResourceType
// must be set. For non-containerized platforms, each of those fields should be
// left empty.
type ImageSpec struct {
	// ImageArtifact is the Artifact whose contents are the container image.
	ImageArtifact Artifact
	// ImageURL points to a path on the worker to use as the rootfs. This
	// corresponds with `task.rootfs_uri`:
	// https://concourse-ci.org/tasks.html#schema.task.rootfs_uri
	ImageURL string
	// ResourceType is the name of the base resource type to use for the image.
	ResourceType string

	// FetchedImageType, when set, names the resource type whose get produced
	// ImageArtifact: an image fetched through a type other than registry-image,
	// so a rootfs artifact and no registry reference. ResourceType then holds
	// the name of the custom type that image is for, so that an operator's
	// base resource type mapping can name a runnable image for it; with no
	// ResourceType (a task's image_resource) nothing may map it. A runtime
	// that runs only registry images refuses such a spec unless a mapping
	// names an image, instead of pulling the type's name as an image.
	FetchedImageType string

	// Privileged indicates whether the container should be privileged. The
	// precise meaning of "privileged" is runtime specific.
	Privileged bool
}

// ContainerLimits defines resource limits for a Container.
type ContainerLimits struct {
	// CPU defines the CPU limit for all Processes run in the Container,
	// measured in shares. Unset means no limit.
	CPU *uint64
	// Memory defines the memory limit for all Processes run in the Container,
	// measured in bytes. Unset means no limit.
	Memory *uint64
	// EphemeralStorage defines the ephemeral-storage limit in bytes.
	EphemeralStorage *uint64

	// CPURequest defines the CPU request (in shares), independent from limits.
	// When set alongside CPU (limit), enables Burstable QoS.
	CPURequest *uint64
	// MemoryRequest defines the memory request (in bytes), independent from limits.
	// When set alongside Memory (limit), enables Burstable QoS.
	MemoryRequest *uint64
	// EphemeralStorageRequest defines the ephemeral-storage request in bytes.
	EphemeralStorageRequest *uint64
}

// Artifact represents an output from a step that can be used as an input to
// other steps.
type Artifact interface {
	// StreamOut converts the contents of the Artifact under path to a compressed
	// tar stream. The result of StreamOut can be passed in to StreamIn for
	// another Artifact.
	//
	// path is a relative path - "." indicates using the root of the Artifact.
	StreamOut(ctx context.Context, path string, compression compression.Compression) (io.ReadCloser, error)

	// Handle gives the globally unique ID of the Volume.
	Handle() string

	// Source gives the original source of the artifact e.g. worker name
	Source() string
}

// Volume represents a data volume that can be mounted to a Container.
type Volume interface {
	Artifact

	// StreamIn accepts a compressed tar stream and populates the contents of
	// the Volume with the contents under path. This tar stream can be the
	// result of a StreamOut call for another Volume.
	//
	// path is a relative path - "." indicates using the root of the Volume.
	StreamIn(ctx context.Context, path string, compression compression.Compression, limitInMB float64, reader io.Reader) error

	// InitializeResourceCache is called upon a successful run of the get step
	// to register this Volume as a resource cache.
	InitializeResourceCache(ctx context.Context, urc db.ResourceCache) (*db.UsedWorkerResourceCache, error)

	// InitializeStreamedResourceCache is called when an external resource
	// cache volume is streamed locally to register this volume as a resource
	// cache.
	InitializeStreamedResourceCache(ctx context.Context, urc db.ResourceCache, sourceWorkerResourceCacheID int) (*db.UsedWorkerResourceCache, error)

	// InitializeTaskCache is called upon a successful run of the task step to
	// register this Volume as a task cache.
	InitializeTaskCache(ctx context.Context, identity atc.TaskCacheIdentity, stepName string, path string, privileged bool) error

	DBVolume() db.CreatedVolume
}

// PersistableVolume is a Volume that has no volume row until something outside
// the build has to address it by one. On JetBridge a step output is held by the
// node's artifact daemon under its artifact key, and DBVolume is nil. A
// download (`fly execute -o`) finds an artifact through its volume row, so the
// artifact output step asks the volume for one.
type PersistableVolume interface {
	Volume

	// PersistVolume returns the created volume row for this volume's handle,
	// owned by teamID on the volume's own worker, creating it if there is none.
	// Calling it again returns the same row.
	PersistVolume(teamID int) (db.CreatedVolume, error)
}

// VolumeMount defines a Volume mounted at a particular path in a Container.
type VolumeMount struct {
	// Volume is the mounted Volume.
	Volume Volume
	// MountPath is the absolute path in the Container at which the Volume is
	// mounted.
	MountPath string
}
