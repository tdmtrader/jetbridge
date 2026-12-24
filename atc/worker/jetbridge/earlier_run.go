package jetbridge

// What the earlier runs of a step left, asked wherever the runtime is about
// to make a pod or a Job for the step.
//
// A repeat is told it is one (runtime.Repeat) and disposes of the earlier
// runs before it makes anything (prepareRepeat). A step run with no repeat
// can meet an earlier run all the same: a web that restarted runs the step
// from the top, and a check reuses its container. Such a step found what the
// earlier run left only under the step's own Job or pod name. A Job's pod
// that outlived its Job (an interrupted Wait deletes the Job on its way out,
// and the pod terminates for as long as its node takes) was under no name it
// looked at, and a new Job was made beside it.
//
// The rule is one, and the repeat's:
//
//   - Every pod of the step carries the step's handle (handleLabelKey), on
//     either step runtime, with or without a Job. stepPods lists them, and it
//     is what a repeat's setup disposes of (discardInterruptedRun) and what a
//     creation with no repeat looks at (earlierRunLeft).
//   - A creation with no repeat that finds a pod of an earlier run that is
//     being deleted, or that was lost, makes nothing. It ends with that pod's
//     interruption. One it finds running, with no deletion asked of it, is a
//     pod it cannot follow: it deletes that pod first and then says so
//     (deleteUnfollowedPod). The step is then repeated like any interrupted step: the
//     repeat's setup deletes the pod without force, waits until it is known
//     dead, refuses when it is not, keeps the repeat off its node and names
//     the repeat a step directory of its own. Nothing here waits, so an
//     aborted build or a step past its timeout ends at once.
//   - A run that may not be the step's first and found nothing writes a step
//     directory of its own all the same (nameLaterRunDirectory): what a run
//     before it left on another node is then under a name no later step is
//     told to resolve.
//
// A first run pays nothing for this. Its container was made for it, so its
// handle is new and no pod can carry it: nothing is listed, and its pod and
// its directory are what they were. A container found already made (a web
// before this one had it, or it is a check's) pays one list of pods by label
// when a Job or pause pod is made for it.
//
// An exact execution is not looked at. Nothing of one is removed or run again
// here, and its lost outcome stays unresolved.

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"strconv"
	"time"

	"github.com/concourse/concourse/atc/db"
	"github.com/concourse/concourse/atc/runtime"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
)

// stepPods lists every pod that carries this step's handle: the pause pod of
// the exec step runtime, the pod of a step Job, and a Job's pod whose Job is
// gone.
// removeStepJobsOfTheOtherRuntime deletes every step Job that carries the
// step's handle, for a web on the exec step runtime, which makes none: a Job
// there is one a web left under the job step runtime before it was switched.
// Such a Job may have no pod yet and still make one, so the step's pods say
// nothing of it. It is deleted by its UID before the pods are listed; with
// the Job gone nothing makes another pod, and the list that follows is the
// whole of what the earlier runs left.
//
// A list or a deletion that is refused is an error: that the web may not
// look does not show there is no Job.
func (c *Container) removeStepJobsOfTheOtherRuntime(ctx context.Context) error {
	if c.jobRuntime() {
		return nil
	}
	handle := c.handle
	if len(handle) > 63 {
		handle = handle[:63]
	}
	jobs, err := c.clientset.BatchV1().Jobs(c.config.Namespace).List(ctx, metav1.ListOptions{
		LabelSelector: handleLabelKey + "=" + handle,
	})
	if err != nil {
		return fmt.Errorf("listing the step jobs an earlier run left: %w", err)
	}
	for i := range jobs.Items {
		job := &jobs.Items[i]
		if err := deleteStepJob(ctx, c.clientset, c.config.Namespace, job.Name, job.UID); err != nil {
			return err
		}
	}
	return nil
}

func (c *Container) stepPods(ctx context.Context) ([]corev1.Pod, error) {
	handle := c.handle
	if len(handle) > 63 {
		// As buildPodLabels cuts it.
		handle = handle[:63]
	}
	listed, err := c.clientset.CoreV1().Pods(c.config.Namespace).List(ctx, metav1.ListOptions{
		LabelSelector: handleLabelKey + "=" + handle,
	})
	if err != nil {
		return nil, err
	}
	return listed.Items, nil
}

