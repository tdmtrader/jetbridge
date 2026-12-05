package jetbridge

// A step run again in place after an interruption (runtime.Repeat).
//
// The step keeps its container, and so its handle, its Job or pod name and
// its step directory. What the lost run left under those names is disposed of
// here, before anything of the repeat is attached to or made, so the repeat
// is a first run in every other respect: Attach finds nothing, Run makes a
// new Job or pause pod, and the outputs recorded are the new run's. This is
// the only path that removes a pod whose command had started so that the
// command can be run again, and it is taken only for a container whose spec
// carries a Repeat: a task, a get or a check the engine decided to repeat. It
// loosens nothing for recreatePausePod, which still refuses once the exec
// transport has carried a byte.

import (
	"context"
	"errors"
	"fmt"
	"time"

	"code.cloudfoundry.org/lager/v3"
	"code.cloudfoundry.org/lager/v3/lagerctx"
	"github.com/concourse/concourse/artifactwire"
	"github.com/concourse/concourse/atc/runtime"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// repeatLabelKey marks the Job and pod of a step's repeat with the repeat's
// number, for whoever reads the cluster.
const repeatLabelKey = "concourse.ci/interruption-repeat"

// repeatIDLabelKey marks the Job and pod of a step's repeat with the ID of
// the run that made them (runtime.Repeat.ID). Preparing a repeat leaves a Job
// or pod that carries its own ID alone, and replaces any other, whatever
// number it carries: a web that restarted counts its repeats from 1 again,
// and a dead Job labelled repeat 1 is not its repeat 1.
const repeatIDLabelKey = "concourse.ci/interruption-repeat-id"

// interruptedRunGrace is how long a repeat waits for the lost run's pod to
// go before removing it outright. A pod that was deleted on a node that is
// still there may run its command through its termination grace, and the
// repeat does not start beside it; a pod on a node that is gone never goes.
// A variable so a test can shorten it.
var interruptedRunGrace = time.Duration(stepJobTerminationGrace+15) * time.Second

// interruptedRunRemoval bounds the wait for a pod removed outright to leave
// the API.
const interruptedRunRemoval = 30 * time.Second

// staleStepDirBudget bounds the request that removes the lost run's step
// directory from a node's artifact daemon.
const staleStepDirBudget = 5 * time.Second

// prepareRepeat disposes of what the step's lost run left and decides which
// nodes the repeat's pod is kept off. It does nothing for a first run.
func (c *Container) prepareRepeat(ctx context.Context) error {
	repeat := c.containerSpec.Repeat
	if repeat == nil {
		return nil
	}
	if c.containerSpec.ExecutionControl != nil {
		return fmt.Errorf("%w: the outcome of one lost with its node stays unresolved", runtime.ErrNeverRepeated)
	}
	logger := lagerctx.FromContext(ctx).Session("prepare-repeat", lager.Data{
		"handle": c.handle, "repeat": repeat.Number, "repeat-id": repeat.ID, "lost-nodes": repeat.LostNodes,
	})
	if err := c.discardInterruptedRun(ctx, logger); err != nil {
		return fmt.Errorf("removing the step's lost run before running it again: %w", err)
	}
	c.removeStaleStepDirs(ctx, logger)
	c.excludedNodes = c.nodesToKeepOff(ctx, logger)
	return nil
}

// ownRepeat reports whether a Job or pod carrying labels was made by this
// run of the step.
func (c *Container) ownRepeat(labels map[string]string) bool {
	id := c.containerSpec.Repeat.ID
	return id != "" && labels[repeatIDLabelKey] == id
}

// discardInterruptedRun deletes the Job (job step runtime) or the pause pod
// (exec step runtime) of the step's earlier run and waits for its pod to be
// gone.
func (c *Container) discardInterruptedRun(ctx context.Context, logger lager.Logger) error {
	pods := c.clientset.CoreV1().Pods(c.config.Namespace)

	var left []corev1.Pod
	if c.jobRuntime() {
		job, err := c.clientset.BatchV1().Jobs(c.config.Namespace).Get(ctx, c.podName, metav1.GetOptions{})
		switch {
		case apierrors.IsNotFound(err):
		case err != nil:
			return fmt.Errorf("reading the step job: %w", err)
		case c.ownRepeat(job.Labels):
			return nil
		default:
			logger.Info("deleting-interrupted-step-job", lager.Data{"job": job.Name, "uid": job.UID})
			if err := deleteStepJob(ctx, c.clientset, c.config.Namespace, job.Name, job.UID); err != nil {
				return err
			}
		}
		listed, err := pods.List(ctx, metav1.ListOptions{LabelSelector: jobNameLabelKey + "=" + c.podName})
		if err != nil {
			return fmt.Errorf("listing the step job's pods: %w", err)
		}
		for _, pod := range listed.Items {
			if !c.ownRepeat(pod.Labels) {
				left = append(left, pod)
			}
		}
	} else {
		pod, err := pods.Get(ctx, c.podName, metav1.GetOptions{})
		switch {
		case apierrors.IsNotFound(err):
			return nil
		case err != nil:
			return fmt.Errorf("reading the step's pod: %w", err)
		case c.ownRepeat(pod.Labels):
			return nil
		}
		logger.Info("deleting-interrupted-pause-pod", lager.Data{"pod": pod.Name, "phase": string(pod.Status.Phase)})
		uid := pod.UID
		err = pods.Delete(ctx, pod.Name, metav1.DeleteOptions{Preconditions: &metav1.Preconditions{UID: &uid}})
		if err != nil && !apierrors.IsNotFound(err) && !apierrors.IsConflict(err) {
			return fmt.Errorf("deleting the step's pod: %w", err)
		}
		left = append(left, *pod)
	}

	for i := range left {
		if err := c.awaitInterruptedPodGone(ctx, logger, &left[i]); err != nil {
			return err
		}
	}
	return nil
}

// awaitInterruptedPodGone waits for one pod of the lost run to leave the API.
// A pod that is terminal has no command left and is removed at once; any
// other is given interruptedRunGrace to end, and then removed with no grace.
func (c *Container) awaitInterruptedPodGone(ctx context.Context, logger lager.Logger, lost *corev1.Pod) error {
	pods := c.clientset.CoreV1().Pods(c.config.Namespace)
	graceEnds := time.Now().Add(interruptedRunGrace)
	var removalEnds time.Time
	for {
		pod, err := pods.Get(ctx, lost.Name, metav1.GetOptions{})
		if apierrors.IsNotFound(err) || (err == nil && pod.UID != lost.UID) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("waiting for pod %s of the lost run to go: %w", lost.Name, err)
		}
		terminal := pod.Status.Phase == corev1.PodSucceeded || pod.Status.Phase == corev1.PodFailed
		if removalEnds.IsZero() && (terminal || time.Now().After(graceEnds)) {
			logger.Info("removing-interrupted-pod", lager.Data{"pod": pod.Name, "node": pod.Spec.NodeName, "phase": string(pod.Status.Phase)})
			noGrace := int64(0)
			uid := pod.UID
			err := pods.Delete(ctx, pod.Name, metav1.DeleteOptions{
				GracePeriodSeconds: &noGrace, Preconditions: &metav1.Preconditions{UID: &uid},
			})
			if err != nil && !apierrors.IsNotFound(err) && !apierrors.IsConflict(err) {
				return fmt.Errorf("removing pod %s of the lost run: %w", lost.Name, err)
			}
			removalEnds = time.Now().Add(interruptedRunRemoval)
			continue
		}
		if !removalEnds.IsZero() && time.Now().After(removalEnds) {
			return fmt.Errorf("pod %s of the lost run is still present %s after its removal", lost.Name, interruptedRunRemoval)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(100 * time.Millisecond):
		}
	}
}

