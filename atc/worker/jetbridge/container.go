package jetbridge

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"code.cloudfoundry.org/lager/v3"
	"code.cloudfoundry.org/lager/v3/lagerctx"
	"github.com/concourse/concourse/atc"
	"github.com/concourse/concourse/atc/db"
	"github.com/concourse/concourse/atc/imageresolver"
	"github.com/concourse/concourse/atc/metric"
	"github.com/concourse/concourse/atc/runtime"
	"github.com/concourse/concourse/hangar/executioncontrol"
	"github.com/concourse/concourse/tracing"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/validation"
	"k8s.io/client-go/kubernetes"
)

const (
	exitStatusPropertyName      = "concourse:exit-status"
	resourceResultPropertyName  = "concourse:resource-result"
	mainContainerName           = "main"
	exitStatusAnnotationKey     = "concourse.ci/exit-status"
	buildIDLabelKey             = "concourse.ci/build-id"
	resourceResultAnnotationKey = "concourse.ci/resource-result"
)

// persistableAnnotations maps container property keys to pod annotation keys
// for properties that should survive web restarts.
var persistableAnnotations = map[string]string{
	exitStatusPropertyName:     exitStatusAnnotationKey,
	resourceResultPropertyName: resourceResultAnnotationKey,
}

// Compile-time check that Container satisfies runtime.Container.
var _ runtime.Container = (*Container)(nil)

// Container implements runtime.Container backed by a Kubernetes Pod.
// The Pod is created lazily when Run() is called, since the command
// (ProcessSpec) isn't known at FindOrCreateContainer time.
type Container struct {
	recordWitness func(context.Context, executioncontrol.Acknowledgement) error
	checkStart    func(context.Context) error
	// relocate moves the execution to another node when its pod was never
	// bound (process_relocation.go). Nil for a container no Run admitted.
	relocate        func(context.Context, []string) (runtime.ContainerSpec, error)
	handle          string
	podName         string
	metadata        db.ContainerMetadata
	containerSpec   runtime.ContainerSpec
	dbContainer     db.CreatedContainer
	clientset       kubernetes.Interface
	config          Config
	workerName      string
	mu              sync.RWMutex
	properties      map[string]string
	loadAnnotations sync.Once
	executor        PodExecutor
	volumes         []*Volume
	storageBackend  StorageBackend
	// lookedUp is true when the Container was built by LookupContainer
	// (fly hijack/intercept). Such a Container has no ContainerSpec -- it can
	// only attach to a pod some step already created, never build one, and
	// its Run first asks InterceptRefusal whether it may attach at all.
	lookedUp bool
	// reused is true when FindOrCreateContainer found an existing container
	// in the DB (crash-recovery path). In DaemonSet mode this means the
	// hostPath directory may contain stale data and needs cleanup.
	reused bool

	// outputControls reaches the output plane on whichever node this
	// container's Pod lands on. Nil on every deployment with no output plane,
	// and nil is the ordinary path rather than a degraded one.
	outputControls OutputControlResolver

	// captureClass reads what the source ledger says about this container's
	// step directory, for the two operations a held marker refuses:
	// hijacking a looked-up container and replacing a terminal pause Pod.
	captureClass captureClassifier

	// identities resolves the ServiceAccount this container's pods run as,
	// from the build its metadata names and nothing else.
	identities stepPodIdentities

	// jobPodName is the Job's pod under the job step runtime, once found
	// (step_job.go). podName names the Job there.
	jobPodName string
	// jobUID is the step Job's UID once known; its pod carries it as a label.
	jobUID types.UID
	// envelopes is where the job step runtime registers a step's envelope
	// for its pod to fetch. Nil on the exec runtime.
	envelopes *StepEnvelopes
	// stepJobListing is the process's memory of a Role that cannot list step
	// Jobs (runtime_switch.go). Nil asks every time.
	stepJobListing *StepJobListing

	// excludedNodes are the nodes a repeat's pod is kept off: the nodes that
	// took the step's earlier runs (prepareRepeat). Empty for a first run.
	excludedNodes []string

	// stepDir names the step directory of a repeat, of a run that may not be
	// the step's first (nameLaterRunDirectory), or of a pod this container
	// found and follows; empty for a first run, whose step directory is
	// named by the handle (stepDirectory).
	stepDirMu sync.RWMutex
	stepDir   string

	// madeRun is set once this container has made a Job or a pod: one it
	// makes after that is not the step's first (mayHaveRunBefore).
	madeRun atomic.Bool
	// foundRepeat is the highest repeat number a Job or pod of this step
	// carried when this container found it (noteRunFound).
	foundRepeat atomic.Int32

	// taskCacheIDs is the task_caches row of each of containerSpec.Caches, in
	// order, as the worker found or made it (Worker.taskCacheIDs). Empty when
	// the worker has no task cache factory or the step has no task cache
	// identity; its cache directories are then keyed without a row.
	taskCacheIDs []int
}

// taskCacheID is the task_caches row of the i'th cache, or 0 for none.
func (c *Container) taskCacheID(i int) int {
	if i < len(c.taskCacheIDs) {
		return c.taskCacheIDs[i]
	}
	return 0
}

// ContainerWiring is what a Container was built with: the collaborators its
// worker handed it. It exists so the wiring can be asserted end to end, from
// the pool's worker factory to a created container, rather than inferred from
// a startup validation or a worker field nothing reads.
type ContainerWiring struct {
	Executor        PodExecutor
	ArtifactLocator *ArtifactLocator
	DaemonClient    *DaemonClient
	OutputControls  OutputControlResolver
	// StartChecked is true when an ExecutionPreparer admits this container's
	// command before it starts.
	StartChecked bool
}

// Wiring reports the collaborators this container holds.
func (c *Container) Wiring() ContainerWiring {
	wiring := ContainerWiring{
		Executor:       c.executor,
		OutputControls: c.outputControls,
		StartChecked:   c.checkStart != nil,
	}
	if daemonSet, ok := c.storageBackend.(*DaemonSetBackend); ok {
		wiring.ArtifactLocator = daemonSet.artifactLocator
		wiring.DaemonClient = daemonSet.daemonClient
	}
	return wiring
}

func newContainer(
	handle string,
	metadata db.ContainerMetadata,
	containerSpec runtime.ContainerSpec,
	dbContainer db.CreatedContainer,
	clientset kubernetes.Interface,
	config Config,
	workerName string,
	executor PodExecutor,
	volumes []*Volume,
	storageBackend StorageBackend,
	identities stepPodIdentities,
	reused bool,
	lookedUp bool,
) *Container {
	// The ledger classifier, wired HERE and nowhere else.
	//
	// It was never assigned in production before this pass, which made
	// refuseIfCaptureHeld a no-op on every path: pause pod recreation and
	// hijack over a capture-held source were refused only in tests that
	// supplied the collaborator themselves. It is nil when there is no output
	// plane and when there is no storage backend, and both nils are correct:
	// the guard fails CLOSED on an unreadable ledger, so a worker with no
	// daemon to ask must not be given something to ask.
	var classifier captureClassifier
	if config.OutputPlaneEnabled && storageBackend != nil {
		if daemonSet, ok := storageBackend.(*DaemonSetBackend); ok {
			classifier = daemonSet
		}
	}

	return &Container{
		handle:         handle,
		captureClass:   classifier,
		podName:        GeneratePodName(metadata, handle),
		metadata:       metadata,
		containerSpec:  containerSpec,
		dbContainer:    dbContainer,
		clientset:      clientset,
		config:         config,
		workerName:     workerName,
		properties:     make(map[string]string),
		executor:       executor,
		volumes:        volumes,
		storageBackend: storageBackend,
		identities:     identities,
		lookedUp:       lookedUp,
		reused:         reused,
	}
}

// InterceptRefusal is why this worker's configuration takes no intercept into
// a container, or nil when it takes one. It is the one place that decides it,
// and it reads only the configuration, never the pod: under the job step
// runtime no intercept is exec'd into a step's pod, whichever runtime made the
// pod (a step Job's, or a pause pod left from before a switch to job). The
// operator debugs with kubectl exec instead.
func (c *Container) InterceptRefusal() error {
	if c.config.StepRuntime == StepRuntimeJob {
		return runtime.InterceptRefusedError{Message: fmt.Sprintf(
			"intercept refused for container %[1]q: this web runs steps under the job step runtime "+
				"(--kubernetes-step-runtime=job), which starts no process in a step's pod for an intercept.\n"+
				"To debug the step, exec into its pod under your own Kubernetes permissions while the pod is still there:\n"+
				"  kubectl -n %[2]s get pods -l %[3]s=%[1]s\n"+
				"  kubectl -n %[2]s exec -it <pod> -c %[4]s -- sh",
			c.handle, c.config.Namespace, handleLabelKey, mainContainerName)}
	}
	if c.executor == nil {
		return runtime.InterceptRefusedError{Message: fmt.Sprintf(
			"container %q cannot be intercepted: worker %q has no exec transport configured", c.handle, c.workerName)}
	}
	return nil
}

