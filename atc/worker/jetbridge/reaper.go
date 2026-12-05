package jetbridge

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"code.cloudfoundry.org/lager/v3"
	"github.com/concourse/concourse/artifactwire"
	"github.com/concourse/concourse/atc/db"
	"github.com/concourse/concourse/atc/gc"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes"
)

// Reaper implements the GC sweep loop for K8s-backed containers and volumes.
// It reports active pods to the DB, deletes pods that the DB has marked as
// "destroying", and asks the artifact daemon to drop their artifacts.
// RunningBuildLookup reports the builds the ATC still considers in flight.
//
// The reaper needs it to tell a completed step whose build is over from one
// whose build is still running. db.BuildFactory satisfies it.
type RunningBuildLookup interface {
	GetAllStartedBuilds() ([]db.Build, error)
}

type Reaper struct {
	logger              lager.Logger
	clientset           kubernetes.Interface
	cfg                 Config
	containerRepository db.ContainerRepository
	destroyer           gc.Destroyer
	volumeRepository    db.VolumeRepository
	executor            PodExecutor
	artifactLocator     *ArtifactLocator
	nodeIPResolver      *NodeIPResolver
	daemonClient        *DaemonClient
	wire                *artifactwire.Client
	buildLookup         RunningBuildLookup

	// stepJobsForbiddenNoted is set once this process has said that its Role
	// cannot collect step Jobs (see stepJobsForbidden).
	stepJobsForbiddenNoted atomic.Bool
	// stepEnvSecretsForbiddenNoted is set once this process has said that its
	// Role cannot delete step params Secrets (see stepEnvSecretsForbidden).
	stepEnvSecretsForbiddenNoted atomic.Bool
	// stepEnvSecretsSeen is, for each handle whose pod this process has
	// listed lately, whether that pod read a params Secret
	// (collectStepEnvSecrets).
	stepEnvSecretsMu   sync.Mutex
	stepEnvSecretsSeen map[string]seenStepPod
	// finishFailuresNoted is each retained Pod whose owed end has already
	// failed once and been logged (finishOwedPausePods). Passes do not overlap.
	finishFailuresNoted map[types.UID]bool
	// finishOwedBudget overrides finishOwedPassBudget when set (tests).
	finishOwedBudget time.Duration
}

// seenStepPod is what the reaper last saw of a handle's pod.
type seenStepPod struct {
	readsSecret bool
	at          time.Time
}

// SetBuildLookup sets the source of truth for which builds are still running.
// Without it the reaper cannot prove a completed pod is finished with, so it
// retains every such pod and leaves them to the DB-driven destroying path.
func (r *Reaper) SetBuildLookup(lookup RunningBuildLookup) {
	r.buildLookup = lookup
}

// SetExecutor sets the exec transport the reaper ends a finished Run task's
// pause container with, when the Wait that owed it did not
// (finishOwedPausePods). Without it such a Pod runs until its build ends.
func (r *Reaper) SetExecutor(executor PodExecutor) {
	r.executor = executor
}

// NewReaper creates a Reaper that will manage pod lifecycle using the given
// K8s clientset, config, container repository, and destroyer.
func NewReaper(
	logger lager.Logger,
	clientset kubernetes.Interface,
	cfg Config,
	containerRepository db.ContainerRepository,
	destroyer gc.Destroyer,
) *Reaper {
	return &Reaper{
		logger:              logger,
		clientset:           clientset,
		cfg:                 cfg,
		containerRepository: containerRepository,
		destroyer:           destroyer,
		nodeIPResolver:      NewNodeIPResolver(clientset),
		daemonClient:        NewDaemonClientFromConfig(logger.Session("daemon-client"), clientset, cfg),
	}
}

// reaperDeleteTimeout bounds one daemon's answer to a delete.
const reaperDeleteTimeout = 10 * time.Second

// SetArtifactLocator sets the ArtifactLocator for DaemonSet cleanup.
func (r *Reaper) SetArtifactLocator(locator *ArtifactLocator) {
	r.artifactLocator = locator
	r.wire = newWireClient(r.cfg)
}

