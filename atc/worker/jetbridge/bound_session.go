package jetbridge

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"time"

	"github.com/concourse/concourse/hangar/executioncontrol"
	"github.com/concourse/concourse/hangar/output"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
)

// ExecBoundSession is a transport for an already-authorized, one-use session.
// Its caller owns Run/principal authorization and supplies a fixed helper, not
// a command taken from the request. Stdin is never put in a Kubernetes object.
// The installed deadline survives loss of this controller. Actual termination
// and memory cleanup still require kubelet observation; a patch is not proof.
func (s *OutputSource) ExecBoundSession(ctx context.Context, node string, start executioncontrol.Acknowledgement, lifetime time.Duration, command []string, stdin io.Reader, stdout io.Writer) error {
	if s.executor == nil || lifetime <= 0 || len(command) == 0 || stdin == nil || stdout == nil {
		return output.ErrIncomplete
	}
	if err := start.Validate(); err != nil {
		return err
	}
	if start.Kind != executioncontrol.AcknowledgementStart {
		return output.ErrInvalidIdentity
	}
	client, err := s.recoveryClient(ctx, node, string(start.NodeUID))
	if err != nil {
		return err
	}
	current, err := client.Classify(ctx, start.Identity)
	if err != nil {
		return err
	}
	if err := current.Validate(); err != nil {
		return err
	}
	if current.Identity != start.Identity || current.Classification != executioncontrol.ClassificationExecuting {
		return fmt.Errorf("%w: session execution is not running", output.ErrConflict)
	}
	// Classification already proved a start exists. This can only replay that
	// start, and refuses another Pod/process instead of authorizing a new one.
	original, err := client.RecordStart(ctx, start.Identity, start.PodUID, start.ProcessIdentity)
	if err != nil {
		return err
	}
	if original != start {
		return output.ErrInvalidIdentity
	}
	pod, err := s.sessionPod(ctx, node, start)
	if err != nil {
		return err
	}
	containerID, err := liveSessionContainer(pod)
	if err != nil {
		return err
	}
	pod, seconds, deadline, err := s.installSessionDeadline(ctx, pod, lifetime)
	if err != nil {
		return err
	}
	if err := s.checkBoundSession(ctx, pod.Name, node, start, containerID, seconds, deadline); err != nil {
		return err
	}
	ctx, cancel := context.WithDeadline(ctx, deadline)
	defer cancel()
	if err := s.executor.ExecInPod(ctx, pod.Namespace, pod.Name, mainContainerName, command, stdin, stdout, nil, false, ExecAttrs{Purpose: "session-handoff"}); err != nil {
		return err
	}
	// Exec addresses a name. Refuse a successful response if it crossed a Pod
	// or node replacement; the caller must then treat readiness as uncertain.
	return s.checkBoundSession(ctx, pod.Name, node, start, containerID, seconds, deadline)
}

// InspectBoundSession reads everything ExecBoundSession refuses before it
// writes, and writes nothing: no start is replayed, no pod patched, nothing
// exec'd. The node's ledger holds the execution as executing under this very
// start (read, where ExecBoundSession replays it); the start's pod is on the
// node with its first main running; and lifetime from the pod's start is not
// already spent. Its caller has not yet spent the session's one use, and
// asks so that a target that is plainly gone does not cost it.
//
// nil promises nothing about what follows: ExecBoundSession makes every one
// of these checks itself.
func (s *OutputSource) InspectBoundSession(ctx context.Context, node string, start executioncontrol.Acknowledgement, lifetime time.Duration) error {
	if s.executor == nil || lifetime <= 0 {
		return output.ErrIncomplete
	}
	if err := start.Validate(); err != nil {
		return err
	}
	if start.Kind != executioncontrol.AcknowledgementStart {
		return output.ErrInvalidIdentity
	}
	// Nothing in this reading is particular to a step Job's start.
	_, classified, err := s.executingJobStart(ctx, node, start)
	if err != nil {
		return err
	}
	if classified.Classification != executioncontrol.ClassificationExecuting {
		return fmt.Errorf("%w: session execution is not running", output.ErrConflict)
	}
	pod, err := s.sessionPod(ctx, node, start)
	if err != nil {
		return err
	}
	if _, err := liveSessionContainer(pod); err != nil {
		return err
	}
	_, _, err = sessionDeadline(pod, lifetime)
	return err
}

// sessionPod is the pod the start names, read on the start's node.
func (s *OutputSource) sessionPod(ctx context.Context, node string, start executioncontrol.Acknowledgement) (*corev1.Pod, error) {
	pods, err := s.client.CoreV1().Pods(s.controls.config.Namespace).List(ctx, metav1.ListOptions{FieldSelector: "spec.nodeName=" + node})
	if err != nil {
		return nil, err
	}
	for index := range pods.Items {
		if string(pods.Items[index].UID) == string(start.PodUID) {
			return &pods.Items[index], nil
		}
	}
	return nil, fmt.Errorf("%w: original session Pod is absent", output.ErrUnresolved)
}

// sessionDeadline is what holding pod to lifetime from its start comes to:
// the seconds its activeDeadlineSeconds must be, which a tighter deadline the
// pod already has lowers and nothing raises, and the moment they run out. A
// lifetime already spent is refused. The pod must have started.
func sessionDeadline(pod *corev1.Pod, lifetime time.Duration) (int64, time.Time, error) {
	seconds := int64((lifetime-1)/time.Second) + 1
	if pod.Spec.ActiveDeadlineSeconds != nil && *pod.Spec.ActiveDeadlineSeconds < seconds {
		seconds = *pod.Spec.ActiveDeadlineSeconds
	}
	deadline := pod.Status.StartTime.Add(time.Duration(seconds) * time.Second)
	if !time.Now().Before(deadline) {
		return 0, time.Time{}, fmt.Errorf("%w: session lifetime expired", output.ErrConflict)
	}
	return seconds, deadline, nil
}