func (c *Container) Run(ctx context.Context, spec runtime.ProcessSpec, io runtime.ProcessIO) (_ runtime.Process, retErr error) {
	// An interruption leaves carrying the way to show the run dead (lostRun).
	defer func() { retErr = c.lostRun(retErr) }()

	if c.lookedUp {
		if err := c.InterceptRefusal(); err != nil {
			return nil, err
		}
	}
	if c.checkStart != nil {
		if err := c.checkStart(ctx); err != nil {
			return nil, err
		}
	}
	if err := c.reservedRunParam(); err != nil {
		return nil, err
	}
	logger := lagerctx.FromContext(ctx).Session("container-run", lager.Data{
		"handle": c.handle,
	})

	if _, ignoredName, err := runAsUser(spec.User); err != nil {
		return nil, err
	} else if ignoredName {
		// Lager has no warning level. Keep the warning explicit in both
		// the event name and structured data, before either runtime branches.
		logger.Info("warning-ignored-task-user", lager.Data{
			"severity": "warning",
			"user":     spec.User,
			"reason":   "Kubernetes runAsUser takes only a numeric uid, so the step runs as its image's USER",
		})
		// The pipeline author reads the build log, not the web log.
		if io.Stderr != nil {
			fmt.Fprintf(io.Stderr, "run.user %q is not a numeric uid and was ignored; the image's user is kept\n", spec.User)
		}
	}

	execMode := c.executor != nil
	ctx, span := tracing.StartSpan(ctx, "k8s.container.run", tracing.Attrs{
		"handle":    c.handle,
		"image":     imageresolver.Image(c.containerSpec.ImageSpec.ImageURL, c.containerSpec.ImageSpec.ResourceType, c.config.ResourceTypeImages),
		"type":      string(c.containerSpec.Type),
		"namespace": c.config.Namespace,
		"exec-mode": fmt.Sprintf("%t", execMode),
		"build_id":  strconv.Itoa(c.metadata.BuildID),
		"pod_name":  c.podName,
	})
	var err error
	defer func() { tracing.End(span, err) }()

	processID := c.handle
	if spec.ID != "" {
		processID = spec.ID
	}

	// The job step runtime: one suspended Job per step, the command in its
	// pod spec, nothing exec'd (step_job.go).
	if c.jobRuntime() {
		return c.runAsJob(ctx, spec, io)
	}

	// A step Job of this step's name was made by a web on the job step
	// runtime, and is not this web's to run beside (runtime_switch.go). A
	// looked-up container makes no pod, so it has nothing to refuse.
	if !c.lookedUp {
		var finished runtime.Process
		if finished, err = c.jobRuntimeStep(ctx, processID, io); finished != nil || err != nil {
			return finished, err
		}
	}

	// Exec mode: use a pause Pod and exec the real command via SPDY.
	// If the pod already exists and is Running (e.g. fly hijack or
	// repeated check on the same container handle), reuse it. If the
	// pod exists but is in a terminal state (Succeeded/Failed — e.g.
	// the pause pod's sleep expired or it was evicted), delete it and
	// create a fresh one. Otherwise create a new pause pod.
	if execMode {
		podName := c.podName
		existingPod, getErr := c.clientset.CoreV1().Pods(c.config.Namespace).Get(ctx, podName, metav1.GetOptions{})
		// Only a pod the API says is not there is made. A read that failed
		// for any other reason says nothing of the pod: taken for a pod that
		// is gone, a healthy pause pod would be listed as an earlier run's
		// and reported lost, a pause pod would be made over it, and a params
		// Secret would be replaced under its main container before it
		// starts. The error is the step's, and a transient one is tried
		// again.
		if getErr != nil && !apierrors.IsNotFound(getErr) {
			err = wrapIfTransient(fmt.Errorf("reading the step's pod %q: %w", podName, getErr))
			return nil, err
		}
		needsCreate := getErr != nil // the pod does not exist
		if getErr == nil && !c.lookedUp && !podTerminal(existingPod) {
			// A live pod this Run reuses may be a repeat's, made by a web
			// before this one: its step directory is the step's, and its
			// number is that run's (never a check's: noteRunFound).
			c.followStepDirectory(existingPod.Annotations)
			c.noteRunFound(existingPod.Labels)
		}

		// A looked-up Container (fly hijack/intercept) carries no
		// ContainerSpec, so it must never fabricate or replace a pod:
		// building from the empty spec fails with a misleading "empty image
		// for resource type (unknown)" error, and replacing a completed pod
		// would destroy the exit-status annotation a restarted web needs to
		// resume the step. Say plainly that there is nothing to intercept.
		if c.lookedUp {
			if needsCreate {
				return nil, fmt.Errorf("container %q has no pod to intercept: pod %q does not exist", c.handle, c.podName)
			}
			if existingPod.Status.Phase == corev1.PodSucceeded || existingPod.Status.Phase == corev1.PodFailed {
				return nil, fmt.Errorf("container %q has no pod to intercept: pod %q already exited (%s)", c.handle, c.podName, existingPod.Status.Phase)
			}
			// A hijack is a new writer over the step's tree, and the ATC has
			// no execution identity for a looked-up container -- so it cannot
			// take a ticket on that writer's behalf. A capture-enabled task
			// loses post-completion hijack; this is
			// where that loss is spelled, as a refusal that names itself
			// rather than a session that races the capture.
			if err := c.refuseIfCaptureHeld(ctx, "intercepting this container"); err != nil {
				return nil, err
			}
		}

		// A Run task's pause Pod whose step finished (pause_pod_finish.go)
		// carries its exit status beside the owed end. Attach answers from it
		// whatever the Pod's phase; Run is reached as well when Attach's read
		// of the Pod failed, and answers the same. A terminal one is not
		// replaced with a new Pod over its step directory, and one whose end
		// is still in flight is not handed to a new Wait, which would watch
		// it end and replace it then. Nothing is exec'd into the Pod, so this
		// comes before the live Pod's identity is judged.
		if getErr == nil && !c.lookedUp && finishedPausePod(existingPod) {
			process, recoverErr := recoverExecProcess(podName, processID, existingPod)
			if recoverErr == nil {
				return process, nil
			}
		}

		// A pause pod that is being deleted, or one an interruption ended
		// with no exit recorded, is an earlier run of the step that this one
		// has no repeat for (earlier_run.go). The command is not exec'd into
		// a pod that is going, and a lost pod is not replaced without a
		// word: the step ends with the interruption, and its repeat disposes
		// of the pod.
		if getErr == nil && c.repeatedInPlace() && c.containerSpec.Repeat == nil &&
			(podTerminal(existingPod) || existingPod.DeletionTimestamp != nil) {
			if lost := earlierRunInterruption(existingPod); lost != nil {
				c.noteRunFound(existingPod.Labels)
				err = lost
				return nil, err
			}
		}

		// A pod that is still live was made by whatever runtime ran first, and
		// may carry an identity this build no longer resolves to -- the default
		// account with its token, or a grant since removed. Reattaching or
		// hijacking would hand the step that identity, so it is refused before
		// anything is exec'd into the pod.
		if getErr == nil && existingPod.Status.Phase != corev1.PodSucceeded && existingPod.Status.Phase != corev1.PodFailed {
			identity, resolveErr := c.identities.resolve(c.metadata, c.containerSpec)
			if resolveErr != nil {
				return nil, resolveErr
			}
			if !identityConforms(existingPod, identity) {
				return nil, fmt.Errorf("refusing to reuse pod %q: it runs as ServiceAccount %q with the API token %s, "+
					"and its build now resolves to %s", c.podName, podAccount(existingPod.Spec.ServiceAccountName),
					tokenState(existingPod.Spec.AutomountServiceAccountToken), identity.describe())
			}
			// And it may hold privilege the web no longer admits: made under
			// any, or under a grant since removed. Its privilege is judged
			// again under the identity just resolved (re-admission). A
			// looked-up container (fly intercept) is deliberately not
			// re-admitted: it has no spec to resolve a check's owner from.
			if !c.lookedUp {
				if err := c.readmitPod(ctx, existingPod, c.privilegeAllowanceFor(identity)); err != nil {
					return nil, err
				}
				// The live pod's container read its params when it started;
				// nothing is made for it. A web that died before pointing the
				// Secret at the pod has that done now.
				c.ownStepEnvSecret(ctx, existingPod)
			}
		}

		if getErr == nil && (existingPod.Status.Phase == corev1.PodSucceeded || existingPod.Status.Phase == corev1.PodFailed) {
			// A replacement is a NEW POD UID getting a write-capable mount over
			// this step's tree, and for a capture-selected step that tree is
			// the capture's step directory. A held source may not receive
			// one, so it asks the ledger.
			//
			// This is the OTHER pause-pod replacement site. execProcess's
			// recreatePausePod covers a pod that died after Run returned; this
			// one covers a pod that was already terminal when Run was called,
			// which is the same damage reached by a different route. The
			// ordinary path is unchanged: with nothing held the classifier
			// answers unmanaged and the pod is replaced exactly as before.
			if err := c.refuseIfCaptureHeld(ctx, "replacing this step's terminal pause pod"); err != nil {
				return nil, err
			}

			// Pod exists but is terminal — delete it so we can create a fresh one.
			logger.Info("deleting-terminal-pod", lager.Data{
				"pod":   c.podName,
				"phase": string(existingPod.Status.Phase),
			})
			_ = c.clientset.CoreV1().Pods(c.config.Namespace).Delete(ctx, c.podName, metav1.DeleteOptions{})
			needsCreate = true
		}

		if needsCreate {
			// A pod of an earlier run of the step may be there under another
			// name; nothing is made beside it (earlier_run.go).
			if err = c.earlierRunLeft(ctx, ""); err != nil {
				return nil, err
			}
			c.nameLaterRunDirectory()
			var pod *corev1.Pod
			pod, err = c.createPausePod(ctx, spec)
			if err != nil {
				logger.Error("failed-to-create-pause-pod", err)
				metric.Metrics.FailedContainers.Inc()
				return nil, wrapIfTransient(fmt.Errorf("create pause pod: %w", err))
			}
			podName = pod.Name
		}
		metric.Metrics.ContainersCreated.Inc()
		c.bindVolumesToPod(podName)
		process := newExecProcess(processID, podName, c.clientset, c.config, c, c.executor, spec, io, c.storageBackend)
		// A pod this Run found rather than made may already hold the step's
		// command, started by a web before this one.
		process.foundPod = !needsCreate
		return process, nil
	}

	// Fallback direct mode: only used when no executor is configured
	// (e.g. tests that don't set up SPDY). Bakes command into Pod spec. No
	// production web gets here: one on the exec step runtime always holds an
	// exec transport, and one on job, which holds none, returned above -- its
	// own step as a step Job, a looked-up container at InterceptRefusal.
	if err = c.earlierRunLeft(ctx, ""); err != nil {
		return nil, err
	}
	c.nameLaterRunDirectory()
	var pod *corev1.Pod
	pod, err = c.createPod(ctx, spec)
	if err != nil {
		logger.Error("failed-to-create-pod", err)
		metric.Metrics.FailedContainers.Inc()
		return nil, wrapIfTransient(fmt.Errorf("create pod: %w", err))
	}
	metric.Metrics.ContainersCreated.Inc()
	c.bindVolumesToPod(pod.Name)

	return newProcess(processID, pod.Name, c.clientset, c.config, c, io), nil
}

