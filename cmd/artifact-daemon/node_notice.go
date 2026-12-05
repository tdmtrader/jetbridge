package main

// What a Node object says of its own end, as this daemon and the web both
// read it (ADR-0018; the web's reading is atc/worker/jetbridge/node_notice.go).

import (
	"time"

	corev1 "k8s.io/api/core/v1"
)

// PreemptionNoticeAnnotation is written on the daemon's Node with the time
// (RFC 3339) the daemon had notice that the node is being taken. The web
// reads it (atc/worker/jetbridge/node_notice.go: preemptionAnnotation) and
// believes it for a quarter of an hour. AddLabel clears it when a daemon
// starts, for a Node object that outlived its machine.
const PreemptionNoticeAnnotation = "concourse-ci.org/preemption-notice"

// terminationTaints are the taints on a Node that say its machine is being
// taken. The web reads the same list (node_notice.go: terminationTaints).
var terminationTaints = []string{
	"cloud.google.com/impending-node-termination",
}

// noticeValidity is how long a notice annotation is believed, by a peer's
// daemon here and by the web (node_notice.go: preemptionNoticeValidity). The
// daemon that wrote it writes it again while its node is still being taken.
const noticeValidity = 15 * time.Minute

// nodeNoticed reports whether node carries notice that it is being taken: a
// daemon's annotation within its validity, or a termination taint.
func nodeNoticed(node *corev1.Node, now time.Time) bool {
	if value := node.Annotations[PreemptionNoticeAnnotation]; value != "" {
		if at, err := time.Parse(time.RFC3339, value); err == nil && now.Sub(at) <= noticeValidity && at.Sub(now) <= time.Minute {
			return true
		}
	}
	_, tainted := terminationTaintOn(node)
	return tainted
}

// terminationTaintOn is the termination taint node carries, if it carries one.
func terminationTaintOn(node *corev1.Node) (string, bool) {
	for _, taint := range node.Spec.Taints {
		for _, key := range terminationTaints {
			if taint.Key == key {
				return key, true
			}
		}
	}
	return "", false
}
