package jetbridge

// A step run again in place after an interruption (runtime.Repeat).
//
// The step keeps its container, and so its handle and its Job or pod name.
// What the lost run left under those names is disposed of here, before
// anything of the repeat is attached to or made, so the repeat is a first run
// in every other respect: Attach finds nothing, Run makes a new Job or pause
// pod, and the outputs recorded are the new run's. This is the only path that
// removes a pod whose command had started so that the command can be run
// again, and it is taken only for a container whose spec carries a Repeat: a
// task, a get, a put or a check the engine decided to repeat. It removes by
// force only a pod that is terminal (awaitInterruptedPodDead), and it loosens
// nothing for recreatePausePod, which still refuses once the exec transport
// has carried a byte.
//
// The repeat does not keep the step directory. Each repeat writes a
// directory of its own (repeatStepDirectory), so what an interrupted run left
// on its node is under a name no later step is ever told to resolve, whether
// or not it could be deleted.

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"code.cloudfoundry.org/lager/v3"
	"code.cloudfoundry.org/lager/v3/lagerctx"
	"github.com/concourse/concourse/artifactwire"
	"github.com/concourse/concourse/atc/db"
	"github.com/concourse/concourse/atc/runtime"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
)

// repeatLabelKey marks the Job and pod of a step's repeat with the repeat's
// number, for whoever reads the cluster.
const repeatLabelKey = "concourse.ci/interruption-repeat"

// repeatIDLabelKey marks the Job and pod of a step's repeat with the ID of
// the run that made them (runtime.Repeat.ID). Preparing a repeat leaves a Job
// or pod that carries its own ID alone, and replaces any other, whatever
// number it carries: a web that restarted and found nothing of the lost run counts from 1 again,
// and a dead Job labelled repeat 1 is not its repeat 1.
const repeatIDLabelKey = "concourse.ci/interruption-repeat-id"

// interruptedRunGrace is how long a repeat waits for the earlier run to be
// known dead (awaitInterruptedPodDead). It covers the two ways a pod that is
// not yet terminal leaves the API without anyone at the web forcing it:
//
//   - a pod deleted on a node that is still there runs its command through
//     its termination grace (stepJobTerminationGrace) before the kubelet
//     confirms its end;
//   - a pod on a machine that was taken with no notice (a spot VM killed
//     before its kubelet wrote anything) is removed by Kubernetes' pod
//     garbage collector once the cloud's controller has deleted the Node
//     object. The collector runs every 20 seconds, holds a node it finds
//     missing in quarantine for 40 seconds, and removes the node's pods on
//     the first pass after that (kube-controller-manager, podgc:
//     gcCheckPeriod, quarantineTime): up to 80 seconds after the Node object
//     went.
//
// Two minutes is that worst case and half as much again. A variable so a test
// can shorten it.
var interruptedRunGrace = 2 * time.Minute

// stepDirectoryAnnotation names, on the Job and pod of a repeat, the step
// directory that run writes: steps/<value> on its node. A first run's pod has
// no such annotation; its step directory is named by its handle. A web that
// finds the pod after a restart reads its directory here
// (followStepDirectory), and so does the artifact daemon's sweeper, which
// spares the directory of a pod still on its node
// (cmd/artifact-daemon/outputplane: stepDirectoryAnnotation).
const stepDirectoryAnnotation = "concourse.ci/step-directory"

// repeatStepDirectoryInfix joins a handle and a repeat's ID into the name of
// that repeat's step directory.
const repeatStepDirectoryInfix = ".repeat-"

// repeatStepDirectory is the name of the step directory of the repeat with
// this ID: a sibling of the first run's steps/<handle>, never the same
// directory as any other run's. The lost run's partial outputs stay under the
// lost run's name, and only a run that finished files its outputs
// (RecordOutputs), so a later step is told to resolve the finished run's
// directory and no other.
func repeatStepDirectory(handle, id string) string {
	return handle + repeatStepDirectoryInfix + id
}