// Run implements component.Runnable. It reports active pods to the DB,
// deletes pods that the DB has marked for destruction, and asks the artifact
// daemon to drop the artifacts those containers produced.
func (r *Reaper) Run(ctx context.Context) error {
	logger := r.logger.Session("run")

	workerName := fmt.Sprintf("k8s-%s", r.cfg.Namespace)

	// List all pods belonging to this worker.
	labelSelector := fmt.Sprintf("%s=%s", workerLabelKey, workerName)
	pods, err := r.clientset.CoreV1().Pods(r.cfg.Namespace).List(ctx, metav1.ListOptions{
		LabelSelector: labelSelector,
	})
	if err != nil {
		logger.Error("failed-to-list-pods", err)
		return fmt.Errorf("listing pods: %w", err)
	}

	// Proactively delete completed pods (those with exit-status annotation)
	// so check pods and finished builds' pods are reaped without waiting for
	// the full DB GC cycle -- but only once nothing can still need to read
	// that annotation. It is the only durable record of a step's result:
	// engineBuild.Run deliberately leaves job builds "started" on drain so
	// the next web re-attaches, and Container.Attach recovers the result from
	// this annotation. Deleting it while the build is still in flight makes
	// the resumed plan re-execute an already completed step.
	r.notePodsSeen(pods.Items)

	var remainingPods, completedPods []metav1.ObjectMeta
	for _, pod := range pods.Items {
		if _, hasExitStatus := pod.Annotations[exitStatusAnnotationKey]; hasExitStatus {
			completedPods = append(completedPods, pod.ObjectMeta)
			continue
		}
		remainingPods = append(remainingPods, pod.ObjectMeta)
	}

	reapNow, retained := r.splitCompletedPods(logger, completedPods)
	for _, podMeta := range reapNow {
		if err := deleteStepPod(ctx, r.clientset, r.cfg.Namespace, podMeta, metav1.DeleteOptions{}); err != nil {
			if !apierrors.IsNotFound(err) && !r.stepJobsForbidden(logger, err, owningStepJob(podMeta) != "") {
				logger.Error("failed-to-cleanup-completed-pod", err, lager.Data{"pod": podMeta.Name})
			}
		}
	}
	r.releaseCapturedPods(ctx, logger, retained)
	// Last in the pass, whatever else in it fails: an owed end is retried
	// only after the database and destroying work is done (finishOwedPausePods).
	defer r.finishOwedPausePods(ctx, logger, pods.Items, retained)
	// A retained pod is still present in K8s, so it has to be reported as
	// active below. Otherwise UpdateContainersMissingSince marks its
	// container missing and RemoveDestroyingContainers drops the DB row
	// while the pod -- and the annotation -- are still there.
	remainingPods = append(remainingPods, retained...)

	// Collect container handles from remaining (non-completed) pods.
	// When pods have a concourse.ci/handle label (readable pod names),
	// use that as the DB handle. Otherwise fall back to pod.Name for
	// backward compatibility.
	handles := make([]string, len(remainingPods))
	handleToPod := make(map[string]metav1.ObjectMeta, len(remainingPods))
	activePodNames := make([]string, len(remainingPods))
	for i, podMeta := range remainingPods {
		handle := podMeta.Name
		if h, ok := podMeta.Labels[handleLabelKey]; ok && h != "" {
			handle = h
		}
		handles[i] = handle
		handleToPod[handle] = podMeta
		activePodNames[i] = podMeta.Name
	}

	// Report active containers to the DB. This marks containers not in
	// the list as "missing since now" — the first step toward GC.
	err = r.containerRepository.UpdateContainersMissingSince(workerName, handles)
	if err != nil {
		logger.Error("failed-to-update-containers-missing-since", err)
		return fmt.Errorf("updating containers missing since: %w", err)
	}

	// Before the database lets go of a task container, its params Secret. A
	// destroying row whose Secret is not settled is kept for the next pass,
	// and a pass that could not tell drops no destroying row at all: for a
	// container with no pod, that row is the only trace of the Secret.
	unsettled, settled := r.collectStepEnvSecrets(ctx, logger, workerName)

	// Trigger DB-side container destruction for containers whose runtime
	// resource (pod) no longer exists.
	if settled {
		err = r.destroyer.DestroyContainers(workerName, append(append([]string{}, handles...), unsettled...))
		if err != nil {
			logger.Error("failed-to-destroy-containers", err)
			return fmt.Errorf("destroying containers: %w", err)
		}
	}

	// Insert "destroying" records for pods that exist in K8s but have no
	// matching DB container record (orphaned pods). This happens when
	// in-memory check builds finish and their container records are
	// transitioned before the Reaper runs.
	_, err = r.containerRepository.DestroyUnknownContainers(workerName, handles)
	if err != nil {
		logger.Error("failed-to-destroy-unknown-containers", err)
		return fmt.Errorf("destroying unknown containers: %w", err)
	}

	// Find containers the DB has marked for destruction and delete their pods.
	destroying, err := r.containerRepository.FindDestroyingContainers(workerName)
	if err != nil {
		logger.Error("failed-to-find-destroying-containers", err)
		return fmt.Errorf("finding destroying containers: %w", err)
	}

	// One pod that cannot be deleted does not stop the others: it is left
	// for the next pass, and the pass reports the failure once it is over.
	var reaped []string
	var failures []error
	for _, handle := range destroying {
		// Look up the actual pod name from the handle→podName map.
		// If the handle isn't in the map (pod already gone), try
		// deleting by handle directly for backward compatibility.
		podMeta := metav1.ObjectMeta{Name: handle}
		if meta, ok := handleToPod[handle]; ok {
			podMeta = meta
		}
		err := deleteStepPod(ctx, r.clientset, r.cfg.Namespace, podMeta, metav1.DeleteOptions{})
		if err != nil && !apierrors.IsNotFound(err) {
			if !r.stepJobsForbidden(logger, err, owningStepJob(podMeta) != "") {
				logger.Error("failed-to-delete-pod", err, lager.Data{"handle": handle, "pod": podMeta.Name})
				failures = append(failures, fmt.Errorf("deleting pod %s: %w", podMeta.Name, err))
			}
			continue
		}
		reaped = append(reaped, handle)
	}

	// Drop the artifacts the reaped containers produced. A container whose
	// pod is still there keeps them until a pass deletes the pod.
	r.cleanupDaemonSetArtifacts(ctx, logger, reaped)

	r.reapPodlessStepJobs(ctx, logger, workerName)

	if len(failures) > 0 {
		return errors.Join(failures...)
	}
	return nil
}