// bindVolumesToPod sets the pod name on all deferred volumes so that
// StreamIn/StreamOut can target the correct pod.
func (c *Container) bindVolumesToPod(podName string) {
	for _, v := range c.volumes {
		v.SetPodName(podName)
	}
}

func (c *Container) Attach(ctx context.Context, processID string, io runtime.ProcessIO) (runtime.Process, error) {
	process, err := c.attach(ctx, processID, io)
	return process, c.lostRun(err)
}

func (c *Container) attach(ctx context.Context, processID string, io runtime.ProcessIO) (runtime.Process, error) {
	logger := lagerctx.FromContext(ctx).Session("container-attach", lager.Data{
		"handle":     c.handle,
		"process-id": processID,
	})

	ctx, span := tracing.StartSpan(ctx, "k8s.container.attach", tracing.Attrs{
		"handle":     c.handle,
		"process-id": processID,
	})
	var spanErr error
	defer func() { tracing.End(span, spanErr) }()

	// Check if the process has already exited (stored in properties).
	c.mu.RLock()
	statusStr, hasExit := c.properties[exitStatusPropertyName]
	c.mu.RUnlock()
	if hasExit && !c.answerComesWithOutcome() {
		status, err := strconv.Atoi(statusStr)
		if err == nil {
			return &exitedProcess{id: processID, result: runtime.ProcessResult{ExitStatus: status}}, nil
		}
	}

	if c.jobRuntime() {
		process, err := c.attachJob(ctx, processID)
		spanErr = err
		return process, err
	}

	// What is left is a pause pod's process. A looked-up container's is an
	// intercept's, and a web that takes no intercept attaches to none: it
	// would otherwise watch the pod as if it ran the command itself.
	if c.lookedUp {
		if err := c.InterceptRefusal(); err != nil {
			spanErr = err
			return nil, err
		}
	}

	// Check whether the Pod actually exists in K8s. If it does not, return
	// an error so that attachOrRun falls through to Run() which creates
	// the Pod.
	pod, err := c.clientset.CoreV1().Pods(c.config.Namespace).Get(ctx, c.podName, metav1.GetOptions{})
	if err != nil {
		// A capture-selected task gives its Pod back once the node has
		// acknowledged its outcome (process_control.go: releaseCapturedPod),
		// so its result is recovered from that node's ledger rather than from
		// a Pod annotation that went with the Pod. Falling through to Run
		// would build a replacement Pod the held source may not take.
		if c.executor != nil {
			process := newExecProcess(processID, c.podName, c.clientset, c.config, c, c.executor,
				runtime.ProcessSpec{}, io, c.storageBackend)
			if process.releasedCaptureAcknowledged(ctx) {
				return process, nil
			}
		}
		logger.Error("failed-to-get-pod", err)
		spanErr = err
		return nil, fmt.Errorf("attach: pod %q not found: %w", c.podName, err)
	}

	// For exec-mode containers (pause pods), in-memory properties are lost
	// on web restart. Check the pod annotation for a persisted exit status.
	if c.executor != nil {
		c.followStepDirectory(pod.Annotations)
		c.noteRunFound(pod.Labels)
		// No annotation means the exec has not completed. The error makes
		// the engine fall through to Run(), which detects the existing pod
		// and re-execs the command.
		var process runtime.Process
		process, spanErr = recoverExecProcess(c.podName, processID, pod)
		return process, spanErr
	}

	return newProcess(processID, c.podName, c.clientset, c.config, c, io), nil
}

func (c *Container) Properties() (map[string]string, error) {
	// On first call, load any persisted annotations from the pod. This
	// recovers properties (like resource-result cache) after a web restart.
	if c.podName != "" && c.clientset != nil {
		c.loadAnnotations.Do(func() {
			c.loadPersistedAnnotations()
		})
	}

	c.mu.RLock()
	defer c.mu.RUnlock()
	copy := make(map[string]string, len(c.properties))
	maps.Copy(copy, c.properties)
	return copy, nil
}

func (c *Container) SetProperty(name string, value string) error {
	c.mu.Lock()
	c.properties[name] = value
	c.mu.Unlock()

	// Persist known properties as pod annotations for crash recovery.
	if c.podName != "" && c.clientset != nil {
		if annotationKey, ok := persistableAnnotations[name]; ok {
			c.annotatePod(annotationKey, value)
		}
	}
	return nil
}

// rememberProperty sets a property in memory only, for a caller that persists
// it itself (execProcess.recordExitStatus writes the exit status in the one
// patch that may also mark the pause container's end owed).
func (c *Container) rememberProperty(name, value string) {
	c.mu.Lock()
	c.properties[name] = value
	c.mu.Unlock()
}

// loadPersistedAnnotations fetches the pod and loads any persisted properties
// from annotations into the in-memory map. Only properties not already in
// the map are loaded (in-memory values take precedence).
func (c *Container) loadPersistedAnnotations() {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	name, err := c.resolvePodName(ctx)
	if err != nil {
		return
	}
	pod, err := c.clientset.CoreV1().Pods(c.config.Namespace).Get(ctx, name, metav1.GetOptions{})
	if err != nil {
		return
	}

	c.mu.Lock()
	defer c.mu.Unlock()
	for propKey, annKey := range persistableAnnotations {
		if value, ok := pod.Annotations[annKey]; ok {
			if _, exists := c.properties[propKey]; !exists {
				c.properties[propKey] = value
			}
		}
	}
}