// validRepeatID reports whether id can name a step directory: it becomes part
// of a path on a node.
func validRepeatID(id string) bool {
	if id == "" || len(id) > 64 {
		return false
	}
	for _, r := range id {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '-', r == '_':
		default:
			return false
		}
	}
	return true
}

// isRepeatStepDirectory reports whether directory names the step directory of
// a repeat of the container with this handle.
func isRepeatStepDirectory(handle, directory string) bool {
	id, ok := strings.CutPrefix(directory, handle+repeatStepDirectoryInfix)
	return ok && validRepeatID(id)
}

// stepDirectory is the name, under steps/, of the directory this container's
// run writes: the handle for a first run, a repeat's own for a repeat.
func (c *Container) stepDirectory() string {
	c.stepDirMu.RLock()
	defer c.stepDirMu.RUnlock()
	if c.stepDir != "" {
		return c.stepDir
	}
	return c.handle
}

// followStepDirectory takes the step directory of a Job or pod this container
// found rather than made, from its annotations. A web that restarted runs the
// step with no Repeat and may find a repeat's pod still running: the outputs
// are where that pod writes them. Only the directory of a repeat of this
// container's own handle is taken; anything else leaves the directory as it
// is.
func (c *Container) followStepDirectory(annotations map[string]string) {
	directory := annotations[stepDirectoryAnnotation]
	c.stepDirMu.Lock()
	defer c.stepDirMu.Unlock()
	switch {
	case directory == "":
		// A first run's pod. A repeat keeps its own directory: it follows no
		// pod but the one it made.
		if c.containerSpec.Repeat == nil {
			c.stepDir = ""
		}
	case isRepeatStepDirectory(c.handle, directory):
		c.stepDir = directory
	}
}

// interruptedRunRemoval bounds the wait for a dead pod removed outright to
// leave the API.
const interruptedRunRemoval = 30 * time.Second

// staleStepDirBudget bounds the request that removes the lost run's step
// directory from a node's artifact daemon.
const staleStepDirBudget = 5 * time.Second

// prepareRepeat names the repeat's own step directory, disposes of what the
// step's lost run left, and decides which nodes the repeat's pod is kept off. It does nothing for a first run. Every
// error it returns but the refusal of an exact execution is a
// runtime.ErrRepeatNotStarted: nothing of the repeat ran.
func (c *Container) prepareRepeat(ctx context.Context) error {
	repeat := c.containerSpec.Repeat
	if repeat == nil {
		return nil
	}
	if c.containerSpec.ExecutionControl != nil {
		return fmt.Errorf("%w: its pod or step Job and whatever outcome it has are left as they are", runtime.ErrNeverRepeated)
	}
	if !validRepeatID(repeat.ID) {
		return repeatNotStarted(fmt.Errorf("repeat %d has the ID %q, which cannot name a step directory of its own", repeat.Number, repeat.ID))
	}
	c.stepDirMu.Lock()
	c.stepDir = repeatStepDirectory(c.handle, repeat.ID)
	c.stepDirMu.Unlock()
	logger := lagerctx.FromContext(ctx).Session("prepare-repeat", lager.Data{
		"handle": c.handle, "repeat": repeat.Number, "repeat-id": repeat.ID, "lost-nodes": repeat.LostNodes,
		"step-directory": repeatStepDirectory(c.handle, repeat.ID),
	})
	// Whatever stops the earlier run being disposed of leaves it not known
	// dead (runtime.ErrEarlierRunMayBeAlive).
	earlier, err := c.discardInterruptedRun(ctx, logger, false)
	if err != nil {
		return repeatNotStarted(fmt.Errorf("%w: %w", runtime.ErrEarlierRunMayBeAlive, err))
	}
	// Every earlier run is known dead. The step is told, so that it does not
	// ask about them again when it ends: by then the repeat's Job or pod
	// stands under the step's name, and would be taken for the lost one.
	runtime.LostRunsDisposed(ctx)
	c.removeStaleStepDirs(ctx, logger, earlier)
	keepOff, err := c.nodesToKeepOff(ctx, logger)
	if err != nil {
		return repeatNotStarted(err)
	}
	c.excludedNodes = keepOff
	// The repeat is set up: what is made next is its own. Until here the
	// step had only asked for it.
	runtime.RepeatStarted(ctx)
	return nil
}