// stepJobsForbidden reports whether err is the API server refusing this web
// batch/jobs under the exec step runtime, and says so once per process.
// jobCall says the refused call was on a step Job (its list, or the delete
// of the Job that owns a pod): a refusal of anything else, a pause pod's
// delete among them, is never quiet.
//
// Under exec the web creates no step Jobs; it only collects the ones a web
// left behind under job. A Role without batch/jobs list and delete (a chart
// older than this web: the image moves ahead of the chart) cannot, and that
// is not worth an error every pass. Under job a refusal stays an error: that
// runtime cannot work without the grant.
func (r *Reaper) stepJobsForbidden(logger lager.Logger, err error, jobCall bool) bool {
	if !jobCall || r.cfg.StepRuntime == StepRuntimeJob || !apierrors.IsForbidden(err) {
		return false
	}
	if r.stepJobsForbiddenNoted.CompareAndSwap(false, true) {
		logger.Info("step-jobs-not-collected", lager.Data{
			"reason": "the Role lacks batch/jobs list and delete; step Jobs left by the job step runtime will not be collected",
			"error":  err.Error(),
		})
	}
	return true
}

// stepEnvSecretOrphanGrace is how long a task container must have been
// missing from the worker (since missing_since, the first pass that did not
// list its pod) before its params Secret is taken. A web clears missing_since
// before it makes a Secret (MarkPresent), so a container that gets a Secret
// is missing again only once a pass after that fails to list its pod, and the
// grace is then far longer than the moment between the Secret and its pod.
// What is left is a pass that read the departing set before MarkPresent and
// deletes after the Secret was made: the time between that read and its
// DELETE, normally well under a second (ADR-0013 accepts it).
// A step Job's container may have no pod for longer (podlessStepJobGrace);
// its Secret is the Job's, and never taken here.
const stepEnvSecretOrphanGrace = time.Minute

// stepPodSeenFor is how long the reaper remembers whether a handle's pod read
// a params Secret: well past the time a container takes to depart once its
// pod is gone (stepEnvSecretOrphanGrace, or at once when destroying).
const stepPodSeenFor = 30 * time.Minute