// annotatePod persists a value as a pod annotation. This is best-effort;
// failures are non-fatal since the property is still in memory.
func (c *Container) annotatePod(annotationKey, value string) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	valueJSON, err := json.Marshal(value)
	if err != nil {
		return
	}
	name, err := c.resolvePodName(ctx)
	if err != nil {
		return
	}
	patch := fmt.Sprintf(`{"metadata":{"annotations":{"%s":%s}}}`, annotationKey, string(valueJSON))
	_, _ = c.clientset.CoreV1().Pods(c.config.Namespace).Patch(
		ctx, name, types.MergePatchType, []byte(patch), metav1.PatchOptions{},
	)
}

func (c *Container) DBContainer() db.CreatedContainer {
	return c.dbContainer
}

func (c *Container) createPod(ctx context.Context, processSpec runtime.ProcessSpec) (*corev1.Pod, error) {
	pod, err := c.buildPod(processSpec, []string{processSpec.Path}, processSpec.Args)
	if err != nil {
		return nil, err
	}
	return c.createStepPod(ctx, pod)
}

// pauseCommand is the shell command used by pause pods. It sleeps for
// pausePodLifetime and exits cleanly on SIGTERM so the pod can be stopped.
const pauseCommand = "trap 'exit 0' TERM; sleep 86400 & wait"

// pausePodLifetime is how long a pause pod can be exec'd into: its sleep.
// After it the pause container has exited, nothing execs into the pod, and
// an exit journal in it is never read again. A step is over long before
// that; a pause pod the job step runtime's web was left with is not
// (runtime_switch.go), and its exact execution can be closed only until then.
const pausePodLifetime = 86400 * time.Second

// createPausePod creates a Pod that runs indefinitely (pause mode) so that
// Process.Wait can exec the real command via the PodExecutor with full
// stdin/stdout/stderr support.
func (c *Container) createPausePod(ctx context.Context, processSpec runtime.ProcessSpec) (*corev1.Pod, error) {
	pod, err := c.buildPod(processSpec, []string{"sh", "-c", pauseCommand}, nil)
	if err != nil {
		return nil, err
	}
	return c.createStepPod(ctx, pod)
}

// composePod constructs a Pod spec with the given command and args. All other
// fields (image, env, volumes, security, etc.) are derived from the
// Container's spec and config. It resolves the pod's step pod identity once
// and hands back the privilege allowance derived from it, for the one
// admission the pod passes once it is complete: buildPod's for the exec
// runtime, buildStepJob's for the job runtime. Nothing composePod returns
// has been admitted.
func (c *Container) composePod(processSpec runtime.ProcessSpec, command []string, args []string) (*corev1.Pod, privilegeAllowance, error) {
	if err := c.validateInputs(); err != nil {
		return nil, privilegeAllowance{}, err
	}
	// The envelope is validated against the SPEC, before any container is
	// composed: an undeclared output, an output overlapping a Run input or
	// a capture riding the base capability must be a refusal rather than a pod
	// that comes back and then cannot be held.
	if err := c.containerSpec.ExecutionControl.Validate(c.containerSpec); err != nil {
		return nil, privilegeAllowance{}, err
	}
	// And the worker's own switch, which the envelope cannot carry: a spec may
	// be admitted with a capture by a control plane that believes the plane is
	// on, and land on a worker whose output plane is not enabled.
	//
	// This is a refusal at ADMISSION rather than an omission in the Pod. The
	// difference matters: a worker that quietly built the
	// ordinary pod would produce a step that ran, succeeded and captured
	// nothing, and its pending capture row would sit until its capture
	// deadline. The honest answer is that no capture pod is built.
	if c.containerSpec.ExecutionControl.HasDurableOutputCapture() {
		if !c.config.OutputPlaneEnabled {
			return nil, privilegeAllowance{}, fmt.Errorf("%w: this step selected durable output capture and this "+
				"worker's output plane is not enabled, so no capture pod is built. Durable "+
				"output capture never degrades into an ordinary step: a pod that ran and "+
				"captured nothing would leave its capture row pending until its "+
				"capture deadline", runtime.ErrInvalidExecutionControl)
		}
	}

	image, err := stepPodImage(c.containerSpec.ImageSpec, c.config.ResourceTypeImages)
	if err != nil {
		return nil, privilegeAllowance{}, err
	}

	dir := processSpec.Dir
	if dir == "" {
		dir = c.containerSpec.Dir
	}

	// A task's params are read from the step's own Secret, in the place their
	// literal values used to take: after the step's own env, before the
	// process's (step_env_secret.go). The size is checked here, before any
	// call to the API server.
	if _, err := stepEnvSecretData(c.containerSpec.Params); err != nil {
		return nil, privilegeAllowance{}, err
	}
	env := envVars(c.containerSpec.Env)
	env = append(env, stepParamEnv(c.handle, c.containerSpec.Params)...)
	env = append(env, envVars(processSpec.Env)...)

	volumes, volumeMounts := c.buildVolumeMounts()
	resources := buildResourceRequirements(c.containerSpec.Limits)
	privileged := c.containerSpec.ImageSpec.Privileged
	uid, _, err := runAsUser(processSpec.User)
	if err != nil {
		return nil, privilegeAllowance{}, err
	}
	securityContext := buildContainerSecurityContext(privileged)
	securityContext.RunAsUser = uid

	// Add the artifact storage volume, when a backend is configured.
	if artifactVol := c.buildArtifactStoreVolume(); artifactVol != nil {
		volumes = append(volumes, *artifactVol)
	}

	var initContainers []corev1.Container

	// The capture control init goes FIRST, before every writer.
	//
	// The durable source hold goes ahead of the producer main
	// process, and every other container this pod builds writes into the tree
	// that hold protects: `cleanup-stale` removes it, `artifact-fetch` stages
	// inputs into it, the main container and its sidecars produce into it. So
	// "before the main process" is not enough; it is index 0 of the init
	// slice, and the ordering scenario asserts the index rather than mere
	// membership.
	//
	// An execution that selected no capture reaches none of this: the ordinary
	// pod is byte-identical to the one this runtime built before the output
	// plane existed, which is the control scenario for the whole
	// capture-pod feature.
	//
	// OutputPlaneEnabled deliberately does NOT gate this, and Phase 8 is where
	// that changes. The flag gates the cleanup probe and the ATC's own control
	// calls -- the places where a worker with no output plane would otherwise
	// dial one -- but the capture init is emitted whenever the spec carries a
	// capture, because a spec only carries one if the control plane put it
	// there. Phase 8's scenario `A worker whose output plane is not enabled
	// builds no capture pod` needs the SELECTION gated rather than the init,
	// which is a refusal at admission and not an omission here; that is where
	// this flag becomes load-bearing on this path.
	if captureInit := c.buildCaptureControlInitContainer(); captureInit != nil {
		initContainers = append(initContainers, *captureInit)
	}

	// If this container handle was reused (crash recovery), prepend a cleanup
	// init container to remove stale hostPath data before anything else runs.
	cleanup, err := c.buildCleanupInitContainer()
	if err != nil {
		return nil, privilegeAllowance{}, err
	}
	if cleanup != nil {
		initContainers = append(initContainers, *cleanup)
	}

	artifactInits, err := c.buildArtifactInitContainers(volumes, volumeMounts)
	if err != nil {
		return nil, privilegeAllowance{}, fmt.Errorf("build artifact init containers: %w", err)
	}
	initContainers = append(initContainers, artifactInits...)

	containers := []corev1.Container{
		{
			Name:            mainContainerName,
			Image:           image,
			Command:         command,
			Args:            args,
			WorkingDir:      dir,
			Env:             env,
			VolumeMounts:    volumeMounts,
			Resources:       resources,
			SecurityContext: securityContext,
			ImagePullPolicy: corev1.PullIfNotPresent,
		},
	}

	containers = append(containers, buildSidecarContainers(c.containerSpec.Sidecars, volumeMounts, dir)...)

	// Pause pods trap SIGTERM and exit immediately; 10s is more than
	// enough grace and avoids the default 30s delay during pod teardown.
	var terminationGrace int64 = 10

	affinity := c.buildAffinity()

	// The pod's identity comes from the build that owns it, resolved here so
	// no path to a pod can skip it.
	identity, err := c.identities.resolve(c.metadata, c.containerSpec)
	if err != nil {
		return nil, privilegeAllowance{}, err
	}

	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:        c.podName,
			Namespace:   c.config.Namespace,
			Labels:      c.buildPodLabels(),
			Annotations: c.buildPodAnnotations(),
		},
		Spec: corev1.PodSpec{
			RestartPolicy:      corev1.RestartPolicyNever,
			SecurityContext:    buildPodSecurityContext(privileged),
			ImagePullSecrets:   buildImagePullSecrets(c.config.ImagePullSecrets, c.config.ImageRegistry),
			ServiceAccountName: identity.serviceAccount,
			// Only a grant's own ServiceAccount carries an API token; the
			// default step pod identity, and a privilege-only grant that keeps
			// its account, carry none in any container.
			AutomountServiceAccountToken: &identity.ownAccount,
			InitContainers:               initContainers,
			Volumes:                      volumes,
			Containers:                   containers,
			Affinity:                     affinity,
			Tolerations:                  c.buildTolerations(),

			TerminationGracePeriodSeconds: &terminationGrace,
		},
	}
	if err := validatePodVolumeMounts(pod); err != nil {
		return nil, privilegeAllowance{}, err
	}
	allowance := c.privilegeAllowanceFor(identity)
	if allowance.enforced && identity.check && identity.privileged {
		// A check admitted privileged under a resource-type grant says which,
		// so hack/step-pod-audit can hold the pod to that grant from outside.
		pod.Annotations[stepPodGrantAnnotation] = identity.grant
	}
	return pod, allowance, nil
}