func repeatNotStarted(err error) error {
	if errors.Is(err, runtime.ErrRepeatNotStarted) {
		return err
	}
	return fmt.Errorf("%w: %w", runtime.ErrRepeatNotStarted, err)
}

// ownRepeat reports whether a Job or pod carrying labels was made by this
// run of the step, a repeat.
func (c *Container) ownRepeat(labels map[string]string) bool {
	repeat := c.containerSpec.Repeat
	return repeat != nil && repeat.ID != "" && labels[repeatIDLabelKey] == repeat.ID
}

// lostRunError is the error of a run of this container that an interruption
// took, with the way to show that run dead (runtime.LostRunConfirmer). It
// says and unwraps to exactly what the run returned.
type lostRunError struct {
	cause     error
	container *Container
}

func (e *lostRunError) Error() string { return e.cause.Error() }

func (e *lostRunError) Unwrap() error { return e.cause }

func (e *lostRunError) ConfirmLostRunDead(ctx context.Context) error {
	return e.container.confirmLostRunDead(ctx)
}

// LostRunRepeat is which run of the step was lost (runtime.LostRunCounter).
func (e *lostRunError) LostRunRepeat() int { return e.container.lostRunRepeat() }

// lostRun is err, what a run of this container ended with, carrying the way
// to show the run dead when an interruption is its cause. An interruption
// says the pod was being taken, not that its command has ended. A step that
// is run again has the earlier run shown dead by the repeat's setup
// (prepareRepeat); one that is not run again asks through this error before
// it ends, because the build may be rerun (runtime.ConfirmLostRunDead).
//
// The error of an exact execution is left as it is: nothing of one is ever
// removed here, and its build is never rerun.
func (c *Container) lostRun(err error) error {
	if err == nil || c == nil || c.containerSpec.ExecutionControl != nil {
		return err
	}
	var interruption runtime.InterruptionError
	if !errors.As(err, &interruption) {
		return err
	}
	var carried runtime.LostRunConfirmer
	if errors.As(err, &carried) {
		return err
	}
	return &lostRunError{cause: c.preemptionNoticed(err), container: c}
}

// confirmLostRunDead disposes of what this container's interrupted run left,
// its own Job or pod included, and returns once that run is known dead
// (awaitInterruptedPodDead): the same deletion, the same wait and the same
// refusal as a repeat's setup, for a step with no repeat to come. It can
// hold the end of a step for interruptedRunGrace when the pod neither ends
// nor leaves the API.
//
// It asks by the step's name, so it must not be asked once a repeat of the
// step has been set up: the repeat's Job or pod then stands under that name.
// A repeat's setup says when it has disposed of the earlier runs
// (runtime.LostRunsDisposed), and the step asks about none of them after.
//
// The step keeps to that, and this does not rely on it. The run asked about
// is this container's, and it is bound to that run by its number: a Job or
// pod that carries a later repeat's number is a later run's, and nothing of a
// later run is touched (laterRun). One found there is also the proof that
// this run is dead: a repeat makes nothing until its setup has disposed of
// every run before it. Without the binding, an old interruption asked about
// after its repeat succeeded would delete the repeat's Job or pod and the
// exit it holds, and a web that restarted would run a finished command
// again.
func (c *Container) confirmLostRunDead(ctx context.Context) error {
	logger := lagerctx.FromContext(ctx).Session("confirm-lost-run-dead", lager.Data{"handle": c.handle})
	later, err := c.laterRunMade(ctx)
	if err != nil {
		return fmt.Errorf("%w: %w", runtime.ErrEarlierRunMayBeAlive, err)
	}
	if later {
		logger.Info("a-later-run-of-the-step-disposed-of-this-one")
		return nil
	}
	if _, err := c.discardInterruptedRun(ctx, logger, true); err != nil {
		return fmt.Errorf("%w: %w", runtime.ErrEarlierRunMayBeAlive, err)
	}
	return nil
}