// removeStaleStepDirs asks the artifact daemon of each lost node, if it still
// answers, to delete the step's directory. The lost run may have written part
// of an output there, and a daemon resolves a key from its own disk before it
// asks a peer, so a later step landing on that node could otherwise be handed
// the lost run's partial output. Best effort: a node that is gone has no
// daemon to ask, and its directory goes with it or to the sweeper.
func (c *Container) removeStaleStepDirs(ctx context.Context, logger lager.Logger) {
	backend, ok := c.storageBackend.(*DaemonSetBackend)
	if !ok || backend == nil || backend.wire == nil || backend.nodeIPResolver == nil {
		return
	}
	for _, node := range c.containerSpec.Repeat.LostNodes {
		removeCtx, cancel := context.WithTimeout(ctx, staleStepDirBudget)
		host, err := daemonAddress(removeCtx, node, backend.daemonClient, backend.nodeIPResolver)
		if err == nil {
			err = backend.wire.Delete(removeCtx, host, artifactwire.StepsPrefix+c.handle)
		}
		cancel()
		if err != nil && !errors.Is(err, artifactwire.ErrNotFound) {
			logger.Info("stale-step-directory-left", lager.Data{"node": node, "error": err.Error()})
		}
	}
}

// nodesToKeepOff is the lost nodes, which the repeat's pod is required to
// keep off -- unless the artifact daemons say there is nowhere else: every
// ready daemon is on a lost node. A step pod only schedules onto a node with
// a ready daemon, so the exclusion would then leave the repeat unschedulable
// on a cluster whose one node came back. With no daemon to ask, or none
// ready, the exclusion stands.
func (c *Container) nodesToKeepOff(ctx context.Context, logger lager.Logger) []string {
	lost := c.containerSpec.Repeat.LostNodes
	if len(lost) == 0 {
		return nil
	}
	backend, ok := c.storageBackend.(*DaemonSetBackend)
	if !ok || backend == nil || backend.daemonClient == nil {
		return lost
	}
	discoveryCtx, cancel := context.WithTimeout(ctx, discoveryTimeout)
	defer cancel()
	endpoints, err := backend.daemonClient.daemonEndpoints(discoveryCtx)
	if err != nil || len(endpoints) == 0 {
		return lost
	}
	isLost := map[string]bool{}
	for _, node := range lost {
		isLost[node] = true
	}
	for _, endpoint := range endpoints {
		if endpoint.Node == "" || !isLost[endpoint.Node] {
			return lost
		}
	}
	logger.Info("no-other-node-for-repeat", lager.Data{"lost-nodes": lost})
	return nil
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