// buildPod is composePod admitted: the exec runtime's pod, as it is created.
func (c *Container) buildPod(processSpec runtime.ProcessSpec, command []string, args []string) (*corev1.Pod, error) {
	pod, allowance, err := c.composePod(processSpec, command, args)
	if err != nil {
		return nil, err
	}
	if err := c.refuseLiteralParams(pod); err != nil {
		return nil, err
	}
	if err := admitStepPod(pod, c.stepPodRoots(), allowance); err != nil {
		return nil, err
	}
	return pod, nil
}

func (c *Container) stepPodRoots() stepPodRoots {
	return stepPodRootsFor(c.config, c.stepDirectory(), captureStepDirectory(c.containerSpec))
}

func strictlyWithin(parent, child string) bool {
	child = filepath.Clean(child)
	return child != parent && pathContains(parent, child)
}

func (c *Container) validateInputs() error {
	for _, input := range c.containerSpec.Inputs {
		hasArtifact := input.Artifact != nil
		hasHangarTree := input.HangarTree != nil
		if hasArtifact == hasHangarTree {
			return fmt.Errorf("input %q must set exactly one of Artifact or HangarTree", input.DestinationPath)
		}
		if !hasHangarTree {
			if input.HangarRead != nil {
				return fmt.Errorf("input %q carries a managed read without its tree", input.DestinationPath)
			}
			continue
		}
		// A Run input carries its managed read: the read the web admitted
		// for this pod, for exactly the tree the input binds.
		read := input.HangarRead
		if read == nil || read.Validate() != nil || read.Ref != *input.HangarTree {
			return fmt.Errorf("Run input %q carries no managed read for its tree", input.DestinationPath)
		}
		if !c.config.OutputPlaneEnabled {
			return fmt.Errorf("Run input %q presented while the output plane is disabled", input.DestinationPath)
		}
		if c.storageBackend == nil {
			return fmt.Errorf("Run input %q requires node-local storage", input.DestinationPath)
		}
		for outputName, outputPath := range c.containerSpec.Outputs {
			if containerPathsOverlap(outputPath, input.DestinationPath) {
				return fmt.Errorf("Run input %q must not overlap output %q", input.DestinationPath, outputName)
			}
		}
	}
	return nil
}

func containerPathsOverlap(left, right string) bool {
	left = filepath.Clean(left)
	right = filepath.Clean(right)
	return pathContains(left, right) || pathContains(right, left)
}

func pathContains(parent, child string) bool {
	if parent == child {
		return true
	}
	separator := string(filepath.Separator)
	if parent == separator {
		return filepath.IsAbs(child)
	}
	return strings.HasPrefix(child, parent+separator)
}

func validatePodVolumeMounts(pod *corev1.Pod) error {
	declared := make(map[string]struct{}, len(pod.Spec.Volumes))
	for _, volume := range pod.Spec.Volumes {
		declared[volume.Name] = struct{}{}
	}
	for _, containers := range [][]corev1.Container{pod.Spec.InitContainers, pod.Spec.Containers} {
		for _, container := range containers {
			for _, mount := range container.VolumeMounts {
				if _, found := declared[mount.Name]; !found {
					return fmt.Errorf("container %q volume mount %q has no matching Pod volume", container.Name, mount.Name)
				}
			}
		}
	}
	return nil
}

// buildArtifactStoreVolume returns a volume for the artifact store via the
// storage backend, or nil if no backend is configured.
func (c *Container) buildArtifactStoreVolume() *corev1.Volume {
	if c.storageBackend == nil {
		return nil
	}
	return c.storageBackend.ArtifactStoreVolume(c.containerSpec.Type)
}

// buildArtifactInitContainers creates init containers for fetching input
// artifacts via the storage backend. Returns nil when no backend is configured.
func (c *Container) buildArtifactInitContainers(podVolumes []corev1.Volume, mainMounts []corev1.VolumeMount) ([]corev1.Container, error) {
	if c.storageBackend == nil {
		return nil, nil
	}
	return c.storageBackend.BuildFetchInitContainers(c.stepDirectory(), c.containerSpec.Inputs, podVolumes, mainMounts)
}

// buildCleanupInitContainer creates an init container that removes stale data
// from the hostPath steps directory for this container handle. Delegates to
// the storage backend. Returns nil when no backend is configured.
func (c *Container) buildCleanupInitContainer() (*corev1.Container, error) {
	if c.storageBackend == nil {
		return nil, nil
	}
	return c.storageBackend.BuildCleanupInitContainer(c.stepDirectory(), c.containerSpec.Type, c.reused)
}

// buildSidecarContainers converts SidecarConfig entries into K8s container
// specs. Each sidecar receives the same volume mounts as the main container
// so it can access inputs, outputs, and caches. Sidecars that do not specify
// their own WorkingDir inherit defaultDir from the main container.
func buildSidecarContainers(sidecars []atc.SidecarConfig, mainMounts []corev1.VolumeMount, defaultDir string) []corev1.Container {
	if len(sidecars) == 0 {
		return nil
	}

	allowEscalation := false
	var containers []corev1.Container

	for _, sc := range sidecars {
		var mounts []corev1.VolumeMount
		if len(mainMounts) > 0 {
			mounts = append([]corev1.VolumeMount{}, mainMounts...)
		}

		workDir := sc.WorkingDir
		if workDir == "" {
			workDir = defaultDir
		}

		c := corev1.Container{
			Name:            sc.Name,
			Image:           atc.StripImageRefPrefix(sc.Image),
			Command:         sc.Command,
			Args:            sc.Args,
			WorkingDir:      workDir,
			VolumeMounts:    mounts,
			ImagePullPolicy: corev1.PullIfNotPresent,
			SecurityContext: &corev1.SecurityContext{
				AllowPrivilegeEscalation: &allowEscalation,
			},
		}

		for _, e := range sc.Env {
			c.Env = append(c.Env, corev1.EnvVar{Name: e.Name, Value: e.Value})
		}

		for _, p := range sc.Ports {
			protocol := corev1.ProtocolTCP
			if p.Protocol != "" {
				protocol = corev1.Protocol(p.Protocol)
			}
			c.Ports = append(c.Ports, corev1.ContainerPort{
				ContainerPort: int32(p.ContainerPort),
				Protocol:      protocol,
			})
		}

		if sc.Resources != nil {
			c.Resources = buildSidecarResourceRequirements(*sc.Resources)
		}

		containers = append(containers, c)
	}

	return containers
}

// buildSidecarResourceRequirements converts SidecarResources to K8s
// ResourceRequirements using Kubernetes quantity strings.
func buildSidecarResourceRequirements(res atc.SidecarResources) corev1.ResourceRequirements {
	reqs := corev1.ResourceRequirements{}

	if res.Requests.CPU != "" || res.Requests.Memory != "" {
		reqs.Requests = corev1.ResourceList{}
		if res.Requests.CPU != "" {
			reqs.Requests[corev1.ResourceCPU] = resource.MustParse(res.Requests.CPU)
		}
		if res.Requests.Memory != "" {
			reqs.Requests[corev1.ResourceMemory] = resource.MustParse(res.Requests.Memory)
		}
	}

	if res.Limits.CPU != "" || res.Limits.Memory != "" {
		reqs.Limits = corev1.ResourceList{}
		if res.Limits.CPU != "" {
			reqs.Limits[corev1.ResourceCPU] = resource.MustParse(res.Limits.CPU)
		}
		if res.Limits.Memory != "" {
			reqs.Limits[corev1.ResourceMemory] = resource.MustParse(res.Limits.Memory)
		}
	}

	return reqs
}