// laterRun reports whether a Job or pod carrying labels was made by a run of
// the step later than this container's: it carries a repeat number greater
// than the number of this container's run (lostRunRepeat). Within one web the
// numbers only go up, and a web that restarted counts on from the number it
// finds.
//
// A check is bound to nothing: it reuses its container, and the number on a
// pod it finds is that of a check before it (noteRunFound), which says
// nothing of which run is later.
func (c *Container) laterRun(labels map[string]string) bool {
	if c.containerSpec.Type == db.ContainerTypeCheck || c.metadata.Type == db.ContainerTypeCheck {
		return false
	}
	number, err := strconv.Atoi(labels[repeatLabelKey])
	return err == nil && number > c.lostRunRepeat()
}

// laterRunMade reports whether a later run of the step left a Job or pod:
// the step's Job on the job step runtime, or any pod that carries the step's
// handle.
func (c *Container) laterRunMade(ctx context.Context) (bool, error) {
	if c.jobRuntime() {
		job, err := c.clientset.BatchV1().Jobs(c.config.Namespace).Get(ctx, c.podName, metav1.GetOptions{})
		if err != nil && !apierrors.IsNotFound(err) {
			return false, fmt.Errorf("reading the step job: %w", err)
		}
		if err == nil && c.laterRun(job.Labels) {
			return true, nil
		}
	}
	pods, err := c.stepPods(ctx)
	if err != nil {
		return false, fmt.Errorf("listing the step's pods: %w", err)
	}
	for i := range pods {
		if c.laterRun(pods[i].Labels) {
			return true, nil
		}
	}
	return false, nil
}

