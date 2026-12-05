package jetbridge

// What a Node object says of its own end, read by the web where it already
// reads the node: when a step's pod is lost there, and when a repeat is
// placed. The web keeps no watch on nodes (ADR-0018). A node that is being
// terminated loses its pods within moments, and the watch each step holds on
// its own pod is what ends the wait.
//
// Two things on the Node say that it was given notice of its preemption:
//
//   - the artifact daemon's annotation (preemptionAnnotation), which the
//     node's daemon writes when the cloud tells the machine it is being
//     taken, with the time it was told;
//   - a termination taint the cloud's own controller puts on the node
//     (terminationTaints).
//
// Neither needs a cloud API here: both are on the Node object.

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/concourse/concourse/atc/runtime"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// preemptionNoticeValidity is how long a daemon's notice on a Node is
// believed. A notice is for a machine that goes within minutes. One older than
// this is on a Node object that outlived its machine (a cloud that gives the
// replacement the same name) and says nothing of a loss now. The daemon also
// clears the annotation when it starts.
const preemptionNoticeValidity = 15 * time.Minute

// preemptionNoticeSkew is how far ahead of the web's clock a notice's time
// may be and still be believed.
const preemptionNoticeSkew = time.Minute

// terminationTaints are the taints that say a node's machine is being taken.
// GKE's is here from the name it is known by; its documentation of Spot VMs
// does not describe it (ADR-0018), so the daemon's annotation, written from
// the machine's own metadata, is what a GKE cluster is expected to rely on.
var terminationTaints = []string{
	"cloud.google.com/impending-node-termination",
}

// goneTaints are the taints Kubernetes itself puts on a node it has lost
// touch with. Such a node may come back, so they are no notice of a
// preemption. They are a reason to name the node among those a repeat keeps
// off, but only while the node is not Ready: the node controller lifts the
// taint a moment after the node reports Ready again, and a Ready node under a
// taint not yet lifted took repeats before notices were read and still does.
var goneTaints = map[string]corev1.TaintEffect{
	corev1.TaintNodeUnreachable: corev1.TaintEffectNoExecute,
	corev1.TaintNodeNotReady:    corev1.TaintEffectNoExecute,
}

// nodeNoticeReadBudget bounds the one read of a lost pod's node.
const nodeNoticeReadBudget = 3 * time.Second

// preemptionNoticeOn reports whether node carries notice of its preemption,
// and what says so.
func preemptionNoticeOn(node *corev1.Node, now time.Time) (string, bool) {
	if node == nil {
		return "", false
	}
	if value := node.Annotations[preemptionAnnotation]; value != "" {
		// A time ahead of this clock by more than a clock's skew is not a
		// notice: it would be believed for as long as it is ahead.
		if at, err := time.Parse(time.RFC3339, value); err == nil &&
			now.Sub(at) <= preemptionNoticeValidity && at.Sub(now) <= preemptionNoticeSkew {
			return fmt.Sprintf("its artifact daemon was told at %s", at.UTC().Format(time.RFC3339)), true
		}
	}
	for _, taint := range node.Spec.Taints {
		for _, key := range terminationTaints {
			if taint.Key == key {
				return "it carries the taint " + key, true
			}
		}
	}
	return "", false
}

// nodeBeingTerminated reports whether node is one no step should be placed
// on because it is going or gone: it carries notice of its preemption, an
// operator declared it out of service, or it is not Ready under a taint
// Kubernetes puts on a node it has lost.
func nodeBeingTerminated(node *corev1.Node, now time.Time) bool {
	if _, noticed := preemptionNoticeOn(node, now); noticed {
		return true
	}
	for _, taint := range node.Spec.Taints {
		if taint.Key == corev1.TaintNodeOutOfService {
			return true
		}
		if effect, gone := goneTaints[taint.Key]; gone && effect == taint.Effect && !nodeReady(node) {
			return true
		}
	}
	return false
}

// noticedInterruption is an interruption on a node that carried notice of its
// preemption: the same loss, with preemption as its reason. It unwraps to the
// error the run ended with.
type noticedInterruption struct {
	interruption runtime.Interruption
	evidence     string
	lost         error
}

func (e *noticedInterruption) Error() string {
	said := fmt.Sprintf("node %s had notice of its preemption: %s", e.interruption.Node, e.evidence)
	var inner runtime.InterruptionError
	if errors.As(e.lost, &inner) {
		if cause := errors.Unwrap(inner); cause != nil {
			said += "; " + cause.Error()
		}
	}
	return e.interruption.String() + " (" + said + ")"
}

func (e *noticedInterruption) Unwrap() error { return e.lost }

func (e *noticedInterruption) InterruptionReason() runtime.InterruptionReason {
	return e.interruption.Reason
}

func (e *noticedInterruption) Interruption() runtime.Interruption { return e.interruption }

func (e *noticedInterruption) IsRetryable() bool { return !e.interruption.CommandStarted }

// preemptionNoticed is err, the interruption a run of this container ended
// with, read against the node it names. A pod lost on a node that carries
// notice of its preemption was preempted, whatever the pod itself shows took
// it: a deletion, the kubelet's shutdown, an eviction. The node is read once,
// here, when the pod is already lost. A node that cannot be read, or is gone,
// changes nothing.
func (c *Container) preemptionNoticed(err error) error {
	var interruption runtime.InterruptionError
	if c.clientset == nil || !errors.As(err, &interruption) {
		return err
	}
	lost := interruption.Interruption()
	if lost.Node == "" || lost.Reason == runtime.InterruptionPreempted {
		return err
	}
	// The step's own context may be over; the read is bounded by itself.
	ctx, cancel := context.WithTimeout(context.Background(), nodeNoticeReadBudget)
	defer cancel()
	node, getErr := c.clientset.CoreV1().Nodes().Get(ctx, lost.Node, metav1.GetOptions{})
	if getErr != nil {
		return err
	}
	evidence, noticed := preemptionNoticeOn(node, time.Now())
	if !noticed {
		return err
	}
	lost.Reason = runtime.InterruptionPreempted
	return &noticedInterruption{interruption: lost, evidence: evidence, lost: err}
}