// volumeNameForMountPath finds the K8s volume name that is mounted at the
// given path by scanning the container's volume mounts.
func volumeNameForMountPath(mounts []corev1.VolumeMount, mountPath string) string {
	for _, m := range mounts {
		if m.MountPath == mountPath {
			return m.Name
		}
	}
	return ""
}

// hostPathForVolume returns the hostPath.Path for a named volume, or ""
// if the volume is not hostPath-backed or not found.
func hostPathForVolume(volumes []corev1.Volume, name string) string {
	for _, v := range volumes {
		if v.Name == name && v.HostPath != nil {
			return v.HostPath.Path
		}
	}
	return ""
}

// buildAffinity constructs pod affinity rules via the storage backend.
// Returns nil when no backend is configured.
func (c *Container) buildAffinity() *corev1.Affinity {
	var affinity *corev1.Affinity
	if c.storageBackend != nil {
		affinity = c.storageBackend.BuildAffinity(c.containerSpec.Inputs, c.containerSpec.ExecutionControl)
	}
	if preferred := c.config.PreferredStepNode; preferred != nil {
		if affinity == nil {
			affinity = &corev1.Affinity{}
		}
		if affinity.NodeAffinity == nil {
			affinity.NodeAffinity = &corev1.NodeAffinity{}
		}
		affinity.NodeAffinity.PreferredDuringSchedulingIgnoredDuringExecution = append(
			affinity.NodeAffinity.PreferredDuringSchedulingIgnoredDuringExecution, preferred.preferredTerm())
	}
	if required := c.config.RequiredStepNode; required != nil {
		if affinity == nil {
			affinity = &corev1.Affinity{}
		}
		if affinity.NodeAffinity == nil {
			affinity.NodeAffinity = &corev1.NodeAffinity{}
		}
		if affinity.NodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution == nil {
			affinity.NodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution = &corev1.NodeSelector{}
		}
		selector := affinity.NodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution
		if len(selector.NodeSelectorTerms) == 0 {
			selector.NodeSelectorTerms = []corev1.NodeSelectorTerm{{}}
		}
		// Terms are ORed, so the requirement goes into every one of them.
		for i := range selector.NodeSelectorTerms {
			selector.NodeSelectorTerms[i].MatchExpressions = append(selector.NodeSelectorTerms[i].MatchExpressions, required.requirement())
		}
	}
	// A step run again after an interruption keeps off the nodes that took
	// its earlier runs (interruption_repeat.go).
	affinity = keepOffNodes(affinity, c.excludedNodes)
	control := c.containerSpec.ExecutionControl
	if control == nil || control.Node == nil {
		return affinity
	}
	if affinity == nil {
		affinity = &corev1.Affinity{}
	}
	if affinity.NodeAffinity == nil {
		affinity.NodeAffinity = &corev1.NodeAffinity{}
	}
	if affinity.NodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution == nil {
		affinity.NodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution = &corev1.NodeSelector{}
	}
	selector := affinity.NodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution
	if len(selector.NodeSelectorTerms) == 0 {
		selector.NodeSelectorTerms = []corev1.NodeSelectorTerm{{}}
	}
	for i := range selector.NodeSelectorTerms {
		selector.NodeSelectorTerms[i].MatchFields = append(selector.NodeSelectorTerms[i].MatchFields, corev1.NodeSelectorRequirement{Key: "metadata.name", Operator: corev1.NodeSelectorOpIn, Values: []string{control.Node.Name}})
	}
	return affinity
}

// buildPodLabels constructs the label map for the pod, including the
// existing worker/type labels plus rich metadata labels for pipeline,
// job, build, step, and handle. Empty metadata fields are omitted.
// Values are truncated to 63 chars (K8s label value limit).
func (c *Container) buildPodLabels() map[string]string {
	labels := map[string]string{
		workerLabelKey: c.workerName,
		typeLabelKey:   string(c.containerSpec.Type),
	}

	addLabel := func(key, value string) {
		if value != "" {
			if len(value) > 63 {
				value = value[:63]
			}
			labels[key] = value
		}
	}

	addLabel("concourse.ci/pipeline", c.metadata.PipelineName)
	addLabel("concourse.ci/job", c.metadata.JobName)
	addLabel("concourse.ci/build", c.metadata.BuildName)
	addLabel("concourse.ci/step", c.metadata.StepName)
	if c.metadata.BuildID != 0 {
		addLabel(buildIDLabelKey, strconv.Itoa(c.metadata.BuildID))
	}
	addLabel(handleLabelKey, c.handle)
	if repeat := c.containerSpec.Repeat; repeat != nil {
		addLabel(repeatLabelKey, strconv.Itoa(repeat.Number))
		if repeat.ID != "" {
			addLabel(repeatIDLabelKey, repeat.ID)
		}
	}

	return labels
}

// buildPodAnnotations returns annotations for the pod.
//
// The capture's step directory is stamped here because a looked-up Container
// has no ContainerSpec to read it from -- `LookupContainer` builds one with an
// empty spec -- and the hijack refusal has to know WHICH
// directory the capture holds. The handle is a sibling of it, so a guard that
// fell back to the handle could only ever be told `unmanaged`.
func (c *Container) buildPodAnnotations() map[string]string {
	annotations := map[string]string{}
	if reserved := captureStepDirectory(c.containerSpec); reserved != "" {
		annotations[captureStepAnnotation] = reserved
	}
	// A repeat's pod says which step directory it writes, for a web that
	// finds the pod after a restart and for the node's sweeper. A first
	// run's is named by its handle and says nothing.
	if directory := c.stepDirectory(); directory != c.handle {
		annotations[stepDirectoryAnnotation] = directory
	}
	// Every task pod this web makes says whether it reads a params Secret:
	// the Secret's name, or empty for a task with no params. A task pod with
	// no annotation at all is an older web's, which says nothing either way
	// (the reaper reads the difference).
	if c.hasStepEnvSecret() {
		annotations[stepEnvSecretAnnotation] = stepEnvSecretName(c.handle)
	} else if c.containerSpec.Type == db.ContainerTypeTask {
		annotations[stepEnvSecretAnnotation] = ""
	}

	return annotations
}

// stepPodImage is the registry image a step pod runs for spec.
//
// A name with no URL is pulled as the image its mapping gives it, or by that
// name when no mapping holds it (an undeclared type a node can resolve, say a
// pre-loaded <type>:latest). The exception is an image fetched through a
// resource type other than registry-image (spec.FetchedImageType): that get
// produced a rootfs artifact a pod cannot run, and the name it carries is a
// custom type's, never an image. Only an operator mapping for that name makes
// it runnable; otherwise the step is refused before any pod exists.
func stepPodImage(spec runtime.ImageSpec, resourceTypeImages map[string]string) (string, error) {
	if spec.ImageURL == "" && spec.FetchedImageType != "" {
		if spec.ResourceType == "" {
			return "", fmt.Errorf(
				"task image_resource of type %q yields no registry image: a step pod can only run an image "+
					"that a registry-image type names; use type: registry-image",
				spec.FetchedImageType,
			)
		}
		mapping := resourceTypeImages
		if mapping == nil {
			mapping = imageresolver.DefaultResourceTypeImages
		}
		if mapped, ok := mapping[spec.ResourceType]; ok {
			return mapped, nil
		}
		return "", fmt.Errorf(
			"resource type %q has no registry image: its image was produced by resource type %q, and a step pod "+
				"can only run an image that a registry-image type or a direct image: names. Declare %q with "+
				"type: registry-image or a direct image:, or map it with --kubernetes-base-resource-type %s=<image> "+
				"(chart kubernetes.baseResourceTypes)",
			spec.ResourceType, spec.FetchedImageType, spec.ResourceType, spec.ResourceType,
		)
	}

	image := imageresolver.Image(spec.ImageURL, spec.ResourceType, resourceTypeImages)
	if image != "" {
		return image, nil
	}
	if spec.ImageArtifact != nil {
		return "", errors.New(
			"the task's image: artifact is not a registry image: only a registry-image get's output " +
				"carries one, and a task output or another type's get is a rootfs or OCI artifact, " +
				"which a step pod cannot run",
		)
	}
	return "", errors.New("the step names no image: no image reference, resource type or image artifact")
}