// discardInterruptedRun deletes what the step's earlier runs left, by an
// ordinary deletion, and waits until each is known dead: the step's Job (job
// step runtime) and every pod that carries the step's handle, whichever step
// runtime made it and whether or not a Job still owns it (stepPods). It
// returns the step directories of the earlier runs whose Job or pod was
// there to name one.
//
// A repeat's setup leaves what the repeat itself made. With own set, what
// this container's own run made is disposed of as well: the run is over, and
// nothing follows it.
//
// Either way nothing of a later run is touched (laterRun): a later repeat may
// have been made between the look that found none and this.
func (c *Container) discardInterruptedRun(ctx context.Context, logger lager.Logger, own bool) ([]string, error) {
	spared := func(labels map[string]string) bool {
		return (!own && c.ownRepeat(labels)) || (own && c.laterRun(labels))
	}
	var earlier []string
	noteDirectory := func(annotations map[string]string) {
		if directory := annotations[stepDirectoryAnnotation]; isRepeatStepDirectory(c.handle, directory) {
			earlier = append(earlier, directory)
		}
	}
	pods := c.clientset.CoreV1().Pods(c.config.Namespace)

	// The step's Job goes first: while it is there its controller answers a
	// deleted pod with another.
	deletedJobs := map[types.UID]bool{}
	if c.jobRuntime() {
		job, err := c.clientset.BatchV1().Jobs(c.config.Namespace).Get(ctx, c.podName, metav1.GetOptions{})
		switch {
		case apierrors.IsNotFound(err):
		case err != nil:
			return nil, fmt.Errorf("reading the step job of the earlier run: %w", err)
		case spared(job.Labels):
			return nil, nil
		default:
			noteDirectory(job.Annotations)
			logger.Info("deleting-interrupted-step-job", lager.Data{"job": job.Name, "uid": job.UID})
			if err := deleteStepJob(ctx, c.clientset, c.config.Namespace, job.Name, job.UID); err != nil {
				return nil, err
			}
			deletedJobs[job.UID] = true
		}
	}
	// On the exec step runtime a Job is one the job step runtime left
	// before the web was switched, and it may have no pod yet.
	if err := c.removeStepJobsOfTheOtherRuntime(ctx); err != nil {
		return nil, err
	}
	// Every pod that carries the step's handle is an earlier run's: the
	// Job's pod, a pod whose Job went before it did, a pause pod, and a pod
	// the other step runtime made before the web was switched (stepPods).
	listed, err := c.stepPods(ctx)
	if err != nil {
		return nil, fmt.Errorf("listing the pods of the earlier run: %w", err)
	}
	var left []corev1.Pod
	seen := map[types.UID]bool{}
	deletedOwner := false
	for _, pod := range listed {
		if spared(pod.Labels) {
			continue
		}
		seen[pod.UID] = true
		// A Job still there that owns the pod (one the other step runtime
		// made) is deleted before its pod is, for the same reason. A pod
		// that is already terminating says nothing of its Job: the web
		// deletes the pod alone when it meets one it cannot follow, and the
		// Job is then still there to answer.
		if job, uid := owningStepJobRef(pod.ObjectMeta); job != "" && !deletedJobs[uid] {
			logger.Info("deleting-interrupted-step-job", lager.Data{"job": job, "uid": uid})
			if err := deleteStepJob(ctx, c.clientset, c.config.Namespace, job, uid); err != nil {
				return nil, err
			}
			deletedJobs[uid] = true
			deletedOwner = true
		}
		left = append(left, pod)
	}
	// A Job that was there when the pods were listed may have made a pod
	// since. With the Job gone nothing makes another, so one more list is
	// the whole of what the earlier runs left.
	if deletedOwner {
		again, err := c.stepPods(ctx)
		if err != nil {
			return nil, fmt.Errorf("listing the pods of the earlier run: %w", err)
		}
		for _, pod := range again {
			if !spared(pod.Labels) && !seen[pod.UID] {
				left = append(left, pod)
			}
		}
	}

	for i := range left {
		noteDirectory(left[i].Annotations)
		// An ordinary deletion: the pod leaves the API only once its kubelet
		// has confirmed its containers ended. A Job's pods are deleted this
		// way by the Job's deletion; one the Job no longer owns is not.
		if left[i].DeletionTimestamp == nil {
			logger.Info("deleting-interrupted-pod", lager.Data{"pod": left[i].Name, "phase": string(left[i].Status.Phase)})
			uid := left[i].UID
			err := pods.Delete(ctx, left[i].Name, metav1.DeleteOptions{Preconditions: &metav1.Preconditions{UID: &uid}})
			if err != nil && !apierrors.IsNotFound(err) && !apierrors.IsConflict(err) {
				return nil, fmt.Errorf("deleting pod %s of the earlier run: %w", left[i].Name, err)
			}
		}
		if err := c.awaitInterruptedPodDead(ctx, logger, &left[i]); err != nil {
			return nil, err
		}
	}
	return earlier, nil
}