// notePodsSeen records, for every listed step pod, whether it reads a params
// Secret, and forgets what it saw longer ago than stepPodSeenFor. A handle's
// pods all come from one spec, so one pod answers for its replacements; a
// later pod that answers otherwise (an older web's, replaced by this one)
// overwrites it.
func (r *Reaper) notePodsSeen(pods []corev1.Pod) {
	now := time.Now()
	r.stepEnvSecretsMu.Lock()
	defer r.stepEnvSecretsMu.Unlock()
	if r.stepEnvSecretsSeen == nil {
		r.stepEnvSecretsSeen = map[string]seenStepPod{}
	}
	for _, pod := range pods {
		handle := pod.Labels[handleLabelKey]
		if handle == "" {
			handle = pod.Name
		}
		// Only a pod that carries the annotation answers: an older web's
		// pod carries none, whatever its params, and its replacement by this
		// web may read a Secret.
		name, said := pod.Annotations[stepEnvSecretAnnotation]
		if !said {
			delete(r.stepEnvSecretsSeen, handle)
			continue
		}
		r.stepEnvSecretsSeen[handle] = seenStepPod{readsSecret: name != "", at: now}
	}
	for handle, seen := range r.stepEnvSecretsSeen {
		if now.Sub(seen.at) > stepPodSeenFor {
			delete(r.stepEnvSecretsSeen, handle)
		}
	}
}

// collectStepEnvSecrets deletes, by name, the params Secret of every task
// container that is leaving the database: destroying, or missing for longer
// than stepEnvSecretOrphanGrace. A Secret is normally deleted with the pod or
// step Job that owns it; this is for one a web left with no owner, by dying
// between making it and making its pod or pointing it at the pod. Such a
// container may have no pod at all, and then the database drops it without
// it ever reaching the destroying pass below (RemoveDestroyingContainers,
// RemoveMissingContainers), so it is collected here, first.
//
// No list of Secrets: each handle names its Secret. Skipped without a call:
// a handle whose pod this process saw lately saying it reads no Secret (the
// annotation present and empty: a task with no params, whose replacements
// have none either), and a handle with a step Job, whose Secret the Job owns and
// which may be pod-less for longer than the grace while its pod waits to be
// made. A handle is asked again on every pass while it stays departing, so a
// Secret a web made after an earlier pass's delete, and then died, is still
// taken. The cost of a pass with any candidate is one Jobs LIST and one
// DELETE per candidate: each departing task container whose pod read a
// Secret or was not seen lately (after a restart, every one), for as long as
// it departs -- until a destroying row is dropped, or the collector drops a
// missing one (--gc-missing-grace-period).
//
// It returns the destroying handles whose Secret is not settled, to be kept
// another pass, and whether it could tell at all.
func (r *Reaper) collectStepEnvSecrets(ctx context.Context, logger lager.Logger, workerName string) ([]string, bool) {
	departing, err := r.containerRepository.FindDepartingContainers(workerName, db.ContainerTypeTask, stepEnvSecretOrphanGrace)
	if err != nil {
		logger.Error("failed-to-find-departing-task-containers", err)
		return nil, false
	}
	var candidates []string
	r.stepEnvSecretsMu.Lock()
	for _, handle := range departing {
		if seen, ok := r.stepEnvSecretsSeen[handle]; ok && !seen.readsSecret {
			continue
		}
		candidates = append(candidates, handle)
	}
	r.stepEnvSecretsMu.Unlock()
	if len(candidates) == 0 {
		return nil, true
	}
	withJobs, ok := r.handlesWithStepJobs(ctx, logger, workerName)
	if !ok {
		return nil, false
	}
	var unsettled []string
	for _, handle := range candidates {
		if withJobs[handle] {
			continue
		}
		if err := deleteStepEnvSecret(ctx, r.clientset, r.cfg.Namespace, handle); err != nil && !r.stepEnvSecretsForbidden(logger, err) {
			logger.Error("failed-to-delete-step-env-secret", err, lager.Data{"handle": handle, "secret": stepEnvSecretName(handle)})
			unsettled = append(unsettled, handle)
		}
	}
	return unsettled, true
}