func envVars(env []string) []corev1.EnvVar {
	var result []corev1.EnvVar
	for _, e := range env {
		parts := splitEnvVar(e)
		if len(parts) == 2 {
			result = append(result, corev1.EnvVar{
				Name:  parts[0],
				Value: parts[1],
			})
		}
	}
	return result
}

func splitEnvVar(env string) []string {
	for i := 0; i < len(env); i++ {
		if env[i] == '=' {
			return []string{env[:i], env[i+1:]}
		}
	}
	return []string{env}
}

// buildResourceRequirements translates ContainerLimits into K8s resource
// requirements. CPU is mapped to millicores, Memory to bytes.
//
// QoS behavior:
//   - Guaranteed: limits set, no independent requests → requests = limits
//   - Burstable:  both limits and requests set → each mapped independently
//   - Burstable (no cap): only requests set → requests only, no limits
//   - BestEffort: neither set → empty ResourceRequirements
func buildResourceRequirements(limits runtime.ContainerLimits) corev1.ResourceRequirements {
	reqs := corev1.ResourceRequirements{}

	hasLimits := limits.CPU != nil || limits.Memory != nil || limits.EphemeralStorage != nil
	hasRequests := limits.CPURequest != nil || limits.MemoryRequest != nil || limits.EphemeralStorageRequest != nil

	if !hasLimits && !hasRequests {
		return reqs
	}

	if hasLimits {
		res := corev1.ResourceList{}
		if limits.CPU != nil {
			res[corev1.ResourceCPU] = *resource.NewMilliQuantity(int64(*limits.CPU), resource.DecimalSI)
		}
		if limits.Memory != nil {
			res[corev1.ResourceMemory] = *resource.NewQuantity(int64(*limits.Memory), resource.BinarySI)
		}
		if limits.EphemeralStorage != nil {
			res[corev1.ResourceEphemeralStorage] = *resource.NewQuantity(int64(*limits.EphemeralStorage), resource.BinarySI)
		}
		reqs.Limits = res

		if !hasRequests {
			// No independent requests → Guaranteed QoS (requests = limits)
			reqs.Requests = res
			return reqs
		}
	}

	// Independent requests specified → Burstable QoS
	reqRes := corev1.ResourceList{}
	if limits.CPURequest != nil {
		reqRes[corev1.ResourceCPU] = *resource.NewMilliQuantity(int64(*limits.CPURequest), resource.DecimalSI)
	}
	if limits.MemoryRequest != nil {
		reqRes[corev1.ResourceMemory] = *resource.NewQuantity(int64(*limits.MemoryRequest), resource.BinarySI)
	}
	if limits.EphemeralStorageRequest != nil {
		reqRes[corev1.ResourceEphemeralStorage] = *resource.NewQuantity(int64(*limits.EphemeralStorageRequest), resource.BinarySI)
	}
	reqs.Requests = reqRes

	return reqs
}

// buildPodSecurityContext returns the pod-level security context.
// We intentionally do NOT set RunAsNonRoot here because Concourse resource
// type images (time, git, registry-image, etc.) run as root, and we cannot
// know at pod-creation time whether an arbitrary image supports non-root.
// Container-level AllowPrivilegeEscalation=false still provides hardening.
func buildPodSecurityContext(privileged bool) *corev1.PodSecurityContext {
	return &corev1.PodSecurityContext{
		SeccompProfile: &corev1.SeccompProfile{
			Type: corev1.SeccompProfileTypeRuntimeDefault,
		},
	}
}

// buildContainerSecurityContext returns the container-level security context.
// Non-privileged containers disallow privilege escalation.
// Privileged containers get full privileges.
func buildContainerSecurityContext(privileged bool) *corev1.SecurityContext {
	if privileged {
		return &corev1.SecurityContext{
			Privileged: &privileged,
		}
	}
	allowEscalation := false
	return &corev1.SecurityContext{
		AllowPrivilegeEscalation: &allowEscalation,
	}
}

// runAsUser maps root to 0 and unsigned decimal uids from 0 to 2147483647
// to Kubernetes' runAsUser, as validated by validation.IsValidUserID.
// An empty user keeps the image's USER. Names also keep the image's
// USER for compatibility, with ignoredName telling Run to warn on both runtimes.
// Only all-decimal strings (optionally signed) are treated as uid attempts;
// signed or out-of-range uids are refused. Other values, including user:group,
// are treated as names because Kubernetes cannot resolve them.
//
// On hostPath storage (the artifact daemon), step directories and caches are
// hostPath DirectoryOrCreate: the kubelet creates them root-owned 0755, so a
// non-root uid cannot write its working directory, a fresh output or a cache
// directory. The mount hides image permissions, and an unprivileged uid cannot
// chmod a root-owned directory. Caches are shared across builds regardless of
// each build's uid, so a per-uid chown is not a generic fix. emptyDir volumes
// are world-writable and do not have this problem. These directory
// permissions are not changed here.
func runAsUser(user string) (uid *int64, ignoredName bool, err error) {
	switch user {
	case "":
		return nil, false, nil
	case "root":
		root := int64(0)
		return &root, false, nil
	}
	digits := user
	if user[0] == '+' || user[0] == '-' {
		digits = user[1:]
	}
	if digits == "" {
		return nil, true, nil
	}
	for _, digit := range digits {
		if digit < '0' || digit > '9' {
			return nil, true, nil
		}
	}
	parsed, parseErr := strconv.ParseInt(user, 10, 64)
	if parseErr != nil || len(validation.IsValidUserID(parsed)) != 0 || user[0] == '+' || user[0] == '-' {
		return nil, false, fmt.Errorf("unsupported task user %q: a numeric uid must be unsigned decimal digits from 0 to 2147483647, the range Kubernetes runAsUser accepts", user)
	}
	return &parsed, false, nil
}

// buildImagePullSecrets converts a list of secret names into K8s
// LocalObjectReference entries for the pod spec. If an ImageRegistryConfig
// is provided with a SecretName, it is automatically included (deduplicated).
func buildImagePullSecrets(secretNames []string, registry *ImageRegistryConfig) []corev1.LocalObjectReference {
	seen := make(map[string]bool, len(secretNames)+1)
	var refs []corev1.LocalObjectReference
	for _, name := range secretNames {
		if !seen[name] {
			refs = append(refs, corev1.LocalObjectReference{Name: name})
			seen[name] = true
		}
	}
	if registry != nil && registry.SecretName != "" && !seen[registry.SecretName] {
		refs = append(refs, corev1.LocalObjectReference{Name: registry.SecretName})
	}
	return refs
}

// stableCacheKey returns a deterministic, filesystem-safe key for a task cache
// scoped to a specific job and step. The same job+step+path always produces
// the same key, enabling cache reuse across builds.
//
// taskCacheID is the task cache's task_caches row, or 0 when the worker has
// no task cache factory. The row is what fly clear-task-cache deletes: the
// next build makes a new row, so its key names a new, empty directory on
// every node at once, and no node has to be reached to clear it. A clear
// leaves the old directory on each node that held it; nothing reclaims it.
func stableCacheKey(identity atc.TaskCacheIdentity, stepName string, cachePath string, taskCacheID int) string {
	h := sha256.New()
	if identity.JobID > 0 {
		fmt.Fprintf(h, "%d\x00%s\x00%s", identity.JobID, stepName, cachePath)
	} else {
		fmt.Fprintf(h, "run-task-cache/v1\x00%d\x00%d\x00%s\x00%s\x00%s", identity.TeamID, identity.TemplatePipelineID, identity.RunJobName, stepName, cachePath)
	}
	if taskCacheID > 0 {
		fmt.Fprintf(h, "\x00task-cache/%d", taskCacheID)
	}
	hash := hex.EncodeToString(h.Sum(nil))[:12]
	// Sanitize stepName for filesystem safety (replace non-alphanumeric with -)
	safe := strings.Map(func(r rune) rune {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '-' || r == '_' {
			return r
		}
		return '-'
	}, stepName)
	if len(safe) > 40 {
		safe = safe[:40]
	}
	if identity.JobID > 0 {
		return fmt.Sprintf("job-%d-%s-%s", identity.JobID, safe, hash)
	}
	return fmt.Sprintf("run-%d-%d-%s-%s", identity.TeamID, identity.TemplatePipelineID, safe, hash)
}