// awaitInterruptedPodDead returns once one pod of the earlier run is known
// dead, so that the repeat is a second command and never a second copy of a
// live one. An interruption says the pod was being taken, not that its
// command has ended: a pod being deleted on a node that stopped answering is
// an interruption while its command still runs. The earlier run is known
// dead only when
//
//   - its pod is terminal (Succeeded or Failed): Kubernetes says no container
//     of it runs. The kubelet wrote that, or the pod garbage collector did on
//     its way to removing the pod of a node that no longer exists; or
//   - its pod has left the API. The web deleted it without force, so
//     Kubernetes removed it: the pod's kubelet confirmed the containers
//     ended; or the pod was never bound to a node, and the API server removes
//     such a pod at once; or Kubernetes' pod garbage collector removed the
//     pod of a node that no longer exists; or an operator forced it away.
//
// The web takes Kubernetes' word (or the operator's) in both and makes no
// judgement of its own about the node. In particular a Node object that no
// longer exists is not proof: deleting the object stops no machine, and a
// machine cut off from the API server goes on running its containers. A pod
// on such a node is waited on like any other.
//
// A terminal pod is an object with nothing running, and is removed with no
// grace. No other pod is ever forced. One that is neither terminal nor gone
// after interruptedRunGrace is left as it is and the repeat is refused: its
// node may still be running the command.
//
// What this cannot see: Kubernetes itself removes the pods of a node whose
// Node object is gone, without asking the machine. A Node object deleted by
// hand while its machine still runs therefore ends with the pod removed and
// the repeat run beside a command that may still be alive. Nothing inside
// Kubernetes tells that case from a machine that is gone.
func (c *Container) awaitInterruptedPodDead(ctx context.Context, logger lager.Logger, lost *corev1.Pod) error {
	pods := c.clientset.CoreV1().Pods(c.config.Namespace)
	graceEnds := time.Now().Add(interruptedRunGrace)
	var removalEnds time.Time
	poll := 50 * time.Millisecond
	for {
		pod, err := pods.Get(ctx, lost.Name, metav1.GetOptions{})
		if apierrors.IsNotFound(err) || (err == nil && pod.UID != lost.UID) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("waiting for pod %s of the earlier run to end: %w", lost.Name, err)
		}
		if removalEnds.IsZero() {
			if podTerminal(pod) {
				logger.Info("removing-terminal-interrupted-pod", lager.Data{"pod": pod.Name, "node": pod.Spec.NodeName, "phase": string(pod.Status.Phase)})
				noGrace := int64(0)
				uid := pod.UID
				err := pods.Delete(ctx, pod.Name, metav1.DeleteOptions{
					GracePeriodSeconds: &noGrace, Preconditions: &metav1.Preconditions{UID: &uid},
				})
				if err != nil && !apierrors.IsNotFound(err) && !apierrors.IsConflict(err) {
					return fmt.Errorf("removing pod %s of the earlier run: %w", lost.Name, err)
				}
				removalEnds = time.Now().Add(interruptedRunRemoval)
				continue
			}
			if time.Now().After(graceEnds) {
				logger.Info("interrupted-pod-may-be-alive", lager.Data{"pod": pod.Name, "node": pod.Spec.NodeName, "phase": string(pod.Status.Phase)})
				return fmt.Errorf("%w: pod %s of the earlier run, on node %s, has not ended and has not left the API after %s: "+
					"the node may still be running the command, so the pod is left as it is and nothing is run beside it",
					runtime.ErrRepeatNotStarted, pod.Name, pod.Spec.NodeName, interruptedRunGrace)
			}
		} else if time.Now().After(removalEnds) {
			return fmt.Errorf("pod %s of the earlier run is still present %s after its removal", lost.Name, interruptedRunRemoval)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(poll):
		}
		if poll < time.Second {
			poll *= 2
		}
	}
}

// podTerminal reports whether Kubernetes says no container of pod runs.
func podTerminal(pod *corev1.Pod) bool {
	return pod.Status.Phase == corev1.PodSucceeded || pod.Status.Phase == corev1.PodFailed
}

// removeStaleStepDirs asks the artifact daemon of each lost node, if it still
// answers, to delete the step directories the earlier runs left there: the
// first run's, and that of each earlier repeat whose pod was still there to
// say so. Disk hygiene, and best effort. Nothing depends on it: the repeat
// writes a directory of its own, so a directory left here is one no step is
// told to resolve, and the node's sweeper removes it once its pod is gone and
// it has not been read for the TTL.
func (c *Container) removeStaleStepDirs(ctx context.Context, logger lager.Logger, earlier []string) {
	backend, ok := c.storageBackend.(*DaemonSetBackend)
	if !ok || backend == nil || backend.wire == nil || backend.nodeIPResolver == nil {
		return
	}
	own := c.stepDirectory()
	directories := []string{}
	for _, directory := range append([]string{c.handle}, earlier...) {
		if directory != own && !slices.Contains(directories, directory) {
			directories = append(directories, directory)
		}
	}
	for _, node := range c.containerSpec.Repeat.LostNodes {
		removeCtx, cancel := context.WithTimeout(ctx, staleStepDirBudget)
		host, err := daemonAddress(removeCtx, node, backend.daemonClient, backend.nodeIPResolver)
		for _, directory := range directories {
			if err != nil {
				break
			}
			err = backend.wire.Delete(removeCtx, host, artifactwire.StepsPrefix+directory)
			if errors.Is(err, artifactwire.ErrNotFound) {
				err = nil
			}
		}
		cancel()
		if err != nil {
			logger.Info("stale-step-directory-left", lager.Data{"node": node, "error": err.Error()})
		}
	}
}