// handlesWithStepJobs is the handles that have a step Job. Not ok when the
// Jobs cannot be listed for a reason other than a Role without batch/jobs
// (stepJobsForbidden: a web that may not list step Jobs made none): no
// Secret is taken then, as any may be a Job's.
func (r *Reaper) handlesWithStepJobs(ctx context.Context, logger lager.Logger, workerName string) (map[string]bool, bool) {
	jobs, err := r.clientset.BatchV1().Jobs(r.cfg.Namespace).List(ctx, metav1.ListOptions{
		LabelSelector: fmt.Sprintf("%s=%s", workerLabelKey, workerName),
	})
	if err != nil {
		if r.stepJobsForbidden(logger, err, true) {
			return nil, true
		}
		logger.Error("failed-to-list-step-jobs-for-step-env-secrets", err)
		return nil, false
	}
	handles := make(map[string]bool, len(jobs.Items))
	for _, job := range jobs.Items {
		if handle := job.Labels[handleLabelKey]; handle != "" {
			handles[handle] = true
		}
	}
	return handles, true
}

// stepEnvSecretsForbidden reports whether err is the API server refusing this
// web the delete of a step's params Secret, and says so once per process. A
// Role without it (a chart older than this web) let this web make no such
// Secret either, so there is nothing of its own to collect.
func (r *Reaper) stepEnvSecretsForbidden(logger lager.Logger, err error) bool {
	if !apierrors.IsForbidden(err) {
		return false
	}
	if r.stepEnvSecretsForbiddenNoted.CompareAndSwap(false, true) {
		logger.Info("step-env-secrets-not-collected", lager.Data{
			"reason": "the Role lacks secrets delete; a task step's params Secret left without an owner will not be collected",
			"error":  err.Error(),
		})
	}
	return true
}

// podlessStepJobGrace is how old a step Job with no pod must be before the
// reaper takes it: longer than the Job controller needs to create a pod,
// and than a web needs to unsuspend what it created.
const podlessStepJobGrace = 10 * time.Minute

// reapPodlessStepJobs deletes step Jobs that own no pod and have for a
// while: a Job a web created and died before unsuspending, or whose pod the
// cluster took. Everything above keys on pods, so a Job without one is
// invisible to it and would stay forever.
func (r *Reaper) reapPodlessStepJobs(ctx context.Context, logger lager.Logger, workerName string) {
	jobs, err := r.clientset.BatchV1().Jobs(r.cfg.Namespace).List(ctx, metav1.ListOptions{
		LabelSelector: fmt.Sprintf("%s=%s", workerLabelKey, workerName),
	})
	if err != nil {
		if !r.stepJobsForbidden(logger, err, true) {
			logger.Error("failed-to-list-step-jobs", err)
		}
		return
	}
	var running map[string]bool
	for _, job := range jobs.Items {
		if job.DeletionTimestamp != nil || time.Since(job.CreationTimestamp.Time) < podlessStepJobGrace {
			continue
		}
		if _, err := findPodOfJob(ctx, r.clientset, r.cfg.Namespace, job.Name, job.UID); !errors.Is(err, errJobPodNotFound) {
			continue
		}
		if job.Labels[exactExecutionLabelKey] != "" {
			// An exact execution's Job is kept while its build runs, as its
			// pause pod would be on the exec runtime: a Run does not finish a
			// build over an open execution, and a web resuming the step
			// resumes this Job under its UID rather than making another.
			// Unknown is running: the lookup fails closed, and so does a Job
			// that names no build, which nothing can show is over.
			if running == nil {
				running = r.runningBuilds(logger)
			}
			if build := job.Labels[buildIDLabelKey]; build == "" || running[build] || running[unknownBuilds] {
				logger.Debug("keeping-podless-exact-step-job", lager.Data{"job": job.Name, "build": build})
				continue
			}
		}
		logger.Info("deleting-podless-step-job", lager.Data{"job": job.Name, "age": time.Since(job.CreationTimestamp.Time).String()})
		if err := deleteStepJob(ctx, r.clientset, r.cfg.Namespace, job.Name, job.UID); err != nil && !r.stepJobsForbidden(logger, err, true) {
			logger.Error("failed-to-delete-podless-step-job", err, lager.Data{"job": job.Name})
		}
	}
}

// unknownBuilds is the key runningBuilds sets when it cannot say which
// builds are running: every build is then taken to be.
const unknownBuilds = "\x00unknown"