// repeatedInPlace reports whether this container's step is one the engine
// may run again in place: not an exact execution, and not a container that
// was only looked up.
func (c *Container) repeatedInPlace() bool {
	return !c.lookedUp && c.containerSpec.ExecutionControl == nil
}

// isCheck reports whether this is a check's container, which every check of
// the resource reuses.
func (c *Container) isCheck() bool {
	return c.containerSpec.Type == db.ContainerTypeCheck || c.metadata.Type == db.ContainerTypeCheck
}

// mayHaveRunBefore reports whether a run of this step may have gone before
// the one about to be made: its container was found already made, or this
// container made a pod or a Job before.
func (c *Container) mayHaveRunBefore() bool {
	return c.reused || c.madeRun.Load()
}

// nameLaterRunDirectory gives a run that may not be the step's first, and is
// not a repeat, a step directory of its own, before its pod is composed. A
// first run keeps steps/<handle>, and a repeat has the directory its setup
// named. So does a check: no later step reads a check's directory, and every
// check of a resource reuses the one container.
//
// A Job or pod the step then finds and follows names its own directory, and
// that one is taken instead (followStepDirectory).
func (c *Container) nameLaterRunDirectory() {
	if !c.mayHaveRunBefore() || !c.repeatedInPlace() || c.containerSpec.Repeat != nil {
		return
	}
	if c.isCheck() {
		return
	}
	c.stepDirMu.Lock()
	c.stepDir = repeatStepDirectory(c.handle, newRunID())
	c.stepDirMu.Unlock()
}

// newRunID is an ID no other run of any step has, fit to name a step
// directory (validRepeatID).
func newRunID() string {
	var id [8]byte
	if _, err := rand.Read(id[:]); err != nil {
		return strconv.FormatInt(time.Now().UnixNano(), 36)
	}
	return hex.EncodeToString(id[:])
}

// earlierRunLeft is the interruption of a run of this step that went before
// the one about to be made and left a pod, or nil. made is the UID of the
// step Job this run has just created, still suspended; its pods are this
// run's.
//
// The caller makes nothing when it is not nil. A pod that is not terminal is
// preferred to one that is: it is the one that may be running the command.
//
// A list that failed is the step's error. A step that ends before it comes
// here -- cancelled, or never reached by a plan run again from the top --
// looked for no pod: the build's pods are asked about as a whole before
// anything is run beside them (BuildPods).
func (c *Container) earlierRunLeft(ctx context.Context, made types.UID) error {
	if !c.mayHaveRunBefore() || !c.repeatedInPlace() || c.containerSpec.Repeat != nil {
		return nil
	}
	if err := c.removeStepJobsOfTheOtherRuntime(ctx); err != nil {
		return wrapIfTransient(err)
	}
	pods, err := c.stepPods(ctx)
	if err != nil {
		return wrapIfTransient(fmt.Errorf("listing the pods the step's earlier runs left: %w", err))
	}
	var lost runtime.InterruptionError
	terminal := true
	for i := range pods {
		pod := &pods[i]
		if made != "" && pod.Labels[jobUIDLabelKey] == string(made) {
			continue
		}
		interruption := earlierRunInterruption(pod)
		if !podTerminal(pod) && pod.DeletionTimestamp == nil {
			interruption, err = c.deleteUnfollowedPod(ctx, pod)
			if err != nil {
				return err
			}
		}
		if interruption == nil {
			continue
		}
		c.noteRunFound(pod.Labels)
		if lost == nil || (terminal && !podTerminal(pod)) {
			lost, terminal = interruption, podTerminal(pod)
		}
	}
	if lost == nil {
		return nil
	}
	return lost
}