// sessionDeadlineAttempts bounds how often the session deadline's patch is
// tried against a pod that changed under it, and sessionDeadlineRetryPause is
// the pause before the first retry; each later one waits that much longer.
const sessionDeadlineAttempts = 5

var sessionDeadlineRetryPause = 100 * time.Millisecond

// installSessionDeadline holds a session's pod to lifetime from the pod's
// start, as its activeDeadlineSeconds: the kubelet ends the pod then, whatever
// becomes of this web. A deadline the pod already has that is tighter is
// kept, never raised. It returns the pod as patched, the seconds the pod is
// held to and the moment they run out; a lifetime already spent is refused
// and nothing is patched.
//
// The patch is tested against the pod that was read, by UID and
// resourceVersion, so the deadline lands on the pod that was judged and on no
// later state of it. Any write to the pod in between fails that test, and a
// pod that has just started its command is written to by its kubelet. A
// refused patch is therefore tried again a bounded number of times, each on a
// fresh read that must be the same pod, still live: the caller has already
// spent a one-use claim, and one status write must not cost it.
//
// The API server answers a failed test with 422, which is also how it
// answers a patch it refuses on its merits: an admission policy, or a
// deadline it will not accept. The two cannot be told apart from the status,
// so a genuine refusal is retried as well, to the same bound, each time on a
// fresh read, and then fails with ErrConflict carrying the server's reason.
// That costs a doomed delivery about a second of waiting.
func (s *OutputSource) installSessionDeadline(ctx context.Context, pod *corev1.Pod, lifetime time.Duration) (*corev1.Pod, int64, time.Time, error) {
	for attempt := 1; ; attempt++ {
		seconds, deadline, err := sessionDeadline(pod, lifetime)
		if err != nil {
			return nil, 0, time.Time{}, err
		}
		if pod.Spec.ActiveDeadlineSeconds != nil && *pod.Spec.ActiveDeadlineSeconds <= seconds {
			return pod, seconds, deadline, nil
		}
		patch, err := json.Marshal([]map[string]any{
			{"op": "test", "path": "/metadata/uid", "value": string(pod.UID)},
			{"op": "test", "path": "/metadata/resourceVersion", "value": pod.ResourceVersion},
			{"op": "add", "path": "/spec/activeDeadlineSeconds", "value": seconds},
		})
		if err != nil {
			return nil, 0, time.Time{}, err
		}
		patched, err := s.client.CoreV1().Pods(pod.Namespace).Patch(ctx, pod.Name, types.JSONPatchType, patch, metav1.PatchOptions{})
		if err == nil {
			return patched, seconds, deadline, nil
		}
		if !apierrors.IsInvalid(err) && !apierrors.IsConflict(err) {
			return nil, 0, time.Time{}, err
		}
		if attempt == sessionDeadlineAttempts {
			return nil, 0, time.Time{}, fmt.Errorf("%w: pod %s changed under each of %d attempts to install its session deadline: %v",
				output.ErrConflict, pod.Name, attempt, err)
		}
		select {
		case <-ctx.Done():
			return nil, 0, time.Time{}, ctx.Err()
		case <-time.After(time.Duration(attempt) * sessionDeadlineRetryPause):
		}
		current, err := s.client.CoreV1().Pods(pod.Namespace).Get(ctx, pod.Name, metav1.GetOptions{})
		if err != nil {
			return nil, 0, time.Time{}, err
		}
		if current.UID != pod.UID {
			return nil, 0, time.Time{}, output.ErrInvalidIdentity
		}
		if _, err := liveSessionContainer(current); err != nil {
			return nil, 0, time.Time{}, err
		}
		pod = current
	}
}

func (s *OutputSource) checkBoundSession(ctx context.Context, name, node string, start executioncontrol.Acknowledgement, containerID string, seconds int64, deadline time.Time) error {
	pod, err := s.client.CoreV1().Pods(s.controls.config.Namespace).Get(ctx, name, metav1.GetOptions{})
	if err != nil {
		return err
	}
	if string(pod.UID) != string(start.PodUID) || pod.Spec.NodeName != node {
		return output.ErrInvalidIdentity
	}
	actual, err := liveSessionContainer(pod)
	if err != nil {
		return err
	}
	if actual != containerID || pod.Spec.ActiveDeadlineSeconds == nil || *pod.Spec.ActiveDeadlineSeconds > seconds ||
		pod.Status.StartTime.Add(time.Duration(*pod.Spec.ActiveDeadlineSeconds)*time.Second).After(deadline) {
		return fmt.Errorf("%w: session container or deadline changed", output.ErrConflict)
	}
	_, err = s.recoveryClient(ctx, node, string(start.NodeUID))
	return err
}

func liveSessionContainer(pod *corev1.Pod) (string, error) {
	if pod.DeletionTimestamp != nil || pod.Status.Phase != corev1.PodRunning || pod.Status.StartTime == nil || pod.Spec.RestartPolicy != corev1.RestartPolicyNever {
		return "", fmt.Errorf("%w: session Pod is not live", output.ErrUnresolved)
	}
	for _, status := range pod.Status.ContainerStatuses {
		if status.Name == mainContainerName && status.State.Running != nil && status.RestartCount == 0 && status.ContainerID != "" {
			return status.ContainerID, nil
		}
	}
	return "", fmt.Errorf("%w: original session container is not running", output.ErrUnresolved)
}