// runningBuilds is the ids of the builds still running, or {unknownBuilds}
// when there is no lookup or it fails.
func (r *Reaper) runningBuilds(logger lager.Logger) map[string]bool {
	if r.buildLookup == nil {
		return map[string]bool{unknownBuilds: true}
	}
	builds, err := r.buildLookup.GetAllStartedBuilds()
	if err != nil {
		logger.Error("failed-to-list-started-builds", err)
		return map[string]bool{unknownBuilds: true}
	}
	running := map[string]bool{}
	for _, build := range builds {
		running[strconv.Itoa(build.ID())] = true
	}
	return running
}

// cleanupDaemonSetArtifacts asks the artifact daemon to drop each destroyed
// container's step directory, steps/<handle>, and the directory of each
// repeat of it that recorded an output, and retires the locator keys recorded
// for it. Best-effort — failures are logged but don't block GC.
//
// The Reaper is handed container handles and the locator is keyed by volume
// handle ("<h>-dir", "<h>-input-N", "<h>-output-<name>"), so the step is found
// through the locator's per-step index, never by looking the handle up as a
// key: no writer records the bare handle.
//
// A step directory a resource cache alias resolves into is never deleted
// here. The cache outlives the get's container by design -- a later build's
// get is a hit because the container is gone and the bytes are not -- and a
// delete would leave the daemon's alias naming nothing. The directory stays
// for the daemon's sweeper, which reclaims it and the aliases into it together
// once nothing has read it for the TTL; only the container's own volume keys
// are forgotten.
func (r *Reaper) cleanupDaemonSetArtifacts(ctx context.Context, logger lager.Logger, handles []string) {
	if len(handles) == 0 || r.artifactLocator == nil || r.wire == nil {
		return
	}

	for _, handle := range handles {
		if strings.HasPrefix(handle, "/") || strings.Contains(handle, "..") || handle == "" {
			continue
		}
		step := r.artifactLocator.Step(handle)
		if len(step.Keys) == 0 {
			// Nothing this web recorded: another web's step, or one from
			// before a restart. The daemon's sweeper reclaims it.
			continue
		}

		if len(step.AliasedBy) > 0 {
			logger.Info("keeping-step-dir-a-resource-cache-resolves-into", lager.Data{
				"handle": handle, "aliases": step.AliasedBy,
			})
			r.artifactLocator.ForgetStep(handle)

			continue
		}

		if len(step.Nodes) == 0 {
			// Recorded before its node was known: no daemon to ask, and an
			// entry naming no node is only growth.
			logger.Info("forgetting-step-recorded-without-a-node", lager.Data{"handle": handle})
			r.artifactLocator.ForgetStep(handle)

			continue
		}

		done := true
		for _, node := range step.Nodes {
			// steps/<handle>, and the directory of each repeat that recorded
			// an output.
			for _, directory := range step.Directories {
				if !r.deleteStepDir(ctx, logger, directory, node) {
					done = false
				}
			}
		}
		if done {
			r.artifactLocator.ForgetStep(handle)
		}
	}
}

// deleteStepDir DELETEs steps/<handle> on one node's daemon and reports
// whether the daemon is finished with it -- deleted, or its final word that
// the bytes are not there. Anything else keeps the locator entries so the next
// sweep retries.
func (r *Reaper) deleteStepDir(ctx context.Context, logger lager.Logger, handle, sourceNode string) bool {
	if r.nodeIPResolver == nil {
		logger.Error("no-node-ip-resolver", nil, lager.Data{"handle": handle})
		return false
	}

	nodeIP, err := daemonAddress(ctx, sourceNode, r.daemonClient, r.nodeIPResolver)
	if err != nil {
		logger.Error("failed-to-resolve-node-ip", err, lager.Data{"node": sourceNode, "handle": handle})
		return false
	}

	// Delete the step directory (not a tar file), bounded per daemon so
	// one silent node cannot stall the whole sweep.
	deleteCtx, cancel := context.WithTimeout(ctx, reaperDeleteTimeout)
	err = r.wire.Delete(deleteCtx, nodeIP, artifactwire.StepsPrefix+handle)
	cancel()

	var refusal *artifactwire.Refusal
	switch {
	case err == nil:
		return true
	case errors.As(err, &refusal):
		// A REFUSED delete is not a done delete. The daemon answers 409
		// when a durable output capture still holds the source, which is
		// the whole point of that refusal -- and the Reaper used to drop
		// the key anyway, so the one caller that could come back and try
		// again forgot the handle instead. The source is not leaked (once
		// the capture releases, the classifier answers unmanaged and the
		// sweeper's TTL reclaims it), but nothing retries, and "the Reaper
		// will clean it up" stops being true for exactly the sources that
		// most need cleaning up. A 5xx is the same: not done, try again.
		if errors.Is(err, artifactwire.ErrHeld) || errors.Is(err, artifactwire.ErrUnavailable) {
			logger.Info("delete-refused-keeping-locator-entry", lager.Data{
				"handle": handle, "node": sourceNode, "status": refusal.Status,
			})

			return false
		}
		// Any other refusal is the daemon's final word about this key: the
		// bytes will not be found under it again, so the entry can go.
		logger.Info("delete-refused-forgetting", lager.Data{
			"handle": handle, "node": sourceNode, "status": refusal.Status,
		})

		return true
	default:
		logger.Error("failed-to-delete-artifact", err, lager.Data{"handle": handle, "node": sourceNode})

		// The bytes are still there and the locator is the only thing that
		// knows where. Forgetting the key now would leave a source no
		// sweep of ours can find again, so the next sweep retries.
		return false
	}
}