// nodesToKeepOff is the lost nodes, which the repeat's pod is required to
// keep off when another node can take it, and every node that is being
// terminated, a lost one included, which it is kept off in any case.
//
// A node can take a step pod when it exists, is Ready and schedulable, is not
// being terminated (it carries no notice of its preemption and no taint of a
// node Kubernetes has lost: nodeBeingTerminated), carries the required step
// node label if one is configured, and has a ready artifact daemon. Other
// taints and free capacity are not judged here: a pod they keep off every
// node waits out the scheduling timeout and ends as a repeat that was not
// started (repeatUnschedulable).
//
//   - Another node can take it: the lost nodes are kept off.
//   - Only lost nodes can (one node, back and ready): the repeat is let back
//     onto those of them that can, for there is nowhere else. A lost node
//     that cannot take it is still kept off.
//   - No node can: an error, at once. The repeat's pod would only wait.
//
// Nodes are read only where the web may list them (it may with execution
// control on; otherwise its role grants get alone and nothing is learned of
// them here).
//
// What cannot be learned (no nodes listed, no ready daemon known) is not held
// against a node, and with nothing learned at all the exclusion stands.
func (c *Container) nodesToKeepOff(ctx context.Context, logger lager.Logger) ([]string, error) {
	lost := c.containerSpec.Repeat.LostNodes
	if len(lost) == 0 {
		return nil, nil
	}
	discoveryCtx, cancel := context.WithTimeout(ctx, discoveryTimeout)
	defer cancel()

	// daemons is the nodes with a ready artifact daemon, nil when unknown.
	var daemons map[string]bool
	if backend, ok := c.storageBackend.(*DaemonSetBackend); ok && backend != nil && backend.daemonClient != nil {
		if endpoints, err := backend.daemonClient.daemonEndpoints(discoveryCtx); err == nil && len(endpoints) > 0 {
			daemons = map[string]bool{}
			for _, endpoint := range endpoints {
				if endpoint.Node == "" {
					// A daemon on a node that is not named could be anywhere.
					daemons = nil
					break
				}
				daemons[endpoint.Node] = true
			}
		}
	}
	// nodes is the nodes that exist and take pods, nil when unknown.
	// terminating is the nodes that are going or gone by their own Node
	// object's word (nodeBeingTerminated): none of them can take the repeat,
	// and the repeat's pod is kept off each by name, since a pod that
	// tolerates the taint, or one placed before the daemon's label was
	// dropped, could still land there.
	var nodes map[string]bool
	var terminating []string
	now := time.Now()
	required := c.config.RequiredStepNode
	if listed, err := c.clientset.CoreV1().Nodes().List(discoveryCtx, metav1.ListOptions{}); err == nil && len(listed.Items) > 0 {
		nodes = map[string]bool{}
		for i := range listed.Items {
			node := &listed.Items[i]
			if nodeBeingTerminated(node, now) {
				// Whether or not it is also among the lost: the lost are let
				// go of when only they can take the repeat, and this one is
				// not to be.
				terminating = append(terminating, node.Name)
				continue
			}
			if node.Spec.Unschedulable || !nodeReady(node) {
				continue
			}
			if required != nil && node.Labels[required.Key] != required.Value {
				continue
			}
			nodes[node.Name] = true
		}
	}
	if nodes == nil && daemons == nil {
		return lost, nil
	}
	if nodes == nil {
		// The nodes could not be listed, but the lost ones are known by name
		// and the web may read a node by name.
		for _, name := range lost {
			if node, err := c.clientset.CoreV1().Nodes().Get(discoveryCtx, name, metav1.GetOptions{}); err == nil && nodeBeingTerminated(node, now) {
				terminating = append(terminating, name)
			}
		}
	}

	canTake := func(node string) bool {
		return !slices.Contains(terminating, node) && (nodes == nil || nodes[node]) && (daemons == nil || daemons[node])
	}
	isLost := map[string]bool{}
	for _, node := range lost {
		isLost[node] = true
	}
	candidates := nodes
	if candidates == nil {
		candidates = daemons
	}
	backOnLost := false
	for node := range candidates {
		if !canTake(node) {
			continue
		}
		if !isLost[node] {
			// The lost and the terminating, each named once.
			keepOff := slices.Clone(lost)
			for _, node := range terminating {
				if !isLost[node] {
					keepOff = append(keepOff, node)
				}
			}
			return keepOff, nil
		}
		backOnLost = true
	}
	if backOnLost {
		// Let back onto the lost nodes that can take it, and onto no other:
		// one that is being terminated, or cannot take a step pod for any
		// other reason, is still kept off.
		keepOff := slices.Clone(terminating)
		for _, node := range lost {
			if !canTake(node) && !slices.Contains(keepOff, node) {
				keepOff = append(keepOff, node)
			}
		}
		logger.Info("no-other-node-for-repeat", lager.Data{"lost-nodes": lost, "kept-off": keepOff})
		return keepOff, nil
	}
	which := "no node is ready and schedulable with a ready artifact daemon"
	if required != nil {
		which = fmt.Sprintf("no node labelled %s=%s is ready and schedulable with a ready artifact daemon", required.Key, required.Value)
	}
	return nil, runtime.NoNodeForRepeat(fmt.Errorf("%w: %s, so its pod would never be scheduled", runtime.ErrRepeatNotStarted, which))
}

