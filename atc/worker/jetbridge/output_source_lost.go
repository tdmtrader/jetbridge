package jetbridge

import (
	"context"

	"github.com/concourse/concourse/atc/runtime"
	"github.com/concourse/concourse/hangar/executioncontrol"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// ExecutionPods says what Kubernetes shows of the pods of one exact
// execution: whether the pod that could be running its command is known
// dead, whether it is being taken, and whether the execution's node still
// exists (runtime.ExecutionPods). It only reads. Nothing of an exact
// execution is ever removed here, a terminal pod included: the answer is
// what the API says now, and a caller that wants to wait asks again.
//
// handle is the step's container handle, which every pod of the step
// carries. started is the pod the execution's start names, empty when the
// Run retained no start. With a start, that pod alone decides: the command
// ran in it and nowhere else, and a pause pod a later web made under the
// same handle runs nothing. With no start every pod of the handle must be
// dead, because any of them might hold a start nobody retained.
func (s *OutputSource) ExecutionPods(ctx context.Context, handle, node, nodeUID string, started executioncontrol.PodUID) (runtime.ExecutionPods, error) {
	var observed runtime.ExecutionPods

	found, err := s.client.CoreV1().Nodes().Get(ctx, node, metav1.GetOptions{})
	switch {
	case apierrors.IsNotFound(err):
		observed.NodeGone = true
	case err != nil:
		return observed, err
	default:
		observed.NodeGone = string(found.UID) != nodeUID
	}

	var pods []corev1.Pod
	if handle != "" {
		label := handle
		if len(label) > 63 {
			// As buildPodLabels cuts it.
			label = label[:63]
		}
		listed, err := s.client.CoreV1().Pods(s.controls.config.Namespace).List(ctx, metav1.ListOptions{
			LabelSelector: handleLabelKey + "=" + label,
		})
		if err != nil {
			return observed, err
		}
		pods = listed.Items
	}

	// What the step is said to have been lost with when no pod is left to
	// say: its node, when that is gone, and a deletion otherwise.
	observed.Interruption = runtime.Interruption{Reason: runtime.InterruptionPodDeleted, Pod: handle, Node: node}
	if observed.NodeGone {
		observed.Interruption.Reason = runtime.InterruptionNodeLost
	}

	observed.Dead = true
	described := false
	for i := range pods {
		pod := &pods[i]
		if started != "" && string(pod.UID) != string(started) {
			continue
		}
		deleting := pod.DeletionTimestamp != nil
		reason, taken := interruptionReasonForPod(pod, deleting)
		if !podTerminal(pod) {
			observed.Dead = false
			if deleting || taken {
				observed.Taken = true
			}
		}
		if !described || !podTerminal(pod) {
			if !taken {
				reason = observed.Interruption.Reason
			}
			podNode := pod.Spec.NodeName
			if podNode == "" {
				podNode = node
			}
			observed.Interruption = runtime.Interruption{Reason: reason, Pod: pod.Name, Node: podNode}
			described = true
		}
	}
	return observed, nil
}