// releaseCapturedPods retries the graceful delete Wait owes a capture-selected
// pause Pod (process_control.go: releaseCapturedPod), for Pods the sweep is
// otherwise retaining because their build is still running.
//
// The exit-status annotation on a capture-selected Pod is written only after
// the node acknowledged the outcome, so annotation plus capture step directory
// is exactly "a captured execution that has finished". Its build cannot finish
// until the capture's seal has observed this Pod terminate, so retaining it
// would retain it forever. The delete is graceful -- default DeleteOptions --
// and touches no source: the capture's step directory is on the node, held.
// The Pod stays in the retained set for this sweep; once it is gone, the
// next sweep finds no Pod, as it would after Wait's own delete.
//
// A step Job's pod is owed nothing: its command is its main container, so it
// terminates by itself and the seal sees that. It is never deleted here -- a
// step pod goes only through its Job, with its build -- and until then its
// terminated status is what a web resuming the step reads.
func (r *Reaper) releaseCapturedPods(ctx context.Context, logger lager.Logger, retained []metav1.ObjectMeta) {
	for _, podMeta := range retained {
		if podMeta.Annotations[captureStepAnnotation] == "" || podMeta.DeletionTimestamp != nil || owningStepJob(podMeta) != "" {
			continue
		}
		err := r.clientset.CoreV1().Pods(r.cfg.Namespace).Delete(ctx, podMeta.Name, metav1.DeleteOptions{})
		if err != nil && !apierrors.IsNotFound(err) {
			logger.Error("failed-to-release-captured-pod", err, lager.Data{"pod": podMeta.Name})
		}
	}
}