// earlierRunInterruption is the interruption that a pod of an earlier run of
// a step stands for, when the step comes to it with no repeat:
//
//   - a pod that is being deleted and has not ended may be running the
//     command. Nothing is run in it or beside it;
//   - a terminal pod that an interruption took, with no exit recorded, is a
//     lost run. It is known dead, and the run that follows it is a repeat;
//   - any other terminal pod is a run that ended by itself, and stands for
//     nothing: nil.
//
// A pod that is running with no deletion asked of it is not lost, and is not
// said to be: it stands for nothing here. Under the step's own name it is
// followed; under any other it is deleteUnfollowedPod's.
//
// A pause pod says nothing of the command exec'd into it, so its command is
// counted as started.
func earlierRunInterruption(pod *corev1.Pod) runtime.InterruptionError {
	started := earlierRunCommandStarted(pod)
	if podTerminal(pod) {
		if _, recorded := pod.Annotations[exitStatusAnnotationKey]; recorded {
			return nil
		}
		return interruptionErrorForPod(pod, false, started, nil)
	}
	if pod.DeletionTimestamp == nil {
		return nil
	}
	return interruptionErrorForPod(pod, true, started,
		fmt.Errorf("pod %s of an earlier run of the step is still being deleted (%s), so nothing is run in it or beside it", pod.Name, pod.Status.Phase))
}

func earlierRunCommandStarted(pod *corev1.Pod) bool {
	return pod.Labels[runtimeLabelKey] != StepRuntimeJob || commandMayHaveStarted(pod)
}

// deleteUnfollowedPod deletes a pod of an earlier run of the step that is
// running, with no deletion asked of it, and that the step about to be made
// cannot follow, and returns the interruption that deletion is.
//
// The step follows an earlier run by its own Job or pause pod name. A live
// pod it meets only by the step's handle is under neither: a Job's pod met
// by the exec step runtime or a pause pod met by the job step runtime (the
// step runtime was changed under a build), or a Job's pod whose Job is gone
// and that the garbage collector has not come to yet. No Wait of this web
// can read such a pod's outcome, so it cannot be followed, and nothing is
// run beside it. It is deleted, without force and by its UID, and only then
// said to have been deleted. The step's repeat waits until it is known dead,
// as for any lost run.
//
// The interruption names no node. The pod was not lost with its node, and
// the repeat has no reason to keep off it.
func (c *Container) deleteUnfollowedPod(ctx context.Context, pod *corev1.Pod) (runtime.InterruptionError, error) {
	uid := pod.UID
	err := c.clientset.CoreV1().Pods(pod.Namespace).Delete(ctx, pod.Name, metav1.DeleteOptions{
		Preconditions: &metav1.Preconditions{UID: &uid},
	})
	if apierrors.IsNotFound(err) || apierrors.IsConflict(err) {
		// The pod that was looked at is gone already.
		return nil, nil
	}
	if err != nil {
		return nil, wrapIfTransient(fmt.Errorf(
			"deleting pod %s of an earlier run of the step, which is still running and cannot be followed: %w", pod.Name, err))
	}
	return runtime.NewInterruptionError(runtime.Interruption{
		Reason:         runtime.InterruptionPodDeleted,
		Pod:            pod.Name,
		CommandStarted: earlierRunCommandStarted(pod),
	}, fmt.Errorf("pod %s of an earlier run of the step was still running on node %s and this run of the step cannot follow it; "+
		"the web deleted it, and nothing is run beside it", pod.Name, pod.Spec.NodeName)), nil
}

// noteRunFound remembers the repeat number that a Job or pod of this step
// carries, when the container found it and did not make it. It is the number
// of the run an interruption of this container then reports (lostRunRepeat).
func (c *Container) noteRunFound(labels map[string]string) {
	// A check reuses its container, and what it finds there was made for a
	// check before it: that one's number says nothing of this one.
	if c.isCheck() {
		return
	}
	number, err := strconv.Atoi(labels[repeatLabelKey])
	if err != nil || number <= 0 {
		return
	}
	for {
		known := c.foundRepeat.Load()
		if int32(number) <= known || c.foundRepeat.CompareAndSwap(known, int32(number)) {
			return
		}
	}
}

// lostRunRepeat is which run of the step a run of this container is: 0 for a
// first run, the repeat's number for a repeat, and for a run a web found
// after a restart the number its Job or pod carries. The engine counts its
// repeats from it (runtime.LostRunRepeat), so a web that restarted does not
// give the step a new budget while the lost run's Job or pod is there to
// read.
func (c *Container) lostRunRepeat() int {
	number := int(c.foundRepeat.Load())
	if repeat := c.containerSpec.Repeat; repeat != nil && repeat.Number > number {
		number = repeat.Number
	}
	return number
}
