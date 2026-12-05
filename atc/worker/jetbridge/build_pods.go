package jetbridge

import (
	"context"
	"fmt"
	"strconv"
	"time"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
)

// BuildPods answers, for a build, whether anything its steps were given may
// still be running a command: the question asked before something is run
// beside what an earlier run of the build left (ADR-0015, ADR-0016).
//
// It asks about the pods themselves, and not about what the build's plan did
// this time. A web that restarted runs the plan from the top, and the plan
// does not reach every step it reached before: a fail-fast in_parallel stops
// scheduling, a sequence ends at an earlier step, a hook is not due, an
// attempt is replayed and skipped. A step the plan did not reach looked for
// no pod, and its pod from before is still there.
type BuildPods struct {
	clientset kubernetes.Interface
	cfg       Config
}

// NewBuildPods is the BuildPods of the step namespace of cfg.
func NewBuildPods(clientset kubernetes.Interface, cfg Config) *BuildPods {
	return &BuildPods{clientset: clientset, cfg: cfg}
}

// NotKnownDead names a step pod, or a step Job, of the build that is not
// known dead and that asked says is one to ask about, by the handle it
// carries. It returns "" when there is none.
//
// Every step pod and step Job carries its build's id (buildIDLabelKey) and
// its container's handle (handleLabelKey), on both step runtimes, so what is
// asked about is everything the build was given, by any web.
//
// Known dead is ADR-0015's: the pod is terminal, or gone from the API. A pod
// that is being deleted and has not ended is not dead. Two things more are
// taken as ended:
//
//   - a pause pod with its command's exit recorded on it. The exec step
//     runtime's pod outlives its command until the build ends, and the exit
//     is recorded when the command has ended;
//   - a step Job that is suspended, finished or being deleted, with no pod:
//     nothing unsuspends a Job but the step it is of, and neither of the
//     others makes a pod.
//
// A pause pod with no exit recorded is counted as running its command,
// whether or not one was ever exec'd into it: the pod does not say.
//
// It waits up to interruptedRunGrace for what it finds to end: a step that
// was just cancelled has a pod that is ending, and that pod is not one to
// refuse over. A list or a read that fails is returned as it is, and so is
// the end of ctx: nothing was learned, and the caller runs nothing beside
// what it could not ask about.
func (p *BuildPods) NotKnownDead(ctx context.Context, buildID int, asked func(handle string) (bool, error)) (string, error) {
	graceEnds := time.Now().Add(interruptedRunGrace)
	poll := 50 * time.Millisecond
	for {
		found, err := p.notKnownDead(ctx, buildID, asked)
		if err != nil || found == "" {
			return "", err
		}
		if time.Now().After(graceEnds) {
			return found, nil
		}
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case <-time.After(poll):
		}
		if poll < time.Second {
			poll *= 2
		}
	}
}

func (p *BuildPods) notKnownDead(ctx context.Context, buildID int, asked func(handle string) (bool, error)) (string, error) {
	ofBuild := metav1.ListOptions{LabelSelector: buildIDLabelKey + "=" + strconv.Itoa(buildID)}

	// Jobs first: a Job seen with no pod, whose pod is made between the two
	// lists, is still named here.
	jobs, err := p.clientset.BatchV1().Jobs(p.cfg.Namespace).List(ctx, ofBuild)
	if err != nil {
		// Under exec the web makes no step Job, and a Role from a chart
		// older than this web may not grant the list (stepJobsForbidden).
		// What a web left under job is still found by its pod.
		if p.cfg.StepRuntime == StepRuntimeJob || !apierrors.IsForbidden(err) {
			return "", fmt.Errorf("listing the step jobs of build %d: %w", buildID, err)
		}
		jobs = &batchv1.JobList{}
	}
	pods, err := p.clientset.CoreV1().Pods(p.cfg.Namespace).List(ctx, ofBuild)
	if err != nil {
		return "", fmt.Errorf("listing the step pods of build %d: %w", buildID, err)
	}

	for i := range pods.Items {
		pod := &pods.Items[i]
		if !podMayRunCommand(pod) {
			continue
		}
		ask, err := asked(pod.Labels[handleLabelKey])
		if err != nil {
			return "", err
		}
		if ask {
			return "pod " + pod.Name, nil
		}
	}
	for i := range jobs.Items {
		job := &jobs.Items[i]
		if !jobMayMakePod(job) {
			continue
		}
		ask, err := asked(job.Labels[handleLabelKey])
		if err != nil {
			return "", err
		}
		if ask {
			return "step job " + job.Name, nil
		}
	}
	return "", nil
}

// podMayRunCommand reports whether pod is not known dead, as NotKnownDead
// has it.
func podMayRunCommand(pod *corev1.Pod) bool {
	if podTerminal(pod) {
		return false
	}
	if pod.Labels[runtimeLabelKey] == StepRuntimeJob {
		return true
	}
	_, exited := pod.Annotations[exitStatusAnnotationKey]
	return !exited
}

// jobMayMakePod reports whether the Job controller may still make a pod for
// job: it is unsuspended, unfinished and not being deleted. The pod it has
// made is asked about as a pod.
func jobMayMakePod(job *batchv1.Job) bool {
	if job.DeletionTimestamp != nil || (job.Spec.Suspend != nil && *job.Spec.Suspend) {
		return false
	}
	for _, condition := range job.Status.Conditions {
		if (condition.Type == batchv1.JobComplete || condition.Type == batchv1.JobFailed) && condition.Status == corev1.ConditionTrue {
			return false
		}
	}
	return true
}