// finishOwedPausePods retries the end Wait owes a finished Run task's pause
// container (pause_pod_finish.go: recordExitStatus), for Pods the sweep is
// retaining because their build is still running.
//
// The owed mark is written in the same patch as the exit status, after the
// node acknowledged the outcome, so a Pod carrying it is a finished step whose
// result a restarted web reads from the annotation, whatever the Pod's phase.
// A web that died between that patch and its exec leaves the Pod running and
// reserving its requests; this ends it. Only a Pod still Running and not
// already being deleted is asked, and it is read again first: the exec goes
// only to the same Pod (by UID), still in that state. Once the Pod is terminal
// the mark is ignored -- it stays, and Run reads it as "finished, never
// replace" (container.go) -- and the Pod is collected with its build as before.
//
// It runs last in the pass, and bounded: at most finishOwedPerPass Pods within
// finishOwedPassBudget, so Pods on a node that does not answer an exec cannot
// hold up the rest of the pass or every pass after it. A Pod's first failure
// is logged; its repeats are Debug.
func (r *Reaper) finishOwedPausePods(ctx context.Context, logger lager.Logger, pods []corev1.Pod, retained []metav1.ObjectMeta) {
	if r.executor == nil {
		return
	}
	retaining := make(map[string]bool, len(retained))
	for _, podMeta := range retained {
		retaining[podMeta.Name] = true
	}
	budget := r.finishOwedBudget
	if budget == 0 {
		budget = finishOwedPassBudget
	}
	ctx, cancel := context.WithTimeout(ctx, budget)
	defer cancel()

	// Pods whose end has not failed before go first: a few pods on a node
	// that does not answer an exec would otherwise spend every pass's budget
	// on their timeouts, and no other owed pod would ever be asked.
	var fresh, failed []*corev1.Pod
	seen := map[types.UID]bool{}
	for i := range pods {
		pod := &pods[i]
		if !retaining[pod.Name] || !owedAndRunning(pod) {
			continue
		}
		seen[pod.UID] = true
		if r.finishFailuresNoted[pod.UID] {
			failed = append(failed, pod)
		} else {
			fresh = append(fresh, pod)
		}
	}
	asked := 0
	for _, pod := range append(fresh, failed...) {
		if asked == finishOwedPerPass || ctx.Err() != nil {
			logger.Debug("owed-pause-pod-finish-deferred", lager.Data{"pod": pod.Name})
			continue
		}
		asked++
		current, err := r.clientset.CoreV1().Pods(r.cfg.Namespace).Get(ctx, pod.Name, metav1.GetOptions{})
		if err != nil || current.UID != pod.UID || !owedAndRunning(current) {
			continue
		}
		if err := finishPausePod(ctx, r.executor, r.cfg.Namespace, pod.Name); err != nil {
			data := lager.Data{"pod": pod.Name, "error": err.Error()}
			if r.finishFailuresNoted[pod.UID] {
				logger.Debug("failed-to-finish-owed-pause-pod", data)
			} else {
				logger.Info("failed-to-finish-owed-pause-pod", data)
			}
			if r.finishFailuresNoted == nil {
				r.finishFailuresNoted = map[types.UID]bool{}
			}
			r.finishFailuresNoted[pod.UID] = true
			continue
		}
		logger.Info("finished-owed-pause-pod", lager.Data{"pod": pod.Name})
	}
	for uid := range r.finishFailuresNoted {
		if !seen[uid] {
			delete(r.finishFailuresNoted, uid)
		}
	}
}

// The reaper's bound on retrying owed pause pod ends in one pass.
const (
	finishOwedPerPass    = 10
	finishOwedPassBudget = 30 * time.Second
)

// owedAndRunning is a Pod whose pause container is owed its end and still
// runs: Running, not being deleted, carrying the owed mark.
func owedAndRunning(pod *corev1.Pod) bool {
	_, owed := pod.Annotations[pauseFinishOwedAnnotationKey]
	return owed && pod.DeletionTimestamp == nil && pod.Status.Phase == corev1.PodRunning
}

// splitCompletedPods divides pods carrying the exit-status annotation into
// those that can be deleted now and those that must survive this sweep.
//
// A completed pod is safe to delete once its owning build is no longer
// running: nothing will re-attach to it, so the annotation has no reader
// left. Pods with no owning build at all -- in-memory check builds, whose
// builds are finished on drain and never resumed, and the resource-type
// get/put steps they spawn -- carry no build-id label and are always safe.
//
// When the running-build set cannot be determined the split is fail-closed:
// every completed pod is retained and falls through to the DB-driven
// destroying path, which still reaps it once GC marks its container. Erring
// toward a pod that lingers is cheap; erring toward a deleted annotation
// costs a re-executed step.
func (r *Reaper) splitCompletedPods(logger lager.Logger, completed []metav1.ObjectMeta) (reap, retain []metav1.ObjectMeta) {
	if len(completed) == 0 {
		return nil, nil
	}

	ownedByBuild := false
	for _, podMeta := range completed {
		if podMeta.Labels[buildIDLabelKey] != "" {
			ownedByBuild = true
			break
		}
	}

	running := map[string]bool{}
	if ownedByBuild {
		if r.buildLookup == nil {
			logger.Debug("retaining-completed-pods-without-build-lookup", lager.Data{"pods": len(completed)})
			return nil, completed
		}
		builds, err := r.buildLookup.GetAllStartedBuilds()
		if err != nil {
			logger.Error("failed-to-list-started-builds", err)
			return nil, completed
		}
		for _, build := range builds {
			running[strconv.Itoa(build.ID())] = true
		}
	}

	for _, podMeta := range completed {
		// A missing label yields "", which is never a running build id.
		if running[podMeta.Labels[buildIDLabelKey]] {
			retain = append(retain, podMeta)
			continue
		}
		reap = append(reap, podMeta)
	}
	return reap, retain
}