func nodeReady(node *corev1.Node) bool {
	for _, condition := range node.Status.Conditions {
		if condition.Type == corev1.NodeReady {
			return condition.Status == corev1.ConditionTrue
		}
	}
	// A node that reports no Ready condition is not held to be unready.
	return true
}

// repeatUnschedulable marks err, a repeat's pod that was never scheduled, as
// a repeat that was not started. The lost nodes are kept off it, so the
// cluster that ran the first run may have no node for the second (a taint, no
// free capacity, a selector). A first run's scheduling timeout is left as it
// is.
func (c *Container) repeatUnschedulable(err error) error {
	if err == nil || c == nil || c.containerSpec.Repeat == nil {
		return err
	}
	kept := "no node"
	if len(c.excludedNodes) > 0 {
		kept = strings.Join(c.excludedNodes, ", ")
	}
	return runtime.NoNodeForRepeat(fmt.Errorf("%w: its pod, kept off %s, was not scheduled: %w", runtime.ErrRepeatNotStarted, kept, err))
}

// inputLostOnRepeat marks err, the failure of a repeat's pod to start, as an
// input lost with the node when the pod's fetch init is what failed. The
// repeat's pod is on another node, where the fetch init asks the artifact
// daemon for the step's inputs; one whose only copy was on the lost node is
// not there to fetch. A first run's fetch failure is left as it is: no node
// was lost.
func (c *Container) inputLostOnRepeat(pod *corev1.Pod, err error) error {
	if err == nil || c == nil || c.containerSpec.Repeat == nil {
		return err
	}
	if name, _, failed := failedInitContainer(pod); !failed || name != fetchInitContainerName {
		return err
	}
	return fmt.Errorf("%w: the step's inputs could not be fetched on node %s: %w", runtime.ErrInputLost, pod.Spec.NodeName, err)
}

// keepOffNodes adds to affinity the requirement that the pod's node is none of
// nodes, by name, in every term of the required node selector.
func keepOffNodes(affinity *corev1.Affinity, nodes []string) *corev1.Affinity {
	if len(nodes) == 0 {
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
	// Terms are ORed, so the requirement goes into every one of them. A node
	// field requirement takes exactly one value, so there is one per node.
	for i := range selector.NodeSelectorTerms {
		for _, node := range nodes {
			selector.NodeSelectorTerms[i].MatchFields = append(selector.NodeSelectorTerms[i].MatchFields, corev1.NodeSelectorRequirement{
				Key: "metadata.name", Operator: corev1.NodeSelectorOpNotIn, Values: []string{node},
			})
		}
	}
	return affinity
}