// buildVolumeMounts creates K8s Volume and VolumeMount entries for
// the container's Dir, inputs, outputs, and caches.
// stepVolume creates a volume for a step. When a storage backend is set,
// it delegates to the backend. Otherwise emptyDir.
// Check containers always use emptyDir — their working directory is
// ephemeral and must not persist across check runs via hostPath, since
// the same container handle is reused for every check of the same resource.
func (c *Container) stepVolume(name, subdir string) corev1.Volume {
	if c.storageBackend != nil && c.metadata.Type != db.ContainerTypeCheck {
		return c.storageBackend.StepVolume(name, c.stepDirectory(), subdir)
	}
	return emptyDirVolume(name)
}

// outputVolume is stepVolume for a declared output, with one exception: the ONE
// output selected for capture mounts the capture's step directory,
// `steps/<execution>.capture/<output>`, not this step's own directory. That
// is the directory the node's held marker protects and its seal reads; the
// path is derived from the capture (CaptureKey.Directory), exactly as the
// daemon derives it, and no caller chooses it.
func (c *Container) outputVolume(name, outputName string) corev1.Volume {
	reserved := captureStepDirectory(c.containerSpec)
	if reserved == "" || outputName != captureSelectedOutputName(c.containerSpec) {
		return c.stepVolume(name, outputName)
	}
	if c.storageBackend == nil || c.metadata.Type == db.ContainerTypeCheck {
		// No artifact store, or a check container, whose working directory is
		// deliberately ephemeral. Neither can carry a capture; the envelope
		// would not have validated against a spec with no declared output, and
		// an emptyDir here is the same thing the step's other volumes get.
		return emptyDirVolume(name)
	}

	return c.storageBackend.CaptureStepVolume(name, reserved)
}

// inputVolumeName is shared by Pod construction and managed-read admission.
func inputVolumeName(spec runtime.ContainerSpec, index int) string {
	if spec.Dir != "" {
		index++
	}
	return fmt.Sprintf("input-%d", index)
}

func (c *Container) buildVolumeMounts() ([]corev1.Volume, []corev1.VolumeMount) {
	var volumes []corev1.Volume
	var mounts []corev1.VolumeMount

	idx := 0

	if c.containerSpec.Dir != "" {
		name := fmt.Sprintf("dir-%d", idx)
		idx++
		volumes = append(volumes, c.stepVolume(name, "dir"))
		mounts = append(mounts, corev1.VolumeMount{
			Name:      name,
			MountPath: c.containerSpec.Dir,
		})
	}

	// Track input mount paths so overlapping outputs can share the same volume.
	// This handles the common Concourse pattern of same-name input+output,
	// where the task reads input data and writes modifications as output.
	inputMountPaths := make(map[string]bool, len(c.containerSpec.Inputs))

	// Build a map of cleaned output path → output name so that when an input
	// overlaps an output, we use the output name as the hostPath subdir.
	// This ensures the daemon filesystem layout matches the daemonKey recorded
	// by recordOutputLocations (which uses the output name).
	outputNameByPath := make(map[string]string)
	for name, path := range c.containerSpec.Outputs {
		outputNameByPath[filepath.Clean(path)] = name
	}

	for i, input := range c.containerSpec.Inputs {
		name := inputVolumeName(c.containerSpec, i)
		idx++
		// When this input path overlaps an output, use the output name as
		// the hostPath subdir so the daemon key matches the filesystem layout.
		subdir := name
		if outName, overlaps := outputNameByPath[filepath.Clean(input.DestinationPath)]; overlaps {
			subdir = outName
		}
		volumes = append(volumes, c.stepVolume(name, subdir))
		mounts = append(mounts, corev1.VolumeMount{
			Name:      name,
			MountPath: input.DestinationPath,
			ReadOnly:  input.HangarTree != nil,
		})
		inputMountPaths[filepath.Clean(input.DestinationPath)] = true
	}

	// Sort output names for deterministic ordering.
	outputNames := make([]string, 0, len(c.containerSpec.Outputs))
	for name := range c.containerSpec.Outputs {
		outputNames = append(outputNames, name)
	}
	sort.Strings(outputNames)

	for _, outputName := range outputNames {
		path := c.containerSpec.Outputs[outputName]

		// When an output targets the same path as an input, reuse the
		// input's volume instead of creating a second mount that would
		// shadow it. The trailing slash on output paths is stripped for
		// comparison via filepath.Clean.
		if inputMountPaths[filepath.Clean(path)] {
			continue
		}

		name := fmt.Sprintf("output-%d", idx)
		idx++
		volumes = append(volumes, c.outputVolume(name, outputName))
		mounts = append(mounts, corev1.VolumeMount{
			Name:      name,
			MountPath: path,
		})
	}

	// Resolve relative cache paths to absolute using the container's working
	// directory. Kubernetes requires absolute paths for volume MountPath.
	resolvedCaches := make([]string, len(c.containerSpec.Caches))
	for i, cachePath := range c.containerSpec.Caches {
		if !filepath.IsAbs(cachePath) && c.containerSpec.Dir != "" {
			cachePath = filepath.Join(c.containerSpec.Dir, cachePath)
		}
		resolvedCaches[i] = cachePath
	}

	// Resolve cache store mode. When CacheStore is set explicitly, use it.
	// Otherwise auto-detect from config fields.
	cacheMode := c.config.CacheStore
	if cacheMode == "" {
		switch {
		case c.storageBackend != nil && len(resolvedCaches) > 0 && c.containerSpec.TaskCacheIdentity != nil:
			cacheMode = CacheStoreHostPath
		case c.config.CacheHostPath != "" && c.containerSpec.TaskCacheIdentity != nil:
			cacheMode = CacheStoreHostPath
		default:
			cacheMode = CacheStoreEmptyDir
		}
	}
	if cacheMode == CacheStoreHostPath && c.containerSpec.TaskCacheIdentity == nil {
		cacheMode = CacheStoreEmptyDir
	}

	switch cacheMode {
	case CacheStoreHostPath:
		if c.storageBackend != nil {
			for i, cachePath := range resolvedCaches {
				name := fmt.Sprintf("cache-%d", idx)
				idx++
				volumes = append(volumes, c.storageBackend.CacheVolume(name, *c.containerSpec.TaskCacheIdentity, c.metadata.StepName, cachePath, c.taskCacheID(i)))
				mounts = append(mounts, corev1.VolumeMount{
					Name:      name,
					MountPath: cachePath,
				})
			}
		} else {
			// Standalone CacheHostPath mode (no DaemonSet backend).
			basePath := c.config.CacheHostPath
			dirType := corev1.HostPathDirectoryOrCreate
			for i, cachePath := range resolvedCaches {
				key := stableCacheKey(*c.containerSpec.TaskCacheIdentity, c.metadata.StepName, cachePath, c.taskCacheID(i))
				name := fmt.Sprintf("cache-%d", idx)
				idx++
				volumes = append(volumes, corev1.Volume{
					Name: name,
					VolumeSource: corev1.VolumeSource{
						HostPath: &corev1.HostPathVolumeSource{
							Path: filepath.Join(basePath, key),
							Type: &dirType,
						},
					},
				})
				mounts = append(mounts, corev1.VolumeMount{
					Name:      name,
					MountPath: cachePath,
				})
			}
		}

	default: // CacheStoreEmptyDir or unknown
		// Ephemeral emptyDir volumes. Caches are lost on pod termination.
		for _, cachePath := range resolvedCaches {
			name := fmt.Sprintf("cache-%d", idx)
			idx++
			volumes = append(volumes, corev1.Volume{
				Name: name,
				VolumeSource: corev1.VolumeSource{
					EmptyDir: &corev1.EmptyDirVolumeSource{},
				},
			})
			mounts = append(mounts, corev1.VolumeMount{
				Name:      name,
				MountPath: cachePath,
			})
		}
	}

	// Scratch paths — plain emptyDir volumes with no cache semantics.
	for i, scratchPath := range c.containerSpec.ScratchPaths {
		if !filepath.IsAbs(scratchPath) && c.containerSpec.Dir != "" {
			scratchPath = filepath.Join(c.containerSpec.Dir, scratchPath)
		}
		name := fmt.Sprintf("scratch-%d", i)
		volumes = append(volumes, corev1.Volume{
			Name: name,
			VolumeSource: corev1.VolumeSource{
				EmptyDir: &corev1.EmptyDirVolumeSource{},
			},
		})
		mounts = append(mounts, corev1.VolumeMount{
			Name:      name,
			MountPath: scratchPath,
		})
	}

	return volumes, mounts
}
